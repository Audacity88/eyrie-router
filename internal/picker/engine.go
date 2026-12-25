package picker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Audacity88/eyrie-router/internal/config"
)

// Engine runs the v0 decision flow (README section 4).
type Engine struct {
	DataDir         string
	ObsDirs         []string
	Ranker          LLM
	Classifier      Classifier // primary (FastScorer)
	Fallback        Classifier // used when the primary errors or is unsure (Haiku)
	MinClassifyConf float64    // below this FastScorer confidence, ask the fallback too
	Now             func() time.Time
	// rankers: per-request ranker choice (nil = e.Ranker only).
	rankers *rankerPool
	// FastScorer scores the quick preview. Nil = no preview.
	FastScorer *FastScorerClient
	// Usage is the team's API Gateway gateway usage. Nil = none.
	Usage *UsageSource
	// Local returns the local inventory (lane 2). Nil = catalog only.
	Local func(ctx context.Context, taskType string, withCandidates bool) ([]byte, error)
	// LocalTimeout bounds one inventory call (and the warm-up). Zero means
	// DefaultLocalTimeout. An unreachable local worker costs at most this.
	LocalTimeout time.Duration
	// RankerErr is why no ranker could be built (no key). The engine still
	// serves the catalog and the FastScorer preview; Recommend returns
	// ErrRankerUnavailable wrapping it (picker).
	RankerErr error
}

// DefaultLocalTimeout bounds the local inventory per request.
const DefaultLocalTimeout = 25 * time.Second

// ErrRankerUnavailable: Recommend can't run because no ranking model is
// configured. The server answers 503; the preview still works.
var ErrRankerUnavailable = errors.New("no ranking model available")

func (e *Engine) localTimeout() time.Duration {
	if e.LocalTimeout > 0 {
		return e.LocalTimeout
	}
	return DefaultLocalTimeout
}

// WarmUp fills the local inventory cache for the request shape the page
// sends first (no task type, candidates included), bounded like a request.
// Errors are logged, not returned: a cold or failed warm-up only means the
// first request does the work itself.
func (e *Engine) WarmUp(ctx context.Context) {
	if e.Local == nil {
		return
	}
	t0 := time.Now()
	lctx, cancel := context.WithTimeout(ctx, e.localTimeout())
	defer cancel()
	if _, err := e.Local(lctx, "", true); err != nil {
		slog.Warn("picker: local inventory warm-up failed", "error", err, "ms", time.Since(t0).Milliseconds())
		return
	}
	slog.Info("picker: local inventory warmed", "ms", time.Since(t0).Milliseconds())
}

var (
	defaultMu    sync.Mutex
	defaultEng   *Engine
	defaultRetry time.Time // earliest rebuild of a ranker-less engine
)

// rankerRetryEvery throttles rebuilding an engine that has no ranker, so a
// missing key doesn't rebuild (and re-warm) on every request.
const rankerRetryEvery = 30 * time.Second

// Default returns the process-wide engine built from the vault and env,
// shared by the HTTP handlers and the commander tool. A failed build is
// retried on the next call, and so is an engine built without a ranker,
// so adding a key in Settings needs no restart. A new engine warms the
// local inventory in the background (bounded by LocalTimeout).
func Default() (*Engine, error) {
	defaultMu.Lock()
	defer defaultMu.Unlock()
	if defaultEng != nil && (defaultEng.RankerErr == nil || time.Now().Before(defaultRetry)) {
		return defaultEng, nil
	}
	defaultRetry = time.Now().Add(rankerRetryEvery)
	e, err := NewEngine(nil)
	if err != nil {
		if defaultEng != nil {
			return defaultEng, nil // keep serving the preview
		}
		return nil, err
	}
	if defaultEng == nil || e.RankerErr == nil {
		first := defaultEng == nil
		defaultEng = e
		if first {
			go e.WarmUp(context.Background())
		}
	}
	return defaultEng, nil
}

