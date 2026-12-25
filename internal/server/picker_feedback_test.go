package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/picker"
)

func TestPickerFeedbackAPI(t *testing.T) {
	withFakePicker(t)
	store, err := pickerFeedbackStore()
	if err != nil {
		t.Fatal(err)
	}
	resp := &picker.FeedbackRecommendationResponse{Response: &picker.Response{Rankings: map[string][]picker.Pick{"quality": {
		{Offering: "x.m@web", Status: "ready"}, {Offering: "x.other@web", Status: "needs_plan"},
	}}}}
	if err := store.RememberAnswer(picker.FeedbackRecommendationRequest{TaskID: "example-task", Request: picker.Request{Audience: "team"}}, resp); err != nil {
		t.Fatal(err)
	}
	s := &Server{mux: http.NewServeMux()}
	s.registerPickerRoutes()
	call := func(path string, body any) *httptest.ResponseRecorder {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		s.mux.ServeHTTP(rec, httptest.NewRequest("POST", path, strings.NewReader(string(b))))
		return rec
	}
	req := picker.FeedbackRequest{AnswerID: resp.AnswerID, Priority: "quality", Chosen: "x.other@web", Rationale: "Prefer another option", Author: "Example", Visibility: "private"}
	r := call("/api/picker/feedback/preview", req)
	if r.Code != 200 {
		t.Fatalf("preview %d: %s", r.Code, r.Body.String())
	}
	var p picker.FeedbackPreview
	if err := json.Unmarshal(r.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if p.Audience != "Dan's private view" {
		t.Fatalf("audience %q", p.Audience)
	}
	r = call("/api/picker/feedback/save", req)
	if r.Code != 409 {
		t.Fatalf("unconfirmed save %d", r.Code)
	}
	req.PreviewHash = p.Hash
	for range 2 {
		r = call("/api/picker/feedback/save", req)
		if r.Code != 200 {
			t.Fatalf("save %d: %s", r.Code, r.Body.String())
		}
	}
	for _, aud := range []string{"team", "unknown", "dan"} {
		r = httptest.NewRecorder()
		s.mux.ServeHTTP(r, httptest.NewRequest("GET", "/api/picker/feedback/"+resp.AnswerID+"?audience="+aud, nil))
		var items []picker.FeedbackRecord
		if err := json.Unmarshal(r.Body.Bytes(), &items); err != nil {
			t.Fatal(err)
		}
		want := 0
		if aud == "dan" {
			want = 1
		}
		if r.Code != 200 || len(items) != want {
			t.Fatalf("list %s: %d, %s", aud, r.Code, r.Body.String())
		}
	}
	req.Chosen = "not-shown"
	r = call("/api/picker/feedback/preview", req)
	if r.Code != 400 {
		t.Fatalf("invalid selection %d", r.Code)
	}
	for _, body := range []string{`{"answer_id":"../escape"}`, `{"rationale":"private sentinel","unexpected":true}`, `{} {}`} {
		r = httptest.NewRecorder()
		s.mux.ServeHTTP(r, httptest.NewRequest("POST", "/api/picker/feedback/save", strings.NewReader(body)))
		if r.Code != 400 || strings.Contains(r.Body.String(), "sentinel") {
			t.Fatalf("bad body reply %d: %s", r.Code, r.Body.String())
		}
	}
	items, err := store.List(context.Background(), resp.AnswerID, "dan")
	if err != nil || len(items) != 1 {
		t.Fatalf("saved items: %+v %v", items, err)
	}
}

func TestPickerFeedbackPrivateAnswerAPI(t *testing.T) {
	withFakePicker(t)
	store, _ := pickerFeedbackStore()
	resp := &picker.FeedbackRecommendationResponse{Response: &picker.Response{Rankings: map[string][]picker.Pick{"balanced": {{Offering: "first", Status: "ready"}, {Offering: "second", Status: "ready"}}}}}
	if err := store.RememberAnswer(picker.FeedbackRecommendationRequest{Request: picker.Request{Audience: "dan"}}, resp); err != nil {
		t.Fatal(err)
	}
	req := picker.FeedbackRequest{AnswerID: resp.AnswerID, Priority: "balanced", Chosen: "second", Author: "Example", Rationale: "private sentinel", Visibility: "team"}
	b, _ := json.Marshal(req)
	r := httptest.NewRecorder()
	(&Server{}).handlePickerFeedbackPreview(r, httptest.NewRequest("POST", "/api/picker/feedback/preview", strings.NewReader(string(b))))
	if r.Code != 403 || strings.Contains(r.Body.String(), "sentinel") {
		t.Fatalf("private reply %d: %s", r.Code, r.Body.String())
	}
}
