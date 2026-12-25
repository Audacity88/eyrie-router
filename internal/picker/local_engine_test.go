package picker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/config"
)

// picker: the demo picker gets local offerings from the inventory hook
// (Engine.Local), and the ranker sees where each runs, whether it's
// installed and healthy, and its speed, quant and fit. Fixtures only.

const localInventoryFixture = `[
 {"id":"local.coder:30b@mlx.mini","model":{"id":"coder-30b","name":"Coder 30B","maker":"m","aliases":["coder:30b"]},"harness":{"id":"mlx","name":"OpenAI-compatible server (local-route coding)","kind":"local-runtime"},"surface":"local",
  "access":{"api":false,"local":{"installed":true,"host":"mini","health":"healthy","served_quant":"mlx-8bit","speed":{"tok_s":41,"basis":"measured"},"fit":{"fit_level":"Perfect","memory_required_gb":32,"score_components":{"quality":80,"speed":70,"fit":90,"context":60}}}},
  "limits":{},"capabilities":["tools"],"privacy":"local","sources":[],"updated":"x"},
 {"id":"local.chatty:8b@ollama","model":{"id":"chatty-8b","name":"Chatty 8B","maker":"m","aliases":["chatty:8b"]},"harness":{"id":"ollama","name":"Ollama","kind":"local-runtime"},"surface":"local",
  "access":{"api":false,"local":{"installed":true,"host":"laptop","health":"healthy"}},
  "limits":{},"capabilities":[],"privacy":"local","sources":[],"updated":"x"},
 {"id":"local.sick:14b@mlx.mini","model":{"id":"sick-14b","name":"Sick 14B","maker":"m","aliases":["sick:14b"]},"harness":{"id":"mlx","name":"mlx","kind":"local-runtime"},"surface":"local",
  "access":{"api":false,"local":{"installed":true,"host":"mini","health":"unhealthy: connection refused"}},
  "limits":{},"capabilities":["tools"],"privacy":"local","sources":[],"updated":"x"},
 {"id":"local.cand-notools@mlx.laptop","model":{"id":"cand-notools","name":"Candidate NoTools","maker":"m"},"harness":{"id":"mlx","name":"mlx","kind":"local-runtime"},"surface":"local",
  "access":{"api":false,"local":{"installed":false,"host":"laptop","fit":{"fit_level":"Good"}}},
  "limits":{},"capabilities":[],"privacy":"local","sources":[],"updated":"x"}
]`

func localEngine(t *testing.T, taskType string, replies ...string) (*Engine, *fakeLLM, *[]string) {
	t.Helper()
	web := off("o@web", "opus", "web", nil, true)
	e, f := testEngine(t, []Offering{web}, nil, replies...)
	e.Classifier = fixedClassifier{taskType}
	var asked []string
	e.Local = func(_ context.Context, tt string, withCandidates bool) ([]byte, error) {
		asked = append(asked, tt)
		return []byte(localInventoryFixture), nil
	}
	return e, f, &asked
}

func rankPrompt(f *fakeLLM) string {
	for _, p := range f.prompts {
		if strings.Contains(p, "o@web") {
			return p
		}
	}
	return ""
}

func TestLocalOfferingsReachTheRanker(t *testing.T) {
	e, f, asked := localEngine(t, "coding.spec", reply(`{"offering":"local.coder:30b@mlx.mini","scores":{"quality":4,"price":5,"speed":4,"privacy":5},"why":"local coder","basis":[{"kind":"judgement","refs":[]}]}`, ""))
	resp, err := e.Recommend(context.Background(), Request{Task: "Refactor this Go package", Priority: "quality"})
	if err != nil {
		t.Fatal(err)
	}
	if len(*asked) != 1 || (*asked)[0] != "" {
		t.Fatalf("inventory asked %v; want one call with no task type (shared cache)", *asked)
	}
	p := rankPrompt(f)
	if p == "" {
		t.Fatal("no rank prompt")
	}
	for _, want := range []string{"local.coder:30b@mlx.mini", "local worker", "health=healthy", "served quant=mlx-8bit", "speed 41 tok/s", "fit=Perfect", "quality 80"} {
		if !strings.Contains(p, want) {
			t.Errorf("rank prompt lacks %q", want)
		}
	}
	// Coding needs tools: the tool-less candidate is dropped before ranking.
	if strings.Contains(p, "local.cand-notools") {
		t.Error("tool-less not-installed candidate reached the ranker for a coding task")
	}
	_ = resp
}

