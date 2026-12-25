package picker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func liveFixtureResponse(o Offering) *Response {
	return &Response{Rankings: map[string][]Pick{"quality": {{Offering: o.ID, Status: "needs_setup"}}}, Offerings: map[string]Offering{o.ID: o}}
}

type liveFixtureTransport func(*http.Request) (*http.Response, error)

func (f liveFixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func liveFixtureFastScorer(t *testing.T) *FastScorerClient {
	t.Helper()
	return &FastScorerClient{URL: "http://fixture.invalid", client: &http.Client{Transport: liveFixtureTransport(func(r *http.Request) (*http.Response, error) {
		var body struct {
			Questions map[string]any `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		answers := map[string]any{}
		for key := range body.Questions {
			answers[key] = map[string]any{"type": "score", "score": 3}
		}
		data, err := json.Marshal(map[string]any{"model": defaultFastScorerModel, "answers": answers})
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(data)))}, nil
	})}}
}

func TestLivePreferenceBeforePreviewAndRanking(t *testing.T) {
	generic := off("m@web", "m", "web", nil, false)
	idle := off("m@cli", "m", "cli", nil, true)
	e, ranker := testEngine(t, []Offering{generic, idle}, nil, reply(`{"offering":"m@cli","why":"fit","basis":[{"kind":"judgement","refs":[]}],`+scores+`}`, ""))
	e.Classifier = fixedClassifier{"writing.edit"}
	e.FastScorer = liveFixtureFastScorer(t)
	state := "ready"
	source := func(_ context.Context, cat *LiveCatalog) error {
		cat.LiveAgents = []LiveAgent{{AgentID: "idle", OfferingID: idle.ID, State: state}}
		cat.Offerings[1].LiveAgents = cat.LiveAgents
		return nil
	}
	req := Request{Task: "edit this paragraph"}
	frozen, err := e.Preview(context.Background(), req)
	if err != nil || len(frozen.Rankings["quality"]) != 1 || frozen.Rankings["quality"][0].Offering != generic.ID {
		t.Fatalf("frozen representative changed: %v", err)
	}
	live, err := e.RecommendWithLive(context.Background(), req, source, true)
	if err != nil || len(live.Rankings["quality"]) != 1 || live.Rankings["quality"][0].Offering != idle.ID || live.Rankings["quality"][0].Status != "ready" {
		t.Fatalf("idle combination missed before preview selection: %v", err)
	}
	live, err = e.RecommendWithLive(context.Background(), req, source, false)
	if err != nil || len(live.Rankings["quality"]) != 1 || live.Rankings["quality"][0].Offering != idle.ID {
		t.Fatalf("idle combination missed before ranking: %v", err)
	}
	if len(ranker.prompts) != 1 || strings.Contains(ranker.prompts[0], generic.ID) || !strings.Contains(ranker.prompts[0], idle.ID) {
		t.Fatal("ranker received a nonpreferred combination")
	}
	for _, next := range []string{"busy", "unreachable"} {
		state = next
		live, err = e.RecommendWithLive(context.Background(), req, source, true)
		if err != nil || len(live.Rankings["quality"]) != 1 || live.Rankings["quality"][0].Offering != generic.ID || live.LiveAgents[0].State != next {
			t.Fatalf("%s target hid a usable alternative: %v", next, err)
		}
	}
	state = "ready"
	req.Surfaces = []string{"web"}
	live, err = e.RecommendWithLive(context.Background(), req, source, true)
	if err != nil || len(live.Rankings["quality"]) != 1 || live.Rankings["quality"][0].Offering != generic.ID {
		t.Fatal("idle combination bypassed the requested surface")
	}
}

func TestLiveStatusFailureAvoidsScoring(t *testing.T) {
	e, ranker := testEngine(t, []Offering{off("m@cli", "m", "cli", nil, true)}, nil)
	e.FastScorer = &FastScorerClient{URL: "http://fixture.invalid", client: &http.Client{Transport: liveFixtureTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("preview scored after status failed")
		return nil, errors.New("unexpected scoring")
	})}}
	source := func(context.Context, *LiveCatalog) error { return errors.New("status unavailable") }
	for _, preview := range []bool{true, false} {
		if result, err := e.RecommendWithLive(context.Background(), Request{Task: "fixture"}, source, preview); err == nil || result != nil {
			t.Fatal("failed status fell back to an answer")
		}
	}
	if len(ranker.prompts) != 0 {
		t.Fatal("ranker called after status failed")
	}
}

func TestLiveEmptySourcePreservesFrozenResults(t *testing.T) {
	e, _ := testEngine(t, []Offering{off("m@cli", "m", "cli", nil, true)}, nil, reply(`{"offering":"m@cli","why":"fit","basis":[{"kind":"judgement","refs":[]}],`+scores+`}`, ""))
	e.FastScorer = liveFixtureFastScorer(t)
	source := func(context.Context, *LiveCatalog) error { return nil }
	req := Request{Task: "write a spec"}
	for _, preview := range []bool{true, false} {
		var frozen *Response
		var err error
		if preview {
			frozen, err = e.Preview(context.Background(), req)
		} else {
			frozen, err = e.RecommendWithLessons(context.Background(), req)
		}
		if err != nil {
			t.Fatal(err)
		}
		live, err := e.RecommendWithLive(context.Background(), req, source, preview)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(frozen.Rankings, live.Rankings) || !reflect.DeepEqual(frozen.Offerings, live.Response.Offerings) || !reflect.DeepEqual(frozen.RuledOut, live.RuledOut) || !reflect.DeepEqual(frozen.Conflicts, live.Conflicts) || !reflect.DeepEqual(frozen.ReadAs, live.ReadAs) {
			t.Fatal("empty live source changed the frozen result")
		}
	}
}

func TestLiveAgentsEligibilityAndPreference(t *testing.T) {
	o := Offering{ID: "live", Model: Model{ID: "m"}, Surface: "cli"}
	for _, state := range []string{"ready", "busy", "unreachable", "unmapped"} {
		cat := NewLiveCatalog(&Catalog{Offerings: []Offering{o}})
		cat.Offerings[0].LiveAgents = []LiveAgent{{AgentID: "stable-id", State: state}}
		original := liveFixtureResponse(o)
		projected, err := ProjectLiveResponse(original, cat, Request{})
		if err != nil {
			t.Fatal(err)
		}
		if (len(projected.Rankings["quality"]) == 1) != (state == "ready") || (len(projected.RuledOut) == 1) != (state != "ready") {
			t.Fatalf("%s eligibility: %+v", state, projected)
		}
		if len(original.Rankings["quality"]) != 1 || original.Rankings["quality"][0].Status != "needs_setup" {
			t.Fatal("frozen response mutated")
		}
	}
	generic := Offering{ID: "generic", Model: Model{ID: "other"}, Surface: "web"}
	busy := Offering{ID: "busy", Model: Model{ID: "busy-model"}, Surface: "cli"}
	cat := NewLiveCatalog(&Catalog{Offerings: []Offering{generic, o, busy}})
	cat.Offerings[1].LiveAgents = []LiveAgent{{AgentID: "idle", State: "ready"}}
	cat.Offerings[2].LiveAgents = []LiveAgent{{AgentID: "running", State: "busy"}}
	original := &Response{Rankings: map[string][]Pick{"quality": {
		{Offering: generic.ID, Status: "ready", TiedWith: []string{busy.ID}},
		{Offering: o.ID, Status: "needs_setup", Scores: map[string]int{"quality": 4}},
		{Offering: busy.ID, Status: "ready"},
	}}, Offerings: map[string]Offering{generic.ID: generic, o.ID: o, busy.ID: busy}}
	projected, err := ProjectLiveResponse(original, cat, Request{})
	if err != nil {
		t.Fatal(err)
	}
	picks := projected.Rankings["quality"]
	if len(picks) != 2 || picks[0].Offering != o.ID || picks[0].Status != "ready" || picks[0].Scores["quality"] != 4 || len(picks[1].TiedWith) != 0 {
		t.Fatalf("idle preference, score or tie drift: %+v", picks)
	}
	if len(projected.Offerings) != 2 || len(projected.Response.Offerings) != 2 {
		t.Fatal("excluded offering retained")
	}
	if len(original.Rankings["quality"][0].TiedWith) != 1 {
		t.Fatal("original ties mutated")
	}
}

func TestLiveCatalogOverlayIsFreshAndFailsClosed(t *testing.T) {
	e, _ := testEngine(t, []Offering{{ID: "live", Model: Model{ID: "m"}, Surface: "cli"}}, nil)
	state, calls := "ready", 0
	source := func(_ context.Context, c *LiveCatalog) error {
		calls++
		c.LiveAgents = []LiveAgent{{AgentID: "stable-id", State: state}}
		c.Offerings[0].LiveAgents = c.LiveAgents
		return nil
	}
	for _, next := range []string{"ready", "busy"} {
		state = next
		cat, err := e.LoadLiveCatalog(context.Background(), source)
		if err != nil || LiveStatus(cat.Offerings[0], Request{}) != next {
			t.Fatalf("stale status %s: %v", next, err)
		}
	}
	if calls != 2 {
		t.Fatal("live status cached across requests")
	}
	source = func(context.Context, *LiveCatalog) error { return errors.New("status unavailable") }
	if cat, err := e.LoadLiveCatalog(context.Background(), source); err == nil || cat != nil {
		t.Fatal("failed status fell back to ready catalog")
	}
}

func TestLiveCatalogDiscardsSavedObservations(t *testing.T) {
	o := Offering{ID: "saved", Model: Model{ID: "m"}, Surface: "cli", Access: Access{API: true}}
	e, _ := testEngine(t, []Offering{o}, nil)
	saved := NewLiveCatalog(&Catalog{Offerings: []Offering{o}})
	saved.LiveAgents = []LiveAgent{{AgentID: "stale-agent", State: "ready"}}
	saved.Offerings[0].LiveAgents = saved.LiveAgents
	data, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.DataDir, "catalog.stub.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	cat, err := e.LoadLiveCatalog(context.Background(), nil)
	if err != nil || len(cat.LiveAgents) != 0 || len(cat.Offerings[0].LiveAgents) != 0 || LiveStatus(cat.Offerings[0], Request{}) == "ready" {
		t.Fatalf("saved observation treated as live: %v", err)
	}
}

func TestRecommendWithLivePreservesFrozenEngineAndNoReplacement(t *testing.T) {
	o := off("m@cli", "m", "cli", nil, true)
	e, _ := testEngine(t, []Offering{o}, nil, reply(`{"offering":"m@cli","why":"fit","basis":[{"kind":"judgement","text":"fit","refs":[]}],"watch_out":null,`+scores+`}`, ""))
	source := func(_ context.Context, cat *LiveCatalog) error {
		cat.LiveAgents = []LiveAgent{{AgentID: "idle", OfferingID: o.ID, State: "ready"}}
		cat.Offerings[0].LiveAgents = cat.LiveAgents
		return nil
	}
	frozen, err := e.Recommend(context.Background(), Request{Task: "write a spec"})
	if err != nil {
		t.Fatal(err)
	}
	if len(frozen.Rankings["quality"]) != 1 || frozen.Rankings["quality"][0].Status != "needs_setup" {
		t.Fatal("frozen entry point changed")
	}
	live, err := e.RecommendWithLive(context.Background(), Request{Task: "write a spec"}, source, false)
	if err != nil || len(live.Rankings["quality"]) != 1 || live.Rankings["quality"][0].Status != "ready" || len(live.Offerings[o.ID].LiveAgents) != 1 {
		t.Fatalf("live integration failed: %v", err)
	}
	// A scored combination changing identity cannot acquire an agent by ID alone.
	for _, change := range []func(*LiveOffering){
		func(o *LiveOffering) { o.Model.ID = "changed-model" },
		func(o *LiveOffering) { o.Harness.ID = "changed-harness" },
		func(o *LiveOffering) { o.Surface = "web" },
	} {
		cat := NewLiveCatalog(&Catalog{Offerings: []Offering{o}})
		change(&cat.Offerings[0])
		cat.Offerings[0].LiveAgents = []LiveAgent{{State: "ready"}}
		if _, err := ProjectLiveResponse(frozen, cat, Request{}); err == nil {
			t.Fatal("catalog drift relabelled scored combination")
		}
	}
	// Never fill an empty ranking with an unscored idle combination.
	cat := NewLiveCatalog(&Catalog{Offerings: []Offering{o}})
	cat.Offerings[0].LiveAgents = []LiveAgent{{State: "ready"}}
	empty := &Response{Rankings: map[string][]Pick{"quality": {}}, Offerings: map[string]Offering{}}
	projected, err := ProjectLiveResponse(empty, cat, Request{})
	if err != nil || len(projected.Rankings["quality"]) != 0 {
		t.Fatal("invented unscored replacement")
	}
}
