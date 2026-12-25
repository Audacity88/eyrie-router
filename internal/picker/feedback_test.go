package picker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func feedbackFixture(t *testing.T, audience string) (*FeedbackStore, *FeedbackRecommendationResponse, FeedbackRequest) {
	t.Helper()
	s := &FeedbackStore{Dir: t.TempDir(), Engine: audienceEngine(t, ""), Sources: t.TempDir()}
	resp := &FeedbackRecommendationResponse{Response: &Response{Rankings: map[string][]Pick{"quality": {
		{Offering: "o@web", Status: "ready", Why: "not persisted"},
		{Offering: "local.coder:30b@mlx.mini", Status: "needs_setup"},
		{Offering: "blocked@web", Status: "unavailable"},
	}}}}
	fp := "private full prompt never stored"
	if err := s.RememberAnswer(FeedbackRecommendationRequest{TaskID: "task-1", Request: Request{Task: "private task never stored", FullPrompt: &fp, Audience: audience}}, resp); err != nil {
		t.Fatal(err)
	}
	req := FeedbackRequest{AnswerID: resp.AnswerID, Priority: "quality", Chosen: "local.coder:30b@mlx.mini", Author: "Example user", Rationale: "Prefer a local option for this task", Visibility: "team"}
	return s, resp, req
}

func TestFeedbackSaveDedupeAndConflict(t *testing.T) {
	s, resp, req := feedbackFixture(t, "team")
	ctx := context.Background()
	p, err := s.Preview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save(ctx, req); !errors.Is(err, ErrFeedbackPreview) {
		t.Fatalf("unconfirmed save: %v", err)
	}
	req.PreviewHash = p.Hash
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			other := *s
			r, err := other.Save(ctx, req)
			if err != nil {
				t.Error(err)
				return
			}
			if r.ID != p.Record.ID || r.Kind != "user_preference" || r.Original != "o@web" || r.TaskID != "task-1" {
				t.Errorf("record = %+v", r)
			}
		}()
	}
	wg.Wait()
	items, err := s.List(ctx, resp.AnswerID, "team")
	if err != nil || len(items) != 1 {
		t.Fatalf("list = %+v, %v", items, err)
	}
	first, _ := s.Save(ctx, req)
	second, _ := s.Save(ctx, req)
	if !first.At.Equal(second.At) {
		t.Fatal("retry changed saved identity/time")
	}
	req.Rationale = "Changed preference"
	if _, err := s.Save(ctx, req); !errors.Is(err, ErrFeedbackPreview) {
		t.Fatalf("stale preview: %v", err)
	}
	p, err = s.Preview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.PreviewHash = p.Hash
	if _, err := s.Save(ctx, req); !errors.Is(err, ErrFeedbackConflict) {
		t.Fatalf("overwrite: %v", err)
	}
	if resp.Rankings["quality"][0].Offering != "o@web" {
		t.Fatal("feedback changed ranking")
	}
	b, err := os.ReadFile(filepath.Join(s.Dir, resp.AnswerID, "answer.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"private task", "private full prompt", "not persisted", "basis", "trace"} {
		if strings.Contains(string(b), text) {
			t.Fatalf("answer stored text %q", text)
		}
	}
	info, _ := os.Stat(filepath.Join(s.Dir, resp.AnswerID, "feedback-"+first.ID+".json"))
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("file permissions: %v", info.Mode())
	}
}

func TestFeedbackInvalidSelectionAndIdentity(t *testing.T) {
	s, resp, req := feedbackFixture(t, "team")
	for _, chosen := range []string{"o@web", "not-in-answer", "blocked@web", ""} {
		r := req
		r.Chosen = chosen
		if _, err := s.Preview(context.Background(), r); !errors.Is(err, ErrFeedbackBadRequest) {
			t.Fatalf("%q: %v", chosen, err)
		}
	}
	for _, id := range []string{"../escape", "unknown-answer"} {
		r := req
		r.AnswerID = id
		if _, err := s.Preview(context.Background(), r); !errors.Is(err, ErrFeedbackBadRequest) {
			t.Fatalf("%q: %v", id, err)
		}
	}
	p, _ := s.Preview(context.Background(), req)
	if err := s.RememberAnswer(FeedbackRecommendationRequest{Request: Request{Audience: "team"}}, resp); err != nil {
		t.Fatal(err)
	}
	req.AnswerID = resp.AnswerID
	other, _ := s.Preview(context.Background(), req)
	if other.Record.ID == p.Record.ID {
		t.Fatal("different answers share feedback identity")
	}
}

