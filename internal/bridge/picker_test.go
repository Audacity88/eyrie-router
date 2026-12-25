package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const pickerRoute = "/bridge/v1/picker/recommend"

type fakePicker func(context.Context, PickerRequest) (*PickerRecommendation, error)

func (f fakePicker) Recommend(ctx context.Context, req PickerRequest) (*PickerRecommendation, error) {
	return f(ctx, req)
}

func pickerServer(p PickerRecommender) *Server {
	return NewServerWithPicker(Config{BridgeTokenSHA256: HashToken(testToken)}, nil, nil, nil, p)
}

func pickerRequest(s *Server, method, path, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func TestPickerRecommendTeamContract(t *testing.T) {
	// Synthetic projected response only. The fake does not prove the live
	// picker engine gate; that stays an adapter integration check after landing.
	want := &PickerRecommendation{TeamProjected: true, Rankings: map[string][]PickerPick{
		"balanced": {{Offering: "model-a@cli", TiedWith: []string{"model-b@cli"}, Why: "Fits the task.", Refs: []string{"nessie:team-example#1", "agg:private:model-a:coding.spec", "https://example.com/benchmark"}}},
		"privacy":  {},
	}}
	var got PickerRequest
	s := pickerServer(fakePicker(func(ctx context.Context, req PickerRequest) (*PickerRecommendation, error) {
		got = req
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 20*time.Second {
			t.Error("recommender did not receive the bridge deadline")
		}
		return want, nil
	}))
	logPath := filepath.Join(t.TempDir(), "access.jsonl")
	log, err := OpenAccessLog(logPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.Close() })
	s.log = log
	body := `{"task":"  log-probe-task  ","full_prompt":"  log-probe-prompt  ","surfaces":["cli"],"only_plans":["Example Plan"],"have_plans":["Example Plan"],"models":["model-a"],"ranker":"example-ranker"}`
	w := pickerRequest(s, "POST", pickerRoute+"?audience=dan", testToken, body)
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if got.Task != "log-probe-task" || got.FullPrompt == nil || *got.FullPrompt != "log-probe-prompt" || got.Audience != "team" || got.Priority != "balanced" || got.Ranker != "example-ranker" || !reflect.DeepEqual(got.Surfaces, []string{"cli"}) || !reflect.DeepEqual(got.Models, []string{"model-a"}) || !reflect.DeepEqual(got.OnlyPlans, []string{"Example Plan"}) || !reflect.DeepEqual(got.HavePlans, []string{"Example Plan"}) {
		t.Fatalf("wrong request: %+v", got)
	}
	encoded, err := json.Marshal(want)
	if err != nil || strings.TrimSpace(w.Body.String()) != string(encoded) {
		t.Fatalf("unexpected projection: %s", w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("bridge hygiene headers changed")
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{testToken, "log-probe", "model-a", "Fits the task", "audience", "Example Plan"} {
		if strings.Contains(string(raw), text) {
			t.Fatalf("access log contains request/result text %q", text)
		}
	}
	var entry AccessEntry
	if err := json.Unmarshal(raw, &entry); err != nil || entry.Route != "picker.recommend" || entry.Status != 200 || entry.Root != "" || entry.Path != "" {
		t.Fatalf("unexpected access entry: %+v, %v", entry, err)
	}
}

func TestPickerRecommendRequestGuards(t *testing.T) {
	cases := []struct {
		name, method, path, token, body string
		status                          int
	}{
		{"missing auth", "POST", pickerRoute, "", `{"task":"test"}`, 401},
		{"wrong auth", "POST", pickerRoute, "eyb_wrong", `{"task":"test"}`, 401},
		{"wrong method", "GET", pickerRoute, testToken, "", 405},
		{"oversize", "POST", pickerRoute, testToken, `{"full_prompt":"` + strings.Repeat("x", maxBodyBytes) + `"}`, 413},
		{"oversize suffix", "POST", pickerRoute, testToken, `{"task":"test"}` + strings.Repeat(" ", maxBodyBytes), 413},
		{"bad JSON", "POST", pickerRoute, testToken, `{`, 400},
		{"unknown field", "POST", pickerRoute, testToken, `{"task":"test","dispatch":true}`, 400},
		{"extra value", "POST", pickerRoute, testToken, `{"task":"test"} {}`, 400},
		{"trailing junk", "POST", pickerRoute, testToken, `{"task":"test"} junk`, 400},
		{"private audience", "POST", pickerRoute, testToken, `{"task":"test","audience":"dan"}`, 400},
		{"unknown audience", "POST", pickerRoute, testToken, `{"task":"test","audience":"other"}`, 400},
		{"empty task", "POST", pickerRoute, testToken, `{"task":" ","full_prompt":" "}`, 400},
		{"null", "POST", pickerRoute, testToken, `null`, 400},
		{"long task", "POST", pickerRoute, testToken, `{"task":"` + strings.Repeat("x", 4001) + `"}`, 400},
		{"bad priority", "POST", pickerRoute, testToken, `{"task":"test","priority":"invalid"}`, 400},
		{"empty models", "POST", pickerRoute, testToken, `{"task":"test","models":[]}`, 400},
		{"no dispatch", "POST", "/bridge/v1/picker/dispatch", testToken, `{"task":"test"}`, 404},
		{"no ask send", "POST", "/bridge/v1/picker/ask/send", testToken, `{"task":"test"}`, 404},
		{"no sources", "GET", "/bridge/v1/picker/sources/test", testToken, "", 404},
		{"no management proxy", "POST", "/api/picker/recommend", testToken, `{"task":"test"}`, 404},
		{"exact route", "POST", pickerRoute + "/", testToken, `{"task":"test"}`, 404},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := pickerServer(fakePicker(func(context.Context, PickerRequest) (*PickerRecommendation, error) {
				t.Fatal("recommender called for rejected request")
				return nil, nil
			}))
			w := pickerRequest(s, tc.method, tc.path, tc.token, tc.body)
			if w.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", w.Code, tc.status, w.Body.String())
			}
			if tc.status == 405 && w.Header().Get("Allow") != "POST" {
				t.Fatal("missing Allow: POST")
			}
		})
	}
}

