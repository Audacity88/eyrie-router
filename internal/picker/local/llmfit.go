package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// UseCaseFor maps a picker task type (docs/picker/README.md) to llmfit's
// --use-case values (general, coding, reasoning, chat, multimodal,
// embedding; `llmfit recommend --help`, v1.1.16). A value that already is
// an llmfit use case passes through. "" means no filter.
func UseCaseFor(taskType string) string {
	t := strings.ToLower(strings.TrimSpace(taskType))
	switch t {
	case "", "other":
		return ""
	case "general", "coding", "reasoning", "chat", "multimodal", "embedding":
		return t
	case "design.ui":
		return "coding" // UI work in this team is UI code
	case "reasoning.programmatic":
		return "reasoning"
	case "agent.computer-use":
		return "multimodal" // needs vision
	case "support.triage":
		return "chat"
	case "research.long", "research.short", "writing.long", "writing.edit",
		"data.bulk-generation", "data.extraction", "ops.automation":
		return "general"
	}
	if strings.HasPrefix(t, "coding.") {
		return "coding"
	}
	return ""
}

// fitKeys are the llmfit fields copied verbatim into access.local.fit.
var fitKeys = []string{
	"name", "provider", "parameter_count", "fit_level", "run_mode", "score",
	"score_components", "estimated_tps", "memory_required_gb", "memory_available_gb",
	"best_quant", "context_length", "effective_context_length", "use_case",
	"runtime", "capabilities", "estimate_confidence", "estimate_basis", "measured_tps", "release_date",
}

// llmfitModel is one llmfit model record, kept raw so the fit object can
// carry llmfit's own field names and values.
type llmfitModel map[string]any

func (m llmfitModel) str(k string) string {
	s, _ := m[k].(string)
	return s
}

func (m llmfitModel) num(k string) (float64, bool) {
	f, ok := m[k].(float64)
	return f, ok
}