func TestLocalCandidatesForChatKeepToolless(t *testing.T) {
	e, f, _ := localEngine(t, "chat.general", reply(`{"offering":"local.chatty:8b@ollama","scores":{"quality":3,"price":5,"speed":4,"privacy":5},"why":"chat","basis":[{"kind":"judgement","refs":[]}]}`, ""))
	if _, err := e.Recommend(context.Background(), Request{Task: "Chat about weekend plans", Priority: "price"}); err != nil {
		t.Fatal(err)
	}
	p := rankPrompt(f)
	if !strings.Contains(p, "local.cand-notools") || !strings.Contains(p, "local.chatty:8b@ollama") {
		t.Errorf("chat task should see tool-less local offers:\n%s", p)
	}
}

func TestUnhealthyLocalRouteIsNotReady(t *testing.T) {
	e, _, _ := localEngine(t, "coding.spec", reply(`{"offering":"local.sick:14b@mlx.mini","scores":{"quality":4,"price":5,"speed":4,"privacy":5},"why":"x","basis":[{"kind":"judgement","refs":[]}]}`, ""))
	resp, err := e.Recommend(context.Background(), Request{Task: "Refactor this Go package", Priority: "quality"})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, picks := range resp.Rankings {
		for _, p := range picks {
			if p.Offering == "local.sick:14b@mlx.mini" {
				found = true
				if p.Status != "unavailable" {
					t.Fatalf("unhealthy route status %q, want unavailable", p.Status)
				}
			}
		}
	}
	if !found {
		t.Fatal("the unhealthy offering never appeared in the response, so its status went unchecked")
	}
}

func TestLocalInventoryDownKeepsCloudPicks(t *testing.T) {
	e, _, _ := localEngine(t, "coding.spec", reply(`{"offering":"o@web","scores":{"quality":5,"price":2,"speed":3,"privacy":2},"why":"cloud","basis":[{"kind":"judgement","refs":[]}]}`, ""))
	e.Local = func(context.Context, string, bool) ([]byte, error) { return nil, context.DeadlineExceeded }
	resp, err := e.Recommend(context.Background(), Request{Task: "Refactor this Go package", Priority: "quality"})
	if err != nil {
		t.Fatalf("inventory down should not fail the request: %v", err)
	}
	if len(resp.Rankings["quality"]) == 0 {
		t.Fatal("no picks with the inventory down")
	}
}

// EYRIE_PICKER_MODEL still overrides the ranker model. The key is a dummy
// from the environment (the vault checks env first) and nothing is called.
// The vault is built directly and never persists, so no real
// ~/.eyrie/keys.json is read or written.
func TestPickerModelOverride(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENROUTER_API_KEY", "test-not-a-key")
	t.Setenv("EYRIE_COMMANDER_PROVIDER", "openrouter")
	t.Setenv("EYRIE_PICKER_MODEL", "")
	vault, err := config.NewKeyVault() // HOME is a temp dir: empty vault
	if err != nil {
		t.Fatal(err)
	}
	def, err := NewRanker(vault)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("EYRIE_PICKER_MODEL", "example/override-model")
	ovr, err := NewRanker(vault)
	if err != nil {
		t.Fatal(err)
	}
	if ovr.ModelName() != "example/override-model" || def.ModelName() == ovr.ModelName() {
		t.Fatalf("override not applied: default %q, override %q", def.ModelName(), ovr.ModelName())
	}
}

// candidate builds a not-installed laptop suggestion with an llmfit score.
func candidate(id string, score int, tools bool) string {
	caps := `[]`
	if tools {
		caps = `["tools"]`
	}
	return `{"id":"` + id + `","model":{"id":"` + id + `","name":"` + id + `","maker":"m"},"harness":{"id":"mlx","name":"mlx","kind":"local-runtime"},"surface":"local",
  "access":{"api":false,"local":{"installed":false,"host":"laptop","fit":{"fit_level":"Good","score":` + strconv.Itoa(score) + `}}},
  "limits":{},"capabilities":` + caps + `,"privacy":"local","sources":[],"updated":"x"}`
}

