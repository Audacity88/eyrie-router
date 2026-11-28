package picker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// PK-D6 fixtures. All synthetic: the "private" notes, the "student" text and
// the machine details below are invented for the test.

const (
	privNote    = "Spent the whole evening untangling the grading pipeline for my own repo"
	studentNote = "Helped Jamie Example in period three debug the essay rubric spreadsheet"
	teamNote    = "Follows a tightly written spec without second-guessing constraints"
	relayNote   = "Heard from a vendor that this model tops the agentic leaderboard"
)

func audienceEngine(t *testing.T, reply string) *Engine {
	t.Helper()
	priv := obs("codex-sessions:abc#1", "opus", "coding.spec", "success", "private", privNote)
	stud := obs("claude-code:def#1", "opus", "coding.spec", "failure", "private", studentNote)
	team := obs("external:team1#1", "opus", "coding.spec", "success", "team", teamNote)
	rel := obs("external:rel1#1", "opus", "coding.spec", "success", "team", relayNote)
	rel.Task.FocusTags = []string{"origin:relayed_news"}
	local := off("local.coder:30b@mlx.mini", "coder", "local", nil, false)
	local.Access.Local = map[string]any{
		"installed": true, "host": "mini", "health": "unhealthy: dial tcp 10.0.0.7:8080: connection refused",
		"base_url": "http://10.0.0.7:8080/v1", "route": "coding", "served_id": "coder-30b-mlx", "mode": "proxy",
		"served_quant": "mlx-8bit",
	}
	e, _ := testEngine(t, []Offering{off("o@web", "opus", "web", nil, true), local},
		[]Observation{priv, stud, team, rel}, reply)
	e.Local = nil
	return e
}

// leakyReply is what a misbehaving ranker might write: it cites a raw
// private session id, quotes a private note and the student note verbatim
// in why/basis/watch_out/conflicts, and picks the local offering.
func leakyReply() string {
	return reply(
		`{"offering":"o@web","scores":{"quality":5,"price":2,"speed":3,"privacy":2},`+
			`"why":"You said: `+privNote+`.",`+
			`"watch_out":"Note: `+studentNote+`.",`+
			`"basis":[`+
			`{"kind":"own_data","text":"`+privNote+`","refs":["codex-sessions:abc#1","agg:private:opus:coding.spec"]},`+
			`{"kind":"team_note","text":"`+teamNote+`","refs":["external:team1#1"]},`+
			`{"kind":"relayed","text":"Second-hand: tops a leaderboard","refs":["external:rel1#1"]}]},`+
			`{"offering":"local.coder:30b@mlx.mini","scores":{"quality":3,"price":5,"speed":3,"privacy":5},"why":"local","basis":[{"kind":"judgement","refs":[]}]}`,
		`{"text":"`+studentNote+`","refs":["agg:private:opus:coding.spec","external:team1#1"]}`)
}

