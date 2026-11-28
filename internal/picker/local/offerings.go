package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Options select what Offerings reports.
type Options struct {
	// TaskType is a picker task type ("coding.spec") or an llmfit use case
	// ("coding"). Agentic and coding types keep only candidates with tool
	// calling; the llmfit use case applies to discovery only.
	TaskType string
	// Profile is an llmfit hardware profile (name or JSON path; see
	// `llmfit hardware list`). When set, every fit number is scored
	// against it instead of the machine that serves the model.
	Profile string
	// Limit caps llmfit discovery results per scoring machine (default 5,
	// max 30). Curated candidates are not capped: every one that fits is
	// returned, in data/picker/local-candidates.json order, because ranking
	// belongs to the picker core (Operator, 2026-10-07). Negative = installed
	// models only (no candidates, no discovery).
	Limit int
	// MaxContext is llmfit's --max-context (tokens) for memory estimates.
	// 0 = $EYRIE_PICKER_MAX_CONTEXT, else 32768.
	MaxContext int
	// IncludeLLMFitDiscovery adds llmfit's own top recommendations (all of
	// Hugging Face, community re-quants included). Off by default.
	IncludeLLMFitDiscovery bool
}

// Source gathers offerings. Fields are injectable for tests; NewSource
// fills the real ones.
type Source struct {
	Run          Runner
	Get          Getter
	ModelRoute   string              // model-route helper path
	LLMFit       string              // llmfit on this machine
	RemoteLLMFit string              // llmfit path on ssh hosts
	Hosts        map[string]HostSpec // "mini", "laptop"
	// LLMFitNames: exceptions name resolution cannot find (served id ->
	// llmfit name). Everything else resolves from the route config,
	// endpoint ids and llmfit's model list.
	LLMFitNames map[string]string
	// RouteConfig: model-route config path; "" = the path `model-route
	// check` prints; "off" = do not read it ($EYRIE_PICKER_ROUTE_CONFIG).
	RouteConfig    string
	CandidatesPath string // "" = data/picker/local-candidates.json (see dataDir)
	BenchFile      string // "" = ~/.eyrie/picker/local-bench.json

	ModelRouteTimeout time.Duration
	EndpointTimeout   time.Duration
	LLMFitTimeout     time.Duration
	BenchTimeout      time.Duration
	TTL               time.Duration
	Now               func() time.Time

	mu    sync.Mutex // guards cache; held while a report computes
	cache map[string]cached

	rmu    sync.Mutex // guards remote
	remote map[string]remoteCodex

	dbMu sync.Mutex
	db   *nameIndex
	dbAt time.Time
}

type cached struct {
	at     time.Time
	report *Report
}

// DefaultLLMFitNames holds only what resolution cannot find on its own.
// devstral-small-2 is a short alias; without the coding route's
// models.json (which names the served repository) nothing ties it to
// Devstral Small 2 24B. Checked with `llmfit info` 2026-10-07.
var DefaultLLMFitNames = map[string]string{
	"devstral-small-2": "mistralai/Devstral-Small-2-24B-Instruct-2512",
}

// DefaultHosts: the laptop (this machine) and the remote machine. ProfileHint
// matches the llmfit user profiles written 2026-10-07
// (~/Library/Application Support/llmfit/hardware/apple-m5-pro-64gb.json,
// apple-m2-16gb.json).
var DefaultHosts = map[string]HostSpec{
	"laptop": {Chip: "Apple M2", MemoryGB: 16, ProfileHint: "apple-m2"},
	"mini":   {SSH: "mini", Chip: "Apple M5 Pro", MemoryGB: 64, ProfileHint: "apple-m5-pro"},
}

// DefaultMaxContext caps the context llmfit assumes for memory estimates
// (llmfit's own default is 8192, which understates KV cache for agent work).
const DefaultMaxContext = 32768

