package discovery

import (
	"context"
	"encoding/json"
	"os"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/instance"
)

// agentBinaryExists is frameworkBinaryExists with one addition for Codex:
// when EYRIE_CODEX_BINARY is unset, the agent's own config.json may name
// the binary (binary_path, e.g. Coordinator's ssh wrapper to the remote machine).
// Without this a Codex instance whose runtime is only reachable through
// its wrapper disappears from discovery unless the env var is set.
// The env var still wins (frameworkBinaryExists checks it first).
func agentBinaryExists(framework, configPath string) bool {
	if framework == adapter.FrameworkCodex && os.Getenv("EYRIE_CODEX_BINARY") == "" && configPath != "" {
		if data, err := os.ReadFile(config.ExpandHome(configPath)); err == nil {
			var cfg struct {
				BinaryPath string `json:"binary_path"`
			}
			if json.Unmarshal(data, &cfg) == nil && cfg.BinaryPath != "" {
				if _, err := os.Stat(config.ExpandHome(cfg.BinaryPath)); err == nil {
					return true
				}
			}
		}
	}
	return frameworkBinaryExists(framework)
}

// Codex has no persistent gateway. Managed instances require an enabled
// lifecycle as well as an available binary; turn busy state is separate.
// Unmanaged Codex agents retain the binary-availability probe.
func probeAgent(ctx context.Context, agent adapter.DiscoveredAgent, probeHost string) bool {
	if agent.Framework == adapter.FrameworkCodex {
		if agent.InstanceID != "" {
			store, err := instance.NewStore()
			if err != nil {
				return false
			}
			inst, err := store.Get(agent.InstanceID)
			if err != nil || inst.Framework != adapter.FrameworkCodex ||
				(inst.Status != instance.StatusRunning && inst.Status != instance.StatusStarting) {
				return false
			}
		}
		return agentBinaryExists(agent.Framework, agent.ConfigPath)
	}
	return probeHealth(ctx, agent.Framework, probeHost, agent.Port)
}
