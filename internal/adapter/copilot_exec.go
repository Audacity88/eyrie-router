package adapter

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

const CopilotWorkerTimeout = 2 * time.Minute
const copilotDefaultTermGrace = 5 * time.Second

// Tests shorten these bounds before starting workers, never during a run.
var copilotTermGrace = copilotDefaultTermGrace
var copilotProbeTimeout = 5 * time.Second

type CopilotExecConfig struct {
	BinaryPath, Workspace, Model          string
	AvailableTools, AllowTools, DenyTools []string
	CopilotHome                           string
}

type CopilotExecPreflight struct {
	Harness   string        `json:"harness"`
	Version   string        `json:"version"`
	Model     string        `json:"model"`
	Workspace string        `json:"workspace"`
	Cancel    bool          `json:"cancel"`
	Timeout   time.Duration `json:"timeout"`
}

type CopilotAuth struct {
	State     string `json:"state"`               // signed-in, signed-out, or unknown
	Mechanism string `json:"mechanism,omitempty"` // gh or keychain; never a credential
}

const (
	CopilotSignedIn    = "signed-in"
	CopilotSignedOut   = "signed-out"
	CopilotAuthUnknown = "unknown"
)

type CopilotExec struct {
	cfg       CopilotExecConfig
	binary    os.FileInfo
	preflight CopilotExecPreflight
	authReady func(context.Context) (CopilotAuth, error)
	prepare   func(*exec.Cmd, string) (workerOwner, error)
}

