package picker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPreviewScorersAndFamily(t *testing.T) {
	cheap, dear := 0.5, 10.0
	api := Offering{Surface: "api", Access: Access{API: true, Price: &Price{InputUSDPerMTok: &cheap}}}
	pricey := Offering{Surface: "cli", Access: Access{API: true, Plans: []string{"Pro"}, Price: &Price{InputUSDPerMTok: &dear}, PlanPrices: map[string]*float64{"Pro": f64(20)}}}
	web := Offering{Surface: "web", Access: Access{Plans: []string{"Free", "Pro"}, PlanPrices: map[string]*float64{"Free": f64(0), "Pro": f64(20)}}}
	loc := Offering{Surface: "local", Access: Access{Local: map[string]any{"host": "mini", "speed": map[string]any{"tok_s": 45.0}}}}
	if priceScore(api, Request{}) != 5 || priceScore(pricey, Request{}) != 2 || priceScore(web, Request{}) != 5 || priceScore(loc, Request{}) != 5 {
		t.Errorf("price scores %d %d %d %d", priceScore(api, Request{}), priceScore(pricey, Request{}), priceScore(web, Request{}), priceScore(loc, Request{}))
	}
	u := map[string]*ModelUsage{"m": {P50TPOT: 10}}
	api.Model.ID = "m"
	if speedScore(api, u) != 5 || speedScore(loc, u) != 3 || speedScore(web, u) != 3 {
		t.Errorf("speed scores")
	}
	if privacyScore(loc) != 4 || privacyScore(api) != 1 {
		t.Errorf("privacy scores")
	}
	ix := NewAliasIndex(ambCatalog())
	reps := []Offering{{ID: "a", Model: Model{ID: "claude-opus-5"}}, {ID: "b", Model: Model{ID: "claude-opus-5-5"}}, {ID: "c", Model: Model{ID: "claude-fable-5"}}}
	got := newestInFamily(reps, ix)
	if len(got) != 2 || got[0].ID != "b" || got[1].ID != "c" {
		t.Errorf("newest in family: %+v", got)
	}
}

func TestPreviewWithFakeFastScorer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Questions map[string]any `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		ans := map[string]any{}
		i := 0.0
		for k := range body.Questions {
			s := 4.0 - i
			ans[k] = map[string]any{"type": "score", "score": s}
			i++
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": defaultFastScorerModel, "answers": ans})
	}))
	defer srv.Close()
	offs := []Offering{off("a@web", "m-a", "web", nil, false), off("b@cli", "m-b", "cli", nil, true), off("c@web", "m-c", "web", nil, false)}
	e, _ := testEngine(t, offs, nil)
	e.FastScorer = &FastScorerClient{URL: srv.URL, Key: "k", client: srv.Client()}
	resp, err := e.Preview(context.Background(), Request{Task: "write a spec", Surfaces: []string{"web", "desktop", "cli", "local"}})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Meta.Preview || len(resp.Rankings["quality"]) == 0 {
		t.Fatalf("preview: %+v", resp.Rankings)
	}
	for _, p := range resp.Rankings["quality"] {
		if _, ok := resp.Offerings[p.Offering]; !ok {
			t.Errorf("preview pick %s missing from offerings", p.Offering)
		}
		if p.Scores["quality"] < 1 || p.Scores["quality"] > 5 {
			t.Errorf("quality out of range: %+v", p.Scores)
		}
	}
}
