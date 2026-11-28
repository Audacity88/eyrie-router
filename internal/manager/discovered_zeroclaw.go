package manager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/Audacity88/eyrie-router/internal/discovery"
)

type legacyZeroClawControl struct {
	installed   func() bool
	exists      func(legacyZeroClawOwner) (bool, error)
	stopService func() error
	kill        func(legacyZeroClawOwner) error
	start       func(bool) error
}

// ExecuteDiscoveredZeroClaw handles default services and plain legacy daemons
// separately from provisioned processes. A live custom config without explicit
// process ownership is refused instead of reporting a false stop or duplicating it.
func ExecuteDiscoveredZeroClaw(ctx context.Context, path string, defaultConfig, alive bool, action LifecycleAction, env []string) error {
	control := legacyZeroClawControl{
		installed:   func() bool { return serviceInstalled(ctx, "zeroclaw") },
		exists:      func(owner legacyZeroClawOwner) (bool, error) { return legacyZeroClawProcess(ctx, false, owner) },
		stopService: func() error { return run(ctx, "zeroclaw", "service", "stop") },
		kill:        func(owner legacyZeroClawOwner) error { _, err := legacyZeroClawProcess(ctx, true, owner); return err },
		start: func(service bool) error {
			if service {
				return run(ctx, "zeroclaw", "service", "start")
			}
			return runDetachedWithEnv(ctx, filepath.Join(filepath.Dir(path), "logs"), mergeEnv(env), "zeroclaw", "daemon", "--config-dir", filepath.Dir(path))
		},
	}
	return controlDiscoveredZeroClaw(ctx, path, defaultConfig, alive, action, control)
}

type legacyZeroClawOwner struct {
	configDir     string
	defaultConfig bool
}

func legacyZeroClawOwnership(path string, defaultConfig bool) legacyZeroClawOwner {
	return legacyZeroClawOwner{discovery.CanonicalConfigPath(filepath.Dir(path)), defaultConfig}
}

// Keep only config selectors from process environment, never credentials.
type legacyZeroClawProcessInfo struct {
	exe       string
	argv      []string
	home      string
	configDir string
	dataDir   string
	workspace string
}

func (p *legacyZeroClawProcessInfo) readSelectors(data []byte) {
	// libc getenv uses the first assignment, even when its value is empty.
	// Both Darwin and Linux must preserve that order for process ownership.
	seen := make(map[string]bool, 4)
	for len(data) > 0 {
		entry, rest, _ := bytes.Cut(data, []byte{0})
		data = rest
		key, value, assigned := bytes.Cut(entry, []byte{'='})
		if !assigned || seen[string(key)] {
			continue
		}
		switch string(key) {
		case "HOME":
			p.home = string(value)
		case "ZEROCLAW_CONFIG_DIR", "ZEROCLAW_DATA_DIR", "ZEROCLAW_WORKSPACE":
			// Rust env::var rejects non-UTF-8 values. Keep the first assignment
			// consumed even when it is rejected, just as libc getenv does.
			selector := ""
			if utf8.Valid(value) {
				selector = string(value)
			}
			switch string(key) {
			case "ZEROCLAW_CONFIG_DIR":
				p.configDir = strings.TrimSpace(selector)
			case "ZEROCLAW_DATA_DIR":
				// ZeroClaw ignores whitespace-only data selectors. Preserve
				// nonempty paths and the workspace selector without trimming.
				if strings.TrimSpace(selector) == "" {
					selector = ""
				}
				p.dataDir = selector
			case "ZEROCLAW_WORKSPACE":
				p.workspace = selector
			}
		default:
			continue
		}
		seen[string(key)] = true
	}
}