// NewEngine wires the ranker (commander provider), FastScorer classifier with a
// Haiku fallback, the repo data dir and ~/.eyrie/picker/observations.
func NewEngine(vault *config.KeyVault) (*Engine, error) {
	dir, err := DataDir()
	if err != nil {
		return nil, err
	}
	// No ranker (no key) is not fatal: the catalog and the FastScorer preview
	// still work, and Recommend says what is missing (picker).
	ranker, rankerErr := NewRanker(vault)
	if rankerErr != nil {
		slog.Warn("picker: no ranking model; preview only", "error", rankerErr)
	}
	e := &Engine{DataDir: dir, ObsDirs: []string{ObservationsDir()}, Ranker: ranker, RankerErr: rankerErr, MinClassifyConf: 0.5, Now: time.Now, Local: LocalInventory}
	if ranker != nil {
		e.rankers = newRankerPool(vault)
	}
	e.FastScorer = NewFastScorer(vault)
	if jc, err := NewFastScorerClassifier(e.FastScorer); err == nil {
		e.Classifier = jc
	} else {
		slog.Warn("picker: FastScorer classifier unavailable", "error", err)
	}
	if h := NewFastLLM(vault); h != nil {
		e.Fallback = NewLLMClassifier(h)
	} else if ranker != nil {
		// No Gateway key: classify with the ranker's provider.
		e.Fallback = NewLLMClassifier(ranker)
	}
	if e.Classifier == nil {
		e.Classifier, e.Fallback = e.Fallback, nil
	}
	if e.Usage = NewUsageSource(vault); e.Usage != nil {
		e.Usage.Rows() // warm the cache in the background
	}
	return e, nil
}

// LoadCatalogMerged loads the catalog and overlays local offerings.
func (e *Engine) LoadCatalogMerged(ctx context.Context) (*Catalog, error) {
	return e.loadCatalog(ctx, "", false)
}

func (e *Engine) loadCatalog(ctx context.Context, taskType string, withCandidates bool) (*Catalog, error) {
	c, path, err := LoadCatalog(e.DataDir)
	if err != nil {
		return nil, err
	}
	if e.Local != nil {
		lctx, cancel := context.WithTimeout(ctx, e.localTimeout())
		raw, err := e.Local(lctx, taskType, withCandidates)
		cancel()
		if err != nil {
			slog.Warn("picker: local inventory unavailable; using catalog entries", "error", err)
		} else if err := mergeLocal(c, raw, NewAliasIndex(c)); err != nil {
			slog.Warn("picker: local inventory JSON rejected", "error", err)
		}
	}
	slog.Debug("picker: catalog loaded", "path", path, "offerings", len(c.Offerings))
	return c, nil
}

// loadObservations reads evidence files and benchmarks, and points each
// item at a catalog model id where its raw name resolves.
func (e *Engine) loadObservations(cat *Catalog) []Observation {
	obs, _ := LoadObservations(e.ObsDirs, []string{filepath.Join(e.DataDir, "observations.seed.jsonl")})
	obs = append(obs, LoadBenchmarks(filepath.Join(e.DataDir, "benchmarks.json"))...)
	remapped, unmapped := normaliseObservations(obs, NewAliasIndex(cat))
	slog.Debug("picker: observations loaded", "total", len(obs), "remapped", remapped, "unmapped", unmapped)
	return obs
}

// Recommend answers one request. Every response goes through the audience
// projection (audience.go) on the way out, whichever return path made it.
func (e *Engine) Recommend(ctx context.Context, req Request) (*Response, error) {
	var snap obsSnapshot
	resp, err := e.recommend(ctx, req, &snap)
	if err == nil {
		e.project(resp, req, &snap)
	}
	return resp, err
}

// obsSnapshot records the observations a request loaded, so the output
// gate checks against exactly what the ranker could have seen (Codex #405
// P2: seed file included).
type obsSnapshot struct {
	loaded bool
	obs    []Observation
}

// observationsFor loads observations and records them in snap.
func (e *Engine) observationsFor(cat *Catalog, snap *obsSnapshot) []Observation {
	obs := e.loadObservations(cat)
	if snap != nil {
		snap.loaded, snap.obs = true, obs
	}
	return obs
}

