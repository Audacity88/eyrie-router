package adapter

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/harness"
	"github.com/BurntSushi/toml"
)

const CodexWorkerTimeout = 2 * time.Minute

var ErrCodexWorkerEscapeSuspected = errors.New("codex worker escape suspected")

// CodexExecPreflight describes the local runtime selected for a read-only job.
// It contains no auth material, prompts, or raw runtime configuration.
type CodexExecPreflight struct {
	Harness   string        `json:"harness"`
	Version   string        `json:"version"`
	Provider  string        `json:"provider"`
	Model     string        `json:"model"`
	Workspace string        `json:"workspace"`
	Cancel    bool          `json:"cancel"`
	Timeout   time.Duration `json:"timeout"`
}

// CodexExec reuses persisted Eyrie configuration without preparing a runtime
// home, seeding credentials, or changing the interactive adapter's settings.
type CodexExec struct {
	cfg           codexConfig
	configPath    string
	fingerprint   [32]byte
	preflight     CodexExecPreflight
	mu            sync.Mutex
	runs          []*ownedWorker
	reapPending   bool
	pendingStarts int
	startsDone    chan struct{}
	exiting       bool
}

func execUnsupported(why string) error {
	return fmt.Errorf("%w: codex exec: %s", harness.ErrUnsupported, why)
}

func workerDirectory(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", execUnsupported("an absolute directory is required")
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", execUnsupported("directory unavailable")
	}
	st, err := os.Stat(canonical)
	if err != nil || !st.IsDir() {
		return "", execUnsupported("directory unavailable")
	}
	return canonical, nil
}

func sameWorkerDirectory(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}

func readWorkerConfig(path, allowedWorkspace string) (codexConfig, string, [32]byte, error) {
	var cfg codexConfig
	var zero [32]byte
	data, err := readWorkerConfigFile(path)
	if err != nil || json.Unmarshal(data, &cfg) != nil {
		return cfg, "", zero, execUnsupported("persisted runtime configuration unavailable")
	}
	workspace, err := workerDirectory(allowedWorkspace)
	if err != nil {
		return cfg, "", zero, err
	}
	cwd, err := workerDirectory(config.ExpandHome(cfg.CWD))
	if err != nil || cwd != workspace {
		return cfg, "", zero, execUnsupported("workspace does not match the allowlist")
	}
	home, err := workerDirectory(config.ExpandHome(cfg.CodexHome))
	if err != nil {
		return cfg, "", zero, execUnsupported("existing Codex home is required")
	}
	cfg.BinaryPath = config.ExpandHome(cfg.BinaryPath)
	if !filepath.IsAbs(cfg.BinaryPath) {
		cfg.BinaryPath = config.LookPathEnriched(cfg.BinaryPath)
		if !filepath.IsAbs(cfg.BinaryPath) {
			cfg.BinaryPath, err = exec.LookPath(cfg.BinaryPath)
			if err != nil {
				return cfg, "", zero, execUnsupported("binary unavailable")
			}
		}
	}
	route, routeErr := SSHWrapperRoute(cfg.BinaryPath)
	if strings.TrimSpace(cfg.Model) == "" || cfg.BinaryPath == "" || routeErr != nil || route.Dest != "" {
		return cfg, "", zero, execUnsupported("an explicit local binary and model are required")
	}
	// Project config may change provider or enable tools outside the sandbox.
	// This first slice refuses it rather than guessing merged configuration.
	// Codex also discovers config in ancestors up to the repository root.
	// Without a repository, the working directory is the project root.
	// The user's ~/.codex is always global, even when HOME is a repo root
	// and the selected CODEX_HOME is a separate provisioned runtime home.
	userHome, err := os.UserHomeDir()
	if err != nil {
		return cfg, "", zero, execUnsupported("user home unavailable")
	}
	globalHome := filepath.Join(userHome, ".codex")
	projectRoot := workspace
	for dir := workspace; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			projectRoot = dir
			break
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}
	for dir := workspace; ; dir = filepath.Dir(dir) {
		projectHome := filepath.Join(dir, ".codex")
		// Compare directory identity as well as spelling: CODEX_HOME or
		// ~/.codex may be a symlink to this directory.
		if !sameWorkerDirectory(projectHome, home) && !sameWorkerDirectory(projectHome, globalHome) {
			if _, err := os.Stat(filepath.Join(projectHome, "config.toml")); !os.IsNotExist(err) {
				return cfg, "", zero, execUnsupported("project Codex configuration is unsupported")
			}
		}
		if dir == projectRoot {
			break
		}
	}
	runtimeData, err := readWorkerConfigFile(filepath.Join(home, "config.toml"))
	if err != nil && !os.IsNotExist(err) {
		return cfg, "", zero, execUnsupported("runtime configuration unavailable")
	}
	var runtime struct {
		Provider  string          `toml:"model_provider"`
		Providers map[string]any  `toml:"model_providers"`
		Profile   string          `toml:"profile"`
		MCP       map[string]any  `toml:"mcp_servers"`
		Profiles  map[string]any  `toml:"profiles"`
		Features  map[string]bool `toml:"features"`
		Notify    []string        `toml:"notify"`
	}
	if len(runtimeData) > 1<<20 {
		return cfg, "", zero, execUnsupported("runtime configuration invalid")
	}
	runtimeMeta, err := toml.Decode(string(runtimeData), &runtime)
	if err != nil {
		return cfg, "", zero, execUnsupported("runtime configuration invalid")
	}
	// The ancestor scan assumes Codex's default .git discovery. Even an
	// empty marker list changes that discovery, so reject explicit settings
	// rather than guessing which additional project configs would apply.
	if runtimeMeta.IsDefined("project_root_markers") {
		return cfg, "", zero, execUnsupported("custom project root discovery is unsupported")
	}
	if runtime.Profile != "" || len(runtime.Profiles) != 0 || len(runtime.MCP) != 0 {
		return cfg, "", zero, execUnsupported("profiles and MCP tools are unsupported")
	}
	if len(runtime.Notify) != 0 {
		return cfg, "", zero, execUnsupported("notification commands are unsupported")
	}
	for name, enabled := range runtime.Features {
		if enabled && (name == "apps" || name == "multi_agent" || name == "collab") {
			return cfg, "", zero, execUnsupported("external tools and delegated agents are unsupported")
		}
	}
	provider := runtime.Provider
	if provider == "" {
		provider = "openai"
	}
	if provider != "openai" && runtime.Providers[provider] == nil {
		return cfg, "", zero, execUnsupported("configured provider definition is missing")
	}
	cfg.CWD, cfg.CodexHome = workspace, home
	// Inspect the resolved local executable, including literal exec targets.
	// Start repeats this check before launching after wrapper changes.
	if err := checkWorkerLauncher(cfg.BinaryPath, make(map[string]bool)); err != nil {
		return cfg, "", zero, err
	}
	return cfg, provider, sha256.Sum256(append(data, runtimeData...)), nil
}

