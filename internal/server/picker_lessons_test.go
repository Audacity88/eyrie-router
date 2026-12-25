package server

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/picker"
)

func TestPickerWorkflowLessonContext(t *testing.T) {
	withFakePicker(t)
	eng, err := pickerEngine()
	if err != nil {
		t.Fatal(err)
	}
	lesson := picker.WorkflowLesson{ID: "lesson:http", Kind: "workflow_lesson", Lesson: "Check the handoff scope.",
		Evidence: "A sample handoff included unrelated files.", Date: "2026-10-10", SourceRef: "manual:sample-handoff",
		AppliesTo: []string{"other"}, Visibility: "team"}
	b, err := json.Marshal(lesson)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(eng.DataDir, "workflow-lessons.jsonl"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	(&Server{}).handlePickerRecommend(rec, httptest.NewRequest("POST", "/api/picker/recommend", strings.NewReader(`{"task":"write a thing"}`)))
	var resp picker.Response
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &resp) != nil {
		t.Fatalf("recommend status %d", rec.Code)
	}
	for _, picks := range resp.Rankings {
		for _, p := range picks {
			if len(p.Basis) != 2 || p.Basis[1].Kind != "workflow_lesson" || p.Basis[1].Refs[0] != lesson.SourceRef {
				t.Fatalf("missing workflow context: %+v", p.Basis)
			}
		}
	}
}

