package picker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ---- fakes -------------------------------------------------------------

type fakeLLM struct {
	replies []string
	prompts []string
}

func (f *fakeLLM) ModelName() string { return "fake" }
func (f *fakeLLM) Complete(_ context.Context, _, user string, _ int) (string, CallStat, error) {
	f.prompts = append(f.prompts, user)
	r := f.replies[0]
	if len(f.replies) > 1 {
		f.replies = f.replies[1:]
	}
	c := 0.001
	return r, CallStat{Model: "fake", InputTokens: 10, OutputTokens: 5, CostUSD: &c}, nil
}

type fixedClassifier []string

func (f fixedClassifier) Name() string { return "fixed" }
func (f fixedClassifier) Classify(context.Context, string) ([]string, CallStat, error) {
	return f, CallStat{Purpose: "classify"}, nil
}

func sp(s string) *string { return &s }

func off(id, model, surface string, plans []string, api bool) Offering {
	o := Offering{ID: id, Model: Model{ID: model, Name: model, Maker: "m"}, Harness: Harness{ID: "h", Name: "h", Kind: "web"},
		Surface: surface, Access: Access{Plans: plans, API: api}, Privacy: "cloud", Capabilities: []string{"tools"}}
	if surface == "local" {
		o.Privacy = "local"
		o.Access.Local = map[string]any{"installed": true}
	}
	return o
}

func obs(id, model, typ, outcome, vis, note string) Observation {
	return Observation{ID: id, Kind: "opinion", Model: sp(model), ModelRaw: model,
		Task: ObsTask{Summary: "s", Types: []string{typ}}, Outcome: outcome, OutcomeBasis: "explicit", Note: note,
		Source: ObsSource{System: "manual", Ref: id}, Visibility: vis,
		Extracted: ObsExtract{By: "t", At: "2026-10-07", Confidence: 0.8}}
}

