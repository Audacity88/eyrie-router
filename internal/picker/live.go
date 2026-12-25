package picker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
)

// LiveAgent is an observation of an existing project target, not a launch
// instruction. No config paths, session credentials or task content belong here.
type LiveAgent struct {
	AgentID           string `json:"agent_id"`
	ProjectID         string `json:"project_id"`
	RuntimeInstanceID string `json:"runtime_instance_id"`
	DisplayName       string `json:"display_name"`
	Runtime           string `json:"runtime"`
	OfferingID        string `json:"offering_id,omitempty"`
	Model             string `json:"model"`
	ModelName         string `json:"model_name"`
	Harness           string `json:"harness"`
	HarnessName       string `json:"harness_name"`
	State             string `json:"state"`
	Reason            string `json:"reason,omitempty"`
}

// Live DTOs extend HTTP results without changing the frozen engine's types.
type LiveOffering struct {
	Offering
	LiveAgents []LiveAgent `json:"live_agents,omitempty"`
}

type LiveCatalog struct {
	*Catalog
	Offerings  []LiveOffering `json:"offerings"`
	LiveAgents []LiveAgent    `json:"live_agents,omitempty"`
}

type LiveResponse struct {
	*Response
	Offerings  map[string]LiveOffering `json:"offerings,omitempty"`
	LiveAgents []LiveAgent             `json:"live_agents,omitempty"`
}

// LiveSource may attach only fresh observations. Saved catalog metadata is
// discarded by the frozen Catalog decoder before this callback sees it.
type LiveSource func(context.Context, *LiveCatalog) error

func NewLiveCatalog(cat *Catalog) *LiveCatalog {
	live := &LiveCatalog{Catalog: cat, Offerings: make([]LiveOffering, len(cat.Offerings))}
	for i, o := range cat.Offerings {
		live.Offerings[i] = LiveOffering{Offering: o}
	}
	return live
}

func (e *Engine) LoadLiveCatalog(ctx context.Context, source LiveSource) (*LiveCatalog, error) {
	cat, err := e.LoadCatalogMerged(ctx)
	if err != nil {
		return nil, err
	}
	live := NewLiveCatalog(cat)
	if source != nil {
		if err := source(ctx, live); err != nil {
			return nil, err
		}
	}
	return live, nil
}

func LiveStatus(o LiveOffering, req Request) string {
	if len(o.LiveAgents) > 0 {
		return o.LiveAgents[0].State
	}
	return Status(o.Offering, req)
}

// RecommendWithLive is the HTTP integration entry point. The frozen engine
// remains independent: live eligibility and the preferred existing combination
// are selected before scoring, using the same catalog and observation snapshot.
func (e *Engine) RecommendWithLive(ctx context.Context, req Request, source LiveSource, preview bool) (*LiveResponse, error) {
	var resp *Response
	var cat *LiveCatalog
	var err error
	if source == nil {
		if preview {
			resp, err = e.Preview(ctx, req)
		} else {
			resp, err = e.RecommendWithLessons(ctx, req)
		}
		if err != nil {
			return nil, err
		}
		return &LiveResponse{Response: resp, Offerings: wrapLiveOfferings(resp.Offerings)}, nil
	}
	var snap obsSnapshot
	if preview {
		resp, cat, err = e.previewObserved(ctx, req, &snap, source)
	} else {
		resp, cat, err = e.recommendObserved(ctx, req, &snap, source)
	}
	if err != nil {
		return nil, err
	}
	if !preview {
		addWorkflowContext(resp, e.workflowLessons(), req.Audience)
	}
	e.project(resp, req, &snap)
	return ProjectLiveResponse(resp, cat, req)
}

func wrapLiveOfferings(offs map[string]Offering) map[string]LiveOffering {
	if offs == nil {
		return nil
	}
	out := make(map[string]LiveOffering, len(offs))
	for id, o := range offs {
		out[id] = LiveOffering{Offering: o}
	}
	return out
}