// checkWorkerLauncher distinguishes local shell setup from an unresolved SSH
// route. Invoked local programs are checked without executing them.
// It deliberately does not interpret dynamically selected programs or sh -c.
func checkWorkerLauncher(path string, seen map[string]bool) error {
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil || seen[canonical] || len(seen) >= 8 {
		return execUnsupported("launcher target unavailable or cyclic")
	}
	seen[canonical] = true
	defer delete(seen, canonical)
	st, err := os.Stat(canonical)
	if err != nil || !st.Mode().IsRegular() || st.Mode()&0o111 == 0 {
		return execUnsupported("binary unavailable")
	}
	if workerDelegates(canonical) {
		return execUnsupported("remote or unresolved wrappers are unsupported")
	}
	f, err := os.Open(canonical)
	if err != nil {
		return execUnsupported("launcher unavailable")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (16<<10)+1))
	if err != nil {
		return execUnsupported("launcher unavailable")
	}
	if !strings.HasPrefix(string(data), "#!") {
		return nil // Native binaries are validated by the bounded CLI probes.
	}
	if len(data) > 16<<10 {
		return execUnsupported("launcher exceeds inspection limit")
	}
	text := strings.ReplaceAll(string(data), "\\\n", " ")
	lines := strings.Split(text, "\n")
	interpreter, err := shellWords(strings.TrimSpace(lines[0][2:]))
	if err != nil || len(interpreter) != 1 || !workerShell(interpreter[0].text) {
		return execUnsupported("unsupported launcher interpreter")
	}
	route, err := SSHWrapperRoute(canonical)
	if err != nil || route.Dest != "" {
		return execUnsupported("remote or unresolved wrappers are unsupported")
	}
	return checkWorkerShellCommands(strings.Join(lines[1:], "\n"), seen, 0)
}