const installedChatty = `{"id":"local.chatty:8b@ollama","model":{"id":"chatty-8b","name":"Chatty 8B","maker":"m"},"harness":{"id":"ollama","name":"Ollama","kind":"local-runtime"},"surface":"local",
  "access":{"api":false,"local":{"installed":true,"host":"laptop","health":"healthy"}},"limits":{},"capabilities":[],"privacy":"local","sources":[],"updated":"x"}`

// picker review (Codex #364): the per-host cap must not be spent on
// candidates the task filter later drops. Three higher-scoring tool-less
// suggestions used to fill the laptop's quota, so the tool-capable one was
// gone before the coding filter ran.
func TestCodingCandidateSurvivesToollessOverCap(t *testing.T) {
	e, f, _ := localEngine(t, "coding.spec", reply(`{"offering":"o@web","scores":{"quality":5,"price":2,"speed":3,"privacy":2},"why":"cloud","basis":[{"kind":"judgement","refs":[]}]}`, ""))
	inv := "[" + strings.Join([]string{installedChatty,
		candidate("local.notools-a@mlx.laptop", 90, false),
		candidate("local.notools-b@mlx.laptop", 80, false),
		candidate("local.notools-c@mlx.laptop", 70, false),
		candidate("local.coder-d@mlx.laptop", 10, true)}, ",") + "]"
	e.Local = func(context.Context, string, bool) ([]byte, error) { return []byte(inv), nil }
	if _, err := e.Recommend(context.Background(), Request{Task: "Refactor this Go package", Priority: "quality"}); err != nil {
		t.Fatal(err)
	}
	p := rankPrompt(f)
	if p == "" {
		t.Fatal("no rank prompt")
	}
	if !strings.Contains(p, "local.coder-d@mlx.laptop") {
		t.Error("tool-capable candidate was capped out by tool-less ones before the coding filter")
	}
	if strings.Contains(p, "local.notools-") {
		t.Error("tool-less candidate reached the ranker for a coding task")
	}
}

// The cap itself still holds after filtering: four eligible suggestions on
// one host, best three by score reach the ranker; installed models are not
// counted.
func TestLocalCandidateCapStillApplies(t *testing.T) {
	e, f, _ := localEngine(t, "coding.spec", reply(`{"offering":"o@web","scores":{"quality":5,"price":2,"speed":3,"privacy":2},"why":"cloud","basis":[{"kind":"judgement","refs":[]}]}`, ""))
	inv := "[" + strings.Join([]string{installedChatty,
		candidate("local.tool-a@mlx.laptop", 40, true),
		candidate("local.tool-b@mlx.laptop", 90, true),
		candidate("local.tool-c@mlx.laptop", 10, true),
		candidate("local.tool-d@mlx.laptop", 70, true)}, ",") + "]"
	e.Local = func(context.Context, string, bool) ([]byte, error) { return []byte(inv), nil }
	if _, err := e.Recommend(context.Background(), Request{Task: "Refactor this Go package", Priority: "quality"}); err != nil {
		t.Fatal(err)
	}
	p := rankPrompt(f)
	for _, want := range []string{"local.tool-a@", "local.tool-b@", "local.tool-d@", "local.chatty:8b@ollama"} {
		if !strings.Contains(p, want) {
			t.Errorf("rank prompt lacks %q", want)
		}
	}
	if strings.Contains(p, "local.tool-c@") {
		t.Error("lowest-scoring fourth candidate on one host was not capped")
	}
}

// picker review (Codex #387): request filters (here Request.Models) must
// also run before the cap. Four tool-capable laptop suggestions scored
// 90/70/40/10; the request allows only the score-10 one plus cloud opus.
// The three excluded ones used to fill the quota, so the allowed local
// model never reached the ranker. Checked through Recommend and Preview.
func selectedOverCapInventory() string {
	return "[" + strings.Join([]string{installedChatty,
		candidate("local.tool-90@mlx.laptop", 90, true),
		candidate("local.tool-70@mlx.laptop", 70, true),
		candidate("local.tool-40@mlx.laptop", 40, true),
		candidate("local.tool-10@mlx.laptop", 10, true)}, ",") + "]"
}

