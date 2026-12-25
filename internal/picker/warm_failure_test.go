package picker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// picker: warm start and failure rehearsal. Fixtures only.

// An unreachable local worker (the inventory call hangs) costs at most
// LocalTimeout and the request still returns eligible cloud picks.
func TestOfflineMiniStillYieldsPicks(t *testing.T) {
	e, _ := testEngine(t, []Offering{off("o@web", "opus", "web", nil, true)}, nil,
		reply(`{"offering":"o@web","scores":{"quality":5,"price":2,"speed":3,"privacy":2},"why":"cloud","basis":[{"kind":"judgement","refs":[]}]}`, ""))
	e.LocalTimeout = 150 * time.Millisecond
	e.Local = func(ctx context.Context, _ string, _ bool) ([]byte, error) {
		<-ctx.Done() // the mini never answers
		return nil, ctx.Err()
	}
	t0 := time.Now()
	resp, err := e.Recommend(context.Background(), Request{Task: "Implement the feature from the spec", Priority: "quality"})
	took := time.Since(t0)
	if err != nil {
		t.Fatalf("offline mini failed the request: %v", err)
	}
	if len(resp.Rankings["quality"]) == 0 {
		t.Fatal("no eligible picks with the mini offline")
	}
	if took > 2*time.Second {
		t.Errorf("request took %v; the inventory bound (150ms) was not applied", took)
	}
	if took < 150*time.Millisecond {
		t.Errorf("request took %v, less than the bound; the fake inventory never ran", took)
	}
}

// No ranker key: Recommend fails fast with ErrRankerUnavailable and makes
// no call; the preview still works on the same engine.
func TestMissingRankerKeyKeepsPreview(t *testing.T) {
	e, _ := testEngine(t, []Offering{off("a@web", "m-a", "web", nil, false), off("b@cli", "m-b", "cli", nil, true)}, nil)
	e.Ranker = nil
	e.RankerErr = errors.New("no OpenRouter API key in vault")
	var calls atomic.Int32
	e.Classifier = countingClassifier{n: &calls}
	_, err := e.Recommend(context.Background(), Request{Task: "write a spec", Priority: "quality"})
	if !errors.Is(err, ErrRankerUnavailable) || !strings.Contains(err.Error(), "OpenRouter") {
		t.Fatalf("err = %v; want ErrRankerUnavailable naming the missing key", err)
	}
	if calls.Load() != 0 {
		t.Errorf("classifier called %d times before failing on the missing ranker", calls.Load())
	}
	e.FastScorer = fakeFastScorer(t)
	p, err := e.Preview(context.Background(), Request{Task: "write a spec", Surfaces: []string{"web", "cli"}})
	if err != nil || len(p.Rankings["quality"]) == 0 {
		t.Fatalf("preview with no ranker: %v %+v", err, p)
	}
	// A request naming a ranker is refused the same way, not with a panic.
	if _, _, err := e.rankerFor(""); !errors.Is(err, ErrRankerUnavailable) {
		t.Errorf("rankerFor with no ranker: %v", err)
	}
}

type countingClassifier struct{ n *atomic.Int32 }

func (c countingClassifier) Name() string { return "counting" }
func (c countingClassifier) Classify(context.Context, string) ([]string, CallStat, error) {
	c.n.Add(1)
	return []string{"coding.spec"}, CallStat{Purpose: "classify"}, nil
}

