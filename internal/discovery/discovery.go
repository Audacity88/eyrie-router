package discovery

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/instance"
)

// WHY package-level singleton: Embedded adapters are stateful (they hold
// a running goroutine, session store, and log buffer). Unlike HTTP-client
// adapters that can be recreated per request, embedded adapters must persist
// across discovery cycles. This map ensures the same adapter is returned
// for a given instance ID. See CLAUDE.md anti-pattern: "Per-request singletons".
var (
	embeddedAdapters   = map[string]*adapter.EmbeddedAdapter{}
	embeddedAdaptersMu sync.RWMutex
)

// Result holds the outcome of a discovery run.
type Result struct {
	Agents []AgentResult
}

type AgentResult struct {
	Agent adapter.DiscoveredAgent
	Alive bool
}

// Run performs agent discovery: scans config files, probes health endpoints,
// and returns all discovered agents with their liveness status.
// Stored tokens from ~/.eyrie/tokens.json are applied automatically.
func Run(ctx context.Context, cfg config.Config) Result {
	return run(ctx, cfg, true)
}

// Observe probes the existing inventory without updating instance lifecycle state.
func Observe(ctx context.Context, cfg config.Config) Result {
	return run(ctx, cfg, false)
}

func run(ctx context.Context, cfg config.Config, recordHealth bool) Result {
	var result Result

	// Stage 1: Scan config files (legacy agents from standard paths)
	discovered := scanConfigFiles(cfg.Discovery.ConfigPaths)

	// Stage 1b: Scan provisioned instances from ~/.eyrie/instances/
	// Embedded instances are handled inline (no config file scanning needed).
	discovered = append(discovered, scanInstances()...)

	// Include manually configured agents
	for _, m := range cfg.Agents {
		host, port := parseURL(m.URL)
		discovered = append(discovered, adapter.DiscoveredAgent{
			Name:      m.Name,
			Framework: m.Framework,
			Host:      host,
			Port:      port,
			Token:     m.Token,
		})
	}

	// Stage 2: Apply stored tokens by identity. Legacy name keys are only
	// safe when exactly one discovered agent has that name.
	nameCounts := make(map[string]int)
	for _, agent := range discovered {
		nameCounts[agent.Name]++
	}
	// Apply stored tokens for agents that don't have one
	if store, err := config.NewTokenStore(); err == nil {
		for i := range discovered {
			if discovered[i].Token == "" {
				discovered[i].Token = store.Get(AgentID(discovered[i]))
				if discovered[i].Token == "" && nameCounts[discovered[i].Name] == 1 {
					discovered[i].Token = store.Get(discovered[i].Name)
				}
			}
		}
	}

	// Stage 3: Probe health endpoints
	if !recordHealth {
		return observeAgents(ctx, discovered)
	}
	instStore, _ := instance.NewStore()
	for _, agent := range discovered {
		// For embedded agents, pass the instance ID so the probe can look up
		// the cached adapter singleton. For all others, pass the host.
		probeHost := agent.Host
		if agent.Framework == adapter.FrameworkEmbedded || agent.Framework == adapter.FrameworkCodex {
			probeHost = AgentID(agent)
		}
		alive := probeAgent(ctx, agent, probeHost)
		result.Agents = append(result.Agents, AgentResult{
			Agent: agent,
			Alive: alive,
		})
		// Codex launches per turn, so its binary probe cannot establish a
		// lifecycle transition. Explicit lifecycle actions own that state.
		if recordHealth && instStore != nil && ManagedInstance(agent) && agent.Framework != adapter.FrameworkCodex {
			if alive {
				// Only write when status actually changes to avoid
				// disk I/O + StatusUpdatedAt churn on every poll cycle.
				if inst, err := instStore.Get(agent.InstanceID); err == nil && inst.Status != instance.StatusRunning {
					if err := instStore.UpdateStatus(agent.InstanceID, instance.StatusRunning); err != nil {
						slog.Debug("failed to update instance status to running", "instance", agent.InstanceID, "error", err)
					}
				}
			} else {
				inst, err := instStore.Get(agent.InstanceID)
				if err != nil {
					slog.Debug("failed to get instance for status check", "instance", agent.InstanceID, "error", err)
				} else if inst.Status == instance.StatusStarting {
					// Give newly started instances 30s to come up before
					// downgrading. Without this grace period, the first
					// discovery poll after "start" would immediately mark
					// the instance as stopped.
					startedAt := inst.StatusUpdatedAt
					if startedAt.IsZero() {
						startedAt = inst.CreatedAt // fallback for instances without StatusUpdatedAt
					}
					if time.Since(startedAt) > 30*time.Second {
						if err := instStore.UpdateStatus(agent.InstanceID, instance.StatusStopped); err != nil {
							slog.Debug("failed to update instance status to stopped", "instance", agent.InstanceID, "error", err)
						}
					}
				} else if inst.Status == instance.StatusRunning {
					if err := instStore.UpdateStatus(agent.InstanceID, instance.StatusStopped); err != nil {
						slog.Debug("failed to update instance status to stopped", "instance", agent.InstanceID, "error", err)
					}
				}
			}
		}
	}

	return result
}