// Inspect command positions in the supported shell subset, rather than words
// named exec in arguments. Unknown delegation fails before any CLI probe.
func checkWorkerShellCommands(text string, seen map[string]bool, depth int) error {
	if depth >= 8 {
		return execUnsupported("launcher substitution nesting exceeds inspection limit")
	}
	for _, line := range strings.Split(text, "\n") {
		words, err := shellScanWords(line)
		if err != nil {
			return execUnsupported("unresolved launcher syntax")
		}
		command, redirect, targetRequired, environmentCommand := true, false, false, false
		for i, word := range words {
			if word.operator {
				if word.text == "(" && i+1 < len(words) && words[i+1].operator && words[i+1].text == "(" {
					return execUnsupported("launcher arithmetic is unsupported")
				}
				if redirect {
					return execUnsupported("unresolved launcher redirection")
				}
				switch word.text {
				case ">", ">>", "<", ">&", "<&":
					redirect = true
				case "<<", ";;":
					return execUnsupported("unsupported launcher shell syntax")
				case ";", "&&", "||", "|", "&", "(":
					if targetRequired {
						return execUnsupported("missing launcher command")
					}
					command, environmentCommand = true, false
				case ")":
					command = false
				}
				continue
			}
			// Substitutions run even in assignments, tests and arguments.
			if word.expands {
				if err := checkWorkerSubstitutions(word.text, seen, depth+1); err != nil {
					return err
				}
			}
			if redirect {
				redirect = false
				continue
			}
			if !command {
				if environmentCommand {
					// Substitution side effects were checked above. A dynamic
					// variable name could select PATH, so it stays unsupported.
					name, _, _ := strings.Cut(word.text, "=")
					if name == "PATH" || word.expands && !isShellName(name) {
						return execUnsupported("launcher PATH changes are unsupported")
					}
				}
				continue
			}
			if word.assignment {
				// PATH changes would invalidate resolution of local utilities.
				if strings.HasPrefix(word.text, "PATH=") {
					return execUnsupported("launcher PATH changes are unsupported")
				}
				continue
			}
			if !word.quoted {
				switch word.text {
				case "if", "then", "elif", "else", "while", "until", "do", "!":
					continue
				case "fi", "done":
					command = false
					continue
				case "for", "case", "select", "function", "{", "}":
					return execUnsupported("unsupported launcher shell syntax")
				}
			}
			if word.expands {
				return execUnsupported("dynamic launcher command is unsupported")
			}
			if targetRequired && !filepath.IsAbs(word.text) {
				return execUnsupported("unresolved launcher target is unsupported")
			}
			switch word.text {
			case "exec", "command": // Quoting does not disable these builtins.
				if targetRequired {
					return execUnsupported("unsupported launcher execution prefix")
				}
				targetRequired = true
				continue
			case ":", "[", "test", "true", "false", "printf", "echo", "pwd", "set", "unset", "export", "ulimit", "exit", "wait", "kill", "shift", "return", "cd":
				environmentCommand = word.text == "export" || word.text == "unset"
				command, targetRequired = false, false
				continue
			}
			target := word.text
			if !filepath.IsAbs(target) {
				// Only these local utilities may be selected from inherited PATH.
				// Recursion also inspects a utility replaced by a shell launcher.
				switch target {
				case "cat", "dirname", "sleep", "grep":
					target, err = exec.LookPath(target)
					if err != nil || !filepath.IsAbs(target) {
						return execUnsupported("local launcher utility unavailable")
					}
				default:
					return execUnsupported("unresolved launcher command is unsupported")
				}
			}
			if err := checkWorkerLauncher(target, seen); err != nil {
				return err
			}
			command, targetRequired = false, false
		}
		if redirect || targetRequired {
			return execUnsupported("incomplete launcher command")
		}
	}
	return nil
}

func checkWorkerSubstitutions(text string, seen map[string]bool, depth int) error {
	if strings.ContainsRune(text, '`') {
		return execUnsupported("backtick launcher substitutions are unsupported")
	}
	// Arithmetic can assign PATH indirectly, including via another variable's
	// expression. Parameter assignments and arithmetic subscripts/slices can
	// also mutate the environment before a later command is resolved.
	if strings.Contains(text, "$((") || strings.Contains(text, "$[") {
		return execUnsupported("launcher arithmetic expansions are unsupported")
	}
	for offset := 0; offset < len(text); {
		start := strings.Index(text[offset:], "${")
		if start < 0 {
			break
		}
		start += offset + 2
		end := start
		for end < len(text) && (text[end] == '_' || text[end] >= 'a' && text[end] <= 'z' || text[end] >= 'A' && text[end] <= 'Z' || text[end] >= '0' && text[end] <= '9') {
			end++
		}
		if end == start || end == len(text) {
			return execUnsupported("unsupported launcher parameter expansion")
		}
		switch text[end] {
		case '}', '-', '+', '?', '%', '#':
		case ':':
			if end+1 == len(text) || !strings.ContainsRune("-+?", rune(text[end+1])) {
				return execUnsupported("assigning or arithmetic launcher parameter expansions are unsupported")
			}
		default:
			return execUnsupported("assigning or arithmetic launcher parameter expansions are unsupported")
		}
		offset = end
	}
	for {
		start := strings.Index(text, "$(")
		if start < 0 {
			return nil
		}
		end, nesting := start+2, 1
		for ; end < len(text); end++ {
			switch text[end] {
			case '(':
				nesting++
			case ')':
				nesting--
			}
			if nesting == 0 {
				break
			}
		}
		if nesting != 0 {
			return execUnsupported("unresolved launcher substitution")
		}
		if err := checkWorkerShellCommands(text[start+2:end], seen, depth); err != nil {
			return err
		}
		text = text[end+1:]
	}
}

