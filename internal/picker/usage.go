package picker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Audacity88/eyrie-router/internal/config"
)

// PlanTFY is the pseudo-plan for the team's TrueFoundry gateway: models
// the gateway serves are usable through any API-capable harness (Claude
// Code, Codex CLI, opencode, ...) at no cost to the person.
const PlanTFY = "TrueFoundry gateway (team)"

// ModelUsage is one catalog model's traffic through the team's TrueFoundry
// gateway over UsageWindow, summed over the gateway's routes for it
// (anthropic-primary/..., aws-bedrock/..., claude-max-traffic/...). Counts
// only; no user or prompt data is stored.
type ModelUsage struct {
	Model       string   `json:"model"`
	Requests    int64    `json:"requests"`
	Failures    int64    `json:"failures"`
	MinUsers    int      `json:"min_users"` // largest distinct-user count on one route (a lower bound)
	CostUSD     float64  `json:"cost_usd"`
	P50Latency  float64  `json:"p50_latency_ms"`
	P50TTFT     float64  `json:"p50_ttft_ms"`
	P50TPOT     float64  `json:"p50_tpot_ms"`
	Routes      []string `json:"routes"`
	WindowStart string   `json:"window_start"`
	WindowEnd   string   `json:"window_end"`
}

// UsageRef is the evidence id the ranker cites for a model's gateway usage.
func UsageRef(model string) string { return "usage:tfy:" + model }

var (
	UsageWindow = 30 * 24 * time.Hour
	UsageTTL    = 6 * time.Hour
)

// usageRow is one gateway route's aggregate (raw API row), cached as is so
// mapping to catalog models can change without a refetch.
type usageRow struct {
	ModelName string  `json:"modelName"`
	Total     int64   `json:"total"`
	Users     int     `json:"countDistinctUserEmail"`
	Cost      float64 `json:"sumCostInUSD"`
	Latency   float64 `json:"p50LatencyMs"`
	TTFT      float64 `json:"p50TimeToFirstTokenMs"`
	TPOT      float64 `json:"p50TimePerOutputTokenLatencyMs"`
	Failures  int64   `json:"failures"`
}

type usageCache struct {
	Fetched string     `json:"fetched"`
	Start   string     `json:"start"`
	End     string     `json:"end"`
	Rows    []usageRow `json:"rows"`
}

// UsageSource fetches and caches gateway usage. Requests never wait for
// the gateway: they read the cache, and a stale or missing cache triggers
// one background refresh.
type UsageSource struct {
	Host, Key string
	CachePath string
	client    *http.Client

	mu         sync.Mutex
	cache      *usageCache
	refreshing bool
}

func NewUsageSource(vault *config.KeyVault) *UsageSource {
	if vault == nil {
		vault = config.GetKeyVault()
	}
	key := vault.Get("tfy")
	if key == "" || os.Getenv("EYRIE_PICKER_TFY_USAGE") == "off" {
		return nil
	}
	host := os.Getenv("EYRIE_TFY_HOST")
	if host == "" {
		home, _ := os.UserHomeDir()
		var c struct {
			Host string `json:"host"`
		}
		if b, err := os.ReadFile(filepath.Join(home, ".truefoundry", "credentials.json")); err == nil {
			_ = json.Unmarshal(b, &c)
		}
		host = c.Host
	}
	if host == "" {
		return nil
	}
	home, _ := os.UserHomeDir()
	return &UsageSource{
		Host: strings.TrimRight(host, "/"), Key: key,
		CachePath: filepath.Join(home, ".eyrie", "picker", "usage", "tfy-models.json"),
		client:    &http.Client{Timeout: 90 * time.Second},
	}
}

// Rows returns cached rows (possibly stale or nil) and starts a background
// refresh when the cache is older than UsageTTL.
func (u *UsageSource) Rows() *usageCache {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.cache == nil {
		if b, err := os.ReadFile(u.CachePath); err == nil {
			var c usageCache
			if json.Unmarshal(b, &c) == nil {
				u.cache = &c
			}
		}
	}
	stale := u.cache == nil
	if u.cache != nil {
		t, err := time.Parse(time.RFC3339, u.cache.Fetched)
		stale = err != nil || time.Since(t) > UsageTTL
	}
	if stale && !u.refreshing {
		u.refreshing = true
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			if err := u.Refresh(ctx); err != nil {
				slog.Warn("picker: TrueFoundry usage refresh failed", "error", err)
			}
		}()
	}
	return u.cache
}

// Refresh fetches usage now (two metrics queries, ~15 s) and writes the cache.
func (u *UsageSource) Refresh(ctx context.Context) error {
	defer func() { u.mu.Lock(); u.refreshing = false; u.mu.Unlock() }()
	end := time.Now().UTC().Truncate(time.Hour)
	start := end.Add(-UsageWindow)
	base := func() map[string]any {
		return map[string]any{
			"startTs": start.Format("2006-01-02T15:04:05.000Z"), "endTs": end.Format("2006-01-02T15:04:05.000Z"),
			"datasource": "realModelMetrics", "type": "distribution", "groupBy": []string{"modelName"},
		}
	}
	q := base()
	q["aggregations"] = []map[string]string{
		{"type": "countDistinct", "column": "userEmail"}, {"type": "sum", "column": "costInUSD"},
		{"type": "p50", "column": "latencyMs"}, {"type": "p50", "column": "timeToFirstTokenMs"},
		{"type": "p50", "column": "timePerOutputTokenLatencyMs"},
	}
	rows, err := u.query(ctx, q)
	if err != nil {
		return err
	}
	fq := base()
	fq["filters"] = []map[string]any{{"fieldName": "isFailure", "operator": "EQUAL", "value": true}}
	failRows, err := u.query(ctx, fq)
	if err != nil {
		return err
	}
	fails := map[string]int64{}
	for _, r := range failRows {
		fails[r.ModelName] = r.Total
	}
	for i := range rows {
		rows[i].Failures = fails[rows[i].ModelName]
	}
	c := &usageCache{Fetched: time.Now().UTC().Format(time.RFC3339), Start: start.Format("2006-01-02"), End: end.Format("2006-01-02"), Rows: rows}
	if err := os.MkdirAll(filepath.Dir(u.CachePath), 0o755); err == nil {
		b, _ := json.Marshal(c)
		_ = os.WriteFile(u.CachePath, b, 0o600)
	}
	u.mu.Lock()
	u.cache = c
	u.mu.Unlock()
	slog.Info("picker: TrueFoundry usage refreshed", "routes", len(rows))
	return nil
}