// NewSource returns a Source wired to the real binaries and network.
func NewSource() *Source {
	home, _ := os.UserHomeDir()
	llmfit := "/opt/homebrew/bin/llmfit"
	if p, err := exec.LookPath("llmfit"); err == nil {
		llmfit = p
	}
	return &Source{
		Run:               ExecRunner{}.Run,
		Get:               httpGet,
		ModelRoute:        filepath.Join(home, ".local", "bin", "model-route"),
		LLMFit:            llmfit,
		RemoteLLMFit:      "/opt/homebrew/bin/llmfit",
		Hosts:             DefaultHosts,
		LLMFitNames:       DefaultLLMFitNames,
		RouteConfig:       os.Getenv("EYRIE_PICKER_ROUTE_CONFIG"),
		ModelRouteTimeout: 15 * time.Second,
		EndpointTimeout:   3 * time.Second,
		LLMFitTimeout:     60 * time.Second,
		BenchTimeout:      5 * time.Minute,
		TTL:               10 * time.Minute,
		Now:               time.Now,
	}
}

// Default is the process-wide Source used by Offerings and the commander.
var Default = NewSource()

// Offerings returns a JSON array of catalog offerings (surface "local")
// that validate against docs/picker/catalog.schema.json: installed models
// first, then curated candidates that fit, then (opt-in) llmfit discovery.
func Offerings(ctx context.Context, opts Options) ([]byte, error) {
	return Default.Offerings(ctx, opts)
}

func (s *Source) Offerings(ctx context.Context, opts Options) ([]byte, error) {
	r, err := s.Report(ctx, opts)
	if err != nil {
		return nil, err
	}
	return json.Marshal(r.Offerings)
}

// Report is Offerings plus what went wrong and how long each step took.
type Report struct {
	Offerings  []Offering  `json:"offerings"`
	Unmatched  []Unmatched `json:"unmatched"`
	Warnings   []string    `json:"warnings,omitempty"`
	UseCase    string      `json:"llmfit_use_case,omitempty"`
	MaxContext int         `json:"max_context"`
	// Calibration: per machine, our median measured / llmfit-roofline
	// ratio (calibration.go), used for unmeasured speed estimates.
	Calibration map[string]*hostCal `json:"calibration,omitempty"`
	Timings     map[string]string   `json:"timings,omitempty"`
	Generated   string              `json:"generated"`
	Cached      bool                `json:"cached"`
}

func maxContext(opt int) int {
	if opt > 0 {
		return opt
	}
	if v, err := strconv.Atoi(os.Getenv("EYRIE_PICKER_MAX_CONTEXT")); err == nil && v > 0 {
		return v
	}
	return DefaultMaxContext
}

// Report computes (or returns the cached) inventory, cached for TTL per
// option set; concurrent callers wait for one computation.
func (s *Source) Report(ctx context.Context, opts Options) (*Report, error) {
	limit := opts.Limit
	if limit == 0 {
		limit = 5
	}
	if limit > 30 {
		limit = 30
	}
	if limit < 0 {
		limit = 0
	}
	opts.Limit = limit
	opts.MaxContext = maxContext(opts.MaxContext)
	key := fmt.Sprintf("%s|%s|%d|%d|%v", opts.TaskType, opts.Profile, opts.Limit, opts.MaxContext, opts.IncludeLLMFitDiscovery)

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.Now()
	if c, ok := s.cache[key]; ok && now.Sub(c.at) < s.TTL {
		cp := *c.report
		cp.Cached = true
		return &cp, nil
	}
	r, err := s.compute(ctx, opts)
	if err != nil {
		return nil, err
	}
	if s.cache == nil {
		s.cache = map[string]cached{}
	}
	s.cache[key] = cached{at: now, report: r}
	return r, nil
}

// installedModel is a served model with its llmfit name resolved.
type installedModel struct {
	route Route
	m     servedModel
	res   Resolution
}