// Cost is a total only when every call is priced; a mix is a labelled
// lower bound; none priced is unknown. Latency is measured, ranker named.
func TestCostAndTimingMetadata(t *testing.T) {
	p := func(v float64) *float64 { return &v }
	cases := []struct {
		name     string
		calls    []CallStat
		total    *float64
		atLeast  *float64
		unpriced int
	}{
		{"all priced", []CallStat{{CostUSD: p(0.002)}, {CostUSD: p(0.003)}}, p(0.005), nil, 0},
		{"mixed", []CallStat{{CostUSD: p(0.002)}, {}}, nil, p(0.002), 1},
		{"none priced", []CallStat{{}, {}}, nil, nil, 2},
		{"no calls", nil, nil, nil, 0},
	}
	e := &Engine{}
	for _, c := range cases {
		resp := &Response{Meta: Meta{Calls: c.calls}}
		e.finish(resp, time.Now().Add(-40*time.Millisecond), 0)
		eq := func(a, b *float64) bool { return (a == nil) == (b == nil) && (a == nil || abs(*a-*b) < 1e-9) }
		if !eq(resp.Meta.CostUSD, c.total) || !eq(resp.Meta.CostAtLeastUSD, c.atLeast) || resp.Meta.UnpricedCalls != c.unpriced {
			t.Errorf("%s: cost %v at_least %v unpriced %d", c.name, resp.Meta.CostUSD, resp.Meta.CostAtLeastUSD, resp.Meta.UnpricedCalls)
		}
		if resp.Meta.LatencyMS < 40 {
			t.Errorf("%s: latency %d ms, not measured from t0", c.name, resp.Meta.LatencyMS)
		}
	}
	// The response names the ranker that actually wrote it.
	e2, _ := testEngine(t, []Offering{off("o@web", "opus", "web", nil, true)}, nil,
		reply(`{"offering":"o@web","scores":{"quality":5,"price":2,"speed":3,"privacy":2},"why":"x","basis":[{"kind":"judgement","refs":[]}]}`, ""))
	resp, err := e2.Recommend(context.Background(), Request{Task: "Implement the feature from the spec", Priority: "quality"})
	if err != nil || resp.Meta.Model != "fake" {
		t.Errorf("meta.model %q (err %v); want the ranker that ran", resp.Meta.Model, err)
	}
}

func abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

// WarmUp asks for the page's first request shape and is bounded.
func TestWarmUpBoundedAndShape(t *testing.T) {
	var gotType string
	var gotCands bool
	e := &Engine{LocalTimeout: 100 * time.Millisecond, Local: func(ctx context.Context, tt string, wc bool) ([]byte, error) {
		gotType, gotCands = tt, wc
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	t0 := time.Now()
	e.WarmUp(context.Background())
	if d := time.Since(t0); d > time.Second || d < 100*time.Millisecond {
		t.Errorf("warm-up took %v; want about the 100ms bound", d)
	}
	if gotType != "" || !gotCands {
		t.Errorf("warm-up asked (%q, %v); want the shared-cache shape (\"\", true)", gotType, gotCands)
	}
	(&Engine{}).WarmUp(context.Background()) // no inventory: no-op, no panic
}

// fakeFastScorer is a FastScorer server that scores every question 4.
func fakeFastScorer(t *testing.T) *FastScorerClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Questions map[string]any `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		ans := map[string]any{}
		for k := range body.Questions {
			ans[k] = map[string]any{"type": "score", "score": 4.0}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": defaultFastScorerModel, "answers": ans})
	}))
	t.Cleanup(srv.Close)
	return &FastScorerClient{URL: srv.URL, Key: "k", client: srv.Client()}
}

// The setup hint names the configured provider, never a key, and doesn't
// ask for an OpenRouter key when that can't help.
func TestRankerSetupHintFollowsProvider(t *testing.T) {
	for prov, want := range map[string]string{
		"":           "OpenRouter key",
		"openrouter": "OpenRouter key",
		"anthropic":  "Anthropic key",
		"bogus":      "not one the picker supports",
	} {
		t.Setenv("EYRIE_COMMANDER_PROVIDER", prov)
		h := RankerSetupHint()
		if !strings.Contains(h, want) {
			t.Errorf("provider %q: hint %q lacks %q", prov, h, want)
		}
		if prov != "" && prov != "openrouter" && strings.Contains(h, "OpenRouter") {
			t.Errorf("provider %q: hint asks for OpenRouter: %q", prov, h)
		}
		if strings.Contains(h, "bogus") {
			t.Errorf("hint echoes the raw setting: %q", h)
		}
	}
}
