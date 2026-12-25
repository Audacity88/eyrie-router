package picker

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func f64(v float64) *float64 { return &v }

func TestAliasResolutionAndNormalise(t *testing.T) {
	c := &Catalog{Offerings: []Offering{
		{ID: "a@web", Model: Model{ID: "claude-fable-5-1", Name: "Claude Fable 5.1", Aliases: []string{"claude fable 5.1"}}, Surface: "web"},
		{ID: "h@cli", Model: Model{ID: "claude-haiku-4-5", Name: "Claude Haiku 4.5", Aliases: []string{"claude-haiku-4-5"}}, Surface: "cli"},
		{ID: "x@web", Model: Model{ID: "x1", Name: "X", Aliases: []string{"shared"}}, Surface: "web"},
		{ID: "y@web", Model: Model{ID: "y1", Name: "Y", Aliases: []string{"shared"}}, Surface: "web"},
	}}
	ix := NewAliasIndex(c)
	for raw, want := range map[string]string{
		"claude-fable-5-1":              "claude-fable-5-1",
		"Claude Fable 5.1":              "claude-fable-5-1",
		"claude-fable-5-1[1m]":          "claude-fable-5-1",
		"claude-group/claude-haiku-4-5": "claude-haiku-4-5",
		"shared":                        "", // two models claim it: never guess
		"unknown":                       "",
	} {
		if got := ix.Resolve(raw); got != want {
			t.Errorf("Resolve(%q) = %q, want %q", raw, got, want)
		}
	}
	obs := []Observation{
		{ID: "1", Model: nil, ModelRaw: "claude-fable-5-1"},
		{ID: "2", Model: sp("claude-group/claude-haiku-4-5"), ModelRaw: "x"},
		{ID: "3", Model: nil, ModelRaw: "unrecorded"},
		{ID: "4", Model: sp("claude-fable-5-1"), ModelRaw: "whatever"},
	}
	re, un := normaliseObservations(obs, ix)
	if re != 2 || un != 1 || *obs[0].Model != "claude-fable-5-1" || *obs[1].Model != "claude-haiku-4-5" || obs[2].Model != nil {
		t.Errorf("remapped=%d unmapped=%d obs=%+v", re, un, obs)
	}
}

func TestMergeLocalInstalledAndCandidates(t *testing.T) {
	c := &Catalog{Offerings: []Offering{
		{ID: "qwen.qwen3-5-9b@ollama", Model: Model{ID: "qwen3.5-9b", Name: "Qwen 3.5 9B", Aliases: []string{"qwen3.5:9b"}}, Surface: "local", Privacy: "local"},
		{ID: "o@web", Model: Model{ID: "opus", Name: "Opus"}, Surface: "web"},
	}}
	inv := `[{"id":"local.qwen3.5:9b@ollama","model":{"id":"qwen3.5:9b","name":"qwen3.5:9b","maker":"?","aliases":["qwen3.5:9b"]},"harness":{"id":"ollama","name":"Ollama","kind":"local-runtime"},"surface":"local","access":{"api":false,"local":{"installed":true,"host":"mini"}},"limits":{},"capabilities":[],"privacy":"local","sources":[],"updated":"x"},
	{"id":"local.junk@mlx.mini","model":{"id":"junk","name":"junk","maker":"?"},"harness":{"id":"mlx","name":"mlx","kind":"local-runtime"},"surface":"local","access":{"api":false,"local":{"installed":false}},"limits":{},"capabilities":[],"privacy":"local","sources":[],"updated":"x"}]`
	if err := mergeLocal(c, []byte(inv), NewAliasIndex(c)); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, o := range c.Offerings {
		ids = append(ids, o.ID+"="+o.Model.ID)
	}
	if got := strings.Join(ids, ","); got != "o@web=opus,local.qwen3.5:9b@ollama=qwen3.5-9b,local.junk@mlx.mini=junk" {
		t.Errorf("after merge: %s", got)
	}
	if !strings.Contains(localNote(c.Offerings[1]), "local worker") {
		t.Errorf("local note does not say where it runs: %s", localNote(c.Offerings[1]))
	}
	if s := Status(c.Offerings[2], Request{}); s != "needs_setup" {
		t.Errorf("not-installed candidate status %s", s)
	}
	sick := c.Offerings[1]
	sick.Access.Local = map[string]any{"installed": true, "health": "down"}
	if s := Status(sick, Request{}); s != "unavailable" {
		t.Errorf("unhealthy installed route status %s, want unavailable", s)
	}
	// Inventory with nothing installed: keep the catalog's local entries.
	c2 := &Catalog{Offerings: []Offering{{ID: "cat.local", Model: Model{ID: "q"}, Surface: "local"}}}
	_ = mergeLocal(c2, []byte(`[{"id":"x","model":{"id":"x","name":"x","maker":"m"},"harness":{"id":"h","name":"h","kind":"local-runtime"},"surface":"local","access":{"api":false,"local":{"installed":false}},"limits":{},"capabilities":[],"privacy":"local","sources":[],"updated":"x"}]`), NewAliasIndex(c2))
	if len(c2.Offerings) != 1 || c2.Offerings[0].ID != "cat.local" {
		t.Errorf("catalog local entries replaced by candidates only: %+v", c2.Offerings)
	}
}

