package picker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"

	"github.com/Audacity88/eyrie-router/internal/picker/local"
)

// ---- model name resolution -----------------------------------------------

// AliasIndex maps every name the catalog knows for a model (id, display
// name, aliases) to the catalog model id. Extractors leave model null
// when they cannot map a raw name; the core resolves it here so evidence
// about "claude-fable-5-1" or "claude-group/claude-haiku-4-5" counts.
type AliasIndex struct {
	byName map[string]string
	models map[string]Model
	// ambiguous: bare name -> candidates, newest first (catalog
	// ambiguous_aliases; rule in docs/picker/README.md, lane 6).
	ambiguous map[string][]datedModel
}

type datedModel struct {
	Model string `json:"model"`
	From  string `json:"from"`
}

// harnessPins: a harness whose bare alias names one fixed version.
// Claude Code's `/model fable` selects Fable 5.1 (catalog notes, 2026-10-07).
var harnessPins = map[string]map[string]string{
	"claude-code": {"fable": "claude-fable-5-1"},
}

var bracketSuffix = regexp.MustCompile(`\[[^\]]*\]$`)

func normName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = bracketSuffix.ReplaceAllString(s, "") // claude-fable-5[1m]
	s = strings.Join(strings.Fields(s), " ")
	return s
}

func NewAliasIndex(c *Catalog) *AliasIndex {
	ix := &AliasIndex{byName: map[string]string{}, models: map[string]Model{}, ambiguous: map[string][]datedModel{}}
	ambiguous := map[string]bool{}
	add := func(name, id string) {
		n := normName(name)
		if n == "" || ambiguous[n] {
			return
		}
		if prev, ok := ix.byName[n]; ok && prev != id {
			delete(ix.byName, n) // two models claim one name: map neither
			ambiguous[n] = true
			return
		}
		ix.byName[n] = id
	}
	for _, o := range c.Offerings {
		m := o.Model
		if _, ok := ix.models[m.ID]; !ok {
			ix.models[m.ID] = m
		}
		add(m.ID, m.ID)
		add(m.Name, m.ID)
		for _, a := range m.Aliases {
			add(a, m.ID)
		}
	}
	for name, raw := range c.AmbiguousAliases {
		var list []datedModel
		if json.Unmarshal(raw, &list) != nil {
			continue // "_note" and other non-list entries
		}
		var keep []datedModel
		for _, d := range list {
			if d.Model != "" && d.From != "" && ix.Has(d.Model) {
				keep = append(keep, d)
			}
		}
		sort.SliceStable(keep, func(i, j int) bool { return keep[i].From > keep[j].From })
		if len(keep) > 0 {
			ix.ambiguous[normName(name)] = keep
		}
	}
	return ix
}

// ResolveDated resolves a bare family name ("opus", "Sonnet") with the
// observation's date and harness: a pinning harness wins; otherwise the
// newest candidate released on or before the date; no date = "" (never
// guess). Only used after Resolve fails.
func (ix *AliasIndex) ResolveDated(raw, date, harness string) string {
	n := normName(raw)
	if pin, ok := harnessPins[strings.ToLower(harness)][n]; ok && ix.Has(pin) {
		return pin
	}
	cands := ix.ambiguous[n]
	if len(cands) == 0 || len(date) < 10 {
		return ""
	}
	day := date[:10]
	for _, c := range cands { // newest first
		if c.From <= day {
			return c.Model
		}
	}
	return "" // older than every candidate: a model the catalog does not list
}

// Resolve returns the catalog model id for a raw name, or "".
func (ix *AliasIndex) Resolve(raw string) string {
	n := normName(raw)
	if n == "" {
		return ""
	}
	if id, ok := ix.byName[n]; ok {
		return id
	}
	// Gateway prefixes: "claude-group/claude-haiku-4-5" -> "claude-haiku-4-5".
	if i := strings.LastIndex(n, "/"); i >= 0 {
		if id, ok := ix.byName[n[i+1:]]; ok {
			return id
		}
	}
	return ""
}

// Has reports whether id is a catalog model id.
func (ix *AliasIndex) Has(id string) bool { _, ok := ix.models[id]; return ok }

// normaliseObservations points every observation at a catalog model id
// where its model or model_raw resolves; unresolvable ones keep model
// null (never guessed). Returns how many were remapped and left unmapped.
func normaliseObservations(obs []Observation, ix *AliasIndex) (remapped, unmapped int) {
	for i := range obs {
		o := &obs[i]
		if o.Model != nil && ix.Has(*o.Model) {
			continue
		}
		id := ""
		if o.Model != nil {
			id = ix.Resolve(*o.Model)
		}
		if id == "" {
			id = ix.Resolve(o.ModelRaw)
		}
		if id == "" {
			id = ix.ResolveDated(o.ModelRaw, deref(o.Source.Date), deref(o.Harness))
		}
		if id == "" {
			if o.Model != nil {
				o.Model = nil
			}
			unmapped++
			continue
		}
		o.Model = &id
		remapped++
	}
	return
}