func workerShell(path string) bool {
	switch filepath.Base(path) {
	case "sh", "bash", "dash", "zsh":
		return true
	}
	return false
}

func workerDelegates(path string) bool {
	if workerShell(path) {
		return true
	}
	switch filepath.Base(path) {
	case "ssh", "env", "nohup", "timeout", "xargs":
		return true
	}
	return false
}

// InspectCodexExec validates the configured worker without starting a process.
// Picker approval requests use it before Operator authorizes binary probes or work.
func InspectCodexExec(configPath, allowedWorkspace string) (*CodexExec, error) {
	cfg, provider, fingerprint, err := readWorkerConfig(configPath, allowedWorkspace)
	if err != nil {
		return nil, err
	}
	return &CodexExec{cfg: cfg, configPath: configPath, fingerprint: fingerprint,
		preflight: CodexExecPreflight{Harness: "codex-exec", Provider: provider,
			Model: cfg.Model, Workspace: cfg.CWD, Cancel: true, Timeout: CodexWorkerTimeout}}, nil
}

// ConfigurationHash binds approval to persisted runtime settings without
// exposing their contents. Start checks the same fingerprint again.
func (a *CodexExec) ConfigurationHash() string { return fmt.Sprintf("%x", a.fingerprint) }

// SameRuntime compares the home and workspace directory identities.
// EvalSymlinks alone does not fold case aliases or macOS firmlinks.
// A different instance name, config file, model or binary is not a new runtime.
func (a *CodexExec) SameRuntime(other *CodexExec) bool {
	return sameWorkerDirectory(a.cfg.CodexHome, other.cfg.CodexHome) &&
		sameWorkerDirectory(a.cfg.CWD, other.cfg.CWD)
}

// CodexRuntimeIdentity reads only Eyrie's directory references. Binding writes
// use it without binary probes, credentials or project/runtime TOML settings.
func CodexRuntimeIdentity(path string) (string, error) {
	cfg, err := readRuntimeDirectories(path)
	if err != nil {
		return "", err
	}
	return (&CodexExec{cfg: cfg}).RuntimeIdentity()
}

// SharesRuntimeConfig resolves identity even for stale bindings without an
// instance record. It reads no credentials or project/runtime TOML settings.
func (a *CodexExec) SharesRuntimeConfig(path string) (bool, error) {
	cfg, err := readRuntimeDirectories(path)
	if err != nil {
		return false, err
	}
	return a.SameRuntime(&CodexExec{cfg: cfg}), nil
}

func readRuntimeDirectories(path string) (codexConfig, error) {
	var cfg codexConfig
	data, err := readWorkerConfigFile(path)
	if err != nil || json.Unmarshal(data, &cfg) != nil {
		return cfg, execUnsupported("persisted runtime identity unavailable")
	}
	cfg.CWD, err = workerDirectory(config.ExpandHome(cfg.CWD))
	if err != nil {
		return cfg, err
	}
	cfg.CodexHome, err = workerDirectory(config.ExpandHome(cfg.CodexHome))
	if err != nil {
		return cfg, err
	}
	return cfg, nil
}

// NewCodexExec preflights the installed binary with bounded local probes.
// allowedWorkspace comes from Eyrie's instance store, never from the prompt.
func NewCodexExec(ctx context.Context, configPath, allowedWorkspace string) (*CodexExec, error) {
	a, err := InspectCodexExec(configPath, allowedWorkspace)
	if err != nil {
		return nil, err
	}
	cfg := a.cfg
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	probe := func(args ...string) (string, error) {
		var out boundedWorkerOutput
		run, err := startOwnedWorker(cfg, args, "", func(r io.Reader) error { _, err := io.Copy(&out, r); return err })
		if err != nil {
			a.mu.Lock()
			a.reapPending = a.reapPending || errors.Is(err, ErrCodexWorkerEscapeSuspected)
			a.mu.Unlock()
			return "", errors.Join(execUnsupported("binary preflight failed"), err)
		}
		a.track(run)
		stop := context.AfterFunc(probeCtx, func() { _ = run.stop() })
		termination := <-run.done
		stop()
		if termination.containment != workerContained {
			return "", errors.Join(execUnsupported("binary preflight containment unconfirmed"), ErrCodexWorkerEscapeSuspected)
		}
		if !termination.exit.Success || out.overflow || probeCtx.Err() != nil {
			return "", execUnsupported("binary preflight failed or containment unavailable")
		}
		return strings.TrimSpace(out.String()), nil
	}
	version, err := probe("--version")
	if err != nil {
		return a, err
	}
	if !strings.HasPrefix(version, "codex-cli ") || len(version) > 100 || strings.ContainsAny(version, "\r\n") {
		return nil, execUnsupported("unrecognized CLI version")
	}
	help, err := probe("exec", "--help")
	if err != nil {
		return a, err
	}
	for _, flag := range []string{"--json", "--sandbox", "--ephemeral", "--model", "--config", "--cd"} {
		if !strings.Contains(help, flag) {
			return nil, execUnsupported("CLI lacks required exec controls")
		}
	}
	a.preflight.Version = version
	return a, nil
}