func (s *Source) compute(ctx context.Context, opts Options) (*Report, error) {
	now := s.Now()
	r := &Report{UseCase: UseCaseFor(opts.TaskType), MaxContext: opts.MaxContext, Generated: now.Format(time.RFC3339),
		Timings: map[string]string{}, Offerings: []Offering{}, Unmatched: []Unmatched{}}
	stamp := func(name string, t0 time.Time) { r.Timings[name] = s.Now().Sub(t0).Round(time.Millisecond).String() }
	retrieved := now.Format(time.RFC3339)
	fc := s.newFitCall(opts.MaxContext)
	profile := opts.Profile

	cands, cerr := s.loadCandidates()
	if cerr != nil {
		r.Warnings = append(r.Warnings, "curated candidates not loaded: "+cerr.Error())
	}
	official := cands.officialOrgs()

	t0 := s.Now()
	routes, rw, routeErr := s.readRoutes(ctx)
	stamp("model-route", t0)
	r.Warnings = append(r.Warnings, rw...)
	if routeErr != nil {
		r.Warnings = append(r.Warnings, "installed models unknown: "+routeErr.Error())
	}

	t1 := s.Now()
	ix, dbErr := s.llmfitDB(ctx)
	stamp("llmfit list", t1)
	if dbErr != nil {
		r.Warnings = append(r.Warnings, "llmfit names unresolved: "+dbErr.Error())
		ix = buildIndex(nil)
	}

	bench, berr := s.loadBench()
	if berr != nil {
		r.Warnings = append(r.Warnings, "bench cache: "+berr.Error())
	}

	// Installed models: resolve names, score each under its route's runtime
	// on the machine that serves it.
	var installed []installedModel
	scoreHosts := map[string]bool{}
	for _, rt := range routes {
		t2 := s.Now()
		fromEndpoint, err := s.endpointModels(ctx, rt)
		stamp("endpoint "+rt.Name, t2)
		if err != nil {
			r.Warnings = append(r.Warnings, fmt.Sprintf("route %s: endpoint %s: %v (using model-route's list)", rt.Name, rt.ModelsURL(), err))
		}
		rt.Runtime, rt.RuntimeBasis = detectRuntime(rt, fromEndpoint)
		scoreHosts[rt.Host()] = true
		for _, m := range routeModels(rt, fromEndpoint) {
			res := s.resolve(ix, official, rt, m)
			if res.Name == "" {
				r.Unmatched = append(r.Unmatched, Unmatched{Route: rt.Name, ServedID: m.ServedID, Tried: res.Tried, Note: res.Notes})
			}
			installed = append(installed, installedModel{route: rt, m: m, res: res})
		}
	}
	installedNames := map[string]bool{} // llmfit names and base-model keys of installed models
	type scoredInstalled struct {
		im   installedModel
		lm   llmfitModel
		t    scoreTarget
		note string
		b    *BenchResult
	}
	var scoredInst []scoredInstalled
	for _, im := range installed {
		installedNames[baseKey(im.m.ServedID)] = true
		if im.m.BackingID != "" {
			installedNames[baseKey(im.m.BackingID)] = true
		}
		host := im.route.Host()
		if profile != "" {
			host = ""
		}
		var lm llmfitModel
		var t scoreTarget
		note := ""
		if im.res.Name != "" {
			installedNames[strings.ToLower(im.res.Name)] = true
			installedNames[baseKey(im.res.Name)] = true
			var args []string
			if im.route.Runtime != "" {
				args = []string{"--force-runtime", im.route.Runtime}
			}
			t3 := s.Now()
			all, tt, err := fc.scoreAll(ctx, host, profile, args...)
			stamp("llmfit recommend "+tt.Label+" "+strings.Join(args, " "), t3)
			t = tt
			if err != nil {
				note = "llmfit: " + err.Error()
			} else if m, ok := all[strings.ToLower(im.res.Name)]; ok {
				lm = m
			} else {
				// Not scored under the forced runtime (does not fit, or no
				// build for it): fall back to info, which cannot force one.
				doc, tt, err := fc.run(ctx, host, profile, []string{"info", im.res.Name})
				t = tt
				if err == nil && len(doc.Models) > 0 {
					lm = doc.Models[0]
					note = fmt.Sprintf("not in llmfit's %s results; scored with llmfit's default runtime", orDefault(im.route.Runtime, "auto"))
				} else if err != nil {
					note = "llmfit info: " + err.Error()
				}
			}
		} else {
			t = fc.target(ctx, host, profile)
			note = "no llmfit entry matched (see unmatched)"
			if im.res.Notes != "" {
				note += "; " + im.res.Notes
			}
		}
		key := benchKey(im.route.Host(), im.route.Name, im.m.ServedID)
		var b *BenchResult
		if br, ok := bench[key]; ok {
			b = &br
		}
		scoredInst = append(scoredInst, scoredInstalled{im, lm, t, note, b})
	}

	// Our own measured/estimated ratio per scoring machine (calibration.go).
	var samples []calSample
	for _, si := range scoredInst {
		// Only measurements scored against the machine that made them: a
		// profile request scores other hardware, so the mini's bench says
		// nothing about it.
		if si.b != nil && si.t.Label == si.im.route.Host() {
			samples = append(samples, calSample{host: si.t.Label, model: si.im.m.ServedID, lm: si.lm, servedQuant: si.im.m.Quant, b: si.b})
		}
	}
	cals := ownCalibration(samples)
	if len(cals) > 0 {
		r.Calibration = cals
	}
	for _, si := range scoredInst {
		r.Offerings = append(r.Offerings, s.installedOffering(si.im, si.lm, si.t, si.note, si.b, cals[si.t.Label], retrieved))
	}

	// Curated candidates not installed, per scoring machine.
	hosts := []string{}
	if profile != "" {
		hosts = []string{""}
	} else {
		// This machine is always scored: "what fits my laptop" should not
		// need a profile when every route is in mini mode.
		scoreHosts["laptop"] = true
		for h := range scoreHosts {
			hosts = append(hosts, h)
		}
		sort.Strings(hosts)
	}
	tools := needsTools(opts.TaskType)
	var recErrs []error
	if opts.Limit > 0 && cands != nil {
		for _, host := range hosts {
			t4 := s.Now()
			all, t, err := fc.scoreAll(ctx, host, profile, "--min-fit", "good")
			stamp("llmfit candidates "+t.Label, t4)
			if err != nil {
				recErrs = append(recErrs, err)
				r.Warnings = append(r.Warnings, fmt.Sprintf("llmfit candidates for %s: %v", t.Label, err))
				continue
			}
			if t.Estimated && profile == "" {
				r.Warnings = append(r.Warnings, t.Basis)
			}
			type scored struct {
				c  Candidate
				lm llmfitModel
			}
			var fits []scored
			for _, c := range cands.Candidates {
				if tools && (c.Tools == nil || !*c.Tools) {
					continue
				}
				if installedNames[baseKey(c.ID)] {
					continue // installed (maybe as another build of the same model)
				}
				for _, n := range c.LLMFitNames {
					if installedNames[strings.ToLower(n)] || installedNames[baseKey(n)] {
						break
					}
					if m, ok := all[strings.ToLower(n)]; ok {
						fits = append(fits, scored{c, m})
						break
					}
				}
			}
			// No ranking and no cap here: lane 2 filters (fits at --min-fit
			// good, tool calling for agentic/coding tasks, not installed) and
			// passes llmfit's score and score_components through in fit; the
			// picker core weighs them against the task.
			for _, f := range fits {
				r.Offerings = append(r.Offerings, candidateOffering(f.c, f.lm, t, cals[t.Label], retrieved))
			}
		}
	}

	// Optional: llmfit's own discovery (all of Hugging Face).
	if opts.IncludeLLMFitDiscovery && opts.Limit > 0 {
		for _, host := range hosts {
			sub := []string{"recommend", "-n", fmt.Sprint(opts.Limit + len(installedNames) + 5)}
			if r.UseCase != "" {
				sub = append(sub, "--use-case", r.UseCase)
			}
			doc, t, err := fc.run(ctx, host, profile, sub)
			if err != nil {
				r.Warnings = append(r.Warnings, fmt.Sprintf("llmfit discovery for %s: %v", t.Label, err))
				continue
			}
			n := 0
			for _, m := range doc.Models {
				if n >= opts.Limit {
					break
				}
				name := m.str("name")
				if name == "" || installedNames[strings.ToLower(name)] {
					continue
				}
				if inst, _ := m["installed"].(bool); inst {
					continue
				}
				r.Offerings = append(r.Offerings, recOffering(m, t, retrieved))
				n++
			}
		}
	}

	if routeErr != nil && dbErr != nil {
		return nil, fmt.Errorf("no local inventory: %v; %w", routeErr, dbErr)
	}
	if routeErr != nil && len(recErrs) == len(hosts) && len(recErrs) > 0 {
		return nil, fmt.Errorf("no local inventory: %v; %w", routeErr, errors.Join(recErrs...))
	}
	return r, nil
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// installedOffering builds the offering for one served model.
func (s *Source) installedOffering(im installedModel, lm llmfitModel, t scoreTarget, fitNote string, b *BenchResult, cal *hostCal, retrieved string) Offering {
	rt, m := im.route, im.m
	host := rt.Host()
	id := strings.ToLower(baseName(m))
	name := baseName(m)
	maker := makerFor(m)
	var released *string
	if lm != nil {
		name = path.Base(lm.str("name"))
		if p := lm.str("provider"); p != "" {
			maker = p
		}
		if d := lm.str("release_date"); d != "" {
			released = &d
		}
	}
	aliases := uniq([]string{m.ServedID, m.BackingID, m.Repository, lmName(lm)})

	health := "healthy"
	if !rt.Healthy {
		health = "unhealthy"
		if rt.Error != "" {
			health += ": " + rt.Error
		}
	}
	runtime, rname := runtimeFor(rt, m)
	localObj := map[string]any{
		"runtime":        runtime,
		"llmfit_runtime": orDefault(rt.Runtime, "auto"),
		"runtime_basis":  rt.RuntimeBasis,
		"host":           host,
		"installed":      true,
		"route":          rt.Name,
		"mode":           rt.Mode,
		"served_id":      m.ServedID,
		"base_url":       rt.BaseURL(),
		"health":         health,
		"served_quant":   nilIfEmpty(m.Quant),
		"fit":            nil,
		"speed":          speedFor(lm, b, cal, m.Quant),
	}
	if m.QuantBasis != "" {
		localObj["served_quant_basis"] = m.QuantBasis
	}
	if m.Repository != "" {
		localObj["served_repository"] = m.Repository
	}
	if m.ParamSize != "" {
		localObj["parameter_size"] = m.ParamSize
	}
	if lm != nil {
		localObj["fit"] = lm.fit(t, im.res.Match)
	}
	if fitNote != "" {
		localObj["fit_note"] = fitNote
	}

	var ctxTokens *int64
	if m.ContextLen > 0 {
		v := m.ContextLen
		ctxTokens = &v
	} else if lm != nil {
		if f, ok := lm.num("context_length"); ok {
			v := int64(f)
			ctxTokens = &v
		}
	}
	notes := fmt.Sprintf("model-route route %q (%s mode) at %s", rt.Name, rt.Mode, rt.BaseURL())
	var version *string
	if rt.Version != "" {
		v := rt.Version
		version = &v
	}
	sources := []Source_{{URL: "model-route status", Retrieved: retrieved, Claim: "installed, host, health; price: local runtime, no per-token charge"}}
	if lm != nil {
		sources = append(sources, Source_{URL: "llmfit", Retrieved: retrieved, Claim: "fit"})
	}
	if b != nil {
		sources = append(sources, Source_{URL: "llmfit bench", Retrieved: b.MeasuredAt, Claim: "speed (measured)"})
	}
	return Offering{
		ID:           fmt.Sprintf("local.%s@%s", id, rt.Name),
		Model:        Model{ID: id, Name: name, Maker: maker, Released: released, Aliases: aliases},
		Harness:      Harness{ID: runtime, Name: rname, Kind: "local-runtime", Version: version},
		Surface:      "local",
		Access:       Access{API: true, Price: &Price{Input: zero(), Output: zero()}, Local: localObj},
		Limits:       Limits{ContextTokens: ctxTokens, Notes: &notes},
		Capabilities: capsFor(m.Caps, lm),
		Privacy:      "local",
		Sources:      sources,
		Updated:      retrieved[:10],
	}
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// candidateOffering: a curated model that fits, not installed.
func candidateOffering(c Candidate, m llmfitModel, t scoreTarget, cal *hostCal, retrieved string) Offering {
	o := recOffering(m, t, retrieved)
	o.Access.Local["speed"] = speedFor(m, nil, cal, "")
	o.Model.ID = strings.ToLower(c.ID)
	o.Model.Name = path.Base(c.ID)
	o.Model.Maker = c.Maker
	if c.Released != nil {
		o.Model.Released = c.Released
	}
	o.Model.Aliases = uniq(append([]string{c.ID}, c.LLMFitNames...))
	o.ID = fmt.Sprintf("local.%s@%s.%s", strings.ToLower(c.ID), o.Harness.ID, t.Label)
	o.Access.Local["candidate"] = map[string]any{"family": c.Family, "tools": c.Tools, "tools_basis": c.ToolsBasis, "tools_source": nilIfEmpty(c.ToolsSource), "license": c.License}
	o.Access.Local["fit"] = m.fit(t, "candidate")
	if c.Tools != nil && *c.Tools && !contains(o.Capabilities, "tools") {
		o.Capabilities = append([]string{"tools"}, o.Capabilities...)
	}
	note := "curated candidate (data/picker/local-candidates.json), not installed; fits per llmfit"
	o.Limits.Notes = &note
	o.Sources = []Source_{
		{URL: c.Source, Retrieved: "2026-10-07", Claim: "model, maker, release"},
		{URL: "llmfit", Retrieved: retrieved, Claim: "fit, speed estimate, quant"},
	}
	return o
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// recOffering: one llmfit recommendation (discovery; opt-in).
func recOffering(m llmfitModel, t scoreTarget, retrieved string) Offering {
	name := m.str("name")
	runtime := strings.ToLower(m.str("runtime"))
	switch runtime {
	case "llama.cpp", "llamacpp":
		runtime = "llama.cpp"
	}
	if runtime == "" {
		runtime = "unknown"
	}
	maker := m.str("provider")
	if maker == "" {
		maker = "unknown"
	}
	var released *string
	if d := m.str("release_date"); d != "" {
		released = &d
	}
	var ctxTokens *int64
	if f, ok := m.num("context_length"); ok {
		v := int64(f)
		ctxTokens = &v
	}
	host := t.Label
	localObj := map[string]any{
		"runtime":   runtime,
		"host":      host,
		"installed": false,
		"fit":       m.fit(t, "recommendation"),
		"speed":     speedFor(m, nil, nil, ""),
	}
	note := "llmfit discovery recommendation, not installed"
	return Offering{
		ID:           fmt.Sprintf("local.%s@%s.%s", strings.ToLower(name), runtime, host),
		Model:        Model{ID: strings.ToLower(name), Name: path.Base(name), Maker: maker, Released: released, Aliases: uniq([]string{name, m.str("ollama_name")})},
		Harness:      Harness{ID: runtime, Name: m.str("runtime"), Kind: "local-runtime"},
		Surface:      "local",
		Access:       Access{API: true, Price: &Price{Input: zero(), Output: zero()}, Local: localObj},
		Limits:       Limits{ContextTokens: ctxTokens, Notes: &note},
		Capabilities: capsFor(nil, m),
		Privacy:      "local",
		Sources:      []Source_{{URL: "llmfit", Retrieved: retrieved, Claim: "fit, recommendation"}},
		Updated:      retrieved[:10],
	}
}

// --- offering shape (docs/picker/catalog.schema.json) -------------------

type Offering struct {
	ID           string    `json:"id"`
	Model        Model     `json:"model"`
	Harness      Harness   `json:"harness"`
	Surface      string    `json:"surface"`
	Access       Access    `json:"access"`
	Limits       Limits    `json:"limits"`
	Capabilities []string  `json:"capabilities"`
	Privacy      string    `json:"privacy"`
	Sources      []Source_ `json:"sources"`
	Updated      string    `json:"updated"`
}

type Model struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Maker    string   `json:"maker"`
	Released *string  `json:"released"`
	Aliases  []string `json:"aliases,omitempty"`
}

type Harness struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Kind    string  `json:"kind"`
	Version *string `json:"version,omitempty"`
}

type Access struct {
	API   bool           `json:"api"`
	Price *Price         `json:"price,omitempty"`
	Local map[string]any `json:"local"`
}

type Price struct {
	Input  *float64 `json:"input_usd_per_mtok"`
	Output *float64 `json:"output_usd_per_mtok"`
	Plan   *float64 `json:"plan_usd_month"`
}

type Limits struct {
	ContextTokens   *int64  `json:"context_tokens"`
	MaxOutputTokens *int64  `json:"max_output_tokens"`
	Notes           *string `json:"notes"`
}

// Source_ is a catalog source entry (named to avoid clashing with Source).
type Source_ struct {
	URL       string `json:"url"`
	Retrieved string `json:"retrieved"`
	Claim     string `json:"claim,omitempty"`
}

// --- helpers ----------------------------------------------------------

func zero() *float64 { z := 0.0; return &z }

// baseName is the model's own name: the backing id's last path element
// when the served id is a placeholder ("default_model") or a path.
func baseName(m servedModel) string {
	if m.BackingID != "" {
		return path.Base(m.BackingID)
	}
	if strings.Contains(m.ServedID, "/") && strings.HasPrefix(m.ServedID, "/") {
		return path.Base(m.ServedID)
	}
	return m.ServedID
}

func lmName(m llmfitModel) string {
	if m == nil {
		return ""
	}
	return m.str("name")
}

func makerFor(m servedModel) string {
	f := strings.ToLower(m.Family + " " + m.ServedID)
	switch {
	case strings.Contains(f, "qwen"):
		return "Alibaba"
	case strings.Contains(f, "llama"):
		return "Meta"
	}
	return "unknown"
}

func runtimeFor(rt Route, m servedModel) (id, name string) {
	if rt.Kind == "ollama" {
		return "ollama", "Ollama (model-route " + rt.Name + ")"
	}
	return "openai-compatible", "OpenAI-compatible server (model-route " + rt.Name + ")"
}

// capsFor maps runtime and llmfit capabilities onto the schema's enum.
func capsFor(runtimeCaps []string, lm llmfitModel) []string {
	set := map[string]bool{}
	for _, c := range runtimeCaps {
		switch strings.ToLower(c) {
		case "tools":
			set["tools"] = true
		case "vision":
			set["vision"] = true
		}
	}
	if lm != nil {
		for _, c := range lm.strs("capability_ids") {
			switch c {
			case "tool_use":
				set["tools"] = true
			case "vision":
				set["vision"] = true
			case "audio", "tts":
				set["voice"] = true
			}
		}
	}
	out := []string{}
	for _, c := range []string{"tools", "vision", "voice"} {
		if set[c] {
			out = append(out, c)
		}
	}
	return out
}

func uniq(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func httpGet(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	return body, nil
}