// ---- local inventory -------------------------------------------------------

// LocalInventory returns lane 2's local offerings JSON (installed models
// and llmfit suggestions). Engine.Local defaults to this in NewEngine;
// tests leave it nil.
//
// withCandidates adds lane 2's curated not-installed candidates that fit
// (laptop always, mini when it serves); taskType keeps tool-capable ones
// for agentic and coding types.
func LocalInventory(ctx context.Context, taskType string, withCandidates bool) ([]byte, error) {
	limit := -1
	if withCandidates {
		limit = 0
	}
	return local.Offerings(ctx, local.Options{TaskType: taskType, Limit: limit})
}

// MaxLocalCandidatesPerHost caps not-installed suggestions per machine
// sent to the ranker (best llmfit score first). Installed models are all
// kept. Applied by capLocalCandidates to the survivors of every filter.
var MaxLocalCandidatesPerHost = 3

// capLocalCandidates keeps every offering except inventory suggestions
// (explicit installed=false) beyond MaxLocalCandidatesPerHost per host,
// best llmfit score first. Run it on the survivors of every request and
// task filter (tool calling, surfaces, models, plans, capabilities), so an
// excluded suggestion cannot use up a host's quota. Catalog local
// entries (no installed flag) are never capped. Order is preserved.
func capLocalCandidates(offs []Offering) []Offering {
	score := func(o Offering) float64 {
		if f, ok := o.Access.Local["fit"].(map[string]any); ok {
			if v, ok := f["score"].(float64); ok {
				return v
			}
		}
		return 0
	}
	isCand := func(o Offering) bool {
		if o.Surface != "local" || o.Access.Local == nil {
			return false
		}
		inst, ok := o.Access.Local["installed"].(bool)
		return ok && !inst
	}
	host := func(o Offering) string { h, _ := o.Access.Local["host"].(string); return h }
	var idx []int
	for i, o := range offs {
		if isCand(o) {
			idx = append(idx, i)
		}
	}
	sort.SliceStable(idx, func(a, b int) bool { return score(offs[idx[a]]) > score(offs[idx[b]]) })
	drop := map[int]bool{}
	perHost := map[string]int{}
	for _, i := range idx {
		h := host(offs[i])
		if perHost[h] >= MaxLocalCandidatesPerHost {
			drop[i] = true
			continue
		}
		perHost[h]++
	}
	out := make([]Offering, 0, len(offs)-len(drop))
	for i, o := range offs {
		if !drop[i] {
			out = append(out, o)
		}
	}
	return out
}

// mergeLocal replaces the catalog's local offerings with what the
// inventory reports installed, mapping each to the catalog model (so names
// and evidence line up). Suggestions that are not installed are dropped:
// they are llmfit's guesses, not models anyone on the team has tried. If
// the inventory reports nothing installed, the catalog entries stay.
func mergeLocal(c *Catalog, raw []byte, ix *AliasIndex) error {
	raw = []byte(strings.TrimSpace(string(raw)))
	if len(raw) == 0 {
		return nil
	}
	var offs []Offering
	if raw[0] == '[' {
		if err := json.Unmarshal(raw, &offs); err != nil {
			return err
		}
	} else {
		var doc Catalog
		if err := json.Unmarshal(raw, &doc); err != nil {
			return err
		}
		offs = doc.Offerings
	}
	// No per-host cap here: the inventory is fetched once for every task
	// type (shared cache), so request and task filters must run first.
	// Recommend and Preview cap their survivors with capLocalCandidates.
	var installed []Offering
	for _, o := range bestCandidatesFirst(validOfferings(offs, "local")) {
		id := ix.Resolve(o.Model.ID)
		if id == "" {
			for _, a := range o.Model.Aliases {
				if id = ix.Resolve(a); id != "" {
					break
				}
			}
		}
		if id != "" {
			m := ix.models[id]
			m.Aliases = append(append([]string{}, m.Aliases...), o.Model.Aliases...)
			o.Model = m
		}
		if o.Surface == "" {
			o.Surface = "local"
		}
		o.Harness.Name = localHarnessName(o)
		o.Privacy = "local"
		installed = append(installed, o)
	}
	if !anyInstalled(installed) {
		return nil // inventory down or empty: keep the catalog's local entries
	}
	kept := c.Offerings[:0]
	for _, o := range c.Offerings {
		if o.Surface != "local" {
			kept = append(kept, o)
		}
	}
	seen := map[string]bool{}
	for _, o := range kept {
		seen[o.ID] = true
	}
	for _, o := range installed {
		if seen[o.ID] {
			continue
		}
		seen[o.ID] = true
		kept = append(kept, o)
	}
	c.Offerings = kept
	slog.Debug("picker: local inventory merged", "installed", len(installed))
	return nil
}

