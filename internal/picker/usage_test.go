package picker

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestUsageAggregateAndGatewayStatus(t *testing.T) {
	c := &Catalog{Offerings: []Offering{
		{ID: "a@cli", Model: Model{ID: "claude-opus-5-5", Name: "Claude Opus 5.5", Aliases: []string{"claude-opus-5-5"}}, Surface: "cli", Access: Access{API: true, Plans: []string{"Claude Pro"}}},
		{ID: "a@web", Model: Model{ID: "claude-opus-5-5", Name: "Claude Opus 5.5"}, Surface: "web", Access: Access{Plans: []string{"Claude Pro"}}},
		{ID: "h@cli", Model: Model{ID: "claude-haiku-4-5", Name: "Claude Haiku 4.5", Aliases: []string{"claude-haiku-4-5"}}, Surface: "cli", Access: Access{API: true}},
	}}
	ix := NewAliasIndex(c)
	cache := &usageCache{Start: "2026-09-07", End: "2026-10-07", Rows: []usageRow{
		{ModelName: "anthropic-primary/claude-opus-5-5", Total: 1000, Users: 40, Cost: 100, TPOT: 10, TTFT: 2000, Failures: 10},
		{ModelName: "aws-bedrock/global.anthropic.claude-opus-5-5", Total: 1000, Users: 30, Cost: 200, TPOT: 20, TTFT: 3000, Failures: 0},
		{ModelName: "anthropic-primary/claude-haiku-4-5-20251001", Total: 50, Users: 3, Cost: 1},
		{ModelName: "claude-opus-5-5", Total: 99, Failures: 99}, // unrouted name: all failed
		{ModelName: "mystery/unknown-9", Total: 5},
	}}
	u := aggregateUsage(cache, ix)
	m := u["claude-opus-5-5"]
	if m == nil || m.Requests != 2000 || m.Failures != 10 || m.MinUsers != 40 || m.CostUSD != 300 || len(m.Routes) != 2 {
		t.Fatalf("opus usage %+v", m)
	}
	if m.P50TPOT < 14.9 || m.P50TPOT > 15.1 {
		t.Errorf("weighted TPOT %.2f", m.P50TPOT)
	}
	if u["claude-haiku-4-5"] == nil || len(u) != 2 {
		t.Errorf("haiku dated route not resolved or extra models: %v", u)
	}
	if txt := usageText("Claude Opus 5.5", m); !strings.Contains(txt, "2.0k requests by at least 40") || !strings.Contains(txt, "0.5% of requests failed") {
		t.Errorf("usage text: %s", txt)
	}
	r := Request{HavePlans: []string{PlanGateway}, gateway: map[string]bool{"claude-opus-5-5": true}}
	if s := Status(c.Offerings[0], r); s != "ready" {
		t.Errorf("gateway API offering status %s", s)
	}
	if s := Status(c.Offerings[1], r); s != "needs_plan" {
		t.Errorf("web offering must not be ready via the gateway: %s", s)
	}
	r.OnlyPlans = []string{PlanGateway}
	keep, _ := Filter(c.Offerings, r)
	if len(keep) != 1 || keep[0].ID != "a@cli" {
		t.Errorf("only_plans=gateway kept %+v", keep)
	}
	v := &validator{usage: map[string]bool{UsageRef("claude-opus-5-5"): true}}
	if e := v.basisError(Basis{Kind: "team_usage", Text: "t", Refs: []string{UsageRef("claude-opus-5-5")}}); e != "" {
		t.Errorf("usage ref rejected as team_usage: %s", e)
	}
	if e := v.basisError(Basis{Kind: "own_data", Text: "t", Refs: []string{UsageRef("claude-opus-5-5")}}); e == "" {
		t.Error("team-wide usage accepted as the user's own data")
	}
	if e := v.basisError(Basis{Kind: "team_note", Text: "t", Refs: []string{UsageRef("claude-opus-5-5")}}); e == "" {
		t.Error("usage ref accepted as a team note")
	}
}

// TestUsageLive fetches real gateway usage (network). Gated.
func TestUsageLive(t *testing.T) {
	if os.Getenv("EYRIE_PICKER_Gateway_LIVE") != "1" {
		t.Skip("set EYRIE_PICKER_Gateway_LIVE=1")
	}
	src := NewUsageSource(nil)
	if src == nil {
		t.Fatal("no Gateway key")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := src.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	cat, _, err := LoadCatalog(repoRoot(t) + "/data/picker")
	if err != nil {
		t.Fatal(err)
	}
	ix := NewAliasIndex(cat)
	u := aggregateUsage(src.cache, ix)
	var unmapped []string
	var reqMapped, reqAll int64
	for _, r := range src.cache.Rows {
		reqAll += r.Total
		if resolveGatewayModel(ix, r.ModelName) == "" {
			if r.Total > 1000 && r.Failures < r.Total {
				unmapped = append(unmapped, r.ModelName)
			}
		} else {
			reqMapped += r.Total
		}
	}
	for id, m := range u {
		t.Logf("%s: %s", id, usageText(id, m))
	}
	t.Logf("USAGE_LIVE_OK routes=%d models=%d mapped %.1f%% of requests; unmapped >1k: %v", len(src.cache.Rows), len(u), 100*float64(reqMapped)/float64(reqAll), unmapped)
}