// ProjectLiveResponse copies the result before applying live status. Catalog
// identity drift fails closed rather than relabelling a scored combination.
func ProjectLiveResponse(resp *Response, cat *LiveCatalog, req Request) (*LiveResponse, error) {
	copy := *resp
	copy.Rankings = make(map[string][]Pick, len(resp.Rankings))
	copy.Offerings = make(map[string]Offering)
	copy.RuledOut = append([]RuledOut{}, resp.RuledOut...)
	live := &LiveResponse{Response: &copy, Offerings: make(map[string]LiveOffering), LiveAgents: cat.LiveAgents}
	byID := make(map[string]LiveOffering, len(cat.Offerings))
	for _, o := range cat.Offerings {
		byID[o.ID] = o
	}
	ruled := map[string]bool{}
	for priority, picks := range resp.Rankings {
		kept := []Pick{}
		for _, p := range picks {
			base, ok := resp.Offerings[p.Offering]
			if !ok {
				return nil, errors.New("scored offering unavailable")
			}
			o := LiveOffering{Offering: base}
			if observed, ok := byID[p.Offering]; ok && len(observed.LiveAgents) > 0 {
				if observed.Model.ID != base.Model.ID || observed.Harness.ID != base.Harness.ID || observed.Surface != base.Surface {
					return nil, errors.New("catalog combination changed during recommendation")
				}
				o.LiveAgents = observed.LiveAgents
				p.Status = LiveStatus(o, req)
				if p.Status != "ready" {
					if !ruled[p.Offering] {
						copy.RuledOut = append(copy.RuledOut, RuledOut{Offering: p.Offering, Reason: "existing agent is " + p.Status})
						ruled[p.Offering] = true
					}
					continue
				}
			}
			kept = append(kept, p)
			copy.Offerings[p.Offering], live.Offerings[p.Offering] = base, o
		}
		// Prefer eligible idle targets among already scored combinations. Keep
		// the engine's relative order and scores within each availability group.
		sort.SliceStable(kept, func(i, j int) bool {
			return len(live.Offerings[kept[i].Offering].LiveAgents) > 0 && len(live.Offerings[kept[j].Offering].LiveAgents) == 0
		})
		present := map[string]bool{}
		for _, p := range kept {
			present[p.Offering] = true
		}
		for i := range kept {
			ties := kept[i].TiedWith
			kept[i].TiedWith = nil
			for _, tied := range ties {
				if present[tied] {
					kept[i].TiedWith = append(kept[i].TiedWith, tied)
				}
			}
		}
		copy.Rankings[priority] = kept
	}
	return live, nil
}