// project applies the output gate for req's audience. ValidateRequest has
// already defaulted an empty audience to "team"; an unvalidated request
// (an early error path) is treated as team too.
func (e *Engine) project(resp *Response, req Request, snap *obsSnapshot) {
	aud := req.Audience
	if aud != "dan" {
		aud = "team"
	}
	var private []Observation
	if aud == "team" {
		// The private notes and ids are needed only to spot leaks. Use the
		// request's own snapshot; a response that returned before loading
		// any (nothing fit) gets the same source set loaded here. The text
		// stays in this process.
		var all []Observation
		if snap != nil && snap.loaded {
			all = snap.obs
		} else {
			all, _ = LoadObservations(e.ObsDirs, []string{filepath.Join(e.DataDir, "observations.seed.jsonl")})
		}
		for _, o := range all {
			if o.Visibility == "private" {
				private = append(private, o)
			}
		}
	}
	ProjectForAudience(resp, aud, private)
}

func (e *Engine) recommend(ctx context.Context, req Request, snap *obsSnapshot) (*Response, error) {
	t0 := time.Now()
	if err := ValidateRequest(&req); err != nil {
		return nil, &RequestError{err}
	}
	if e.Ranker == nil && (e.rankers == nil || req.Ranker == "") {
		// Checked before any call, so a missing key costs nothing.
		why := e.RankerErr
		if why == nil {
			why = errors.New("no ranker configured")
		}
		return nil, fmt.Errorf("%w: %v", ErrRankerUnavailable, why)
	}
	// Classifier and local inventory run side by side. The inventory is
	// asked without a task type so its 10-minute cache serves every
	// request; the tool-calling filter lane 2 would apply per task type is
	// applied here instead (dropToolless).
	var (
		types   []string
		calls   []CallStat
		clsName string
		wg      sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		types, calls, clsName = e.classify(ctx, req)
	}()
	wantLocal := len(req.Surfaces) == 0 || contains(req.Surfaces, "local")
	cat, err := e.loadCatalog(ctx, "", wantLocal)
	wg.Wait()
	if err != nil {
		return nil, err
	}
	if needsTools(types[0]) {
		cat.Offerings = dropToollessCandidates(cat.Offerings)
	}
	resp := &Response{Rankings: map[string][]Pick{}, Conflicts: []Conflict{}, RuledOut: []RuledOut{}}
	for _, p := range RankingKeys {
		resp.Rankings[p] = []Pick{}
	}
	resp.Meta.CatalogUpdated = cat.Updated
	ranker, rankerLabel, err := e.rankerFor(req.Ranker)
	if err != nil {
		return nil, &RequestError{err}
	}
	resp.Meta.Model = ranker.ModelName()
	resp.Meta.RankerLabel = rankerLabel

	ix := NewAliasIndex(cat)
	var usage map[string]*ModelUsage
	if e.Usage != nil {
		usage = aggregateUsage(e.Usage.Rows(), ix)
		req.gateway = map[string]bool{}
		for id := range usage {
			req.gateway[id] = true
		}
	}

	survivors, ruled := Filter(cat.Offerings, req)
	resp.RuledOut = append(resp.RuledOut, ruled...)

	resp.Meta.Calls = append(resp.Meta.Calls, calls...)
	resp.Meta.Classifier = clsName
	resp.ReadAs.Types = types

	survivors, ruled = filterCapability(survivors, requiredCapability(types))
	resp.RuledOut = append(resp.RuledOut, ruled...)
	// Cap local suggestions only after every request and task filter, so
	// excluded suggestions cannot use a host's quota (Codex #364, #387).
	survivors = capLocalCandidates(survivors)

	if len(survivors) == 0 {
		resp.ReadAs.Summary = "Nothing in the catalog fits those limits."
		e.finish(resp, t0, 0)
		return resp, nil
	}

	models := map[string]string{}
	for _, o := range survivors {
		models[o.Model.ID] = o.Model.Name
	}
	sel := selectObservations(e.observationsFor(cat, snap), models, types, req.Audience)
	urls := sourceURLs(survivors)

	data := promptData(req, types, survivors, sel)
	var usageViews []aggView
	usageIDs := map[string]bool{}
	for id, name := range models {
		if m, ok := usage[id]; ok && m.Requests >= 20 {
			usageViews = append(usageViews, aggView{ID: UsageRef(id), Text: usageText(name, m)})
			usageIDs[UsageRef(id)] = true
		}
	}
	sort.Slice(usageViews, func(i, j int) bool { return usageViews[i].ID < usageViews[j].ID })
	data["Usage"] = usageViews
	if len(usageViews) > 0 {
		data["UsageWindow"] = usage[strings.TrimPrefix(usageViews[0].ID, "usage:gateway:")].WindowStart + " to " + usage[strings.TrimPrefix(usageViews[0].ID, "usage:gateway:")].WindowEnd
	}
	prompt, err := render("rank.tmpl", data)
	if err != nil {
		return nil, fmt.Errorf("render rank prompt: %w", err)
	}
	system := "You are a careful, plain-spoken advisor. Reply with JSON only."
	v := &validator{req: req, offerings: indexOfferings(survivors), sel: sel, urls: urls, usage: usageIDs}

	resp.Meta.Candidates = len(survivors)
	resp.Meta.CandidateModels = len(models)
	out, st, err := ranker.Complete(ctx, system, prompt, 6000)
	st.Purpose = "rank"
	resp.Meta.Calls = append(resp.Meta.Calls, st)
	if err != nil {
		e.finish(resp, t0, sel.used)
		return nil, fmt.Errorf("ranking call: %w", err)
	}
	parsed, problems := v.check(out)
	if len(problems) > 0 {
		slog.Info("picker: ranking had problems, retrying once", "problems", len(problems))
		retry := prompt + "\n\n## Your previous answer\n\n" + out + "\n\n## Problems found in it\n\n- " + strings.Join(problems, "\n- ") +
			"\n\nReturn the full corrected JSON. Use only offering ids and evidence ids listed above; a claim without one is a judgement with refs []."
		out2, st2, err2 := ranker.Complete(ctx, system, retry, 6000)
		st2.Purpose = "rank-retry"
		resp.Meta.Calls = append(resp.Meta.Calls, st2)
		if err2 == nil {
			if p2, probs2 := v.check(out2); p2 != nil {
				keepLocal(p2, parsed, v)
				parsed, problems = p2, probs2
			}
		} else {
			slog.Warn("picker: ranking retry failed; keeping first answer", "error", err2)
		}
	}
	if parsed == nil {
		e.finish(resp, t0, sel.used)
		// Problems quote the model's refs and kinds; report only how many.
		return nil, fmt.Errorf("ranking reply unusable (%d problems)", len(problems))
	}
	clean, dropped, relabelled := v.finalize(parsed)
	resp.Meta.Dropped = dropped
	resp.Meta.Relabelled = relabelled
	resp.ReadAs.Summary = strings.TrimSpace(parsed.ReadAsSummary)
	resp.Rankings = clean.Rankings
	resp.Offerings = map[string]Offering{}
	for _, picks := range resp.Rankings {
		for _, p := range picks {
			resp.Offerings[p.Offering] = v.offerings[p.Offering]
		}
	}
	resp.Conflicts = mergeConflicts(clean.Conflicts, append(outcomeConflicts(sel, types), sel.aggConflicts...))
	for i := range resp.Conflicts {
		resp.Conflicts[i].Models = conflictModels(resp.Conflicts[i].Refs, sel)
	}
	e.finish(resp, t0, sel.used)
	return resp, nil
}

