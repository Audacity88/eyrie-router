package picker

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func ambCatalog() *Catalog {
	return &Catalog{
		Offerings: []Offering{
			{ID: "a", Model: Model{ID: "claude-opus-5", Name: "Claude Opus 5"}},
			{ID: "b", Model: Model{ID: "claude-opus-5-5", Name: "Claude Opus 5.5"}},
			{ID: "c", Model: Model{ID: "claude-fable-5", Name: "Claude Fable 5"}},
			{ID: "d", Model: Model{ID: "claude-fable-5-1", Name: "Claude Fable 5.1"}},
		},
		AmbiguousAliases: map[string]json.RawMessage{
			"_note": json.RawMessage(`"Bare family names map to different models over time."`),
			"opus":  json.RawMessage(`[{"model":"claude-opus-5-5","from":"2026-09-22"},{"model":"claude-opus-5","from":"2026-07-24"}]`),
			"fable": json.RawMessage(`[{"model":"claude-fable-5-1","from":"2026-09-01"},{"model":"claude-fable-5","from":"2026-06-09"},{"_known_fact":"x"}]`),
		},
	}
}

func TestAmbiguousAliasesDatedAndPinned(t *testing.T) {
	ix := NewAliasIndex(ambCatalog())
	obs := []Observation{
		{ID: "1", ModelRaw: "Opus", Source: ObsSource{Date: sp("2026-08-01")}},
		{ID: "2", ModelRaw: "opus", Source: ObsSource{Date: sp("2026-10-01T09:00:00Z")}},
		{ID: "3", ModelRaw: "fable", Harness: sp("claude-code"), Source: ObsSource{Date: sp("2026-07-01")}},
		{ID: "4", ModelRaw: "opus"}, // undated: never guess
		{ID: "5", ModelRaw: "opus", Source: ObsSource{Date: sp("2026-05-01")}},                        // older than every candidate
		{ID: "6", ModelRaw: "fable", Harness: sp("codex"), Source: ObsSource{Date: sp("2026-07-01")}}, // no pin: by date
	}
	normaliseObservations(obs, ix)
	want := []string{"claude-opus-5", "claude-opus-5-5", "claude-fable-5-1", "", "", "claude-fable-5"}
	for i, w := range want {
		got := ""
		if obs[i].Model != nil {
			got = *obs[i].Model
		}
		if got != w {
			t.Errorf("obs %s (%s): got %q, want %q", obs[i].ID, obs[i].ModelRaw, got, w)
		}
	}
}

func TestRelayedKind(t *testing.T) {
	own := Observation{ID: "own", Kind: "opinion", Model: sp("m"), Visibility: "team", Task: ObsTask{FocusTags: []string{"origin:own_experience"}}}
	news := Observation{ID: "news", Kind: "opinion", Model: sp("m"), Visibility: "team", Task: ObsTask{FocusTags: []string{"origin:relayed_news"}}}
	rb := Observation{ID: "rb", Kind: "benchmark", Model: sp("m"), Visibility: "team", Task: ObsTask{FocusTags: []string{"origin:relayed_benchmark"}}}
	plain := Observation{ID: "plain", Kind: "opinion", Model: sp("m"), Visibility: "team"}
	v := &validator{sel: selection{byID: map[string]Observation{"own": own, "news": news, "rb": rb, "plain": plain}}}
	cases := []struct {
		kind, ref string
		ok        bool
	}{
		{"team_note", "own", true}, {"team_note", "plain", true}, {"team_note", "news", false}, {"relayed", "news", true},
		{"relayed", "own", false}, {"benchmark", "rb", false}, {"relayed", "rb", true}, {"team_note", "rb", false},
	}
	for _, c := range cases {
		e := v.basisError(Basis{Kind: c.kind, Text: "t", Refs: []string{c.ref}})
		if (e == "") != c.ok {
			t.Errorf("%s with %s: ok=%v, err=%q", c.kind, c.ref, e == "", e)
		}
	}
	if !strings.HasPrefix(viewKind(news), "relayed opinion") || viewKind(plain) != "opinion" {
		t.Errorf("view kinds: %q / %q", viewKind(news), viewKind(plain))
	}
	// A relayed claim the ranker labels team_note is relabelled, and kept.
	v.offerings = map[string]Offering{"o": {ID: "o"}}
	out, _, rel := v.finalize(&rankReply{Candidates: []rankPickRaw{{Offering: "o", Why: "w", Basis: []Basis{{Kind: "team_note", Text: "t", Refs: []string{"news"}}}, Scores: map[string]int{"quality": 3}}}})
	if len(rel) != 1 || out.Rankings["quality"][0].Basis[0].Kind != "judgement" {
		t.Errorf("mislabelled relayed claim: rel=%v basis=%+v", rel, out.Rankings["quality"][0].Basis)
	}
}

// TestZZRealCounts reports mapping and relayed counts on the real
// observations (gated; for the handoff).
func TestZZRealCounts(t *testing.T) {
	if os.Getenv("ZZ_COUNTS") == "" {
		t.Skip()
	}
	cat, _, err := LoadCatalog(repoRoot(t) + "/data/picker")
	if err != nil {
		t.Fatal(err)
	}
	load := func() []Observation {
		o, _ := LoadObservations([]string{ObservationsDir()}, nil)
		return o
	}
	count := func(obs []Observation) (n, external, all int) {
		for _, o := range obs {
			all++
			if strings.HasPrefix(o.ID, "external:") {
				external++
			}
			if o.Model != nil {
				n++
			}
		}
		return
	}
	mapped := func(obs []Observation, pref string) int {
		k := 0
		for _, o := range obs {
			if strings.HasPrefix(o.ID, pref) && o.Model != nil {
				k++
			}
		}
		return k
	}
	before := load()
	ixNo := NewAliasIndex(cat)
	ixNo.ambiguous = map[string][]datedModel{}
	normaliseObservations(before, ixNo)
	after := load()
	normaliseObservations(after, NewAliasIndex(cat))
	b, _, all := count(before)
	a, nes, _ := count(after)
	rel := 0
	for _, o := range after {
		if Relayed(o) {
			rel++
		}
	}
	t.Logf("COUNTS all=%d mapped before=%d after=%d; external=%d mapped before=%d after=%d; relayed=%d", all, b, a, nes, mapped(before, "external:"), mapped(after, "external:"), rel)
}
