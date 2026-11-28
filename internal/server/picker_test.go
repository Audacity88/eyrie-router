package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/picker"
)

type pickerFakeLLM struct{}

func (pickerFakeLLM) ModelName() string { return "fake" }
func (pickerFakeLLM) Complete(context.Context, string, string, int) (string, picker.CallStat, error) {
	return `{"read_as_summary":"ok","candidates":[{"offering":"x.m@web","why":"w","basis":[{"kind":"judgement","text":"t","refs":[]}],"watch_out":null,"scores":{"quality":4,"price":3,"speed":3,"privacy":1}}],"conflicts":[]}`,
		picker.CallStat{}, nil
}

type pickerFakeClassifier struct{}

func (pickerFakeClassifier) Name() string { return "fake" }
func (pickerFakeClassifier) Classify(context.Context, string) ([]string, picker.CallStat, error) {
	return []string{"other"}, picker.CallStat{}, nil
}

func withFakePicker(t *testing.T) {
	t.Helper()
	t.Setenv("EYRIE_PICKER_FEEDBACK", t.TempDir())
	dir := t.TempDir()
	cat := `{"updated":"2026-10-07","offerings":[{"id":"x.m@web","model":{"id":"m","name":"M","maker":"X"},"harness":{"id":"w","name":"W","kind":"web"},"surface":"web","access":{"plans":["X Plus"],"api":false},"limits":{},"capabilities":[],"privacy":"cloud","sources":[],"updated":"2026-10-07"}]}`
	if err := os.WriteFile(filepath.Join(dir, "catalog.stub.json"), []byte(cat), 0o644); err != nil {
		t.Fatal(err)
	}
	eng := &picker.Engine{DataDir: dir, ObsDirs: []string{t.TempDir()}, Ranker: pickerFakeLLM{}, Classifier: pickerFakeClassifier{}}
	old := pickerEngine
	pickerEngine = func() (*picker.Engine, error) { return eng, nil }
	t.Cleanup(func() { pickerEngine = old })
}

func TestPickerRecommendBadInput(t *testing.T) {
	withFakePicker(t)
	s := &Server{}
	for _, body := range []string{
		`not json`,
		`{}`,
		`{"task":"  "}`,
		`{"task":"x","priority":"vibes"}`,
		`{"task":"x","audience":"public"}`,
		`{"task":"x","surfaces":["phone"]}`,
		`{"task":"x","models":[]}`,
		`{"task":"x","unexpected":true}`,
		`{"task":"x","task_id":"../escape"}`,
	} {
		rec := httptest.NewRecorder()
		s.handlePickerRecommend(rec, httptest.NewRequest("POST", "/api/picker/recommend", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400 (%s)", body, rec.Code, rec.Body.String())
		}
	}
}

func TestPickerRecommendOK(t *testing.T) {
	withFakePicker(t)
	rec := httptest.NewRecorder()
	(&Server{}).handlePickerRecommend(rec, httptest.NewRequest("POST", "/api/picker/recommend",
		strings.NewReader(`{"task":"write a thing","full_prompt":null,"surfaces":["web"],"only_plans":null,"models":null,"priority":"quality","audience":"team"}`)))
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var resp picker.Response
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if q := resp.Rankings["quality"]; len(q) != 1 || q[0].Offering != "x.m@web" || q[0].Status != "needs_plan" {
		t.Errorf("quality = %+v", q)
	}
}

func TestPickerCatalog(t *testing.T) {
	withFakePicker(t)
	rec := httptest.NewRecorder()
	(&Server{}).handlePickerCatalog(rec, httptest.NewRequest("GET", "/api/picker/catalog", nil))
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	var v pickerCatalogView
	_ = json.Unmarshal(rec.Body.Bytes(), &v)
	if len(v.Models) != 1 || v.Models[0].Name != "M" || len(v.Plans) != 2 || v.Plans[0] != picker.PlanTFY || v.Plans[1] != "X Plus" {
		t.Errorf("catalog view = %+v", v)
	}
}

// PK-D6: the catalog endpoint is a team view; local offerings lose machine
// details there as in recommendation responses.
func TestPickerCatalogStripsLocalMachineDetails(t *testing.T) {
	dir := t.TempDir()
	cat := `{"updated":"2026-10-07","offerings":[{"id":"local.c@mlx.mini","model":{"id":"c","name":"C","maker":"X"},"harness":{"id":"mlx","name":"mlx","kind":"local-runtime"},"surface":"local","access":{"api":false,"local":{"installed":true,"host":"mini","base_url":"http://10.0.0.7:8080/v1","route":"coding","served_id":"c-mlx","health":"unhealthy: dial tcp 10.0.0.7"}},"limits":{},"capabilities":[],"privacy":"local","sources":[],"updated":"2026-10-07"}]}`
	if err := os.WriteFile(filepath.Join(dir, "catalog.stub.json"), []byte(cat), 0o644); err != nil {
		t.Fatal(err)
	}
	eng := &picker.Engine{DataDir: dir, ObsDirs: []string{t.TempDir()}, Ranker: pickerFakeLLM{}, Classifier: pickerFakeClassifier{}}
	old := pickerEngine
	pickerEngine = func() (*picker.Engine, error) { return eng, nil }
	t.Cleanup(func() { pickerEngine = old })
	rec := httptest.NewRecorder()
	(&Server{}).handlePickerCatalog(rec, httptest.NewRequest("GET", "/api/picker/catalog", nil))
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "local.c@mlx.mini") {
		t.Fatalf("status %d; local offering missing, so nothing is checked: %.200s", rec.Code, body)
	}
	for _, bad := range []string{"10.0.0.7", "base_url", "served_id", `"route"`} {
		if strings.Contains(body, bad) {
			t.Errorf("catalog response contains %q", bad)
		}
	}
}

// PK-D7: no ranker key is a 503 with a plain message and a code the page
// can act on, not a 502 that looks like an outage.
func TestPickerRecommendNoRankerIs503(t *testing.T) {
	withFakePicker(t)
	eng, _ := pickerEngine()
	eng.Ranker = nil
	eng.RankerErr = errors.New("no OpenRouter API key in vault")
	rec := httptest.NewRecorder()
	(&Server{}).handlePickerRecommend(rec, httptest.NewRequest("POST", "/api/picker/recommend",
		strings.NewReader(`{"task":"write a thing","priority":"quality"}`)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503: %s", rec.Code, rec.Body.String())
	}
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["code"] != "ranker_unavailable" || !strings.Contains(body["error"], "quick estimate") {
		t.Errorf("body %v", body)
	}
	// With Anthropic configured the message points at the Anthropic key.
	t.Setenv("EYRIE_COMMANDER_PROVIDER", "anthropic")
	rec = httptest.NewRecorder()
	(&Server{}).handlePickerRecommend(rec, httptest.NewRequest("POST", "/api/picker/recommend",
		strings.NewReader(`{"task":"write a thing","priority":"quality"}`)))
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if !strings.Contains(body["error"], "Anthropic key") || strings.Contains(body["error"], "OpenRouter") {
		t.Errorf("anthropic provider: %q", body["error"])
	}
}