var _ harness.Adapter = (*CopilotExec)(nil)
var copilotVersion = regexp.MustCompile(`^GitHub Copilot CLI [0-9]+\.[0-9]+\.[0-9]+\.?$`)
var copilotModel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)
var copilotSession = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,256}$`)
var copilotRequiredFlags = []string{
	"-p", "--prompt", "-s", "--silent", "--model", "--session-id", "--resume", "-C",
	"--output-format", "--disable-builtin-mcps", "--allow-tool", "--deny-tool", "--available-tools",
	"--max-ai-credits", "--no-custom-instructions", "--no-auto-update", "--no-ask-user", "--disallow-temp-dir", "--log-dir",
}

func copilotUnsupported(why string) error {
	return errors.Join(harness.ErrUnsupported, errors.New("copilot: "+why))
}

// copilotChildEnv is the sole environment builder for runs and local probes.
// Keep only OS/home/locale identity. Explicitly exclude token names even if the
// allowlist grows. The shared owner adds its private run marker after this.
func copilotChildEnv(cfg CopilotExecConfig) []string {
	var env []string
	for _, key := range []string{"HOME", "PATH", "TMPDIR", "LANG", "LC_ALL", "USER", "LOGNAME"} {
		switch key {
		case "GH_TOKEN", "GITHUB_TOKEN", "COPILOT_GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN":
			continue
		}
		value, ok := os.LookupEnv(key)
		if key == "PATH" {
			if value == "" {
				value = "/opt/homebrew/bin"
			} else if !slices.Contains(filepath.SplitList(value), "/opt/homebrew/bin") {
				value = "/opt/homebrew/bin" + string(os.PathListSeparator) + value
			}
			ok = true
		}
		if ok {
			env = append(env, key+"="+value)
		}
	}
	env = append(env, "COPILOT_AUTO_UPDATE=false")
	if cfg.CopilotHome != "" {
		env = append(env, "COPILOT_HOME="+cfg.CopilotHome)
	}
	return env
}

func copilotCommand(ctx context.Context, cfg CopilotExecConfig, binary string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir, cmd.Env = cfg.Workspace, copilotChildEnv(cfg)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		// Setpgid makes the leader's PID the group ID. Kill the whole probe
		// group so descendants cannot outlive a timeout or hold its pipes open.
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		return nil
	}
	cmd.WaitDelay = time.Second
	// nil stdin is /dev/null. Runs use the owner's empty, closed input pipe.
	return cmd
}

// Lookup in the child's PATH, never exec.LookPath's parent environment.
func copilotLookPath(name string, env []string) (string, bool) {
	for _, entry := range env {
		if !strings.HasPrefix(entry, "PATH=") {
			continue
		}
		for _, dir := range filepath.SplitList(strings.TrimPrefix(entry, "PATH=")) {
			if !filepath.IsAbs(dir) {
				continue
			}
			p := filepath.Join(dir, name)
			if copilotExecutable(p) {
				return p, true
			}
		}
	}
	return "", false
}

func copilotExecutable(path string) bool {
	st, err := os.Stat(path)
	return filepath.IsAbs(path) && err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0
}

func DetectCopilot(paths ...string) (string, bool) {
	for _, path := range paths {
		if copilotExecutable(path) {
			return path, true
		}
	}
	return "", false
}

func LookupCopilot() (string, bool) {
	if p, ok := DetectCopilot("/opt/homebrew/bin/copilot", "/usr/local/bin/copilot"); ok {
		return p, true
	}
	return copilotLookPath("copilot", copilotChildEnv(CopilotExecConfig{}))
}

// CopilotAuthStatus never captures command output or reads credential files.
func CopilotAuthStatus(ctx context.Context, cfg CopilotExecConfig) (CopilotAuth, error) {
	return copilotAuthStatus(ctx, cfg, runtime.GOOS, copilotLookPath)
}

func copilotAuthStatus(ctx context.Context, cfg CopilotExecConfig, platform string, lookup func(string, []string) (string, bool)) (CopilotAuth, error) {
	probeCtx, cancel := context.WithTimeout(ctx, copilotProbeTimeout)
	defer cancel()
	for _, layer := range []struct {
		name, mechanism string
		args            []string
	}{
		{"gh", "gh", []string{"auth", "status"}},
		{"security", "keychain", []string{"find-generic-password", "-s", "copilot-cli"}},
	} {
		if layer.name == "security" && platform != "darwin" {
			continue
		}
		if err := probeCtx.Err(); err != nil {
			return CopilotAuth{State: CopilotAuthUnknown}, err
		}
		path, ok := lookup(layer.name, copilotChildEnv(cfg))
		if !ok {
			continue
		}
		cmd := copilotCommand(probeCtx, cfg, path, layer.args...)
		cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
		err := cmd.Run()
		if probeCtx.Err() != nil {
			return CopilotAuth{State: CopilotAuthUnknown}, probeCtx.Err()
		}
		if err == nil {
			return CopilotAuth{State: CopilotSignedIn, Mechanism: layer.mechanism}, nil
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return CopilotAuth{State: CopilotAuthUnknown}, copilotUnsupported("auth probe unavailable")
		}
	}
	return CopilotAuth{State: CopilotSignedOut}, nil
}

// NewCopilotExec probes only --version and --help. Auth is checked separately
// when capabilities or Start are requested; no model request occurs here.
func NewCopilotExec(ctx context.Context, cfg CopilotExecConfig) (*CopilotExec, error) {
	return newCopilotExec(ctx, cfg, func(ctx context.Context) (CopilotAuth, error) { return CopilotAuthStatus(ctx, cfg) })
}

func newCopilotExec(ctx context.Context, cfg CopilotExecConfig, auth func(context.Context) (CopilotAuth, error)) (*CopilotExec, error) {
	if !copilotModel.MatchString(cfg.Model) || strings.EqualFold(cfg.Model, "auto") {
		return nil, copilotUnsupported("an explicit model is required")
	}
	if !copilotExecutable(cfg.BinaryPath) {
		return nil, copilotUnsupported("binary unavailable")
	}
	workspace, err := workerDirectory(cfg.Workspace)
	if err != nil {
		return nil, copilotUnsupported("workspace unavailable")
	}
	cfg.Workspace = workspace
	if cfg.CopilotHome != "" && !filepath.IsAbs(cfg.CopilotHome) {
		return nil, copilotUnsupported("Copilot home must be absolute")
	}
	// Own the slices so a caller cannot alter a preflighted configuration.
	cfg.AvailableTools, cfg.AllowTools, cfg.DenyTools = slices.Clone(cfg.AvailableTools), slices.Clone(cfg.AllowTools), slices.Clone(cfg.DenyTools)
	st, err := os.Stat(cfg.BinaryPath)
	if err != nil {
		return nil, copilotUnsupported("binary unavailable")
	}
	a := &CopilotExec{cfg: cfg, binary: st, authReady: auth, prepare: prepareCopilotWorker}
	probeCtx, cancel := context.WithTimeout(ctx, copilotProbeTimeout)
	defer cancel()
	probe := func(arg string) (string, error) {
		cmd := copilotCommand(probeCtx, cfg, cfg.BinaryPath, arg)
		var out boundedWorkerOutput
		cmd.Stdout, cmd.Stderr = &out, io.Discard
		if cmd.Run() != nil || out.overflow {
			return "", copilotUnsupported("unrecognized CLI")
		}
		return out.String(), nil
	}
	version, err := probe("--version")
	if err != nil {
		return nil, err
	}
	version = strings.TrimSuffix(strings.SplitN(version, "\n", 2)[0], "\r")
	if !copilotVersion.MatchString(version) {
		return nil, copilotUnsupported("unrecognized CLI")
	}
	help, err := probe("--help")
	if err != nil {
		return nil, err
	}
	// Token boundaries prevent --model-alias or --resume-other from passing.
	for _, flag := range copilotRequiredFlags {
		pattern := `(^|[\s,])` + regexp.QuoteMeta(flag) + `($|[\s=\[<,])`
		if !regexp.MustCompile(pattern).MatchString(help) {
			return nil, copilotUnsupported("unrecognized CLI")
		}
	}
	a.preflight = CopilotExecPreflight{Harness: a.Name(), Version: version, Model: cfg.Model, Workspace: workspace, Cancel: true, Timeout: CopilotWorkerTimeout}
	return a, nil
}

func (a *CopilotExec) Name() string                    { return "copilot" }
func (a *CopilotExec) Preflight() CopilotExecPreflight { return a.preflight }
func (a *CopilotExec) ready(ctx context.Context) error {
	auth, err := a.authReady(ctx)
	if err != nil || auth.State != CopilotSignedIn {
		return copilotUnsupported("auth unavailable")
	}
	// Auth probes may take seconds. Check the binary after them, immediately
	// before capability approval or launch, as the Claude adapter does.
	st, err := os.Stat(a.cfg.BinaryPath)
	if err != nil || !os.SameFile(a.binary, st) || st.Size() != a.binary.Size() || !st.ModTime().Equal(a.binary.ModTime()) || st.Mode()&0o111 == 0 {
		return copilotUnsupported("binary changed or unavailable after preflight")
	}
	return nil
}
func (a *CopilotExec) Capabilities(ctx context.Context) (harness.Capabilities, error) {
	if err := a.ready(ctx); err != nil {
		return harness.Capabilities{}, err
	}
	return harness.Capabilities{Launch: true, Cancel: true, Resume: true, Usage: true, Models: []string{a.cfg.Model}}, nil
}

func (a *CopilotExec) Start(ctx context.Context, req harness.Request) (harness.Handle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	caps, err := a.Capabilities(ctx)
	if err != nil {
		return nil, err
	}
	if err := harness.Check(a.Name(), caps, req); err != nil {
		return nil, err
	}
	workspace, err := workerDirectory(req.Workspace)
	if err != nil || workspace != a.cfg.Workspace {
		return nil, copilotUnsupported("workspace does not match the allowlist")
	}
	if req.Limits.Timeout > CopilotWorkerTimeout || len(req.Prompt) == 0 || len(req.Prompt) > 64<<10 || req.ResumeSession != "" && !copilotSession.MatchString(req.ResumeSession) {
		return nil, copilotUnsupported("job exceeds fixed limits")
	}
	args := []string{"-C", workspace, "-p", req.Prompt, "--model", a.cfg.Model, "--output-format", "json", "--no-ask-user", "--no-auto-update", "--disable-builtin-mcps", "--no-custom-instructions", "--available-tools=" + strings.Join(a.cfg.AvailableTools, ",")}
	for _, tool := range a.cfg.AllowTools {
		args = append(args, "--allow-tool="+tool)
	}
	args = append(args, "--deny-tool=shell(git push)", "--deny-tool=shell(gh:*)")
	for _, tool := range a.cfg.DenyTools {
		args = append(args, "--deny-tool="+tool)
	}
	if req.ResumeSession != "" {
		args = append(args, "--resume="+req.ResumeSession)
	}
	h := &copilotExecHandle{codexExecHandle: codexExecHandle{events: make(chan harness.Event, 32), done: make(chan struct{}), requestedModel: a.cfg.Model}, stopDone: make(chan struct{})}
	// Retain only controls for the opt-in smoke, never the prompt.
	h.argv = slices.Clone(args)
	h.argv[3] = "<prompt omitted>"
	cmd := copilotCommand(context.Background(), a.cfg, a.cfg.BinaryPath, args...)
	run, err := startOwnedWorkerCommandUsing(cmd, "", h.readStream, a.prepare)
	if err != nil {
		return nil, err
	}
	h.run = run
	// H-01 cancels its startup context on return; detach after the handoff.
	stopStartup := context.AfterFunc(ctx, func() { _ = h.Cancel(context.Background()) })
	if !stopStartup() && ctx.Err() != nil {
		_ = h.Cancel(context.Background())
	}
	// Attribute cancellation during Start before a fast clean exit can be
	// finalized. The owned worker can complete independently of this handle.
	go h.finish()
	go func() {
		timer := time.NewTimer(req.Limits.Timeout)
		defer timer.Stop()
		select {
		case <-timer.C:
			_ = h.Cancel(context.Background())
		case <-h.done:
		}
	}()
	return h, nil
}

type copilotExecHandle struct {
	codexExecHandle
	cancelRequested bool // mu protects attribution before any signal
	stopOnce        sync.Once
	stopDone        chan struct{}
	stopErr         error
	argv            []string // immutable, prompt omitted
}

func (h *copilotExecHandle) Cancel(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.mu.Lock()
	select {
	case <-h.done:
		h.mu.Unlock()
		return nil
	default:
	}
	h.stopOnce.Do(func() {
		var grace func() error
		if owner, ok := h.run.owner.(interface{ ArmGrace() func() error }); ok {
			grace = owner.ArmGrace()
		}
		// Acquiring the phase precedes cancellation attribution. Exit cleanup
		// cannot win between recording the request and arming its grace phase.
		h.cancelRequested = true
		go func() {
			if grace != nil {
				h.stopErr = grace()
			}
			h.stopErr = errors.Join(h.stopErr, h.run.stop())
			close(h.stopDone)
		}()
	})
	h.mu.Unlock()
	select {
	case <-h.stopDone:
		return h.stopErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *copilotExecHandle) readStream(stdout io.Reader) error {
	scan := bufio.NewScanner(stdout)
	scan.Buffer(make([]byte, 4096), 1<<20)
	result := harness.Result{State: harness.StateUnknown}
	terminal, failed, invalid := false, false, false
	total := 0
	for scan.Scan() {
		total += len(scan.Bytes()) + 1
		var ev struct {
			Type      string          `json:"type"`
			Ephemeral bool            `json:"ephemeral"`
			SessionID string          `json:"sessionId"`
			ExitCode  *int            `json:"exitCode"`
			Usage     json.RawMessage `json:"usage"`
			Data      struct {
				Model string `json:"model"`
			} `json:"data"`
		}
		if total > 4<<20 || json.Unmarshal(scan.Bytes(), &ev) != nil || terminal {
			invalid = true
			break
		}
		switch ev.Type {
		case "model.call_start", "session.tools_updated", "assistant.message", "model.call_final_result":
			if ev.Data.Model != "" {
				result.Model = ev.Data.Model
				failed = failed || result.Model != h.requestedModel
			} else if ev.Type == "model.call_start" {
				invalid = true
			}
		case "result":
			terminal = true
			invalid = ev.ExitCode == nil || !copilotSession.MatchString(ev.SessionID) || result.Model == ""
			failed = failed || ev.ExitCode != nil && *ev.ExitCode != 0
			if ev.Usage != nil {
				// Usage has no premium-request or duration fields. Do not invent
				// token counts, dollars or a conversion from premium requests.
				result.Usage = harness.NormalizeUsage(&harness.Usage{Provider: "github", Model: result.Model})
			}
			h.mu.Lock()
			h.session = ev.SessionID
			h.mu.Unlock()
		case "session.info", "session.mcp_servers_loaded", "user.message", "assistant.turn_start", "assistant.message_start", "assistant.message_delta", "assistant.reasoning_delta", "assistant.reasoning", "assistant.tool_call_delta", "tool.execution_start", "tool.execution_complete", "model.call_finished", "assistant.turn_end", "session.usage_checkpoint", "session.background_tasks_changed", "assistant.idle":
		default:
			invalid = true
		}
		if failed || invalid {
			break
		}
		if !ev.Ephemeral {
			select {
			case h.events <- harness.Event{Kind: harness.EventProgress, Summary: "Copilot " + ev.Type}:
			default:
			}
		}
	}
	invalid = invalid || scan.Err() != nil
	h.mu.Lock()
	h.result, h.invalid, h.failed, h.completed = result, invalid, failed, terminal
	h.mu.Unlock()
	if invalid || failed {
		return errors.New("unsupported Copilot stream")
	}
	return nil
}

func (h *copilotExecHandle) finish() {
	t := <-h.run.done
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case t.containment != workerContained:
		h.result.State = harness.StateUnknown
	case h.invalid:
		h.result.State = harness.StateUnknown
	case h.failed:
		h.result.State = harness.StateFailed
	case h.cancelRequested:
		h.result.State = harness.StateCancelled
	case h.completed && t.exit.Success:
		h.result.State = harness.StateSucceeded
	case !t.exit.Success:
		h.result.State = harness.StateFailed
	default:
		h.result.State = harness.StateUnknown
	}
	h.result.Success = h.result.State == harness.StateSucceeded
	h.result.NativeSession, h.result.Containment = h.session, t.containment
	close(h.events)
	close(h.done)
}
