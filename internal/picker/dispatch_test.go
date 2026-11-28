package picker

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
)

// Every EyrieAdapters entry must name an adapter that exists in
// internal/adapter; this fails to compile or fails here if one is added
// without its implementation.
var adapterImpl = map[string]any{
	"codex":        adapter.NewCodexAdapter,
	"zeroclaw-acp": adapter.NewZeroClawAdapter,
}

func TestEyrieAdaptersHaveImplementations(t *testing.T) {
	for h, a := range EyrieAdapters {
		if adapterImpl[a] == nil {
			t.Errorf("harness %s claims adapter %q, which has no implementation in internal/adapter", h, a)
		}
	}
}

func TestNormaliseDispatch(t *testing.T) {
	mk := func(harness, surface string, d *Dispatch) Offering {
		return Offering{ID: "x", Model: Model{ID: "m"}, Harness: Harness{ID: harness, Name: harness}, Surface: surface, Dispatch: d}
	}
	cases := []struct {
		name      string
		o         Offering
		mode      string
		adapter   string
		corrected bool
	}{
		{"missing defaults to manual", mk("claude-code", "cli", nil), DispatchManual, "", false},
		{"codex eyrie stands", mk("codex-cli", "cli", &Dispatch{Mode: "eyrie", Adapter: "codex"}), DispatchEyrie, "codex", false},
		{"zeroclaw eyrie stands", mk("zeroclaw", "cli", &Dispatch{Mode: "eyrie", Adapter: "zeroclaw-acp"}), DispatchEyrie, "zeroclaw-acp", false},
		{"eyrie without adapter for harness", mk("cursor", "desktop", &Dispatch{Mode: "eyrie", Adapter: "cursor"}), DispatchManual, "", true},
		{"eyrie with wrong adapter", mk("codex-cli", "cli", &Dispatch{Mode: "eyrie", Adapter: "zeroclaw-acp"}), DispatchManual, "", true},
		{"eyrie with no adapter named", mk("codex-cli", "cli", &Dispatch{Mode: "eyrie"}), DispatchManual, "", true},
		{"handoff off the web", mk("claude-desktop", "desktop", &Dispatch{Mode: "handoff"}), DispatchManual, "", true},
		{"handoff on the web", mk("claude-web", "web", &Dispatch{Mode: "handoff", Adapter: "codex"}), DispatchHandoff, "", false},
		{"unknown mode", mk("codex-cli", "cli", &Dispatch{Mode: "run"}), DispatchManual, "", true},
	}
	for _, c := range cases {
		o := c.o
		why := normaliseDispatch(&o)
		if o.Dispatch == nil || o.Dispatch.Mode != c.mode || o.Dispatch.Adapter != c.adapter || (why != "") != c.corrected {
			t.Errorf("%s: got %+v corrected=%q; want mode %s adapter %q corrected=%v", c.name, o.Dispatch, why, c.mode, c.adapter, c.corrected)
		}
	}
	// The input's Dispatch is not mutated through the pointer.
	shared := &Dispatch{Mode: "eyrie", Adapter: "cursor"}
	o := mk("cursor", "desktop", shared)
	normaliseDispatch(&o)
	if shared.Mode != "eyrie" {
		t.Error("normaliseDispatch mutated the caller's Dispatch")
	}
}

func TestCatalogDispatchAndNewHarnesses(t *testing.T) {
	cat, _, err := LoadCatalog(filepath.Join(repoRoot(t), "data", "picker"))
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]Offering{}
	for _, o := range cat.Offerings {
		if o.Dispatch == nil {
			t.Fatalf("%s has no dispatch after loading", o.ID)
		}
		if o.Dispatch.Mode == DispatchEyrie && EyrieAdapters[o.Harness.ID] != o.Dispatch.Adapter {
			t.Errorf("%s claims eyrie via %q", o.ID, o.Dispatch.Adapter)
		}
		if o.Harness.ID == "codex-cli" && o.Dispatch.Mode != DispatchEyrie {
			t.Errorf("%s is Codex CLI but dispatch is %s", o.ID, o.Dispatch.Mode)
		}
		by[o.ID] = o
	}
	// Row 1 (Grok 4.7 in Grok Build): no adapter, so manual. Row 3 (Opus
	// 5.5 on claude.ai): a web handoff.
	for id, want := range map[string]string{
		"xai.grok-4-7@grok-build":              DispatchManual,
		"anthropic.claude-opus-5-5@claude-web": DispatchHandoff,
		"anthropic.claude-opus-5-5@zeroclaw":   DispatchEyrie,
		"xai.grok-4-7@cursor":                  DispatchManual,
		"xai.grok-4-7-fast@cursor":             DispatchManual,
	} {
		o, ok := by[id]
		if !ok {
			t.Errorf("catalog lacks %s", id)
			continue
		}
		if o.Dispatch.Mode != want {
			t.Errorf("%s dispatch %s, want %s", id, o.Dispatch.Mode, want)
		}
		if len(o.Sources) == 0 {
			t.Errorf("%s has no sources", id)
		}
		for _, s := range o.Sources {
			if !strings.HasPrefix(s.URL, "https://") || s.Retrieved == "" || s.Claim == "" {
				t.Errorf("%s source incomplete: %+v", id, s)
			}
		}
	}
	// Cursor carries no invented prices: cursor.com could not be fetched.
	for _, id := range []string{"xai.grok-4-7@cursor", "xai.grok-4-7-fast@cursor"} {
		p := by[id].Access.Price
		if p != nil && (p.InputUSDPerMTok != nil || p.OutputUSDPerMTok != nil || p.PlanUSDMonth != nil) {
			t.Errorf("%s has a price the sources do not give: %+v", id, p)
		}
	}
}

// The response's offerings carry dispatch, so the card can show the badge,
// including after the team-audience projection.
func TestRecommendResponseCarriesDispatch(t *testing.T) {
	cx := off("o@codex", "gpt", "cli", nil, true)
	cx.Harness = Harness{ID: "codex-cli", Name: "Codex CLI", Kind: "cli"}
	cx.Dispatch = &Dispatch{Mode: "eyrie", Adapter: "codex"}
	fake := off("o@fake", "fk", "cli", nil, true)
	fake.Harness = Harness{ID: "cursor", Name: "Cursor", Kind: "desktop"}
	fake.Dispatch = &Dispatch{Mode: "eyrie", Adapter: "cursor"}
	e, _ := testEngine(t, []Offering{cx, fake}, nil, reply(
		`{"offering":"o@codex","why":"a","basis":[{"kind":"judgement","refs":[]}],`+scores+`},`+
			`{"offering":"o@fake","why":"b","basis":[{"kind":"judgement","refs":[]}],`+scores+`}`, ""))
	for _, aud := range []string{"", "team"} {
		resp, err := e.Recommend(context.Background(), Request{Task: "Fix the failing test", Priority: "quality", Audience: aud})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(resp.Offerings)
		var got map[string]struct {
			Dispatch *Dispatch `json:"dispatch"`
		}
		_ = json.Unmarshal(b, &got)
		if d := got["o@codex"].Dispatch; d == nil || d.Mode != "eyrie" || d.Adapter != "codex" {
			t.Errorf("audience %q: codex dispatch %+v", aud, d)
		}
		if d := got["o@fake"].Dispatch; d == nil || d.Mode != "manual" {
			t.Errorf("audience %q: an unimplemented adapter reached the response as %+v", aud, d)
		}
	}
}