func allText(t *testing.T, resp *Response) string {
	t.Helper()
	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestTeamAudienceResponseHasNoPrivateMaterial(t *testing.T) {
	e := audienceEngine(t, leakyReply())
	resp, err := e.Recommend(context.Background(), Request{Task: "Implement the feature from the spec", Priority: "quality", Audience: "team"})
	if err != nil {
		t.Fatal(err)
	}
	out := allText(t, resp)
	for _, bad := range []string{
		"untangling the grading pipeline", // private note
		"Jamie Example",                   // student-identifying text
		"period three",
		"codex-sessions:abc", // raw private session id
		"claude-code:def",
		"10.0.0.7", // machine details from local inventory
		"base_url", "served_id", "connection refused",
	} {
		if strings.Contains(out, bad) {
			t.Errorf("team response contains %q", bad)
		}
	}
	// What's allowed stays: the team note, the relayed item labelled as
	// relayed, and the local offering's public facts. (This own_data basis
	// mixes a raw private id with the aggregate, so the validator turns the
	// whole basis into a judgement; TestTeamAudienceKeepsPrivateCounts
	// covers the aggregate on its own.)
	if len(resp.Meta.Relabelled) == 0 {
		t.Error("expected the mixed-ref own_data basis to be relabelled; the fixture no longer exercises meta notes")
	}
	for _, good := range []string{teamNote, `"kind":"relayed"`, "mlx-8bit", `"health":"unhealthy"`} {
		if !strings.Contains(out, good) {
			t.Errorf("team response lost allowed content %q", good)
		}
	}
}

func TestOperatorAudienceIsUnchanged(t *testing.T) {
	e := audienceEngine(t, leakyReply())
	resp, err := e.Recommend(context.Background(), Request{Task: "Implement the feature from the spec", Priority: "quality", Audience: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	out := allText(t, resp)
	if !strings.Contains(out, "10.0.0.7") {
		t.Error("operator view lost local machine details; the gate should only apply to team")
	}
}

func TestDefaultAudienceIsTeam(t *testing.T) {
	e := audienceEngine(t, leakyReply())
	resp, err := e.Recommend(context.Background(), Request{Task: "Implement the feature from the spec", Priority: "quality"})
	if err != nil {
		t.Fatal(err)
	}
	if out := allText(t, resp); strings.Contains(out, "Jamie Example") || strings.Contains(out, "10.0.0.7") {
		t.Error("request with no audience leaked private material")
	}
}

func TestProjectOfferingKeepsOnlyPublicLocalFields(t *testing.T) {
	o := Offering{ID: "x", Surface: "local", Access: Access{Local: map[string]any{
		"installed": true, "host": "mini", "health": "unhealthy: secret error", "base_url": "http://h/v1",
		"route": "r", "served_id": "s", "mode": "m", "runtime": "mlx", "fit": map[string]any{"fit_level": "Good"},
	}}}
	p := ProjectOffering(o)
	for _, k := range []string{"base_url", "route", "served_id", "mode"} {
		if _, ok := p.Access.Local[k]; ok {
			t.Errorf("%s kept", k)
		}
	}
	if p.Access.Local["health"] != "unhealthy" || p.Access.Local["runtime"] != "mlx" || p.Access.Local["fit"] == nil {
		t.Errorf("public fields wrong: %v", p.Access.Local)
	}
	if o.Access.Local["base_url"] == nil {
		t.Error("ProjectOffering modified its input")
	}
}

func TestQuoteDetectionNeedsSixWords(t *testing.T) {
	ph := privatePhrases([]Observation{{Visibility: "private", Note: privNote}})
	if !quotesPrivate("As noted: spent the whole evening untangling the grading pipeline.", ph) {
		t.Error("six-word quote not caught")
	}
	if quotesPrivate("The grading pipeline was slow.", ph) {
		t.Error("ordinary short overlap flagged")
	}
}

func TestTeamAudienceKeepsPrivateCounts(t *testing.T) {
	r := reply(`{"offering":"o@web","scores":{"quality":5,"price":2,"speed":3,"privacy":2},"why":"ok",`+
		`"basis":[{"kind":"own_data","text":"Your grading-pipeline evening went fine with it","refs":["agg:private:opus:coding.spec"]}]}`, "")
	e := audienceEngine(t, r)
	resp, err := e.Recommend(context.Background(), Request{Task: "Implement the feature from the spec", Priority: "quality", Audience: "team"})
	if err != nil {
		t.Fatal(err)
	}
	out := allText(t, resp)
	if !strings.Contains(out, "agg:private:opus:coding.spec") {
		t.Error("private aggregate (counts) dropped from the team view")
	}
	// A paraphrase, not a six-word quote, so only the own_data rule can
	// remove it.
	if strings.Contains(out, "grading-pipeline evening") {
		t.Error("ranker's own_data wording kept in the team view")
	}
}

// Preview is a separate output path; it must go through the same gate.
func TestPreviewTeamAudienceStripsLocalMachineDetails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Questions map[string]any `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		ans := map[string]any{}
		for k := range body.Questions {
			ans[k] = map[string]any{"type": "score", "score": 4.0}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": jevModel, "answers": ans})
	}))
	defer srv.Close()
	e := audienceEngine(t, leakyReply())
	e.Jev = &JevClient{URL: srv.URL, Key: "k", client: srv.Client()}
	resp, err := e.Preview(context.Background(), Request{Task: "write a spec", Surfaces: []string{"web", "local"}})
	if err != nil {
		t.Fatal(err)
	}
	out := allText(t, resp)
	if !strings.Contains(out, "local.coder:30b@mlx.mini") {
		t.Fatal("local offering absent from the preview; the test checks nothing")
	}
	if strings.Contains(out, "10.0.0.7") || strings.Contains(out, "base_url") {
		t.Error("preview leaked local machine details to a team audience")
	}
}

// Codex #405 P1: read_as.summary goes through the gate, and a known
// private id in free text is caught, both a private-scheme id and a
// private observation whose id has no private scheme.
func TestTeamAudienceGatesSummaryAndFreeTextIDs(t *testing.T) {
	e := audienceEngine(t, "")
	odd := obs("external:privsess42#3", "opus", "coding.spec", "success", "private", "short private note")
	odd.Source.Ref = "https://external.example/s/privsess42"
	appendObs(t, e, odd)
	r := `{"read_as_summary":"Coding: ` + privNote + `.","candidates":[` +
		`{"offering":"o@web","scores":{"quality":5,"price":2,"speed":3,"privacy":2},"why":"Worked in codex-sessions:abc#1 last week.","basis":[{"kind":"judgement","refs":[]}]},` +
		`{"offering":"local.coder:30b@mlx.mini","scores":{"quality":3,"price":5,"speed":3,"privacy":5},"why":"See external:privsess42#3 and https://external.example/s/privsess42 for details.","basis":[{"kind":"judgement","refs":[]}]}` +
		`],"conflicts":[]}`
	e.Ranker = &fakeLLM{replies: []string{r}}
	resp, err := e.Recommend(context.Background(), Request{Task: "Implement the feature from the spec", Priority: "quality", Audience: "team"})
	if err != nil {
		t.Fatal(err)
	}
	out := allText(t, resp)
	for _, bad := range []string{"untangling the grading pipeline", "codex-sessions:abc", "privsess42"} {
		if strings.Contains(out, bad) {
			t.Errorf("team response contains %q", bad)
		}
	}
	if !strings.Contains(out, "summary withheld") {
		t.Error("summary was not withheld; check the fixture still quotes the private note")
	}
	// Operator's own view keeps it all.
	e.Ranker = &fakeLLM{replies: []string{r}}
	operator, err := e.Recommend(context.Background(), Request{Task: "Implement the feature from the spec", Priority: "quality", Audience: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(allText(t, operator), "privsess42") {
		t.Error("operator view lost text; the fixture no longer reaches the response")
	}
}

// Ordinary prose and public refs are not mistaken for private ids.
func TestPrivateGateNoFalsePositives(t *testing.T) {
	g := newPrivateGate([]Observation{obs("codex-sessions:abc#1", "opus", "coding.spec", "success", "private", privNote)})
	for _, ok := range []string{
		"Strong on its own: follows specs well.",
		"Runs in Claude Code: the CLI.",
		"Team note external:team1#1 agrees.",
		"anthropic.claude-opus-5-5@claude-code is the pick.",
	} {
		if g.leaks(ok) {
			t.Errorf("false positive on %q", ok)
		}
	}
	for _, bad := range []string{"see codex-sessions:abc#1", "ZEROCLAW-ACP:deadbeef", "own:2026-10-01/x"} {
		if !g.leaks(bad) {
			t.Errorf("missed %q", bad)
		}
	}
}

// Codex #405 P2: the gate uses the same observation set the ranking used,
// including data/picker/observations.seed.jsonl.
func TestTeamAudienceGatesPrivateSeedQuote(t *testing.T) {
	const seedNote = "Rebuilt the attendance tracker for my homeroom over the long weekend"
	e := audienceEngine(t, "")
	seed := obs("own:seed-private#1", "opus", "coding.spec", "success", "private", seedNote)
	b, _ := json.Marshal(seed)
	if err := os.WriteFile(filepath.Join(e.DataDir, "observations.seed.jsonl"), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	e.Ranker = &fakeLLM{replies: []string{reply(
		`{"offering":"o@web","scores":{"quality":5,"price":2,"speed":3,"privacy":2},"why":"As noted: `+seedNote+`.","basis":[{"kind":"judgement","refs":[]}]}`, "")}}
	resp, err := e.Recommend(context.Background(), Request{Task: "Implement the feature from the spec", Priority: "quality", Audience: "team"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(allText(t, resp), "attendance tracker for my homeroom") {
		t.Error("private seed quote reached a team response")
	}
}

// appendObs adds one observation to the engine's first evidence dir.
func appendObs(t *testing.T, e *Engine, o Observation) {
	t.Helper()
	b, _ := json.Marshal(o)
	f, err := os.OpenFile(filepath.Join(e.ObsDirs[0], "test.jsonl"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		t.Fatal(err)
	}
}

// Codex #420 P1: a schema-valid private benchmark is not sent to a team
// ranker, and if the ranker cites its (non-private-scheme) id anyway, the
// ref is removed. A team benchmark is still sent and cited.
func TestTeamAudiencePrivateBenchmark(t *testing.T) {
	const benchNote = "Internal harness run on the confidential grading corpus scored 71"
	pb := obs("external:privbench77#1", "opus", "coding.spec", "unknown", "private", benchNote)
	pb.Kind = "benchmark"
	pb.Task.Summary = "private-metric"
	tb := obs("external:teambench#1", "opus", "coding.spec", "unknown", "team", "Public leaderboard score 64")
	tb.Kind = "benchmark"
	tb.Task.Summary = "team-metric"
	cite := func(aud string) string {
		return reply(`{"offering":"o@web","scores":{"quality":5,"price":2,"speed":3,"privacy":2},"why":"Strong on benchmarks.",`+
			`"basis":[{"kind":"benchmark","text":"Scores well.","refs":["external:privbench77#1"]},{"kind":"benchmark","text":"Public score.","refs":["external:teambench#1"]}]}`, "")
	}
	e, f := testEngine(t, []Offering{off("o@web", "opus", "web", nil, true)}, []Observation{pb, tb}, cite("team"), cite("team"))
	resp, err := e.Recommend(context.Background(), Request{Task: "Implement the feature from the spec", Priority: "quality", Audience: "team"})
	if err != nil {
		t.Fatal(err)
	}
	p := rankPrompt(f)
	if p == "" {
		t.Fatal("no rank prompt")
	}
	if strings.Contains(p, "confidential grading corpus") || strings.Contains(p, "privbench77") {
		t.Error("private benchmark reached the team ranker prompt")
	}
	if !strings.Contains(p, "Public leaderboard score 64") {
		t.Error("team benchmark missing from the prompt; the fixture no longer exercises benchmarks")
	}
	// The private citation is not a sent item, so the validator relabels
	// that basis as judgement (refs stripped); the team one stands.
	out := allText(t, resp)
	if strings.Contains(out, "privbench77") {
		t.Error("private benchmark id survived in a team response")
	}
	if !strings.Contains(out, "external:teambench#1") {
		t.Error("team benchmark ref lost from the team response")
	}
	// Exact ref filtering, independent of the prompt: a known private id
	// in refs is removed even when the ranker invents the citation.
	g := newPrivateGate([]Observation{pb})
	if got := g.publicRefs([]string{"external:privbench77#1", "external:teambench#1", "agg:private:opus:coding.spec"}); strings.Join(got, ",") != "external:teambench#1,agg:private:opus:coding.spec" {
		t.Errorf("publicRefs kept/dropped wrong refs: %v", got)
	}
}

// Codex #420 P2: short private ids (the parser allows 3+) are caught as
// whole tokens; prose and longer ids that merely contain them are not.
func TestPrivateGateShortIDs(t *testing.T) {
	g := newPrivateGate([]Observation{obs("pv42", "opus", "coding.spec", "success", "private", "x")})
	for _, bad := range []string{"see pv42", "pv42.", "(pv42)", "Per PV42, it worked.", "ref pv42: fine", "pv42"} {
		if !g.leaks(bad) {
			t.Errorf("missed short private id in %q", bad)
		}
	}
	for _, ok := range []string{"see pv421", "xpv42", "pv42x", "external:pv42#1 is different", "pv42.v2 run"} {
		if g.leaks(ok) {
			t.Errorf("false positive on %q", ok)
		}
	}
	if got := g.publicRefs([]string{"pv42", "pv421"}); strings.Join(got, ",") != "pv421" {
		t.Errorf("short private ref not removed exactly: %v", got)
	}
	e := audienceEngine(t, "")
	appendObs(t, e, obs("pv42", "opus", "coding.spec", "success", "private", "x"))
	e.Ranker = &fakeLLM{replies: []string{reply(`{"offering":"o@web","scores":{"quality":5,"price":2,"speed":3,"privacy":2},"why":"Worked in pv42.","basis":[{"kind":"judgement","refs":[]}]}`, "")}}
	resp, err := e.Recommend(context.Background(), Request{Task: "Implement the feature from the spec", Priority: "quality", Audience: "team"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(allText(t, resp), "pv42") {
		t.Error("short private id survived in why")
	}
}