func (owner legacyZeroClawOwner) matchesProcess(p legacyZeroClawProcessInfo) (bool, error) {
	argv := p.argv
	if len(argv) == 0 || filepath.Base(argv[0]) != "zeroclaw" {
		return false, nil
	}
	daemon, configured := false, false
	configDir := ""
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		var dir string
		switch {
		case arg == "--log-level":
			i++
			if i == len(argv) {
				return false, nil
			}
			continue
		case strings.HasPrefix(arg, "--log-level="):
			continue
		case arg == "--config-dir":
			i++
			if i == len(argv) {
				return false, nil
			}
			dir = argv[i]
		case strings.HasPrefix(arg, "--config-dir="):
			dir = strings.TrimPrefix(arg, "--config-dir=")
		case arg == "--":
			// Clap accepts an empty trailing escape after the daemon subcommand.
			// Words after it are positional, not selectors or a subcommand, and
			// the daemon accepts no positional arguments.
			if !daemon || i != len(argv)-1 {
				return false, nil
			}
			continue
		case arg == "--config" || strings.HasPrefix(arg, "--config="):
			return false, fmt.Errorf("unsupported legacy zeroclaw config selector")
		default:
			if !daemon && !strings.HasPrefix(arg, "-") {
				if arg != "daemon" {
					return false, nil
				}
				daemon = true
			}
			continue
		}
		if configured {
			return false, fmt.Errorf("repeated legacy zeroclaw config selector")
		}
		// Match ZeroClaw's selector normalization before tilde expansion and
		// canonicalization, while preserving whitespace inside the path.
		configDir = strings.TrimSpace(dir)
		configured = true
	}
	if !daemon {
		return false, nil
	}
	if !configured {
		switch {
		case p.configDir != "":
			configDir = p.configDir
		case p.dataDir != "" || p.workspace != "":
			// Data directory and deprecated workspace selection need the legacy
			// CLI's config resolver; neither can fall back to HOME here.
			// Refuse both control and launch until ownership is explicit.
			return false, fmt.Errorf("legacy zeroclaw data directory or workspace ownership is ambiguous; restart it with --config-dir")
		default:
			var err error
			configDir, err = p.defaultConfigDir()
			if err != nil {
				return false, err
			}
		}
	}
	if configDir == "~" || strings.HasPrefix(configDir, "~/") {
		if !filepath.IsAbs(p.home) {
			return false, fmt.Errorf("legacy zeroclaw home is unavailable for config expansion")
		}
		configDir = filepath.Join(p.home, strings.TrimPrefix(configDir, "~"))
	}
	// Relative paths need the daemon's cwd, not Eyrie's. Unknown ownership
	// must block Start/Restart as well as signals, even if health is down.
	if !filepath.IsAbs(configDir) {
		return false, fmt.Errorf("legacy zeroclaw config ownership is ambiguous; use an absolute --config-dir")
	}
	return discovery.CanonicalConfigPath(configDir) == owner.configDir, nil
}

func (p legacyZeroClawProcessInfo) homeConfigDir() (string, error) {
	if !filepath.IsAbs(p.home) {
		return "", fmt.Errorf("legacy zeroclaw home is unavailable")
	}
	return filepath.Join(p.home, ".zeroclaw"), nil
}

func controlDiscoveredZeroClaw(ctx context.Context, path string, defaultConfig, alive bool, action LifecycleAction, c legacyZeroClawControl) error {
	if action != ActionStart && action != ActionStop && action != ActionRestart {
		return fmt.Errorf("unknown zeroclaw action %q", action)
	}
	owner := legacyZeroClawOwnership(path, defaultConfig)
	found, err := c.exists(owner)
	if err != nil {
		return err
	}
	service := defaultConfig && c.installed()
	if alive && !found && !service {
		return fmt.Errorf("cannot establish legacy process ownership for %s; use its service or restart it with --config-dir", path)
	}
	if action == ActionStart {
		if found {
			return fmt.Errorf("legacy process is already running; use restart")
		}
		return c.start(service)
	}
	if service {
		if err := c.stopService(); err != nil {
			return err
		}
	}
	if found {
		if err := c.kill(owner); err != nil {
			return err
		}
	}
	for attempt := 0; ; attempt++ {
		still, err := c.exists(owner)
		if err != nil {
			return err
		}
		if !still {
			break
		}
		if attempt == 9 {
			return fmt.Errorf("legacy process still running; refusing success or a duplicate daemon")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if action == ActionRestart {
		return c.start(service)
	}
	return nil
}

// Enumerate only ZeroClaw candidates, then inspect their actual argv. Never
// signal a process merely because its command text contains a matching string.
func legacyZeroClawProcess(ctx context.Context, kill bool, owner legacyZeroClawOwner) (bool, error) {
	output, err := exec.CommandContext(ctx, "pgrep", processMatchArgs("-x", "zeroclaw")...).Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 {
			return false, nil
		}
		return false, fmt.Errorf("legacy zeroclaw ownership enumeration failed: %w", err)
	}
	var pids []int
	for _, field := range strings.Fields(string(output)) {
		pid, err := strconv.Atoi(field)
		if err != nil || pid <= 0 {
			return false, fmt.Errorf("invalid PID in legacy zeroclaw ownership enumeration")
		}
		pids = append(pids, pid)
	}
	return controlLegacyZeroClawPIDs(pids, owner, legacyProcessIdentity, func(pid int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if kill {
			return syscall.Kill(pid, syscall.SIGTERM)
		}
		return nil
	})
}

func controlLegacyZeroClawPIDs(pids []int, owner legacyZeroClawOwner, inspect func(int) (legacyZeroClawProcessInfo, error), control func(int) error) (bool, error) {
	found := false
	for _, pid := range pids {
		info, err := inspect(pid)
		if errors.Is(err, syscall.ESRCH) || errors.Is(err, os.ErrNotExist) {
			continue // The candidate exited while being inspected.
		}
		if err != nil {
			return false, fmt.Errorf("legacy zeroclaw process inspection failed: %w", err)
		}
		matched, err := owner.matchesProcess(info)
		if err != nil {
			return false, err
		}
		if !matched {
			continue
		}
		if err := control(pid); err != nil && !errors.Is(err, syscall.ESRCH) {
			return false, fmt.Errorf("legacy zeroclaw process control failed: %w", err)
		}
		found = true
	}
	return found, nil
}
