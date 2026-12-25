package picker

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixtureSources(t *testing.T) *TaskSources {
	t.Helper()
	ts, err := LoadTaskSources(filepath.Join("testdata", "sources"), "demo-task-1")
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

func byRef(ts *TaskSources) map[string]TaskSource {
	m := map[string]TaskSource{}
	for _, s := range ts.Sources {
		m[s.Ref] = s
	}
	return m
}

const (
	refPlanner = "nessie:11111111-1111-4111-8111-111111111111"
	refWorker  = "nessie:22222222-2222-4222-8222-222222222222"
	refCursor  = "nessie:33333333-3333-4333-8333-333333333333"
	refZC      = "nessie:44444444-4444-4444-8444-444444444444"
	refPrivate = "nessie:55555555-5555-4555-8555-555555555555"
	refNote    = "nessie:66666666-6666-4666-8666-666666666666#2"
	refDenied  = "nessie:77777777-7777-4777-8777-777777777777"
)

// One task groups run traces from at least two Nessie-ingested harnesses,
// with correlation explicit: the stray entry for another task is rejected.
func TestTaskSourcesGroupTwoHarnesses(t *testing.T) {
	ts := fixtureSources(t)
	harnesses := map[string]bool{}
	for _, s := range ts.Sources {
		if s.TaskID != "demo-task-1" {
			t.Errorf("entry %s carries task %q", s.Ref, s.TaskID)
		}
		if s.Kind == "run_trace" && s.State == "ingested" {
			harnesses[s.Harness] = true
		}
	}
	if !harnesses["claude-code"] || !harnesses["codex"] {
		t.Errorf("ingested run-trace harnesses %v; want claude-code and codex", harnesses)
	}
	if _, ok := byRef(ts)["nessie:88888888-8888-4888-8888-888888888888"]; ok {
		t.Error("entry for another task was kept")
	}
	joined := strings.Join(ts.Rejected, "\n")
	if !strings.Contains(joined, "other-task") || !strings.Contains(joined, "zeroclaw-acp:local-session-9") {
		t.Errorf("rejections %q; want the other-task entry and the non-nessie ref", ts.Rejected)
	}
}

func TestTaskSourcesDedupeAndKinds(t *testing.T) {
	ts := fixtureSources(t)
	m := byRef(ts)
	n := 0
	for _, s := range ts.Sources {
		if s.Ref == refWorker {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("worker ref appears %d times; duplicates (case-insensitive) must collapse", n)
	}
	if a := m[refWorker].Agents; len(a) != 2 || a[0] != "worker-agent" || a[1] != "reviewer-agent" {
		t.Errorf("deduped agents %v; want both, first one first", a)
	}
	if m[refNote].Kind != "evidence" || m[refDenied].Kind != "evidence" {
		t.Error("evidence entries were relabelled")
	}
	// Traces come before evidence.
	seenEvidence := false
	for _, s := range ts.Sources {
		if s.Kind == "evidence" {
			seenEvidence = true
		} else if seenEvidence {
			t.Errorf("run trace %s listed after evidence", s.Ref)
		}
	}
}

// Pending, unsupported and denied sources stay visible with their state
// and no link; only ingested, permitted ones link to Nessie.
func TestTaskSourcesStatesAndLinks(t *testing.T) {
	team := ProjectTaskSources(fixtureSources(t), "team")
	m := byRef(team)
	want := map[string]string{refPlanner: "ingested", refWorker: "ingested", refCursor: "pending", refZC: "unsupported", refNote: "ingested", refDenied: "denied"}
	for ref, st := range want {
		s, ok := m[ref]
		if !ok {
			t.Errorf("%s missing from the team view", ref)
			continue
		}
		if s.State != st {
			t.Errorf("%s state %s, want %s", ref, s.State, st)
		}
		hasLink := s.Link != ""
		if hasLink != (st == "ingested") {
			t.Errorf("%s (%s) link %q", ref, st, s.Link)
		}
	}
	if m[refPlanner].Link != "https://nessielabs.com/n/11111111-1111-4111-8111-111111111111" {
		t.Errorf("planner link %q", m[refPlanner].Link)
	}
	if !strings.HasSuffix(m[refNote].Link, "/66666666-6666-4666-8666-666666666666") {
		t.Errorf("evidence link should drop the #n suffix: %q", m[refNote].Link)
	}
}

// The team view names nothing private: the private trace stays as a
// counted, denied row with no ref, link, agent or note; rejection reasons
// (which quote refs) become a count.
func TestTaskSourcesTeamViewHidesPrivate(t *testing.T) {
	ts := fixtureSources(t)
	team := ProjectTaskSources(ts, "team")
	b, _ := json.Marshal(team)
	out := string(b)
	for _, bad := range []string{"55555555", "dan-own", "Dan's own session", "zeroclaw-acp:local-session-9", "other-task"} {
		if strings.Contains(out, bad) {
			t.Errorf("team view contains %q", bad)
		}
	}
	privRows := 0
	for _, s := range team.Sources {
		if s.Visibility == "private" {
			privRows++
			if s.State != "denied" || s.Ref != "" || s.Link != "" || len(s.Agents) != 0 {
				t.Errorf("private row not reduced: %+v", s)
			}
		}
	}
	if privRows != 1 {
		t.Errorf("%d private rows in the team view; want 1 (visible, not named)", privRows)
	}
	if len(team.Rejected) != 1 || !strings.Contains(team.Rejected[0], "2 entries") {
		t.Errorf("team rejections %v", team.Rejected)
	}
	// Dan's view keeps it, and the source index itself is not mutated.
	dan := ProjectTaskSources(ts, "dan")
	if byRef(dan)[refPrivate].Link == "" || !strings.Contains(strings.Join(dan.Rejected, " "), "other-task") {
		t.Error("dan view lost the private row or rejection detail")
	}
	if byRef(ts)[refPrivate].Link != "" {
		t.Error("projection mutated the loaded index")
	}
}

// Links in the file are ignored; only Project sets them.
func TestTaskSourcesIgnoreFileLinksAndBadInput(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("t1.json", `{"task_id":"t1","sources":[{"task_id":"t1","ref":"nessie:11111111-1111-4111-8111-111111111111","kind":"evidence","agents":[],"state":"pending","visibility":"team","link":"https://evil.example/x"}]}`)
	ts, err := LoadTaskSources(dir, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if p := ProjectTaskSources(ts, "dan"); p.Sources[0].Link != "" {
		t.Errorf("file-supplied link survived: %q", p.Sources[0].Link)
	}
	write("t2.json", `{"task_id":"other","sources":[]}`)
	if _, err := LoadTaskSources(dir, "t2"); err == nil {
		t.Error("file whose task_id differs from its name was accepted")
	}
	write("t3.json", `{"task_id":"t3","sources":[],"content":"transcript text"}`)
	if _, err := LoadTaskSources(dir, "t3"); err == nil {
		t.Error("unknown field (content) accepted")
	}
	if _, err := LoadTaskSources(dir, "../t1"); err == nil {
		t.Error("path-like task id accepted")
	}
	if _, err := LoadTaskSources(dir, "absent"); !errors.Is(err, ErrNoTaskSources) {
		t.Errorf("missing index: %v", err)
	}
}

// Codex #490 P1: duplicates resolve conservatively in either order.
func TestTaskSourcesDuplicateMergeIsConservative(t *testing.T) {
	const ref = "nessie:99999999-9999-4999-8999-999999999999"
	entry := func(agent, state, vis string) string {
		return `{"task_id":"t","ref":"` + ref + `","kind":"run_trace","agents":["` + agent + `"],"harness":"codex","state":"` + state + `","visibility":"` + vis + `"}`
	}
	load := func(entries ...string) *TaskSources {
		dir := t.TempDir()
		body := `{"task_id":"t","sources":[` + strings.Join(entries, ",") + `]}`
		if err := os.WriteFile(filepath.Join(dir, "t.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		ts, err := LoadTaskSources(dir, "t")
		if err != nil {
			t.Fatal(err)
		}
		return ts
	}
	pairs := map[string][2]string{
		"team-ingested then private-denied": {entry("team-agent", "ingested", "team"), entry("secret-agent", "denied", "private")},
		"private-denied then team-ingested": {entry("secret-agent", "denied", "private"), entry("team-agent", "ingested", "team")},
	}
	for name, p := range pairs {
		ts := load(p[0], p[1])
		if len(ts.Sources) != 1 {
			t.Fatalf("%s: %d rows", name, len(ts.Sources))
		}
		s := ts.Sources[0]
		if s.Visibility != "private" || s.State != "denied" {
			t.Errorf("%s: merged %s/%s; want private/denied", name, s.Visibility, s.State)
		}
		team := ProjectTaskSources(ts, "team")
		b, _ := json.Marshal(team)
		if strings.Contains(string(b), "secret-agent") || strings.Contains(string(b), "team-agent") || team.Sources[0].Link != "" {
			t.Errorf("%s: team view %s", name, b)
		}
	}
	for name, p := range map[string][2]string{
		"ingested then denied":  {entry("a", "ingested", "team"), entry("b", "denied", "team")},
		"denied then ingested":  {entry("b", "denied", "team"), entry("a", "ingested", "team")},
		"ingested then pending": {entry("a", "ingested", "team"), entry("b", "pending", "team")},
	} {
		ts := load(p[0], p[1])
		got := ProjectTaskSources(ts, "dan").Sources[0]
		if got.State == "ingested" || got.Link != "" {
			t.Errorf("%s: merged state %s link %q; the restrictive state must win and drop the link", name, got.State, got.Link)
		}
	}
	// Kind conflict keeps the weaker claim.
	ev := `{"task_id":"t","ref":"` + ref + `","kind":"evidence","agents":[],"state":"ingested","visibility":"team"}`
	for _, order := range [][2]string{{entry("a", "ingested", "team"), ev}, {ev, entry("a", "ingested", "team")}} {
		s := load(order[0], order[1]).Sources[0]
		if s.Kind != "evidence" || s.Harness != "" {
			t.Errorf("kind conflict merged to %s/%q; want evidence with no harness", s.Kind, s.Harness)
		}
	}
}