func TestBenchmarksLoadAndCite(t *testing.T) {
	bs := LoadBenchmarks(filepath.Join(repoRoot(t), "data", "picker", "benchmarks.json"))
	if len(bs) < 50 {
		t.Fatalf("loaded %d benchmark observations", len(bs))
	}
	for _, b := range bs {
		if _, err := parseObservationStruct(b); err != nil {
			t.Fatalf("benchmark %s invalid: %v", b.ID, err)
		}
	}
	// A benchmark can back a "benchmark" basis but not a "team_note".
	o := bs[0]
	v := &validator{sel: selection{byID: map[string]Observation{o.ID: o}}}
	if e := v.basisError(Basis{Kind: "benchmark", Text: "t", Refs: []string{o.ID}}); e != "" {
		t.Errorf("benchmark basis rejected: %s", e)
	}
	if e := v.basisError(Basis{Kind: "team_note", Text: "t", Refs: []string{o.ID}}); e == "" {
		t.Error("benchmark accepted as a team note")
	}
}

func TestBalancedAndPlanStatus(t *testing.T) {
	cands := []Pick{
		{Offering: "local", Scores: map[string]int{"quality": 2, "price": 5, "speed": 3, "privacy": 5}},
		{Offering: "opus", Scores: map[string]int{"quality": 5, "price": 2, "speed": 3, "privacy": 2}},
		{Offering: "flash", Scores: map[string]int{"quality": 3, "price": 5, "speed": 5, "privacy": 2}},
	}
	var got []string
	for _, p := range rankBy(cands, "balanced") {
		got = append(got, p.Offering)
	}
	if strings.Join(got, ",") != "opus,flash,local" {
		t.Errorf("balanced = %v", got)
	}
	o := Offering{Surface: "web", Access: Access{Plans: []string{"Claude Free", "Claude Pro"},
		PlanPrices: map[string]*float64{"Claude Free": f64(0), "Claude Pro": f64(20)}}}
	if s := Status(o, Request{}); s != "ready" {
		t.Errorf("free-plan offering status %s", s)
	}
	paid := Offering{Surface: "web", Access: Access{Plans: []string{"Claude Pro"}, PlanPrices: map[string]*float64{"Claude Pro": f64(20)}}}
	if s := Status(paid, Request{}); s != "needs_plan" {
		t.Errorf("paid status without plans %s", s)
	}
	if s := Status(paid, Request{HavePlans: []string{"Claude Pro"}}); s != "ready" {
		t.Errorf("paid status with have_plans %s", s)
	}
	keep, _ := Filter([]Offering{paid}, Request{HavePlans: []string{"ChatGPT Plus"}})
	if len(keep) != 1 {
		t.Error("have_plans must not filter")
	}
}