// Status observations use at most four simultaneous probes, each with its own
// deadline. Preserve inventory order and every row when a gateway times out.
func observeAgents(ctx context.Context, agents []adapter.DiscoveredAgent) Result {
	result := Result{Agents: make([]AgentResult, len(agents))}
	for i, agent := range agents {
		result.Agents[i].Agent = agent
	}
	jobs := make(chan int)
	var workers sync.WaitGroup
	for range min(4, len(agents)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for i := range jobs {
				agent := agents[i]
				host := agent.Host
				if agent.Framework == adapter.FrameworkEmbedded || agent.Framework == adapter.FrameworkCodex {
					host = AgentID(agent)
				}
				probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				result.Agents[i].Alive = probeAgent(probeCtx, agent, host)
				cancel()
			}
		}()
	}
	for i := range agents {
		jobs <- i
	}
	close(jobs)
	workers.Wait()
	return result
}

// scanInstances reads all provisioned instances from ~/.eyrie/instances/
// and returns them as discovered agents, using the instance name instead of
// the hardcoded framework name.
func scanInstances() []adapter.DiscoveredAgent {
	store, err := instance.NewStore()
	if err != nil {
		slog.Debug("failed to open instance store", "error", err)
		return nil
	}

	instances, err := store.List()
	if err != nil {
		slog.Debug("failed to list instances", "error", err)
		return nil
	}

	var agents []adapter.DiscoveredAgent
	for _, inst := range instances {
		// Skip instances whose framework binary is no longer installed.
		// After uninstalling a framework the instance metadata lingers —
		// without this check the sidebar keeps showing a stale framework.
		if !agentBinaryExists(inst.Framework, inst.ConfigPath) {
			continue
		}

		// Embedded and Codex agents don't expose a framework gateway to scan —
		// they are discovered directly from the instance metadata.
		if inst.Framework == adapter.FrameworkEmbedded || inst.Framework == adapter.FrameworkCodex {
			agents = append(agents, adapter.DiscoveredAgent{
				Name:        inst.Name,
				DisplayName: inst.DisplayName,
				Framework:   inst.Framework,
				Host:        "127.0.0.1",
				Port:        0, // No gateway port
				ConfigPath:  inst.ConfigPath,
				InstanceID:  inst.ID,
			})
			continue
		}

		// Determine framework from config file extension
		expanded := config.ExpandHome(inst.ConfigPath)
		if _, err := os.Stat(expanded); err != nil {
			continue
		}

		ext := filepath.Ext(expanded)
		var agent *adapter.DiscoveredAgent

		switch ext {
		case ".toml":
			agent, err = scanZeroClawConfig(expanded)
		case ".json":
			// Try PicoClaw first (discriminated by channels.pico field), fall through to OpenClaw
			if data, readErr := os.ReadFile(expanded); readErr == nil && isPicoClawConfig(data) {
				agent, err = scanPicoClawConfig(expanded, data)
			} else {
				agent, err = scanOpenClawConfig(expanded)
			}
		case ".yaml", ".yml":
			agent, err = scanYAMLConfig(expanded)
		default:
			continue
		}

		if err != nil {
			slog.Debug("failed to scan instance config", "instance", inst.Name, "error", err)
			continue
		}
		if agent == nil {
			slog.Debug("scan returned nil agent for instance", "instance", inst.Name)
			continue
		}

		// Override the hardcoded name with the instance name and set instance ID
		agent.Name = inst.Name
		agent.DisplayName = inst.DisplayName
		agent.InstanceID = inst.ID
		agents = append(agents, *agent)
	}
	return agents
}

func scanConfigFiles(paths []string) []adapter.DiscoveredAgent {
	var agents []adapter.DiscoveredAgent
	seen := make(map[string]bool)

	for _, path := range paths {
		expanded := CanonicalConfigPath(path)
		if seen[expanded] {
			continue
		}
		seen[expanded] = true

		var agent *adapter.DiscoveredAgent
		var err error

		if strings.HasSuffix(expanded, ".toml") {
			agent, err = scanZeroClawConfig(expanded)
		} else if strings.HasSuffix(expanded, ".json") {
			// Try PicoClaw first (discriminated by channels.pico field), fall through to OpenClaw
			if data, readErr := os.ReadFile(expanded); readErr == nil && isPicoClawConfig(data) {
				agent, err = scanPicoClawConfig(expanded, data)
			} else {
				agent, err = scanOpenClawConfig(expanded)
			}
		} else if strings.HasSuffix(expanded, ".yaml") || strings.HasSuffix(expanded, ".yml") {
			agent, err = scanYAMLConfig(expanded)
		} else {
			slog.Debug("skipping unknown config format", "path", path)
			continue
		}

		if err != nil {
			slog.Debug("failed to scan config", "path", path, "error", err)
			continue
		}
		if agent == nil {
			continue
		}

		// Skip frameworks whose binary is missing — config exists but the
		// framework was never installed or was uninstalled. Without this,
		// a stale config file causes a red dot in the sidebar.
		if !agentBinaryExists(agent.Framework, agent.ConfigPath) {
			continue
		}

		agent.InstanceID = ConfigInstanceID(agent.ConfigPath)
		agents = append(agents, *agent)
	}

	return agents
}

