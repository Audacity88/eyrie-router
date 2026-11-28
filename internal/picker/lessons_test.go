package picker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func lessonFixture(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/workflow-lessons.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestWorkflowLessonSchemaValidation(t *testing.T) {
	b := lessonFixture(t)
	if _, err := parseWorkflowLesson(b); err != nil {
		t.Fatal(err)
	}
	var good map[string]any
	if err := json.Unmarshal(b, &good); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"id", "kind", "lesson", "evidence", "date", "source_ref", "applies_to", "visibility"} {
		t.Run("missing_"+field, func(t *testing.T) {
			bad := make(map[string]any, len(good))
			for k, v := range good {
				if k != field {
					bad[k] = v
				}
			}
			line, _ := json.Marshal(bad)
			if _, err := parseWorkflowLesson(line); err == nil {
				t.Fatalf("accepted a lesson without %s", field)
			}
		})
	}
	for name, edit := range map[string]map[string]any{
		"model_bound":    {"model": "example-model"},
		"wrong_kind":     {"kind": "session"},
		"short_id":       {"id": "x"},
		"blank_lesson":   {"lesson": "  "},
		"blank_evidence": {"evidence": "  "},
		"blank_ref":      {"source_ref": "  "},
		"bad_date":       {"date": "2026-02-30"},
		"bad_visibility": {"visibility": "everyone"},
		"empty_types":    {"applies_to": []string{}},
		"unknown_type":   {"applies_to": []string{"coding.vibes"}},
		"duplicate_type": {"applies_to": []string{"coding.spec", "coding.spec"}},
		"wrong_type":     {"evidence": []string{"a"}},
		"null_lesson":    {"lesson": nil},
	} {
		t.Run(name, func(t *testing.T) {
			bad := make(map[string]any, len(good))
			for k, v := range good {
				bad[k] = v
			}
			for k, v := range edit {
				bad[k] = v
			}
			line, _ := json.Marshal(bad)
			if _, err := parseWorkflowLesson(line); err == nil {
				t.Fatal("accepted invalid lesson")
			}
		})
	}
	for _, bad := range [][]byte{[]byte("not json"), append(append([]byte{}, b...), []byte(`{}`)...)} {
		if _, err := parseWorkflowLesson(bad); err == nil {
			t.Fatal("accepted malformed or trailing JSON")
		}
	}
}