// testEngine writes a catalog and observations to temp dirs and returns
// an engine with a fake ranker.
func testEngine(t *testing.T, offs []Offering, observations []Observation, replies ...string) (*Engine, *fakeLLM) {
	t.Helper()
	data := t.TempDir()
	obsDir := t.TempDir()
	b, _ := json.Marshal(Catalog{Updated: "2026-10-07", Offerings: offs})
	if err := os.WriteFile(filepath.Join(data, "catalog.stub.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, o := range observations {
		l, _ := json.Marshal(o)
		lines = append(lines, string(l))
	}
	if err := os.WriteFile(filepath.Join(obsDir, "test.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := &fakeLLM{replies: replies}
	return &Engine{DataDir: data, ObsDirs: []string{obsDir}, Ranker: f, Classifier: fixedClassifier{"coding.spec"}}, f
}

func reply(cands string, conflicts string) string {
	return `{"read_as_summary":"Coding from a spec.","candidates":[` + cands + `],"conflicts":[` + conflicts + `]}`
}

const scores = `"scores":{"quality":5,"price":3,"speed":4,"privacy":2}`

// ---- filters -----------------------------------------------------------

func TestFilterSurfacePlansModels(t *testing.T) {
	offs := []Offering{
		off("a@web", "a", "web", []string{"Claude Pro"}, false),
		off("a@cli", "a", "cli", []string{"Claude Pro"}, true),
		off("g@cli", "g", "cli", nil, true),
		off("q@local", "q", "local", nil, false),
		off("f@web", "f", "web", nil, false),
	}
	ids := func(xs []Offering) string {
		var s []string
		for _, x := range xs {
			s = append(s, x.ID)
		}
		return strings.Join(s, ",")
	}
	keep, out := Filter(offs, Request{Surfaces: []string{"cli", "local"}})
	if got := ids(keep); got != "a@cli,g@cli,q@local" {
		t.Errorf("surface filter kept %s", got)
	}
	if len(out) != 2 || !strings.Contains(out[0].Reason, "surfaces") {
		t.Errorf("surface ruled_out = %+v", out)
	}
	keep, out = Filter(offs, Request{OnlyPlans: []string{"ChatGPT Plus"}})
	if got := ids(keep); got != "q@local,f@web" {
		t.Errorf("plan filter kept %s (free and local must pass)", got)
	}
	if len(out) != 3 {
		t.Errorf("plan filter ruled out %d, want 3", len(out))
	}
	keep, _ = Filter(offs, Request{OnlyPlans: []string{"Claude Pro", PlanAPI}})
	if got := ids(keep); got != "a@web,a@cli,g@cli,q@local,f@web" {
		t.Errorf("plan+API filter kept %s", got)
	}
	keep, out = Filter(offs, Request{Models: []string{"g"}})
	if got := ids(keep); got != "g@cli" || len(out) != 4 {
		t.Errorf("model filter kept %s, out %d", got, len(out))
	}
	if s := Status(offs[0], Request{}); s != "needs_plan" {
		t.Errorf("status without plans = %s", s)
	}
	if s := Status(offs[0], Request{OnlyPlans: []string{"Claude Pro"}}); s != "ready" {
		t.Errorf("status with plan = %s", s)
	}
	if s := Status(offs[2], Request{}); s != "needs_setup" {
		t.Errorf("status api = %s", s)
	}
	if s := Status(offs[3], Request{}); s != "ready" {
		t.Errorf("status local installed = %s", s)
	}
}

// ---- validation and retry ---------------------------------------------

func TestRefValidationRetryThenDrop(t *testing.T) {
	offs := []Offering{off("g@cli", "g", "cli", nil, true), off("o@cli", "o", "cli", nil, true)}
	ob := []Observation{obs("n:1", "g", "coding.spec", "success", "team", "Grok follows specs.")}
	bad := reply(
		`{"offering":"g@cli","why":"w","basis":[{"kind":"team_note","text":"t","refs":["n:999"]}],"watch_out":null,`+scores+`},`+
			`{"offering":"nope@x","why":"w","basis":[{"kind":"judgement","text":"t","refs":[]}],"watch_out":null,`+scores+`},`+
			`{"offering":"o@cli","why":"w","basis":[{"kind":"judgement","text":"t","refs":[]}],"watch_out":null,`+scores+`}`, ``)
	good := reply(
		`{"offering":"g@cli","why":"w","basis":[{"kind":"team_note","text":"t","refs":["n:1"]}],"watch_out":null,`+scores+`}`, ``)

	// Retry fixes it.
	e, f := testEngine(t, offs, ob, bad, good)
	resp, err := e.Recommend(context.Background(), Request{Task: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.prompts) != 2 || !strings.Contains(f.prompts[1], `ref "n:999" does not exist`) || !strings.Contains(f.prompts[1], `"nope@x" is not in the list`) {
		t.Fatalf("retry prompt missing errors; prompts=%d", len(f.prompts))
	}
	q := resp.Rankings["quality"]
	if len(q) != 1 || q[0].Offering != "g@cli" || q[0].Basis[0].Refs[0] != "n:1" {
		t.Errorf("after retry quality = %+v", q)
	}

	// Retry still bad: the unknown offering is dropped, the bad-ref claim
	// is kept as a judgement.
	e, f = testEngine(t, offs, ob, bad, bad)
	resp, err = e.Recommend(context.Background(), Request{Task: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.prompts) != 2 {
		t.Fatalf("want exactly one retry, got %d calls", len(f.prompts))
	}
	q = resp.Rankings["quality"]
	if len(q) != 2 || q[0].Offering != "g@cli" || q[1].Offering != "o@cli" {
		t.Fatalf("after failed retry quality = %+v", q)
	}
	if b := q[0].Basis[0]; b.Kind != "judgement" || len(b.Refs) != 0 {
		t.Errorf("bad-ref team_note not relabelled: %+v", b)
	}
	if len(resp.Meta.Dropped) != 1 || len(resp.Meta.Relabelled) != 1 {
		t.Errorf("dropped = %v, relabelled = %v", resp.Meta.Dropped, resp.Meta.Relabelled)
	}
}

func TestBasisKindMustMatchRef(t *testing.T) {
	offs := []Offering{off("g@cli", "g", "cli", nil, true)}
	ob := []Observation{obs("n:1", "g", "coding.spec", "success", "team", "note")}
	// team note with no refs is not allowed; own_data citing a team note is not allowed.
	r := reply(`{"offering":"g@cli","why":"w","basis":[{"kind":"team_note","text":"t","refs":[]}],"watch_out":null,`+scores+`}`, ``)
	r2 := reply(`{"offering":"g@cli","why":"w","basis":[{"kind":"own_data","text":"t","refs":["n:1"]}],"watch_out":null,`+scores+`}`, ``)
	e, _ := testEngine(t, offs, ob, r, r2)
	resp, err := e.Recommend(context.Background(), Request{Task: "x"})
	if err != nil {
		t.Fatal(err)
	}
	q := resp.Rankings["quality"]
	if len(q) != 1 || q[0].Basis[0].Kind != "judgement" || len(q[0].Basis[0].Refs) != 0 {
		t.Errorf("mislabelled claim not relabelled as judgement: %+v", q)
	}
}

// ---- audience ----------------------------------------------------------

func TestAudienceQuotingRule(t *testing.T) {
	offs := []Offering{off("g@cli", "g", "cli", nil, true)}
	secret := "SECRET private session text"
	ob := []Observation{
		obs("p:1", "g", "coding.spec", "success", "private", secret),
		obs("p:2", "g", "coding.spec", "failure", "private", secret),
		obs("t:1", "g", "coding.spec", "success", "team", "team text"),
	}
	r := reply(`{"offering":"g@cli","why":"w","basis":[{"kind":"own_data","text":"2 private sessions","refs":["agg:private:g:coding.spec"]}],"watch_out":null,`+scores+`}`, ``)

	e, f := testEngine(t, offs, ob, r)
	resp, err := e.Recommend(context.Background(), Request{Task: "x", Audience: "team"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.prompts[0], secret) || strings.Contains(f.prompts[0], "[p:1]") {
		t.Error("team audience: private text or id reached the ranker prompt")
	}
	if !strings.Contains(f.prompts[0], "agg:private:g:coding.spec") || !strings.Contains(f.prompts[0], "team text") {
		t.Error("team audience: aggregate or team note missing from prompt")
	}
	if len(resp.Rankings["quality"]) != 1 {
		t.Errorf("aggregate-backed own_data pick dropped: %v", resp.Meta.Dropped)
	}
	foundMixed := false
	for _, c := range resp.Conflicts {
		if strings.Contains(c.Text, "Mixed results in your own use") && c.Refs[0] == "agg:private:g:coding.spec" {
			foundMixed = true
		}
	}
	if !foundMixed {
		t.Errorf("private mixed outcomes not surfaced as a conflict: %+v", resp.Conflicts)
	}

	// A pick citing a private id directly under team audience is rejected.
	bad := reply(`{"offering":"g@cli","why":"w","basis":[{"kind":"own_data","text":"t","refs":["p:1"]}],"watch_out":null,`+scores+`}`, ``)
	e, _ = testEngine(t, offs, ob, bad, bad)
	resp, _ = e.Recommend(context.Background(), Request{Task: "x", Audience: "team"})
	if q := resp.Rankings["quality"]; len(q) != 1 || q[0].Basis[0].Kind != "judgement" || len(q[0].Basis[0].Refs) != 0 {
		t.Errorf("team audience: claim citing a private observation id not relabelled: %+v", q)
	}

	// Operator sees private text.
	e, f = testEngine(t, offs, ob, r)
	if _, err := e.Recommend(context.Background(), Request{Task: "x", Audience: "operator"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.prompts[0], secret) {
		t.Error("operator audience: private text should be quotable")
	}
}

// ---- observations ------------------------------------------------------

func TestBadObservationLinesSkipped(t *testing.T) {
	dir := t.TempDir()
	good, _ := json.Marshal(obs("n:1", "g", "coding.spec", "success", "team", "ok"))
	badType := strings.Replace(string(good), `"coding.spec"`, `"coding.vibes"`, 1)
	badVis := strings.Replace(string(good), `"team"`, `"everyone"`, 1)
	extra := strings.Replace(string(good), `{"id"`, `{"surprise":1,"id"`, 1)
	content := strings.Join([]string{string(good), "not json", badType, badVis, extra, string(good), ""}, "\n")
	if err := os.WriteFile(filepath.Join(dir, "a.jsonl"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	// A file of 60 non-observation lines is abandoned after notObservationsAfter.
	var junk []string
	for i := 0; i < 60; i++ {
		junk = append(junk, `{"source":"claude-code","id":"x"}`)
	}
	if err := os.WriteFile(filepath.Join(dir, "b-index.jsonl"), []byte(strings.Join(junk, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	got, skipped := LoadObservations([]string{dir, filepath.Join(dir, "missing")}, nil)
	var bSkipped int
	for _, s := range skipped {
		if strings.HasPrefix(s, "b-index.jsonl:") {
			bSkipped++
		}
	}
	if bSkipped != notObservationsAfter {
		t.Errorf("index file: %d lines rejected, want reading to stop at %d", bSkipped, notObservationsAfter)
	}
	skipped = skipped[:len(skipped)-bSkipped]
	if len(got) != 1 {
		t.Errorf("loaded %d, want 1", len(got))
	}
	if len(skipped) != 5 {
		t.Errorf("skipped %d, want 5 (bad json, bad type, bad visibility, unknown field, duplicate): %v", len(skipped), skipped)
	}
}

func TestSeedFilesValid(t *testing.T) {
	root := repoRoot(t)
	got, skipped := LoadObservations(nil, []string{filepath.Join(root, "data", "picker", "observations.seed.jsonl")})
	if len(skipped) > 0 || len(got) < 10 {
		t.Errorf("seed: %d loaded, skipped %v", len(got), skipped)
	}
	cat, _, err := LoadCatalog(filepath.Join(root, "data", "picker"))
	if err != nil || len(cat.Offerings) < 10 {
		t.Fatalf("catalog: %v", err)
	}
	ids := map[string]bool{}
	for _, o := range cat.Offerings {
		ids[o.Model.ID] = true
	}
	for _, o := range got {
		if o.Model != nil && !ids[*o.Model] {
			t.Errorf("seed observation %s names model %s not in the catalog", o.ID, *o.Model)
		}
	}
}

// ---- conflicts ---------------------------------------------------------

func TestConflictPassthrough(t *testing.T) {
	offs := []Offering{off("s@desk", "sol", "desktop", nil, true), off("a@desk", "astra", "desktop", nil, true)}
	ob := []Observation{
		obs("c:1", "sol", "coding.spec", "success", "team", "Sol is best"),
		obs("c:2", "astra", "coding.spec", "success", "team", "Astra is amazing"),
		obs("c:3", "astra", "coding.spec", "failure", "team", "Astra rewrote my constraints"),
		obs("c:4", "sol", "other", "success", "team", "Sol for everything"),
	}
	r := reply(`{"offering":"s@desk","why":"w","basis":[{"kind":"team_note","text":"t","refs":["c:1"]}],"watch_out":null,`+scores+`}`,
		`{"text":"a teammate named Sol, then Astra.","refs":["c:1","c:2"]},{"text":"made up","refs":["zzz"]},`+
			`{"text":"Opus is a daily driver but Sol is best here.","refs":["c:1","c:4"]},{"text":"one-sided","refs":["c:3"]}`)
	e, _ := testEngine(t, offs, ob, r, r)
	resp, err := e.Recommend(context.Background(), Request{Task: "x"})
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, c := range resp.Conflicts {
		texts = append(texts, c.Text)
	}
	all := strings.Join(texts, " | ")
	if !strings.Contains(all, "a teammate named Sol, then Astra.") {
		t.Errorf("ranker conflict not passed through: %s", all)
	}
	if !strings.Contains(all, "Mixed evidence for astra on coding.spec") {
		t.Errorf("code-found outcome conflict missing: %s", all)
	}
	if strings.Contains(all, "made up") {
		t.Errorf("conflict with no valid refs kept: %s", all)
	}
	// Same model, same type, private successes vs a team failure: a real conflict.
	v := &validator{sel: selection{byID: map[string]Observation{"c:3": ob[2]}, aggIDs: map[string]bool{"agg:private:astra:coding.spec": true},
		aggCounts: map[string][3]int{"agg:private:astra:coding.spec": {4, 0, 0}}}}
	if !v.realConflict([]string{"agg:private:astra:coding.spec", "c:3"}) {
		t.Error("private successes vs a team failure on one model and type should be a conflict")
	}
	if strings.Contains(all, "daily driver") || strings.Contains(all, "one-sided") {
		t.Errorf("non-conflict kept (different task types / one side only): %s", all)
	}
}

// ---- request validation --------------------------------------------------

func TestValidateRequest(t *testing.T) {
	cases := []struct {
		r   Request
		bad bool
	}{
		{Request{Task: "x"}, false},
		{Request{}, true},
		{Request{Task: "x", Priority: "vibes"}, true},
		{Request{Task: "x", Audience: "world"}, true},
		{Request{Task: "x", Surfaces: []string{"phone"}}, true},
		{Request{Task: "x", Models: []string{}}, true},
		{Request{FullPrompt: sp("do the thing")}, false},
	}
	for i, c := range cases {
		err := ValidateRequest(&c.r)
		if (err != nil) != c.bad {
			t.Errorf("case %d: err=%v want bad=%v", i, err, c.bad)
		}
	}
	r := Request{Task: "x"}
	_ = ValidateRequest(&r)
	if r.Priority != "balanced" || r.Audience != "team" {
		t.Errorf("defaults not applied: %+v", r)
	}
}

func TestTypesFromDistribution(t *testing.T) {
	got := typesFromDistribution("research.long", map[string]float64{"research.long": 0.5, "writing.long": 0.3, "other": 0.1, "data.extraction": 0.25})
	if strings.Join(got, ",") != "research.long,writing.long,data.extraction" {
		t.Errorf("got %v", got)
	}
}

func TestRankPromptRenders(t *testing.T) {
	sel := selection{views: []obsView{{ID: "n:1", Model: "G", Kind: "opinion", Types: []string{"coding.spec"}, Outcome: "success", OutcomeBasis: "explicit", Who: "P", Summary: "s", Note: "n", Confidence: 0.9}}}
	out, err := render("rank.tmpl", promptData(Request{Task: "build it", Priority: "quality"}, []string{"coding.spec"}, []Offering{off("g@cli", "g", "cli", nil, true)}, sel))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"build it", "id: g@cli", "[n:1]", "coding.spec", `"candidates"`} {
		if !strings.Contains(out, want) {
			t.Errorf("rank prompt missing %q", want)
		}
	}
}