func parseURL(rawURL string) (host string, port int) {
	host = "127.0.0.1"
	port = 0

	// Strip scheme
	u := rawURL
	for _, prefix := range []string{"http://", "https://", "ws://", "wss://"} {
		u = strings.TrimPrefix(u, prefix)
	}

	// Split host:port
	if idx := strings.LastIndex(u, ":"); idx >= 0 {
		host = u[:idx]
		for _, c := range u[idx+1:] {
			if c >= '0' && c <= '9' {
				port = port*10 + int(c-'0')
			} else {
				break
			}
		}
	} else {
		host = u
	}

	return host, port
}

// NewAgent creates an adapter.Agent from a discovered agent.
func NewAgent(d adapter.DiscoveredAgent) adapter.Agent {
	id := AgentID(d)
	switch d.Framework {
	case adapter.FrameworkZeroClaw:
		return adapter.NewZeroClawAdapter(
			id, d.Name, d.URL(), d.Token, d.ConfigPath,
		)
	case adapter.FrameworkOpenClaw:
		return adapter.NewOpenClawAdapter(
			id, d.Name, d.Host, d.Port, d.Token, d.ConfigPath,
		)
	case adapter.FrameworkPicoClaw:
		return adapter.NewPicoClawAdapter(
			id, d.Name, d.Host, d.Port, d.Token, d.ConfigPath,
		)
	case adapter.FrameworkHermes:
		binaryPath := config.ExpandHome("~/.local/bin/hermes")
		return adapter.NewHermesAdapter(
			id, d.Name, d.ConfigPath, binaryPath,
		)
	case adapter.FrameworkEmbedded:
		// Return the cached adapter if it exists — embedded adapters are
		// stateful singletons that must persist across discovery cycles.
		embeddedAdaptersMu.Lock()
		if existing, ok := embeddedAdapters[id]; ok {
			embeddedAdaptersMu.Unlock()
			return existing
		}
		workspacePath := ""
		if d.ConfigPath != "" {
			workspacePath = filepath.Join(filepath.Dir(d.ConfigPath), "workspace")
		}
		a := adapter.NewEmbeddedAdapter(id, d.Name, d.ConfigPath, workspacePath)
		a.SetVault(config.GetKeyVault())
		embeddedAdapters[id] = a
		embeddedAdaptersMu.Unlock()
		return a
	case adapter.FrameworkCodex:
		workspacePath := ""
		if d.ConfigPath != "" {
			workspacePath = filepath.Join(filepath.Dir(d.ConfigPath), "workspace")
		}
		return adapter.NewCodexAdapter(id, d.Name, d.ConfigPath, workspacePath)
	default:
		return adapter.NewZeroClawAdapter(
			id, d.Name, d.URL(), d.Token, d.ConfigPath,
		)
	}
}

// frameworkBinaryExists returns true if the framework's binary can be found on
// disk. Embedded agents always return true (they run in-process).
func frameworkBinaryExists(framework string) bool {
	var binaryName string
	switch framework {
	case adapter.FrameworkZeroClaw:
		_, err := config.ResolveZeroClawBinary()
		return err == nil
	case adapter.FrameworkOpenClaw:
		binaryName = "openclaw"
	case adapter.FrameworkPicoClaw:
		binaryName = "picoclaw"
	case adapter.FrameworkHermes:
		binaryName = "hermes"
	case adapter.FrameworkEmbedded:
		return true // in-process, no binary needed
	case adapter.FrameworkCodex:
		// v0 spike: EYRIE_CODEX_BINARY names a wrapper (e.g. ssh to the
		// remote machine's codex) when no local codex is installed.
		if v := os.Getenv("EYRIE_CODEX_BINARY"); v != "" {
			_, err := os.Stat(v)
			return err == nil
		}
		binaryName = "codex"
	default:
		return true // unknown framework — don't filter
	}
	resolved := config.LookPathEnriched(binaryName)
	if filepath.IsAbs(resolved) {
		_, err := os.Stat(resolved)
		return err == nil
	}
	_, err := exec.LookPath(binaryName)
	return err == nil
}