type boundedWorkerOutput struct {
	strings.Builder
	overflow bool
}

func (b *boundedWorkerOutput) Write(p []byte) (int, error) {
	if b.Len()+len(p) > 64<<10 {
		b.overflow = true
		return 0, errors.New("output limit")
	}
	return b.Builder.Write(p)
}

func workerCommand(_ context.Context, cfg codexConfig, args ...string) *exec.Cmd {
	cmd := exec.Command(cfg.BinaryPath, args...)
	cmd.Dir = cfg.CWD
	cmd.Env = codexProcessEnv(os.Environ(), cfg)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}

// WaitForExit is independent of the immutable outcome. Admission can be
// released after late reaping without changing an escape-suspected receipt.
// It seals this adapter against further starts and includes launches that
// have not yet registered their process ownership.
func (a *CodexExec) WaitForExit(ctx context.Context) error {
	a.mu.Lock()
	a.exiting = true
	startsDone := a.startsDone
	a.mu.Unlock()
	if startsDone != nil {
		select {
		case <-startsDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	a.mu.Lock()
	runs := append([]*ownedWorker(nil), a.runs...)
	reapPending := a.reapPending
	a.mu.Unlock()
	for _, run := range runs {
		select {
		case <-run.reaped:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if reapPending {
		return codexWorkerReaper.waitForExit(ctx)
	}
	return nil
}
func (a *CodexExec) track(run *ownedWorker) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.runs = append(a.runs, run)
}

func (a *CodexExec) Preflight() CodexExecPreflight { return a.preflight }
func (a *CodexExec) Name() string                  { return "codex-exec" }
func (a *CodexExec) Capabilities(context.Context) (harness.Capabilities, error) {
	return harness.Capabilities{Launch: true, Cancel: true, Usage: true, Models: []string{a.cfg.Model}}, nil
}

func (a *CodexExec) Start(ctx context.Context, req harness.Request) (harness.Handle, error) {
	return a.startUsing(ctx, req, startOwnedWorker)
}

func (a *CodexExec) startUsing(ctx context.Context, req harness.Request, launch func(codexConfig, []string, string, func(io.Reader) error) (*ownedWorker, error)) (harness.Handle, error) {
	// Registration and the exit barrier share a lock. Even a start stalled
	// before cmd.Start must resolve before admission can be released.
	a.mu.Lock()
	if a.exiting {
		a.mu.Unlock()
		return nil, execUnsupported("worker exit confirmation already requested")
	}
	if a.pendingStarts == 0 {
		a.startsDone = make(chan struct{})
	}
	a.pendingStarts++
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.pendingStarts--
		if a.pendingStarts == 0 {
			close(a.startsDone)
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	caps, _ := a.Capabilities(ctx)
	if err := harness.Check(a.Name(), caps, req); err != nil {
		return nil, err
	}
	workspace, err := workerDirectory(req.Workspace)
	if err != nil || workspace != a.cfg.CWD {
		return nil, execUnsupported("workspace does not match the allowlist")
	}
	if req.Limits.Timeout > CodexWorkerTimeout || len(req.Prompt) == 0 || len(req.Prompt) > 64<<10 {
		return nil, execUnsupported("job exceeds fixed limits")
	}
	cfg, _, fingerprint, err := readWorkerConfig(a.configPath, a.cfg.CWD)
	if err != nil {
		return nil, err
	}
	if fingerprint != a.fingerprint || cfg.BinaryPath != a.cfg.BinaryPath || cfg.CodexHome != a.cfg.CodexHome {
		return nil, execUnsupported("runtime configuration changed after preflight")
	}
	args := []string{"exec", "--json", "--ephemeral", "--sandbox", "read-only", "--model", cfg.Model, "--cd", cfg.CWD,
		"--config", `approval_policy="never"`, "--config", `web_search="disabled"`,
		"--config", "features.apps=false", "--config", "features.multi_agent=false"}
	if cfg.Effort != "" {
		args = append(args, "--config", "model_reasoning_effort="+strconv.Quote(cfg.Effort))
	}
	if cfg.Personality != "" {
		args = append(args, "--config", "personality="+strconv.Quote(cfg.Personality))
	}
	args = append(args, "-")
	// Start's context ends on return. Only the owned job's timeout survives.
	h := &codexExecHandle{events: make(chan harness.Event), done: make(chan struct{}), requestedModel: req.Model,
		provider: a.preflight.Provider}
	run, err := launch(cfg, args, req.Prompt, h.readStream)
	if err != nil {
		a.mu.Lock()
		a.reapPending = a.reapPending || errors.Is(err, ErrCodexWorkerEscapeSuspected)
		a.mu.Unlock()
		return nil, err
	}
	h.run = run
	a.track(run)
	stopStartup := context.AfterFunc(ctx, func() { _ = run.stop() })
	if !stopStartup() && ctx.Err() != nil {
		_ = run.stop()
	}
	go func() {
		timer := time.NewTimer(req.Limits.Timeout)
		defer timer.Stop()
		select {
		case <-timer.C:
			_ = run.stop()
		case <-h.done:
		}
	}()
	go h.finish()
	return h, nil
}

type workerTermination struct {
	exit        workerExit
	containment string
	stopped     bool
}

type ownedWorker struct {
	cmd                               *exec.Cmd
	owner                             workerOwner
	done                              chan workerTermination
	finished                          chan struct{}
	reaped                            chan struct{}
	stopRequested                     chan struct{}
	stopOnce                          sync.Once
	mu                                sync.Mutex
	stopped, commandReaped, finalized bool
}

// Complete Stop before starting exit confirmation. After root reaping, the
// owner already performs descendant cleanup; another Stop would race that
// cleanup and delay the stream drain. Linux also reports root stop attribution.
func (r *ownedWorker) stop() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finalized || r.commandReaped {
		return nil
	}
	if r.cmd.Process != nil && r.cmd.Process.Signal(syscall.Signal(0)) == nil {
		r.stopped = true
	}
	r.stopOnce.Do(func() { close(r.stopRequested) })
	return r.owner.Stop()
}

func startOwnedWorker(cfg codexConfig, args []string, prompt string, consume func(io.Reader) error) (*ownedWorker, error) {
	runID := workerRunID()
	startWorkerReaper()
	if err := codexWorkerReaper.admit(runID); err != nil {
		return nil, errors.Join(execUnsupported("leftover process cleanup unavailable"), ErrCodexWorkerEscapeSuspected)
	}
	return startOwnedWorkerWithID(cfg, args, prompt, consume, prepareWorkerCommand, runID)
}

func startOwnedWorkerUsing(cfg codexConfig, args []string, prompt string, consume func(io.Reader) error, prepare func(*exec.Cmd, string) (workerOwner, error)) (*ownedWorker, error) {
	return startOwnedWorkerWithID(cfg, args, prompt, consume, prepare, workerRunID())
}

func startOwnedWorkerWithID(cfg codexConfig, args []string, prompt string, consume func(io.Reader) error, prepare func(*exec.Cmd, string) (workerOwner, error), runID string) (*ownedWorker, error) {
	cmd := workerCommand(context.Background(), cfg, args...)
	return startOwnedWorkerCommandWithID(cmd, prompt, consume, prepare, runID)
}

// Accept an already configured command so each runtime retains its own
// environment and CLI controls while sharing process ownership and cleanup.
func startOwnedWorkerCommandUsing(cmd *exec.Cmd, prompt string, consume func(io.Reader) error, prepare func(*exec.Cmd, string) (workerOwner, error)) (*ownedWorker, error) {
	return startOwnedWorkerCommandWithID(cmd, prompt, consume, prepare, workerRunID())
}

func startOwnedWorkerCommandWithID(cmd *exec.Cmd, prompt string, consume func(io.Reader) error, prepare func(*exec.Cmd, string) (workerOwner, error), runID string) (*ownedWorker, error) {
	// Shared runtimes must be registered before launch too. Otherwise a
	// concurrent Codex reaper can mistake their backend-owned tags for leftovers.
	codexWorkerReaper.mu.Lock()
	codexWorkerReaper.active[runID] = true
	codexWorkerReaper.mu.Unlock()
	launched := false
	defer func() {
		if !launched {
			codexWorkerReaper.release(runID)
		}
	}()
	// Remove inherited tags so the exact tag is unique even for nested Eyrie.
	var env []string
	for _, value := range cmd.Env {
		if !strings.HasPrefix(value, workerRunEnv+"=") {
			env = append(env, value)
		}
	}
	cmd.Env = append(env, workerRunEnv+"="+runID)
	// OS files prevent os/exec's copy goroutines or WaitDelay from deciding
	// whether a stdout-holding child has exited.
	stdout, output, err := os.Pipe()
	if err != nil {
		return nil, execUnsupported("output pipe unavailable")
	}
	stdin, input, err := os.Pipe()
	if err != nil {
		stdout.Close()
		output.Close()
		return nil, execUnsupported("input pipe unavailable")
	}
	discard, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		stdout.Close()
		output.Close()
		stdin.Close()
		input.Close()
		return nil, execUnsupported("stderr unavailable")
	}
	defer discard.Close()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, output, discard
	owner, err := prepare(cmd, runID)
	if err != nil {
		stdout.Close()
		output.Close()
		stdin.Close()
		input.Close()
		return nil, execUnsupported("process containment unavailable")
	}
	r := &ownedWorker{cmd: cmd, owner: owner, done: make(chan workerTermination, 1), finished: make(chan struct{}), reaped: make(chan struct{}), stopRequested: make(chan struct{})}
	if err := cmd.Start(); err != nil {
		owner.Close()
		stdout.Close()
		output.Close()
		stdin.Close()
		input.Close()
		return nil, execUnsupported("process did not start")
	}
	if starter, ok := owner.(workerStarter); ok {
		starter.Started()
	}
	output.Close()
	stdin.Close()
	go func() { defer input.Close(); _, _ = io.WriteString(input, prompt) }()
	consumed := make(chan struct{})
	go func() {
		if err := consume(stdout); err != nil {
			_ = r.stop()
		}
		// A parser/read failure is not EOF. Independently drain even if
		// a consumer returned early, and never confirm EOF on a read error.
		for {
			if _, err := io.Copy(io.Discard, stdout); err == nil {
				close(consumed)
				return
			}
			_ = r.stop()
			time.Sleep(workerReapInterval)
		}
	}()
	go r.terminateAndConfirm(stdout, input, consumed)
	launched = true
	go func() { <-r.reaped; codexWorkerReaper.release(runID) }()

	return r, nil
}

// Every kill request joins this owner. Only the command waiter, descendant
// census and EOF together can release admission. A deadline publishes one
// suspected outcome while supervision continues until actual reaping.
func (r *ownedWorker) terminateAndConfirm(stdout, input *os.File, consumed <-chan struct{}) {
	defer stdout.Close()
	defer input.Close()
	defer r.owner.Close()
	rootReaped := make(chan struct{})
	go func() {
		// Opt-in graceful owners reserve their leader identity before final reaping.
		// Every existing owner retains the original Cmd.Wait path.
		if waiter, ok := r.owner.(interface{ Wait() error }); ok {
			_ = waiter.Wait()
		} else {
			_ = r.cmd.Wait()
		}
		close(rootReaped)
	}()
	rootConfirmed := false
	select {
	case <-rootReaped:
		rootConfirmed = true
	case <-r.stopRequested:
		timer := time.NewTimer(workerCleanupTimeout)
		select {
		case <-rootReaped:
			rootConfirmed = true
		case <-timer.C:
			// Retry the whole owned tree even after an earlier kill error.
			_ = r.owner.Stop()
		}
		timer.Stop()
	}
	exit, containment := workerExit{}, workerEscapeSuspected
	if rootConfirmed {
		r.mu.Lock()
		r.commandReaped = true
		r.mu.Unlock()
		exit, containment = r.owner.ConfirmExit()
	}
	streamConfirmed := false
	timer := time.NewTimer(time.Second)
	select {
	case <-consumed:
		streamConfirmed = true
	case <-timer.C:
		containment = workerEscapeSuspected
		_ = r.owner.Stop()
	}
	timer.Stop()
	treeConfirmed := containment == workerContained
	if proof, ok := r.owner.(interface{ ExitConfirmed() bool }); ok {
		treeConfirmed = rootConfirmed && proof.ExitConfirmed()
	}
	if rootConfirmed && treeConfirmed && streamConfirmed {
		close(r.reaped)
	}
	r.mu.Lock()
	r.finalized = true
	stopped := r.stopped
	if exit.StopKnown {
		stopped = exit.Stopped
	}
	r.mu.Unlock()
	r.done <- workerTermination{exit: exit, containment: containment, stopped: stopped}
	close(r.finished)
	if rootConfirmed && treeConfirmed && streamConfirmed {
		return
	}
	// Keep the private reader open: closing it would discard EOF evidence
	// and permit pipe-handle reuse while a detached writer is still alive.
	if !rootConfirmed {
		ticker := time.NewTicker(workerReapInterval)
		defer ticker.Stop()
		waiting := true
		for waiting {
			select {
			case <-rootReaped:
				waiting = false
			case <-ticker.C:
				_ = r.owner.Stop()
			}
		}
		r.mu.Lock()
		r.commandReaped = true
		r.mu.Unlock()
	}
	for {
		_, confirmation := r.owner.ConfirmExit()
		treeConfirmed = confirmation == workerContained
		if proof, ok := r.owner.(interface{ ExitConfirmed() bool }); ok {
			treeConfirmed = proof.ExitConfirmed()
		}
		if !streamConfirmed {
			select {
			case <-consumed:
				streamConfirmed = true
			default:
			}
		}
		if treeConfirmed && streamConfirmed {
			close(r.reaped)
			return
		}
		_ = r.owner.Stop()
		timer := time.NewTimer(workerReapInterval)
		if !streamConfirmed {
			select {
			case <-consumed:
				streamConfirmed = true
			case <-timer.C:
			}
		} else {
			<-timer.C
		}
		timer.Stop()
		if treeConfirmed && streamConfirmed {
			close(r.reaped)
			return
		}
	}
}

type codexExecHandle struct {
	run                        *ownedWorker
	done                       chan struct{}
	events                     chan harness.Event
	mu                         sync.Mutex
	session                    string
	requestedModel             string
	provider                   string
	result                     harness.Result
	completed, failed, invalid bool
}

func (h *codexExecHandle) NativeSession() string        { h.mu.Lock(); defer h.mu.Unlock(); return h.session }
func (h *codexExecHandle) Events() <-chan harness.Event { return h.events }
func (h *codexExecHandle) Respond(context.Context, string, string) error {
	return harness.ErrOptionNotOffered
}
func (h *codexExecHandle) Cancel(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return h.run.stop()
}
func (h *codexExecHandle) Wait(ctx context.Context) (harness.Result, error) {
	select {
	case <-ctx.Done():
		return harness.Result{}, ctx.Err()
	case <-h.done:
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.result, nil
}

func (h *codexExecHandle) readStream(stdout io.Reader) error {
	scan := bufio.NewScanner(stdout)
	scan.Buffer(make([]byte, 4096), 1<<20)
	total := 0
	for scan.Scan() {
		total += len(scan.Bytes()) + 1
		var ev struct {
			Type     string `json:"type"`
			ThreadID string `json:"thread_id"`
			Model    string `json:"model"`
			Item     struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
			Usage *struct {
				Input   int64    `json:"input_tokens"`
				Output  int64    `json:"output_tokens"`
				CostUSD *float64 `json:"cost_usd"`
			} `json:"usage"`
		}
		h.mu.Lock()
		if total > 4<<20 || json.Unmarshal(scan.Bytes(), &ev) != nil || ev.Type == "" {
			h.invalid = true
			h.mu.Unlock()
			return errors.New("invalid worker stream")
		}
		if ev.Model != "" {
			h.result.Model = ev.Model
		}
		// Usage can accompany failure as well as completion. An empty snapshot
		// is not evidence that earlier consumption disappeared.
		if ev.Usage != nil {
			usage := harness.NormalizeUsage(&harness.Usage{InputTokens: ev.Usage.Input,
				OutputTokens: ev.Usage.Output, CostUSD: ev.Usage.CostUSD, Provider: h.provider, Model: h.result.Model})
			if usage.Kind != harness.UsageUnknown || h.result.Usage == nil || h.result.Usage.Kind == harness.UsageUnknown {
				h.result.Usage = usage
			}
		}
		switch ev.Type {
		case "thread.started":
			h.session = ev.ThreadID
		case "item.completed":
			if ev.Item.Type == "agent_message" {
				h.result.Summary = ev.Item.Text
			}
		case "turn.completed":
			h.completed = true
		case "turn.failed":
			h.failed = true
		case "error":
			// Codex emits retry diagnostics before completion. A later error
			// invalidates an already completed turn without erasing its usage.
			if h.completed {
				h.failed = true
			}
		}
		h.mu.Unlock()
	}
	if err := scan.Err(); err != nil {
		h.mu.Lock()
		h.invalid = true
		h.mu.Unlock()
		return errors.New("invalid worker stream")
	}
	return nil
}

// One rule, evaluated once after tree cleanup and output drain. A terminal
// stream event never licenses a live process. An ESRCH kill is only a no-op.
func workerOutcome(t workerTermination, invalid, failed, completed bool) harness.State {
	switch {
	case t.containment != workerContained:
		return harness.StateUnknown
	case invalid || failed:
		return harness.StateFailed
	case t.stopped && t.exit.Killed:
		return harness.StateCancelled
	case !t.exit.Success:
		return harness.StateFailed
	case completed:
		return harness.StateSucceeded
	default:
		return harness.StateFailed // confirmed exit without a completed turn
	}
}

func (h *codexExecHandle) finish() {
	t := <-h.run.done
	h.mu.Lock()
	modelMismatch := h.requestedModel != "" && h.result.Model != "" && h.result.Model != h.requestedModel
	h.result.State = workerOutcome(t, h.invalid, h.failed || modelMismatch, h.completed)
	h.result.Success = h.result.State == harness.StateSucceeded
	h.result.NativeSession = h.session
	h.result.Containment = t.containment
	h.mu.Unlock()
	close(h.events)
	close(h.done)
}