func TestWorkflowLessonsLoad(t *testing.T) {
	dir := t.TempDir()
	b := string(lessonFixture(t))
	content := "\nnot json\n" + b + b + strings.Replace(b, "lesson:review-scope", "lesson:second", 1)
	if err := os.WriteFile(filepath.Join(dir, "a.jsonl"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	got, skipped := LoadWorkflowLessons([]string{dir, filepath.Join(dir, "missing")}, []string{"testdata/workflow-lessons.jsonl"})
	if len(got) != 2 || len(skipped) != 3 || got[0].ID != "lesson:review-scope" || got[1].ID != "lesson:second" {
		t.Fatalf("loaded %v; skipped %v", got, skipped)
	}
}

func TestWorkflowLessonsContextPreservesRanking(t *testing.T) {
	answer := reply(`{"offering":"g@cli","why":"w","basis":[{"kind":"judgement","text":"t","refs":[]}],"watch_out":null,`+scores+`}`, ``)
	e, llm := testEngine(t, []Offering{off("g@cli", "g", "cli", nil, true)}, nil, answer)
	baseline, err := e.Recommend(context.Background(), Request{Task: "implement a spec"})
	if err != nil {
		t.Fatal(err)
	}
	fixture := lessonFixture(t)
	lesson, err := parseWorkflowLesson(fixture)
	if err != nil {
		t.Fatal(err)
	}
	// Shared lessons can live with repo data; source-specific lessons live
	// below observations, outside its top-level *.jsonl scan.
	if err := os.WriteFile(filepath.Join(e.DataDir, "workflow-lessons.jsonl"), fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	private := lesson
	private.ID, private.Visibility = "lesson:private", "private"
	private.Lesson, private.SourceRef = "Private workflow context", "manual:private-workflow"
	private.Evidence = "Private workflow evidence"
	unmatched := lesson
	unmatched.ID, unmatched.AppliesTo = "lesson:unmatched", []string{"writing.edit", "other"}
	dir := filepath.Join(e.ObsDirs[0], "lessons")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p, _ := json.Marshal(private)
	u, _ := json.Marshal(unmatched)
	if err := os.WriteFile(filepath.Join(dir, "manual.jsonl"), []byte(string(p)+"\n"+string(u)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, aud := range []string{"", "team", "operator"} {
		t.Run("audience_"+aud, func(t *testing.T) {
			resp, err := e.RecommendWithLessons(context.Background(), Request{Task: "implement a spec", Audience: aud})
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if aud == "operator" {
				want++
			}
			for key, picks := range resp.Rankings {
				if len(picks) != len(baseline.Rankings[key]) {
					t.Fatalf("ranking %s changed size", key)
				}
				for i, pick := range picks {
					base := baseline.Rankings[key][i]
					if len(pick.Basis) != len(base.Basis)+want {
						t.Fatalf("%s basis = %+v", key, pick.Basis)
					}
					last := pick.Basis[len(pick.Basis)-1]
					if last.Kind != "workflow_lesson" || last.Text != lesson.Lesson+" Evidence: "+lesson.Evidence || !reflect.DeepEqual(last.Refs, []string{lesson.SourceRef, lesson.ID}) || *last.Date != lesson.Date {
						t.Fatalf("workflow context = %+v", last)
					}
					pick.Basis = pick.Basis[:len(base.Basis)]
					if !reflect.DeepEqual(pick, base) {
						t.Fatalf("pick changed beyond context: %+v vs %+v", pick, base)
					}
				}
			}
			if resp.Meta.ObservationsUsed != baseline.Meta.ObservationsUsed {
				t.Fatal("lessons changed observation counts")
			}
			if aud != "operator" {
				out, _ := json.Marshal(resp)
				if strings.Contains(string(out), private.Lesson) || strings.Contains(string(out), private.SourceRef) {
					t.Fatal("private lesson reached team response")
				}
				if llm.prompts[len(llm.prompts)-1] != llm.prompts[0] {
					t.Fatal("lessons changed ranking prompt")
				}
			}
		})
	}
	// Frozen callers still see exactly the original picks, even with lessons.
	again, err := e.Recommend(context.Background(), Request{Task: "implement a spec"})
	if err != nil || !reflect.DeepEqual(again.Rankings, baseline.Rankings) {
		t.Fatalf("frozen recommendation changed: %v", err)
	}
}

func writeWorkflowLessons(t *testing.T, e *Engine, lessons ...WorkflowLesson) {
	t.Helper()
	var lines []string
	for _, l := range lessons {
		b, err := json.Marshal(l)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(b))
	}
	if err := os.WriteFile(filepath.Join(e.DataDir, "workflow-lessons.jsonl"), []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWorkflowLessonsContextGatesReconstructedReferences(t *testing.T) {
	node := "aaaaaaaa-1111-4111-8111-111111111111"
	answer := reply(`{"offering":"g@cli","why":"fits","basis":[{"kind":"judgement","text":"fits","refs":[]}],"watch_out":null,`+scores+`}`, ``)
	sharedObs := obs("external:"+node+"#2", "g", "coding.spec", "success", "team", "Shared sample")
	e, _ := testEngine(t, []Offering{off("g@cli", "g", "cli", nil, true)}, []Observation{sharedObs}, answer)
	shared, err := parseWorkflowLesson(lessonFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	shared.SourceRef = "external:" + node + "#2"
	private := shared
	private.ID, private.SourceRef, private.Visibility = "lesson:restricted", "external:"+node+"#1", "private"
	private.Lesson, private.Evidence = "Restricted tip.", "Restricted sample."
	writeWorkflowLessons(t, e, shared, private)
	for _, audience := range []string{"", "team", "operator"} {
		resp, err := e.RecommendWithLessons(context.Background(), Request{Task: "implement a spec", Audience: audience})
		if err != nil {
			t.Fatal(err)
		}
		want := 1
		if audience == "operator" {
			want = 3
		}
		picks := resp.Rankings["quality"]
		if len(picks) != 1 || len(picks[0].Basis) != want || picks[0].Basis[0].Text != "fits" {
			t.Fatalf("%q leaked a restricted lesson or lost ordinary evidence: %+v", audience, picks)
		}
	}
}
