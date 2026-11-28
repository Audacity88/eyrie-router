package commander

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/picker/local"
	"github.com/Audacity88/eyrie-router/internal/project"
)

func TestListLocalModelsTool(t *testing.T) {
	calls := 0
	src := local.NewSource()
	dir := t.TempDir()
	src.CandidatesPath = filepath.Join(dir, "c.json")
	os.WriteFile(src.CandidatesPath, []byte(`{"orgs":["a"],"candidates":[{"id":"a/B-7B","family":"B","maker":"A","tools":true,"llmfit_names":["a/B-7B"],"source":"x"}]}`), 0o600)
	src.BenchFile = filepath.Join(dir, "bench.json")
	src.Run = func(ctx context.Context, host string, argv []string) ([]byte, error) {
		calls++
		joined := strings.Join(argv, " ")
		switch {
		case strings.Contains(joined, "model-route"):
			return nil, local.ErrNotInstalled
		case strings.Contains(joined, " list "):
			return []byte(`[{"name":"a/B-7B","provider":"a"}]`), nil
		case strings.Contains(joined, "--use-case reasoning") && strings.Contains(joined, "--profile nvidia-rtx-4090"):
			return []byte(`{"system":{},"models":[{"name":"c/Requant-1B","provider":"c","runtime":"MLX","fit_level":"Perfect","installed":false}]}`), nil
		case strings.Contains(joined, "recommend") && strings.Contains(joined, "--min-fit good") && strings.Contains(joined, "--profile nvidia-rtx-4090") && strings.Contains(joined, "--max-context 16384"):
			return []byte(`{"system":{},"models":[{"name":"a/B-7B","provider":"a","runtime":"llama.cpp","fit_level":"Good","installed":false}]}`), nil
		}
		return nil, fmt.Errorf("unexpected call %s", joined)
	}
	tool := listLocalModelsTool(src)
	if tool.Risk != RiskAuto {
		t.Fatal("list_local_models must be RiskAuto")
	}
	out, err := tool.Execute(context.Background(), map[string]any{"task_type": "reasoning.programmatic", "profile": "nvidia-rtx-4090", "limit": float64(3), "max_context": float64(16384), "include_llmfit_discovery": true})
	if err != nil {
		t.Fatal(err)
	}
	var r struct {
		Offerings []map[string]any `json:"offerings"`
		Warnings  []string         `json:"warnings"`
		UseCase   string           `json:"llmfit_use_case"`
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatal(err)
	}
	if r.UseCase != "reasoning" || len(r.Offerings) != 2 || r.Offerings[0]["id"] != "local.a/b-7b@llama.cpp.profile:nvidia-rtx-4090" || r.Offerings[1]["id"] != "local.c/requant-1b@mlx.profile:nvidia-rtx-4090" {
		t.Fatalf("result = %s", out)
	}
	if reg := NewRegistry(RegistryDeps{}); reg.Get("list_local_models") == nil {
		t.Fatal("list_local_models not registered")
	}
}

// TestLiveListAgents runs list_agents against this machine's real
// discovery (EYRIE_PICKER_LIVE=1). discovery.Run is what the dashboard
// runs every 30 s; like it, it may update instance status files.
func TestLiveListAgents(t *testing.T) {
	if os.Getenv("EYRIE_PICKER_LIVE") != "1" {
		t.Skip("set EYRIE_PICKER_LIVE=1")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	projects, err := project.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	tool := listAgentsTool(func(ctx context.Context) discovery.Result { return discovery.Run(ctx, cfg) }, projects)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	start := time.Now()
	out, err := tool.Execute(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("list_agents took %s", time.Since(start).Round(time.Millisecond))
	var agents []agentSummary
	if err := json.Unmarshal([]byte(out), &agents); err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".zeroclaw", "agents", "fable", "workspace", "eyrie-dot", "model-picker", "lane2c", "live")
	os.MkdirAll(dir, 0o700)
	pretty, _ := json.MarshalIndent(agents, "", "  ")
	_ = os.WriteFile(filepath.Join(dir, "list-agents.json"), pretty, 0o600)
	for _, a := range agents {
		t.Logf("%-24s %-9s alive=%-5v host=%-7s harness=%-17s provider=%-20s model=%s continuity=%d last_used=%+v", a.Name, a.Framework, a.Alive, a.Host, a.Harness, a.Provider, a.Model, len(a.Continuity), a.RouteLastUsed)
	}
	if len(agents) == 0 {
		t.Fatal("no agents discovered")
	}
}
