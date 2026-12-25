package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/manager"
	"github.com/Audacity88/eyrie-router/internal/project"
)

// lockCodexLifecycle serializes admission changes and their persisted status
// across every managed lifecycle route. Use the storage ID, never the alias.
// The returned release is idempotent so callers can defer it on error paths
// and release early before work outside the lifecycle transition.
// Callers must hold it through deletion too, so a waiting Start cannot reopen
// admission on metadata removed by a concurrent destructive action.
func (s *Server) lockCodexLifecycle(framework, id string) (func(), error) {
	if framework != adapter.FrameworkCodex || id == "" {
		return func() {}, nil
	}
	value, _ := s.codexLifecycleLocks.LoadOrStore(id, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	if s.instanceStore == nil {
		mu.Unlock()
		return nil, errors.New("instance store unavailable")
	}
	// A route may have resolved its target before waiting for this lock.
	if _, err := s.instanceStore.Get(id); err != nil {
		mu.Unlock()
		return nil, errors.New("failed to persist instance lifecycle")
	}
	return sync.OnceFunc(mu.Unlock), nil
}

func (s *Server) findInstanceLifecycleAgent(ctx context.Context, inst instance.Instance) (adapter.Agent, error) {
	// Discovery omits unavailable binaries, but a managed Codex instance
	// must still be stoppable. Keep its storage ID to reach active turns.
	if inst.Framework == adapter.FrameworkCodex {
		return discovery.NewAgent(adapter.DiscoveredAgent{
			Name: inst.Name, Framework: inst.Framework, ConfigPath: inst.ConfigPath, InstanceID: inst.ID,
		}), nil
	}
	return s.findAgentAnyState(ctx, inst.Name)
}

// stopInstanceBeforeDelete closes turn admission and waits for active Codex
// runs to exit before their metadata or project references can be removed.
func (s *Server) stopInstanceBeforeDelete(ctx context.Context, inst instance.Instance,
	execute func(context.Context, string, string, manager.LifecycleAction) error) error {
	if !lifecycleViaAdapter(inst.Framework) {
		err := execute(ctx, inst.Framework, inst.ConfigPath, manager.ActionStop)
		// An uninstalled CLI cannot stop anything. Allow cleanup only when
		// independent runtime evidence confirms this managed instance is inactive.
		if (errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist)) &&
			confirmedInactiveForDelete(ctx, inst) {
			return nil
		}
		return err
	}
	agent, err := s.findInstanceLifecycleAgent(ctx, inst)
	if err != nil {
		return err
	}
	if err := agent.Stop(ctx); err != nil {
		return err
	}
	// If reference cleanup or deletion fails, a new server must still see
	// this instance as held, even without the in-memory admission guard.
	if err := s.instanceStore.UpdateStatus(inst.ID, instance.StatusStopped); err != nil {
		return errors.New("failed to persist instance lifecycle")
	}
	return nil
}

// Generic lifecycle calls have no project target identity. Refuse starts and
// restarts of bound runtimes rather than infer a binding or bypass its checks.
// Stops remain available even when a binding no longer permits execution.
func (s *Server) checkGenericLifecycle(d adapter.DiscoveredAgent, action manager.LifecycleAction) error {
	if action == manager.ActionStop {
		return nil
	}
	if s.projectStore == nil {
		return fmt.Errorf("%w: project store unavailable", project.ErrTargetBlocked)
	}
	projects, err := s.projectStore.List()
	if err != nil {
		return fmt.Errorf("%w: cannot check project bindings", project.ErrTargetBlocked)
	}
	path := discovery.CanonicalConfigPath(d.ConfigPath)
	for _, p := range projects {
		for _, b := range p.TargetBindings {
			bound := d.InstanceID != "" && d.InstanceID == b.RuntimeInstanceID
			bindingPath := b.ConfigPath
			if bindingPath == "" && s.instanceStore != nil {
				if inst, err := s.instanceStore.Get(b.RuntimeInstanceID); err == nil {
					bindingPath = inst.ConfigPath
				}
			}
			if path != "" && bindingPath != "" && path == discovery.CanonicalConfigPath(bindingPath) {
				bound = true
			}
			if bound {
				return fmt.Errorf("%w: runtime has a project binding; use POST /api/projects/%s/targets/%s/launch", project.ErrTargetBlocked, p.ID, b.AgentID)
			}
		}
	}
	return nil
}

func confirmedInactiveForDelete(ctx context.Context, inst instance.Instance) bool {
	if inst.Framework != adapter.FrameworkHermes && inst.Framework != adapter.FrameworkPicoClaw {
		return false
	}
	if inst.Status != instance.StatusCreated && inst.Status != instance.StatusStopped {
		return false
	}
	configPath := inst.ConfigPath // The manager passes this exact argument.
	if !filepath.IsAbs(configPath) || !inactivePID(inst.PID) {
		return false
	}
	// Hermes can leave a PID file even when the CLI has been removed. An
	// unreadable or malformed file is uncertain, not proof of inactivity.
	data, err := os.ReadFile(filepath.Join(filepath.Dir(configPath), "gateway.pid"))
	if err == nil {
		var record struct{ PID int }
		if err := json.Unmarshal(data, &record); err != nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				return false
			}
			record.PID = pid
		}
		if record.PID <= 0 || !inactivePID(record.PID) {
			return false
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	// Match the exact config argument, including shell-quoted paths and
	// --config=path, without confusing a sibling config or regex characters.
	output, err := exec.CommandContext(ctx, "pgrep", "-f", configProcessPattern(configPath)).CombinedOutput()
	var exitErr *exec.ExitError
	return ctx.Err() == nil && len(output) == 0 && errors.As(err, &exitErr) && exitErr.ExitCode() == 1
}

func inactivePID(pid int) bool {
	if pid == 0 {
		return true // No recorded PID; the config-scoped process check is required.
	}
	return pid > 0 && errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

func configProcessPattern(configPath string) string {
	return `(^|[[:space:]"'=])` + regexp.QuoteMeta(configPath) + `([[:space:]"']|$)`
}

// lifecycleViaAdapter reports frameworks whose start/stop/restart must go
// through the adapter because the manager's handlers for them are no-ops.
func lifecycleViaAdapter(framework string) bool {
	return framework == adapter.FrameworkCodex
}

func discoveredLifecycle(ctx context.Context, ar discovery.AgentResult, action manager.LifecycleAction, env []string) error {
	d := ar.Agent
	if d.Framework == adapter.FrameworkZeroClaw && !discovery.ManagedInstance(d) {
		path := discovery.CanonicalConfigPath(d.ConfigPath)
		isDefault := path == discovery.CanonicalConfigPath(config.ExpandHome("~/.config/zeroclaw/config.toml"))
		return manager.ExecuteDiscoveredZeroClaw(ctx, path, isDefault, ar.Alive, action, env)
	}
	return manager.ExecuteWithConfigEnv(ctx, d.Framework, d.ConfigPath, action, env)
}

func adapterLifecycle(ctx context.Context, agent adapter.Agent, action manager.LifecycleAction) error {
	switch action {
	case manager.ActionStart:
		return agent.Start(ctx)
	case manager.ActionStop:
		return agent.Stop(ctx)
	case manager.ActionRestart:
		return agent.Restart(ctx)
	}
	return nil
}