func TestFeedbackPrivateProjection(t *testing.T) {
	ctx := context.Background()
	s, resp, req := feedbackFixture(t, "dan")
	if _, err := s.Preview(ctx, req); !errors.Is(err, ErrFeedbackPrivate) {
		t.Fatalf("widen private answer: %v", err)
	}
	req.Visibility, req.Author, req.Rationale = "private", "Dan", privNote
	p, err := s.Preview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.PreviewHash = p.Hash
	if _, err := s.Save(ctx, req); err != nil {
		t.Fatal(err)
	}
	for _, aud := range []string{"team", "unknown", ""} {
		items, err := s.List(ctx, resp.AnswerID, aud)
		if err != nil || len(items) != 0 {
			t.Fatalf("%s leaks: %+v, %v", aud, items, err)
		}
	}
	items, err := s.List(ctx, resp.AnswerID, "dan")
	if err != nil || len(items) != 1 || items[0].Kind != "user_preference" {
		t.Fatalf("private preference confused with verdict: %+v, %v", items, err)
	}

	s, resp, req = feedbackFixture(t, "team")
	for _, reason := range []string{privNote, studentNote, "I saw codex-sessions:abc#1", "claude-code:def#1"} {
		req.Rationale = reason
		if _, err := s.Preview(ctx, req); !errors.Is(err, ErrFeedbackPrivate) {
			t.Fatalf("private rationale accepted: %v", err)
		}
	}
	req.Rationale, req.Visibility = privNote, "private"
	p, _ = s.Preview(ctx, req)
	req.PreviewHash = p.Hash
	if _, err := s.Save(ctx, req); err != nil {
		t.Fatal(err)
	}
	items, err = s.List(ctx, resp.AnswerID, "team")
	if err != nil || len(items) != 0 {
		t.Fatalf("private row in team answer: %+v, %v", items, err)
	}
}