// This integration flow reuses the frozen engine helpers; its source callback
// runs before candidate selection. Keep the frozen entry points unchanged.
func (e *Engine) previewObserved(ctx context.Context, req Request, snap *obsSnapshot, source LiveSource) (response *Response, live *LiveCatalog, err error) {
	t0 := time.Now()
	if e.FastScorer == nil {
		return nil, live, &PreviewUnavailableError{}
	}
	if err := ValidateRequest(&req); err != nil {
		return nil, live, &RequestError{err}
	}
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
		return nil, live, err
	}
	live = NewLiveCatalog(cat)
	if err := source(ctx, live); err != nil {
		return nil, live, err
	}
	if needsTools(types[0]) {
		cat.Offerings = dropToollessCandidates(cat.Offerings)
	}
	resp := &Response{Rankings: map[string][]Pick{}, Conflicts: []Conflict{}, RuledOut: []RuledOut{}, Offerings: map[string]Offering{}}
	for _, p := range RankingKeys {
		resp.Rankings[p] = []Pick{}
	}
	resp.Meta.CatalogUpdated = cat.Updated
	resp.Meta.Model = "fast-scorer:" + defaultFastScorerModel + " (quick estimate)"
	resp.Meta.Classifier = clsName
	resp.Meta.Calls = append(resp.Meta.Calls, calls...)
	resp.Meta.Preview = true
	resp.ReadAs.Types = types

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
	survivors, ruled = filterLiveAvailability(survivors, live, req)
	resp.RuledOut = append(resp.RuledOut, ruled...)
	survivors, ruled = filterCapability(survivors, requiredCapability(types))
	resp.RuledOut = append(resp.RuledOut, ruled...)
	survivors, ruled = preferLiveCombinations(survivors, live, req, types)
	resp.RuledOut = append(resp.RuledOut, ruled...)
	// Cap local suggestions only after every request and task filter, so
	// excluded suggestions cannot use a host's quota (Codex #364, #387).
	survivors = capLocalCandidates(survivors)
	if len(survivors) == 0 {
		e.finish(resp, t0, 0)
		return resp, live, nil
	}

	// One offering per model: the one they can use now, on the surface
	// that suits the task.
	reps := newestInFamily(representatives(survivors, req, types), ix)
	models := map[string]string{}
	for _, o := range reps {
		models[o.Model.ID] = o.Model.Name
	}
	sel := selectObservations(e.observationsFor(cat, snap), models, types, req.Audience)

	resp.Meta.Candidates = len(survivors)
	resp.Meta.CandidateModels = len(reps)
	quality, st, err := e.fastScorerQuality(ctx, req, types, reps, sel)
	resp.Meta.Calls = append(resp.Meta.Calls, st)
	if err != nil {
		e.finish(resp, t0, sel.used)
		return nil, live, fmt.Errorf("fast-scorer scoring: %w", err)
	}
	var cands []Pick
	for _, o := range reps {
		q, ok := quality[o.ID]
		if !ok {
			continue
		}
		cands = append(cands, Pick{
			Offering: o.ID, Status: liveStatusFor(live, o.ID, req), Basis: []Basis{},
			Scores: map[string]int{"quality": q, "price": priceScore(o, req), "speed": speedScore(o, usage), "privacy": privacyScore(o)},
		})
	}
	for _, pr := range RankingKeys {
		pool := cands
		if pr == "privacy" {
			pool = nil
			for _, c := range cands {
				if c.Scores["privacy"] >= 4 {
					pool = append(pool, c)
				}
			}
		}
		resp.Rankings[pr] = rankBy(pool, pr)
		for _, p := range resp.Rankings[pr] {
			for _, o := range reps {
				if o.ID == p.Offering {
					resp.Offerings[o.ID] = o
				}
			}
		}
	}
	e.finish(resp, t0, sel.used)
	return resp, live, nil
}

// This integration flow reuses the frozen engine helpers; its source callback
// runs before candidate selection. Keep the frozen entry points unchanged.
func (e *Engine) recommendObserved(ctx context.Context, req Request, snap *obsSnapshot, source LiveSource) (response *Response, live *LiveCatalog, err error) {
	t0 := time.Now()
	if err := ValidateRequest(&req); err != nil {
		return nil, live, &RequestError{err}
	}
	if e.Ranker == nil && (e.rankers == nil || req.Ranker == "") {
		// Checked before any call, so a missing key costs nothing.
		why := e.RankerErr
		if why == nil {
			why = errors.New("no ranker configured")
		}
		return nil, live, fmt.Errorf("%w: %v", ErrRankerUnavailable, why)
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
		return nil, live, err
	}
	live = NewLiveCatalog(cat)
	if err := source(ctx, live); err != nil {
		return nil, live, err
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
		return nil, live, &RequestError{err}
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
	survivors, ruled = filterLiveAvailability(survivors, live, req)
	resp.RuledOut = append(resp.RuledOut, ruled...)

	resp.Meta.Calls = append(resp.Meta.Calls, calls...)
	resp.Meta.Classifier = clsName
	resp.ReadAs.Types = types

	survivors, ruled = filterCapability(survivors, requiredCapability(types))
	resp.RuledOut = append(resp.RuledOut, ruled...)
	survivors, ruled = preferLiveCombinations(survivors, live, req, types)
	resp.RuledOut = append(resp.RuledOut, ruled...)
	// Cap local suggestions only after every request and task filter, so
	// excluded suggestions cannot use a host's quota (Codex #364, #387).
	survivors = capLocalCandidates(survivors)

	if len(survivors) == 0 {
		resp.ReadAs.Summary = "Nothing in the catalog fits those limits."
		e.finish(resp, t0, 0)
		return resp, live, nil
	}

	models := map[string]string{}
	for _, o := range survivors {
		models[o.Model.ID] = o.Model.Name
	}
	sel := selectObservations(e.observationsFor(cat, snap), models, types, req.Audience)
	urls := sourceURLs(survivors)

	data := promptData(req, types, survivors, sel)
	views := data["Offerings"].([]offeringView)
	for i := range views {
		if liveStatusFor(live, views[i].ID, req) == "ready" {
			views[i].Status = "ready"
		}
	}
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
		return nil, live, fmt.Errorf("render rank prompt: %w", err)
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
		return nil, live, fmt.Errorf("ranking call: %w", err)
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
		return nil, live, fmt.Errorf("ranking reply unusable (%d problems)", len(problems))
	}
	clean, dropped, relabelled := finalizeObserved(v, parsed, live)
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
	return resp, live, nil
}