// classify runs the primary classifier, falling back on error or low
// confidence; with no classifier at all the type is "other".
func (e *Engine) classify(ctx context.Context, req Request) ([]string, []CallStat, string) {
	text := req.Task
	if req.FullPrompt != nil {
		text = strings.TrimSpace(req.Task + "\n\n" + *req.FullPrompt)
	}
	var calls []CallStat
	if e.Classifier != nil {
		if jc, ok := e.Classifier.(*fastScorerClassifier); ok {
			a, st, err := jc.answer(ctx, text)
			calls = append(calls, st)
			if err == nil && a.Confidence >= e.MinClassifyConf {
				return typesFromDistribution(a.Choice, a.Probabilities), calls, jc.Name()
			}
			slog.Info("picker: FastScorer classification not used", "error", err, "confidence", a.Confidence)
		} else {
			types, st, err := e.Classifier.Classify(ctx, text)
			calls = append(calls, st)
			if err == nil {
				return types, calls, e.Classifier.Name()
			}
			slog.Warn("picker: classifier failed", "error", err)
		}
	}
	if e.Fallback != nil {
		types, st, err := e.Fallback.Classify(ctx, text)
		calls = append(calls, st)
		if err == nil {
			return types, calls, e.Fallback.Name()
		}
		slog.Warn("picker: fallback classifier failed", "error", err)
	}
	return []string{"other"}, calls, "none"
}