func TestFeedbackTeamReprojectsRestrictedSources(t *testing.T) {
	s, resp, req := feedbackFixture(t, "team")
	ctx := context.Background()
	ref := "nessie:12345678-1234-1234-1234-123456789abc"
	req.Rationale = "Prefer this option per " + ref
	p, err := s.Preview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.PreviewHash = p.Hash
	if _, err := s.Save(ctx, req); err != nil {
		t.Fatal(err)
	}
	ts := TaskSources{TaskID: "task-1", Sources: []TaskSource{{TaskID: "task-1", Ref: ref, Kind: "evidence", State: "ingested", Visibility: "private"}}}
	b, _ := json.Marshal(ts)
	if err := os.WriteFile(filepath.Join(s.Sources, "task-1.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Preview(ctx, req); !errors.Is(err, ErrFeedbackPrivate) {
		t.Fatalf("restricted ref shared: %v", err)
	}
	items, err := s.List(ctx, resp.AnswerID, "team")
	if err != nil || len(items) != 0 {
		t.Fatalf("stored restricted ref leaked: %+v, %v", items, err)
	}
	items, err = s.List(ctx, resp.AnswerID, "dan")
	if err != nil || len(items) != 1 {
		t.Fatalf("private view lost feedback: %+v, %v", items, err)
	}
}

func TestFeedbackPrivateObservationNessieVariants(t *testing.T) {
	ctx := context.Background()
	node := "12345678-1234-1234-1234-123456789abc"
	for _, field := range []string{"id", "source_ref"} {
		t.Run(field, func(t *testing.T) {
			s, resp, req := feedbackFixture(t, "team")
			ob := obs("private-observation", "opus", "coding.spec", "success", "private", "Synthetic private note")
			if field == "id" {
				ob.ID = "nessie:" + node + "#1"
			} else {
				ob.Source.Ref = "nessie:" + strings.ToUpper(node) + "#1"
			}
			s.Engine, _ = testEngine(t, []Offering{off("o@web", "opus", "web", nil, true)}, []Observation{ob})
			for _, variant := range []string{
				"https://nessielabs.com/n/" + node,
				"https://nessielabs.com/n/" + strings.ToUpper(node) + "#2",
				"nessie:" + node + "#99",
				node,
			} {
				req.Rationale = "Prefer this option per " + variant
				if _, err := s.Preview(ctx, req); !errors.Is(err, ErrFeedbackPrivate) {
					t.Fatalf("private %s variant preview accepted: %v", field, err)
				}
				// Model a previously previewed/saved row from before the fix.
				// Neither a matching old hash nor a legacy record may bypass it.
				p := FeedbackRecord{ID: "legacy", AnswerID: resp.AnswerID, TaskID: "task-1", Priority: req.Priority, Original: "o@web", Chosen: req.Chosen, Rationale: req.Rationale, Author: req.Author, Visibility: "team", Kind: "user_preference"}
				req.PreviewHash = feedbackHash(p)
				if _, err := s.Save(ctx, req); !errors.Is(err, ErrFeedbackPrivate) {
					t.Fatalf("private variant save accepted: %v", err)
				}
				b, _ := json.Marshal(p)
				if err := os.WriteFile(filepath.Join(s.Dir, resp.AnswerID, "feedback-legacy.json"), b, 0o600); err != nil {
					t.Fatal(err)
				}
				items, err := s.List(ctx, resp.AnswerID, "team")
				if err != nil || len(items) != 0 {
					t.Fatalf("private variant in team listing: %+v, %v", items, err)
				}
				items, err = s.List(ctx, resp.AnswerID, "dan")
				if err != nil || len(items) != 1 {
					t.Fatalf("private view lost legacy feedback: %+v, %v", items, err)
				}
			}
		})
	}
}

func TestFeedbackWorkflowLessonPrivacy(t *testing.T) {
	ctx := context.Background()
	node := "12345678-1234-1234-1234-123456789abc"
	for _, field := range []string{"id", "source_ref"} {
		lesson := WorkflowLesson{ID: "lesson:feedback", Kind: "workflow_lesson", Lesson: "Check the handoff scope.",
			Evidence: "The sample handoff contained unrelated files and omitted validation results.", Date: "2026-10-10",
			SourceRef: "manual:feedback-lesson", AppliesTo: []string{"coding.spec"}, Visibility: "team"}
		if field == "id" {
			lesson.ID = "nessie:" + node + "#1"
		} else {
			lesson.SourceRef = "nessie:" + strings.ToUpper(node) + "#1"
		}
		for name, text := range map[string]string{
			"lesson": lesson.Lesson, "evidence": lesson.Evidence,
			"partial_quote": "SAMPLE HANDOFF CONTAINED UNRELATED FILES AND", "id": lesson.ID, "source_ref": lesson.SourceRef,
			"url": "https://nessielabs.com/n/" + node, "url_case_fragment": "https://nessielabs.com/n/" + strings.ToUpper(node) + "#2",
			"fragment": "nessie:" + node + "#99", "author": "https://nessielabs.com/n/" + node,
		} {
			for _, saved := range []bool{false, true} {
				mode := "unsaved"
				if saved {
					mode = "saved"
				}
				t.Run(field+"/"+name+"/"+mode, func(t *testing.T) {
					s, resp, req := feedbackFixture(t, "team")
					current := lesson
					writeWorkflowLessons(t, s.Engine, current)
					req.Rationale = "Prefer this option per " + text
					if name == "author" {
						req.Rationale, req.Author = "Prefer this option", text
					}
					p, err := s.Preview(ctx, req)
					if err != nil {
						t.Fatal(err)
					}
					req.PreviewHash = p.Hash
					if saved {
						if _, err := s.Save(ctx, req); err != nil {
							t.Fatal(err)
						}
						if rows, err := s.List(ctx, resp.AnswerID, "team"); err != nil || len(rows) != 1 {
							t.Fatalf("shared lesson feedback missing: %v", err)
						}
					}
					current.Visibility = "private"
					writeWorkflowLessons(t, s.Engine, current)
					if _, err := s.Preview(ctx, req); !errors.Is(err, ErrFeedbackPrivate) {
						t.Fatalf("private lesson preview accepted: %v", err)
					}
					if _, err := s.Save(ctx, req); !errors.Is(err, ErrFeedbackPrivate) {
						t.Fatalf("stale shared preview saved: %v", err)
					}
					for _, audience := range []string{"team", "unknown", ""} {
						if rows, err := s.List(ctx, resp.AnswerID, audience); err != nil || len(rows) != 0 {
							t.Fatalf("private lesson feedback leaked to %q: %v", audience, err)
						}
					}
					// Private feedback stays usable without widening the answer.
					req.Visibility, req.Author = "private", "Private viewer"
					p, err = s.Preview(ctx, req)
					if err != nil {
						t.Fatal(err)
					}
					req.PreviewHash = p.Hash
					if _, err := s.Save(ctx, req); err != nil {
						t.Fatal(err)
					}
					want := 1
					if saved {
						want++
					}
					if rows, err := s.List(ctx, resp.AnswerID, "dan"); err != nil || len(rows) != want {
						t.Fatalf("private view lost feedback: %v", err)
					}
					if rows, err := s.List(ctx, resp.AnswerID, "team"); err != nil || len(rows) != 0 {
						t.Fatalf("private feedback widened: %v", err)
					}
				})
			}
		}
	}
}