func TestSelectedLocalModelSurvivesOverCapRecommend(t *testing.T) {
	e, f, _ := localEngine(t, "coding.spec", reply(`{"offering":"o@web","scores":{"quality":5,"price":2,"speed":3,"privacy":2},"why":"cloud","basis":[{"kind":"judgement","refs":[]}]}`, ""))
	inv := selectedOverCapInventory()
	e.Local = func(context.Context, string, bool) ([]byte, error) { return []byte(inv), nil }
	resp, err := e.Recommend(context.Background(), Request{Task: "Refactor this Go package", Priority: "quality", Models: []string{"local.tool-10@mlx.laptop", "opus"}})
	if err != nil {
		t.Fatal(err)
	}
	p := rankPrompt(f)
	if p == "" {
		t.Fatal("no rank prompt")
	}
	if !strings.Contains(p, "local.tool-10@mlx.laptop") {
		t.Error("the one allowed local model was capped out by excluded suggestions")
	}
	for _, x := range []string{"local.tool-90@", "local.tool-70@", "local.tool-40@"} {
		if strings.Contains(p, x) {
			t.Errorf("%s was excluded by the request but reached the ranker", x)
		}
	}
	if resp.Meta.Candidates != 2 {
		t.Errorf("candidates %d, want 2 (opus and the allowed local model)", resp.Meta.Candidates)
	}
}

func TestSelectedLocalModelSurvivesOverCapPreview(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Questions map[string]any `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		ans := map[string]any{}
		for k := range body.Questions {
			ans[k] = map[string]any{"type": "score", "score": 3.0}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": defaultFastScorerModel, "answers": ans})
	}))
	defer srv.Close()
	e, _, _ := localEngine(t, "coding.spec")
	e.FastScorer = &FastScorerClient{URL: srv.URL, Key: "k", client: srv.Client()}
	inv := selectedOverCapInventory()
	e.Local = func(context.Context, string, bool) ([]byte, error) { return []byte(inv), nil }
	resp, err := e.Preview(context.Background(), Request{Task: "Refactor this Go package", Priority: "quality", Models: []string{"local.tool-10@mlx.laptop", "opus"}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Meta.Candidates != 2 {
		t.Errorf("preview candidates %d, want 2 (opus and the allowed local model)", resp.Meta.Candidates)
	}
	found := false
	for _, picks := range resp.Rankings {
		for _, pk := range picks {
			found = found || pk.Offering == "local.tool-10@mlx.laptop"
		}
	}
	if !found {
		t.Error("preview never ranked the one allowed local model")
	}
}

// Preview applies the cap too: four eligible laptop suggestions, best three
// plus the installed model and cloud opus are candidates.
func TestLocalCandidateCapStillAppliesPreview(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Questions map[string]any `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		ans := map[string]any{}
		for k := range body.Questions {
			ans[k] = map[string]any{"type": "score", "score": 3.0}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": defaultFastScorerModel, "answers": ans})
	}))
	defer srv.Close()
	e, _, _ := localEngine(t, "coding.spec")
	e.FastScorer = &FastScorerClient{URL: srv.URL, Key: "k", client: srv.Client()}
	inv := selectedOverCapInventory()
	e.Local = func(context.Context, string, bool) ([]byte, error) { return []byte(inv), nil }
	resp, err := e.Preview(context.Background(), Request{Task: "Refactor this Go package", Priority: "quality"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Meta.Candidates != 5 {
		t.Errorf("preview candidates %d, want 5 (opus, installed chatty, best three suggestions)", resp.Meta.Candidates)
	}
	for _, picks := range resp.Rankings {
		for _, pk := range picks {
			if pk.Offering == "local.tool-10@mlx.laptop" {
				t.Error("preview ranked the lowest-scoring fourth suggestion; cap not applied")
			}
		}
	}
}