func (e *Engine) finish(resp *Response, t0 time.Time, used int) {
	now := time.Now
	if e.Now != nil {
		now = e.Now
	}
	resp.Meta.GeneratedAt = now().Format(time.RFC3339)
	resp.Meta.ObservationsUsed = used
	resp.Meta.LatencyMS = time.Since(t0).Milliseconds()
	var total float64
	priced, unpriced := 0, 0
	for _, c := range resp.Meta.Calls {
		if c.CostUSD != nil {
			total += *c.CostUSD
			priced++
		} else {
			unpriced++
		}
		slog.Info("picker: call", "purpose", c.Purpose, "model", c.Model, "in", c.InputTokens, "out", c.OutputTokens,
			"cost_usd", fmtCost(c.CostUSD), "ms", c.LatencyMS)
	}
	// A total is reported only when every call was priced; otherwise the
	// priced part is a lower bound and says so (picker: unknown cost is
	// labelled, never shown as a complete figure).
	switch {
	case priced > 0 && unpriced == 0:
		resp.Meta.CostUSD = &total
	case priced > 0:
		resp.Meta.CostAtLeastUSD = &total
		resp.Meta.UnpricedCalls = unpriced
	default:
		resp.Meta.UnpricedCalls = unpriced
	}
	slog.Info("picker: recommend done", "types", resp.ReadAs.Types, "ms", resp.Meta.LatencyMS, "cost_usd", fmtCost(resp.Meta.CostUSD),
		"observations", used, "dropped", len(resp.Meta.Dropped), "relabelled", len(resp.Meta.Relabelled))
}

func fmtCost(c *float64) string {
	if c == nil {
		return "unknown"
	}
	return fmt.Sprintf("%.5f", *c)
}

// RequestError marks a client error (HTTP 400).
type RequestError struct{ Err error }

func (r *RequestError) Error() string { return r.Err.Error() }
func (r *RequestError) Unwrap() error { return r.Err }

func IsRequestError(err error) bool {
	var re *RequestError
	return errors.As(err, &re)
}

// ---- prompt data -----------------------------------------------------

type offeringView struct {
	ID, ModelName, Maker, Released, HarnessName, Surface, Status, Access, Price, Context, Capabilities, Privacy, LocalNote string
}

func promptData(req Request, types []string, offs []Offering, sel selection) map[string]any {
	var ov []offeringView
	for _, o := range offs {
		access := "free"
		switch {
		case o.Surface == "local" || o.Privacy == "local":
			access = "local, no account or API bill"
		case len(o.Access.Plans) > 0:
			access = "plans: " + plansText(o)
			if o.Access.API {
				access += "; also API"
			}
		case o.Access.API:
			access = "pay-per-use API key"
		}
		local := localNote(o)
		caps := strings.Join(o.Capabilities, ", ")
		if caps == "" {
			caps = "unknown"
		}
		ov = append(ov, offeringView{
			ID: o.ID, ModelName: o.Model.Name, Maker: o.Model.Maker, Released: deref(o.Model.Released), HarnessName: o.Harness.Name, Surface: o.Surface,
			Status: Status(o, req), Access: access, Price: priceText(o.Access.Price), Context: ctxText(o.Limits),
			Capabilities: caps, Privacy: o.Privacy, LocalNote: local,
		})
	}
	fp := ""
	if req.FullPrompt != nil {
		fp = clip(*req.FullPrompt, 40000)
	}
	return map[string]any{
		"Task": req.Task, "FullPrompt": fp, "Types": types, "Priority": req.Priority, "Audience": req.Audience, "HavePlans": req.HavePlans,
		"Offerings": ov, "Observations": sel.views, "Aggregates": sel.aggs, "Counts": sel.counts,
	}
}

func priceText(p *Price) string {
	if p == nil {
		return "unknown"
	}
	var parts []string
	if p.InputUSDPerMTok != nil {
		parts = append(parts, fmt.Sprintf("$%g/Mtok in", *p.InputUSDPerMTok))
	}
	if p.OutputUSDPerMTok != nil {
		parts = append(parts, fmt.Sprintf("$%g/Mtok out", *p.OutputUSDPerMTok))
	}
	if p.PlanUSDMonth != nil {
		parts = append(parts, fmt.Sprintf("plan $%g/month", *p.PlanUSDMonth))
	}
	if len(parts) == 0 {
		return "unknown"
	}
	return strings.Join(parts, ", ")
}