func (u *UsageSource) query(ctx context.Context, body map[string]any) ([]usageRow, error) {
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, "POST", u.Host+"/api/svc/v1/llm-gateway/metrics/query", bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+u.Key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	// Cloudflare in front of the control plane rejects Go's default agent (error 1010).
	req.Header.Set("User-Agent", "eyrie-picker/0.2")
	resp, err := u.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("metrics query returned %d%s", resp.StatusCode, safeErrorCode(rb))
	}
	var out struct {
		Data struct {
			DataPoints []usageRow `json:"dataPoints"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rb, &out); err != nil {
		return nil, err
	}
	return out.Data.DataPoints, nil
}

var (
	gatewayRegion = regexp.MustCompile(`^(global|us|eu|apac)\.`)
	gatewayVendor = regexp.MustCompile(`^(anthropic|openai|google|meta|mistral)\.`)
	gatewayVer    = regexp.MustCompile(`(-v\d+(-\d+)?|-\d{8})$`)
)

// resolveGatewayModel maps a gateway route name to a catalog model id.
func resolveGatewayModel(ix *AliasIndex, name string) string {
	if id := ix.Resolve(name); id != "" {
		return id
	}
	s := name
	if i := strings.LastIndex(s, "/"); i >= 0 {
		s = s[i+1:]
	}
	s = gatewayVendor.ReplaceAllString(gatewayRegion.ReplaceAllString(s, ""), "")
	for i := 0; i < 2; i++ {
		if id := ix.Resolve(s); id != "" {
			return id
		}
		s = gatewayVer.ReplaceAllString(s, "")
	}
	return ""
}

// aggregateUsage folds route rows into per-model usage. Routes where every
// request failed (misspelt or unrouted names) are left out; they say
// nothing about the model.
func aggregateUsage(c *usageCache, ix *AliasIndex) map[string]*ModelUsage {
	out := map[string]*ModelUsage{}
	if c == nil {
		return out
	}
	type wsum struct{ lat, ttft, tpot, wl, wt, wp float64 }
	ws := map[string]*wsum{}
	for _, r := range c.Rows {
		if r.Total == 0 || r.Failures >= r.Total {
			continue
		}
		id := resolveGatewayModel(ix, r.ModelName)
		if id == "" {
			continue
		}
		m := out[id]
		if m == nil {
			m = &ModelUsage{Model: id, WindowStart: c.Start, WindowEnd: c.End}
			out[id] = m
			ws[id] = &wsum{}
		}
		m.Requests += r.Total
		m.Failures += r.Failures
		m.CostUSD += r.Cost
		if r.Users > m.MinUsers {
			m.MinUsers = r.Users
		}
		m.Routes = append(m.Routes, r.ModelName)
		w, n := ws[id], float64(r.Total-r.Failures)
		if r.Latency > 0 {
			w.lat += r.Latency * n
			w.wl += n
		}
		if r.TTFT > 0 {
			w.ttft += r.TTFT * n
			w.wt += n
		}
		if r.TPOT > 0 {
			w.tpot += r.TPOT * n
			w.wp += n
		}
	}
	for id, m := range out {
		w := ws[id]
		if w.wl > 0 {
			m.P50Latency = w.lat / w.wl
		}
		if w.wt > 0 {
			m.P50TTFT = w.ttft / w.wt
		}
		if w.wp > 0 {
			m.P50TPOT = w.tpot / w.wp
		}
		sort.Strings(m.Routes)
	}
	return out
}

// usageText is the ranker's line for one model.
func usageText(name string, m *ModelUsage) string {
	parts := []string{fmt.Sprintf("%s: %s requests by at least %d people", name, compact(m.Requests), m.MinUsers)}
	if m.Requests > 0 && m.CostUSD > 0 {
		parts = append(parts, fmt.Sprintf("average cost $%.3f per request", m.CostUSD/float64(m.Requests)))
	}
	if m.P50TTFT > 0 {
		parts = append(parts, fmt.Sprintf("median time to first token %.1f s", m.P50TTFT/1000))
	}
	// Above ~100 ms/token the median is dominated by short replies and
	// request overhead (Sonnet 5 reads 184 ms), not generation speed.
	if m.P50TPOT > 0 && m.P50TPOT <= 100 {
		parts = append(parts, fmt.Sprintf("median %.0f ms per output token (about %.0f tokens/s)", m.P50TPOT, 1000/m.P50TPOT))
	}
	if m.Requests > 0 {
		parts = append(parts, fmt.Sprintf("%.1f%% of requests failed", 100*float64(m.Failures)/float64(m.Requests)))
	}
	return strings.Join(parts, "; ")
}

func compact(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 10_000:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprintf("%d", n)
}