// parseObservationStruct round-trips an observation through the line
// validator (same checks the loader applies to files).
func parseObservationStruct(o Observation) (Observation, error) {
	b, err := json.Marshal(o)
	if err != nil {
		return o, err
	}
	return parseObservation(b)
}

func TestTiesMarked(t *testing.T) {
	cands := []Pick{
		{Offering: "fable", Scores: map[string]int{"quality": 5, "price": 2, "speed": 3, "privacy": 2}},
		{Offering: "opus", Scores: map[string]int{"quality": 5, "price": 2, "speed": 3, "privacy": 2}},
		{Offering: "sol", Scores: map[string]int{"quality": 4, "price": 3, "speed": 3, "privacy": 2}},
	}
	q := rankBy(cands, "quality")
	if len(q[0].TiedWith) != 1 || q[0].TiedWith[0] != q[1].Offering || len(q[1].TiedWith) != 1 || len(q[2].TiedWith) != 0 {
		t.Errorf("quality ties: %+v", q)
	}
	if q[0].Offering != "fable" {
		t.Errorf("tie order not stable (ranker order): %s first", q[0].Offering)
	}
	cands[1].Status = "ready"
	cands[0].Status = "needs_plan"
	if q := rankBy(cands, "quality"); q[0].Offering != "opus" || len(q[0].TiedWith) != 1 {
		t.Errorf("ready not first within a tie: %+v", q)
	}
	bal := []Pick{
		{Offering: "opus", Status: "needs_plan", Scores: map[string]int{"quality": 5, "price": 2, "speed": 3, "privacy": 2}},
		{Offering: "sonnet", Status: "ready", Scores: map[string]int{"quality": 4, "price": 4, "speed": 4, "privacy": 2}},
	}
	if b := rankBy(bal, "balanced"); b[0].Offering != "sonnet" || len(b[0].TiedWith) != 1 {
		t.Errorf("balanced tie must list the ready one first: %+v", b)
	}
	p := rankBy(cands, "price")
	if p[0].Offering != "sol" || len(p[0].TiedWith) != 0 {
		t.Errorf("price ranking: %+v", p)
	}
	// A tie on price with different quality is not a tie.
	if len(p[1].TiedWith) != 1 {
		t.Errorf("fable/opus also tie on price and quality: %+v", p[1])
	}
}

func TestPrivacyRankingOnlyLocalAndConflictModels(t *testing.T) {
	v := &validator{offerings: map[string]Offering{
		"cloud": {ID: "cloud", Surface: "cli"}, "loc": {ID: "loc", Surface: "local", Access: Access{Local: map[string]any{"installed": true}}},
	}, sel: selection{byID: map[string]Observation{}}}
	raw := &rankReply{Candidates: []rankPickRaw{
		{Offering: "cloud", Why: "w", Basis: []Basis{{Kind: "judgement", Text: "t"}}, Scores: map[string]int{"quality": 5, "price": 3, "speed": 4, "privacy": 2}},
	}}
	out, _, _ := v.finalize(raw)
	if len(out.Rankings["privacy"]) != 0 || len(out.Rankings["quality"]) != 1 {
		t.Errorf("cloud-only candidates must leave privacy empty: %+v", out.Rankings)
	}
	raw.Candidates = append(raw.Candidates, rankPickRaw{Offering: "loc", Why: "w", Basis: []Basis{{Kind: "judgement", Text: "t"}}, Scores: map[string]int{"quality": 2, "price": 5, "speed": 2, "privacy": 5}})
	out, _, _ = v.finalize(raw)
	if p := out.Rankings["privacy"]; len(p) != 1 || p[0].Offering != "loc" {
		t.Errorf("privacy ranking %+v", p)
	}
	m := sp("grok-4.7")
	sel := selection{byID: map[string]Observation{"n1": {ID: "n1", Model: m}}}
	got := conflictModels([]string{"n1", "agg:private:gpt-6-astra:coding.spec", "usage:gateway:claude-opus-5-5", "n1", "nope"}, sel)
	if strings.Join(got, ",") != "grok-4.7,gpt-6-astra,claude-opus-5-5" {
		t.Errorf("conflict models %v", got)
	}
}