// localNote describes where a local offering runs, for the ranker.
func localNote(o Offering) string {
	if o.Access.Local == nil {
		return ""
	}
	l := o.Access.Local
	var parts []string
	host, _ := l["host"].(string)
	switch {
	case host == "" || host == "laptop" || host == "localhost" || host == "this":
		parts = append(parts, "runs on this laptop (data stays here)")
	case strings.HasPrefix(host, "profile:"):
		parts = append(parts, "scored for hardware profile "+strings.TrimPrefix(host, "profile:"))
	default:
		parts = append(parts, "runs on "+host+" (the user's remote machine) over the local network: data leaves the laptop but stays on the user's own machines")
	}
	if inst, ok := l["installed"].(bool); ok {
		if inst {
			parts = append(parts, "installed")
		} else {
			parts = append(parts, "not installed (a suggestion that fits this machine; needs a download)")
		}
	}
	if h, _ := l["health"].(string); h != "" {
		parts = append(parts, "health="+h)
	}
	if q, _ := l["served_quant"].(string); q != "" {
		parts = append(parts, "served quant="+q)
	} else if q, _ := l["quantization"].(string); q != "" {
		parts = append(parts, "quant="+q)
	}
	if sp, ok := l["speed"].(map[string]any); ok {
		if v, ok := sp["tok_s"].(float64); ok {
			basis, _ := sp["basis"].(string)
			parts = append(parts, fmt.Sprintf("speed %.0f tok/s (%s)", v, basisLabel(basis)))
		}
	}
	if f, ok := l["fit"].(map[string]any); ok {
		if v, ok := f["fit_level"]; ok && v != nil {
			parts = append(parts, fmt.Sprintf("fit=%v", v))
		}
		if v, ok := f["memory_required_gb"].(float64); ok {
			parts = append(parts, fmt.Sprintf("needs %.0f GB", v))
		}
		if sc, ok := f["score_components"].(map[string]any); ok {
			var comp []string
			for _, k := range []string{"quality", "speed", "fit", "context"} {
				if v, ok := sc[k].(float64); ok {
					comp = append(comp, fmt.Sprintf("%s %.0f", k, v))
				}
			}
			if len(comp) > 0 {
				parts = append(parts, "llmfit scores (0-100, relative to other local models): "+strings.Join(comp, ", "))
			}
		}
	}
	return strings.Join(parts, ", ")
}

// localHarnessName turns "OpenAI-compatible server (model-route coding)"
// into "local server on the remote machine (model-route coding)": the page shows
// "<model> in <harness>", and where it runs is what a person needs.
func localHarnessName(o Offering) string {
	name := strings.Replace(o.Harness.Name, "OpenAI-compatible server", "local server", 1)
	if name == "" {
		name = o.Harness.ID
	}
	host, _ := o.Access.Local["host"].(string)
	where := ""
	switch host {
	case "", "laptop", "localhost", "this":
		where = "this laptop"
	case "mini":
		where = "the remote machine"
	default:
		where = host
	}
	if i := strings.Index(name, " ("); i > 0 {
		return name[:i] + " on " + where + name[i:]
	}
	return name + " on " + where
}

func basisLabel(b string) string {
	switch b {
	case "measured":
		return "measured on this machine"
	case "measured_community_llmfit":
		return "community measurement on the same hardware"
	case "estimated":
		return "estimate"
	}
	if b == "" {
		return "basis unknown"
	}
	return b
}

func anyInstalled(offs []Offering) bool {
	for _, o := range offs {
		if inst, _ := o.Access.Local["installed"].(bool); inst {
			return true
		}
	}
	return false
}

// bestCandidatesFirst keeps installed models in order and sorts the
// not-installed suggestions by llmfit's composite score, highest first.
func bestCandidatesFirst(offs []Offering) []Offering {
	score := func(o Offering) float64 {
		if f, ok := o.Access.Local["fit"].(map[string]any); ok {
			if v, ok := f["score"].(float64); ok {
				return v
			}
		}
		return 0
	}
	inst := func(o Offering) bool { b, _ := o.Access.Local["installed"].(bool); return b }
	sort.SliceStable(offs, func(i, j int) bool {
		if inst(offs[i]) != inst(offs[j]) {
			return inst(offs[i])
		}
		if inst(offs[i]) {
			return false
		}
		return score(offs[i]) > score(offs[j])
	})
	return offs
}

// needsTools mirrors lane 2's rule: task types where a model without tool
// calling is no use.
func needsTools(taskType string) bool {
	return strings.HasPrefix(taskType, "coding.") || strings.HasPrefix(taskType, "agent.") ||
		strings.HasPrefix(taskType, "ops.") || taskType == "design.ui"
}

// dropToollessCandidates removes not-installed local suggestions without
// tool calling. Installed models stay: the person may still want them.
func dropToollessCandidates(offs []Offering) []Offering {
	out := offs[:0]
	for _, o := range offs {
		inst, _ := o.Access.Local["installed"].(bool)
		if o.Surface == "local" && !inst && o.Access.Local != nil && !contains(o.Capabilities, "tools") {
			continue
		}
		out = append(out, o)
	}
	return out
}