func (m llmfitModel) strs(k string) []string {
	arr, _ := m[k].([]any)
	var out []string
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// fit returns the access.local.fit object for this record.
func (m llmfitModel) fit(t scoreTarget, match string) map[string]any {
	f := map[string]any{}
	for _, k := range fitKeys {
		if v, ok := m[k]; ok {
			f[k] = v
		}
	}
	f["scored_on"] = t.Label
	// hardware_estimated: not scored on the machine that serves the model
	// (profile or unreachable-host fallback). llmfit's own
	// estimate_confidence is about the speed estimate.
	f["hardware_estimated"] = t.Estimated
	if t.Basis != "" {
		f["basis"] = t.Basis
	}
	if match != "" {
		f["match"] = match
	}
	return f
}

type llmfitDoc struct {
	System map[string]any `json:"system"`
	Models []llmfitModel  `json:"models"`
	Error  *struct {
		Kind    string `json:"kind"`
		Message string `json:"message"`
	} `json:"error"`
}

func parseLLMFit(out []byte, runErr error) (*llmfitDoc, error) {
	var doc llmfitDoc
	if jerr := json.Unmarshal(out, &doc); jerr != nil {
		if runErr != nil {
			return nil, runErr
		}
		return nil, fmt.Errorf("llmfit: bad JSON: %w", jerr)
	}
	if doc.Error != nil {
		return nil, fmt.Errorf("llmfit %s: %s", doc.Error.Kind, firstLine(doc.Error.Message))
	}
	if runErr != nil {
		return nil, runErr
	}
	return &doc, nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return s
}

// scoreTarget says where llmfit runs and against which hardware.
type scoreTarget struct {
	Label     string   // "mini", "laptop", "profile:<name>"
	SSH       string   // ssh destination, "" = run locally
	Bin       string   // llmfit path on that machine
	Global    []string // --profile / --memory / --ram, before the subcommand
	Estimated bool     // not measured on the serving machine itself
	Basis     string   // why estimated
}

// HostSpec describes one machine that can serve models.
type HostSpec struct {
	SSH         string // ssh destination; "" = this machine
	Chip        string // for labels and the fallback
	MemoryGB    int    // unified memory; used for the fallback override
	ProfileHint string // substring of a matching llmfit hardware profile name
}

// fitCall carries per-request state: hosts found unreachable stay
// unreachable for the rest of the request.
type fitCall struct {
	s    *Source
	down map[string]error
	// fallbacks computed once per host
	fallback map[string]scoreTarget
	maxCtx   int
	all      map[string]scoredSet // scoreAll results per (host, profile, args)
}

type scoredSet struct {
	byName map[string]llmfitModel
	target scoreTarget
	err    error
}

func (s *Source) newFitCall(maxCtx int) *fitCall {
	return &fitCall{s: s, down: map[string]error{}, fallback: map[string]scoreTarget{}, maxCtx: maxCtx, all: map[string]scoredSet{}}
}

// scoreAll runs one `llmfit recommend -n 100000 <args>` for a machine and
// indexes every model it scores by lowercased name. llmfit's info has no
// --force-runtime, and recommend has no name filter, so scoring a known
// list under a forced runtime means scoring everything once and picking
// (7.6k models / 15 MB for llamacpp, about 1 s; cached per request).
func (c *fitCall) scoreAll(ctx context.Context, host, profile string, args ...string) (map[string]llmfitModel, scoreTarget, error) {
	key := host + "|" + profile + "|" + strings.Join(args, " ")
	if r, ok := c.all[key]; ok {
		return r.byName, r.target, r.err
	}
	sub := append([]string{"recommend", "-n", "100000"}, args...)
	doc, t, err := c.run(ctx, host, profile, sub)
	if err != nil && strings.Contains(err.Error(), "cannot be combined with --force-runtime") {
		// llmfit 1.1.16: "--profile cannot be combined with --force-runtime
		// yet" (not in its help). Score with its default runtime instead.
		var rest []string
		for i := 0; i < len(args); i++ {
			if args[i] == "--force-runtime" {
				i++
				continue
			}
			rest = append(rest, args[i])
		}
		set := scoredSet{}
		set.byName, set.target, set.err = c.scoreAll(ctx, host, profile, rest...)
		set.target.Basis = strings.TrimPrefix(set.target.Basis+"; runtime not forced (llmfit rejects --profile with --force-runtime)", "; ")
		c.all[key] = set
		return set.byName, set.target, set.err
	}
	set := scoredSet{target: t, err: err, byName: map[string]llmfitModel{}}
	if err == nil {
		for _, m := range doc.Models {
			set.byName[strings.ToLower(m.str("name"))] = m
		}
	}
	c.all[key] = set
	return set.byName, t, err
}

// target picks where to score models served by host. profile, when set,
// replaces the hardware entirely.
func (c *fitCall) target(ctx context.Context, host, profile string) scoreTarget {
	s := c.s
	if profile != "" {
		return scoreTarget{Label: "profile:" + profile, Bin: s.LLMFit, Global: []string{"--profile", profile},
			Estimated: true, Basis: "llmfit hardware profile " + profile}
	}
	spec, ok := s.Hosts[host]
	if !ok || spec.SSH == "" {
		return scoreTarget{Label: host, Bin: s.LLMFit}
	}
	if err := c.down[host]; err == nil {
		return scoreTarget{Label: host, SSH: spec.SSH, Bin: s.RemoteLLMFit}
	}
	return c.fallbackTarget(ctx, host, spec)
}

// fallbackTarget scores an unreachable host on this machine: a matching
// llmfit hardware profile if one exists, else memory overrides. Overrides
// keep this machine's bandwidth, so speed estimates are not the host's.
func (c *fitCall) fallbackTarget(ctx context.Context, host string, spec HostSpec) scoreTarget {
	if t, ok := c.fallback[host]; ok {
		return t
	}
	s := c.s
	why := fmt.Sprintf("%s unreachable (%v)", host, c.down[host])
	t := scoreTarget{Label: host, Bin: s.LLMFit, Estimated: true}
	if name := c.matchProfile(ctx, spec); name != "" {
		t.Global = []string{"--profile", name}
		t.Basis = why + "; scored on this machine against llmfit profile " + name
	} else {
		mem := strconv.Itoa(spec.MemoryGB) + "G"
		t.Global = []string{"--memory", mem, "--ram", mem}
		t.Basis = why + "; no matching llmfit hardware profile, scored on this machine with --memory/--ram " + mem +
			" (speed estimates use this machine's bandwidth, not the " + spec.Chip + "'s)"
	}
	c.fallback[host] = t
	return t
}

func (c *fitCall) matchProfile(ctx context.Context, spec HostSpec) string {
	if spec.ProfileHint == "" {
		return ""
	}
	s := c.s
	lctx, cancel := context.WithTimeout(ctx, s.LLMFitTimeout)
	defer cancel()
	out, err := s.Run(lctx, "", []string{s.LLMFit, "--json", "hardware", "list"})
	if err != nil {
		return ""
	}
	var doc struct {
		Profiles []struct {
			Name       string  `json:"name"`
			TotalRAMGB float64 `json:"total_ram_gb"`
		} `json:"profiles"`
	}
	if json.Unmarshal(out, &doc) != nil {
		return ""
	}
	for _, p := range doc.Profiles {
		if strings.Contains(strings.ToLower(p.Name), strings.ToLower(spec.ProfileHint)) &&
			(spec.MemoryGB == 0 || int(p.TotalRAMGB) == spec.MemoryGB) {
			return p.Name
		}
	}
	return ""
}

// run runs one llmfit subcommand for models served by host. A remote
// host that turns out unreachable is marked down and the call is retried
// once against the fallback target.
func (c *fitCall) run(ctx context.Context, host, profile string, sub []string) (*llmfitDoc, scoreTarget, error) {
	t := c.target(ctx, host, profile)
	doc, err := c.runOn(ctx, t, sub)
	if err != nil && t.SSH != "" && (errors.Is(err, ErrUnreachable) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrNotInstalled)) {
		c.down[host] = err
		t = c.target(ctx, host, profile)
		doc, err = c.runOn(ctx, t, sub)
	}
	return doc, t, err
}

func (c *fitCall) runOn(ctx context.Context, t scoreTarget, sub []string) (*llmfitDoc, error) {
	argv := append([]string{t.Bin, "--json"}, t.Global...)
	if c.maxCtx > 0 {
		argv = append(argv, "--max-context", fmt.Sprint(c.maxCtx))
	}
	argv = append(argv, sub...)
	argv = append(argv, "--no-dashboard") // recommend/info would otherwise start llmfit's dashboard server
	lctx, cancel := context.WithTimeout(ctx, c.s.LLMFitTimeout)
	defer cancel()
	out, err := c.s.Run(lctx, t.SSH, argv)
	return parseLLMFit(out, err)
}