func TestPickerRecommendFailures(t *testing.T) {
	cases := []struct {
		name string
		p    PickerRecommender
		code int
		body string
	}{
		{"unwired", nil, 503, "picker_unavailable"},
		{"unavailable", fakePicker(func(context.Context, PickerRequest) (*PickerRecommendation, error) {
			return nil, fmt.Errorf("adapter detail: %w", ErrPickerUnavailable)
		}), 503, "picker_unavailable"},
		{"validation", fakePicker(func(context.Context, PickerRequest) (*PickerRecommendation, error) { return nil, ErrPickerBadRequest }), 400, "bad_request"},
		{"failed", fakePicker(func(context.Context, PickerRequest) (*PickerRecommendation, error) {
			return nil, errors.New("adapter detail")
		}), 502, "picker_failed"},
		{"nil result", fakePicker(func(context.Context, PickerRequest) (*PickerRecommendation, error) { return nil, nil }), 502, "picker_unprojected"},
		{"unprojected", fakePicker(func(context.Context, PickerRequest) (*PickerRecommendation, error) {
			return &PickerRecommendation{Rankings: map[string][]PickerPick{"quality": {{Offering: "test", Why: "unprojected text"}}}}, nil
		}), 502, "picker_unprojected"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := pickerRequest(pickerServer(tc.p), "POST", pickerRoute, testToken, `{"task":"test"}`)
			if w.Code != tc.code || strings.TrimSpace(w.Body.String()) != `{"error":"`+tc.body+`"}` {
				t.Fatalf("unexpected response %d: %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestPickerRecommendTimeoutAndCancellation(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(fmt.Sprintf("canceled=%t", canceled), func(t *testing.T) {
			s := pickerServer(fakePicker(func(ctx context.Context, _ PickerRequest) (*PickerRecommendation, error) {
				<-ctx.Done()
				// Even a late success must not bypass the expired context.
				return &PickerRecommendation{TeamProjected: true}, nil
			}))
			s.pickerTimeout = 10 * time.Millisecond
			r := httptest.NewRequest("POST", pickerRoute, strings.NewReader(`{"task":"test"}`))
			r.Header.Set("Authorization", "Bearer "+testToken)
			want := 504
			if canceled {
				ctx, cancel := context.WithCancel(r.Context())
				cancel()
				r = r.WithContext(ctx)
				want = 408
			}
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			if w.Code != want || s.slots.occupied(false) != 0 {
				t.Fatalf("status %d, want %d; occupied slots %d", w.Code, want, s.slots.occupied(false))
			}
		})
	}
}

func TestPickerRecommendRateAndConcurrency(t *testing.T) {
	var calls atomic.Int32
	s := pickerServer(fakePicker(func(context.Context, PickerRequest) (*PickerRecommendation, error) {
		calls.Add(1)
		return &PickerRecommendation{TeamProjected: true}, nil
	}))
	s.limits.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
	for i := 0; i < rateBurst; i++ {
		if w := pickerRequest(s, "POST", pickerRoute, testToken, `{"task":"test"}`); w.Code != 200 {
			t.Fatal(w.Code)
		}
	}
	w := pickerRequest(s, "POST", pickerRoute, testToken, `{"task":"test"}`)
	if w.Code != 429 || w.Header().Get("Retry-After") == "" || calls.Load() != rateBurst {
		t.Fatal("picker bypassed rate limit")
	}

	started := make(chan struct{}, maxPerPrincipal)
	release := make(chan struct{})
	s = pickerServer(fakePicker(func(ctx context.Context, _ PickerRequest) (*PickerRecommendation, error) {
		started <- struct{}{}
		select {
		case <-release:
			return &PickerRecommendation{TeamProjected: true}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}))
	done := make(chan int, maxPerPrincipal)
	t.Cleanup(func() {
		close(release)
		for i := 0; i < maxPerPrincipal; i++ {
			if code := <-done; code != 200 {
				t.Errorf("in-flight response %d", code)
			}
		}
	})
	for i := 0; i < maxPerPrincipal; i++ {
		go func() { done <- pickerRequest(s, "POST", pickerRoute, testToken, `{"task":"test"}`).Code }()
	}
	for i := 0; i < maxPerPrincipal; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("recommender did not start")
		}
	}
	w = pickerRequest(s, "POST", pickerRoute, testToken, `{"task":"test"}`)
	if w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Fatal("picker bypassed concurrency limit")
	}
}