func ctxText(l Limits) string {
	s := "unknown"
	if l.ContextTokens != nil {
		s = fmt.Sprintf("%d tokens", *l.ContextTokens)
	}
	if l.Notes != nil && *l.Notes != "" {
		s += "; notes: " + clip(*l.Notes, 260)
	}
	return s
}

func indexOfferings(offs []Offering) map[string]Offering {
	m := map[string]Offering{}
	for _, o := range offs {
		m[o.ID] = o
	}
	return m
}

// sourceURLs: URLs a benchmark basis may cite (catalog sources of the
// survivors); value is the retrieval date.
func sourceURLs(offs []Offering) map[string]string {
	m := map[string]string{}
	for _, o := range offs {
		for _, s := range o.Sources {
			if strings.HasPrefix(s.URL, "http://") || strings.HasPrefix(s.URL, "https://") {
				m[s.URL] = s.Retrieved
			}
		}
	}
	return m
}

// ---- conflicts ---------------------------------------------------------

// outcomeConflicts finds, in code, models with both successes and
// failures on one of the request's task types. The ranker finds the
// subtler ones (two people naming different "best" models).
func outcomeConflicts(sel selection, types []string) []Conflict {
	type key struct{ model, typ string }
	good := map[key][]string{}
	bad := map[key][]string{}
	name := map[key]string{}
	for id, o := range sel.byID {
		for _, t := range o.Task.Types {
			if !contains(types, t) {
				continue
			}
			k := key{*o.Model, t}
			for _, v := range sel.views {
				if v.ID == id {
					name[k] = v.Model
				}
			}
			switch o.Outcome {
			case "success":
				good[k] = append(good[k], id)
			case "failure", "abandoned":
				bad[k] = append(bad[k], id)
			}
		}
	}
	var out []Conflict
	for k, g := range good {
		b := bad[k]
		if len(b) == 0 {
			continue
		}
		sort.Strings(g)
		sort.Strings(b)
		out = append(out, Conflict{
			Text: fmt.Sprintf("Mixed evidence for %s on %s: %d item(s) report success, %d report failure.", name[k], k.typ, len(g), len(b)),
			Refs: append(append([]string{}, g...), b...),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Text < out[j].Text })
	return out
}

// mergeConflicts keeps the ranker's conflicts and adds code-found ones
// whose refs the ranker did not already cover.
func mergeConflicts(llm, code []Conflict) []Conflict {
	out := append([]Conflict{}, llm...)
	covered := map[string]bool{}
	for _, c := range llm {
		for _, r := range c.Refs {
			covered[r] = true
		}
	}
	for _, c := range code {
		all := true
		for _, r := range c.Refs {
			if !covered[r] {
				all = false
			}
		}
		if !all {
			out = append(out, c)
		}
	}
	if out == nil {
		out = []Conflict{}
	}
	return out
}

// conflictModels lists the catalog models a conflict's refs are about.
func conflictModels(refs []string, sel selection) []string {
	seen := map[string]bool{}
	var out []string
	add := func(m string) {
		if m != "" && !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	for _, r := range refs {
		switch {
		case strings.HasPrefix(r, "agg:"): // agg:<vis>:<model>:<type>
			if p := strings.SplitN(r, ":", 4); len(p) == 4 {
				add(p[2])
			}
		case strings.HasPrefix(r, "usage:gateway:"):
			add(strings.TrimPrefix(r, "usage:gateway:"))
		default:
			if o, ok := sel.byID[r]; ok && o.Model != nil {
				add(*o.Model)
			}
		}
	}
	return out
}

// keepLocal carries the first answer's local pick into the retry's answer
// when the retry left it out (retries tend to drop local_pick); finalize
// relabels its bad refs if any.
func keepLocal(retry, first *rankReply, v *validator) {
	if first == nil {
		return
	}
	isLocal := func(id string) bool { return v.offerings[id].Surface == "local" }
	for _, c := range retry.Candidates {
		if isLocal(c.Offering) {
			return
		}
	}
	for _, c := range first.Candidates {
		if isLocal(c.Offering) {
			retry.Candidates = append(retry.Candidates, c)
			return
		}
	}
}