// Availability is applied before capability fallback, so an unavailable target
// cannot exclude a usable alternative. Preference follows all task filters.
func filterLiveAvailability(offs []Offering, live *LiveCatalog, req Request) ([]Offering, []RuledOut) {
	keep := []Offering{}
	out := []RuledOut{}
	for _, o := range offs {
		if state := liveStatusFor(live, o.ID, req); hasLiveAgents(live, o.ID) && state != "ready" {
			out = append(out, RuledOut{Offering: o.ID, Reason: "existing agent is " + state})
		} else {
			keep = append(keep, o)
		}
	}
	return keep, out
}

func preferLiveCombinations(offs []Offering, live *LiveCatalog, req Request, types []string) ([]Offering, []RuledOut) {
	idle := []Offering{}
	for _, o := range offs {
		if hasLiveAgents(live, o.ID) {
			idle = append(idle, o)
		}
	}
	preferred := map[string]string{}
	for _, o := range representatives(idle, req, types) {
		preferred[o.Model.ID] = o.ID
	}
	result := []Offering{}
	out := []RuledOut{}
	for _, o := range offs {
		if id := preferred[o.Model.ID]; id != "" && id != o.ID {
			out = append(out, RuledOut{Offering: o.ID, Reason: "eligible idle agent preferred for this model"})
		} else {
			result = append(result, o)
		}
	}
	return result, out
}

// Reuse the frozen validator for every candidate and conflict. Re-ranking its
// individually validated candidates applies observed readiness before top-three
// truncation, without transferring scores between combinations.
func finalizeObserved(v *validator, raw *rankReply, live *LiveCatalog) (*Response, []string, []string) {
	clean, dropped, relabelled := v.finalize(raw)
	cands := []Pick{}
	seen := map[string]bool{}
	for _, p := range raw.Candidates {
		one, _, _ := v.finalize(&rankReply{Candidates: []rankPickRaw{p}})
		picks := one.Rankings["quality"]
		if len(picks) == 0 || seen[p.Offering] {
			continue
		}
		pick := picks[0]
		seen[p.Offering] = true
		pick.Status = liveStatusFor(live, p.Offering, v.req)
		cands = append(cands, pick)
	}
	for _, pr := range RankingKeys {
		pool := cands
		if pr == "privacy" {
			pool = nil
			for _, p := range cands {
				if p.Scores["privacy"] >= 4 {
					pool = append(pool, p)
				}
			}
		}
		clean.Rankings[pr] = rankBy(pool, pr)
	}
	return clean, dropped, relabelled
}

func hasLiveAgents(cat *LiveCatalog, id string) bool {
	for _, o := range cat.Offerings {
		if o.ID == id {
			return len(o.LiveAgents) > 0
		}
	}
	return false
}

func liveStatusFor(cat *LiveCatalog, id string, req Request) string {
	for _, o := range cat.Offerings {
		if o.ID == id {
			return LiveStatus(o, req)
		}
	}
	return "unmapped"
}
