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
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

const ClaudeWorkerTimeout = 2 * time.Minute

// ClaudeExecConfig selects one local, tool-disabled print-mode execution path.
// AuthMode names a mechanism, never a credential. This slice supports only
// Anthropic API-key auth supplied by the process environment.
type ClaudeExecConfig struct {
	BinaryPath string
	Workspace  string
	Provider   string
	AuthMode   string
	Model      string
}

type ClaudeExecPreflight struct {
	Harness   string        `json:"harness"`
	Version   string        `json:"version"`
	Provider  string        `json:"provider"`
	AuthMode  string        `json:"auth_mode"`
	Model     string        `json:"model"`
	Workspace string        `json:"workspace"`
	Cancel    bool          `json:"cancel"`
	Timeout   time.Duration `json:"timeout"`
}

// ClaudeExec implements H-01. Call harness.Run with the caller's recorder and
// explicit approval binding; this adapter does not manufacture authorization.
type ClaudeExec struct {
	cfg       ClaudeExecConfig
	preflight ClaudeExecPreflight
	binary    os.FileInfo
	authReady func() bool
}

var claudePinnedModel = regexp.MustCompile(`^claude-[a-z0-9]+(?:-[a-z0-9]+)*-[0-9]{8}$`)
var claudeVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+ \(Claude Code\)$`)

func claudeUnsupported(why string) error {
	return errors.Join(harness.ErrUnsupported, errors.New("claude code: "+why))
}

// NewClaudeExec probes only local version/help. It never logs in, reads auth
// files, installs software, or makes a model request. Presence is not proof of
// credential validity; the runtime must report any provider rejection.
func NewClaudeExec(ctx context.Context, cfg ClaudeExecConfig) (*ClaudeExec, error) {
	return newClaudeExec(ctx, cfg, func() bool {
		return strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")) != ""
	})
}

func newClaudeExec(ctx context.Context, cfg ClaudeExecConfig, authReady func() bool) (*ClaudeExec, error) {
	if cfg.Provider != "anthropic" || cfg.AuthMode != "api-key" || !claudePinnedModel.MatchString(cfg.Model) {
		return nil, claudeUnsupported("explicit Anthropic API-key auth and a dated model ID are required")
	}
	workspace, err := workerDirectory(cfg.Workspace)
	if err != nil {
		return nil, err
	}
	cfg.Workspace = workspace
	if !filepath.IsAbs(cfg.BinaryPath) || SSHWrapperHost(cfg.BinaryPath) != "" {
		return nil, claudeUnsupported("an explicit local binary is required")
	}
	st, err := os.Stat(cfg.BinaryPath)
	if err != nil || !st.Mode().IsRegular() || st.Mode()&0o111 == 0 {
		return nil, claudeUnsupported("binary unavailable")
	}
	a := &ClaudeExec{cfg: cfg, binary: st, authReady: authReady}
	if err := a.ready(); err != nil {
		return nil, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	probe := func(arg string) (string, error) {
		cmd := a.command(probeCtx, false, arg)
		var out boundedWorkerOutput
		cmd.Stdout, cmd.Stderr = &out, io.Discard
		if cmd.Run() != nil || out.overflow {
			return "", claudeUnsupported("local CLI probe failed")
		}
		return strings.TrimSpace(out.String()), nil
	}
	version, err := probe("--version")
	if err != nil {
		return nil, err
	}
	if len(version) > 100 || !claudeVersion.MatchString(version) {
		return nil, claudeUnsupported("unrecognized CLI version")
	}
	help, err := probe("--help")
	if err != nil {
		return nil, err
	}
	for _, flag := range []string{"--print", "--output-format", "--verbose", "--model", "--bare", "--safe-mode", "--restricted", "--tools", "--permission-mode", "--setting-sources", "--strict-mcp-config", "--mcp-config", "--disable-slash-commands", "--no-session-persistence"} {
		if !strings.Contains(help, flag) {
			return nil, claudeUnsupported("CLI lacks required print-mode controls")
		}
	}
	a.preflight = ClaudeExecPreflight{Harness: a.Name(), Version: version, Provider: cfg.Provider,
		AuthMode: cfg.AuthMode, Model: cfg.Model, Workspace: workspace, Cancel: true, Timeout: ClaudeWorkerTimeout}
	return a, nil
}

func (a *ClaudeExec) ready() error {
	if !a.authReady() {
		return claudeUnsupported("API-key auth is missing")
	}
	st, err := os.Stat(a.cfg.BinaryPath)
	if err != nil || !os.SameFile(a.binary, st) || st.Size() != a.binary.Size() || !st.ModTime().Equal(a.binary.ModTime()) || st.Mode()&0o111 == 0 {
		return claudeUnsupported("binary changed or unavailable after preflight")
	}
	return nil
}

func (a *ClaudeExec) Name() string                   { return "claude-code" }
func (a *ClaudeExec) Preflight() ClaudeExecPreflight { return a.preflight }
func (a *ClaudeExec) Capabilities(context.Context) (harness.Capabilities, error) {
	if err := a.ready(); err != nil {
		return harness.Capabilities{}, err
	}
	return harness.Capabilities{Launch: true, Cancel: true, Usage: true, Models: []string{a.cfg.Model}}, nil
}

func (a *ClaudeExec) command(ctx context.Context, authenticated bool, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, a.cfg.BinaryPath, args...)
	cmd.Dir = a.cfg.Workspace
	// Allowlist environment entries so provider selectors, fallback models,
	// auth helpers, proxies, and customization flags cannot alter this path.
	for _, key := range []string{"HOME", "PATH", "TMPDIR", "LANG"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	if authenticated {
		cmd.Env = append(cmd.Env, "ANTHROPIC_API_KEY="+os.Getenv("ANTHROPIC_API_KEY"))
	}
	cmd.Env = append(cmd.Env, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var once sync.Once
	var stopErr error
	cmd.Cancel = func() error {
		once.Do(func() { stopErr = killCodexGroup(cmd) })
		return stopErr
	}
	cmd.WaitDelay = time.Second
	return cmd
}

func (a *ClaudeExec) Start(ctx context.Context, req harness.Request) (harness.Handle, error) {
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
		return nil, claudeUnsupported("workspace does not match the allowlist")
	}
	if req.Limits.Timeout > ClaudeWorkerTimeout || len(req.Prompt) == 0 || len(req.Prompt) > 64<<10 {
		return nil, claudeUnsupported("job exceeds fixed limits")
	}
	args := []string{"--print", "--output-format", "stream-json", "--verbose", "--model", a.cfg.Model,
		"--bare", "--safe-mode", "--restricted", "--tools", "", "--permission-mode", "dontAsk",
		"--setting-sources", "", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
		"--disable-slash-commands", "--no-session-persistence"}
	// H-01 cancels its startup context when Start returns. S2-04 owns
	// process termination and tree cleanup after successful launch.
	h := &claudeExecHandle{codexExecHandle: codexExecHandle{
		events: make(chan harness.Event, 8), done: make(chan struct{}), requestedModel: a.cfg.Model,
		provider: a.cfg.Provider,
	}}
	cmd := a.command(context.Background(), true, args...)
	run, err := startOwnedWorkerCommandUsing(cmd, req.Prompt, h.readStream, prepareWorkerCommand)
	if err != nil {
		return nil, err
	}
	h.run = run
	stopStartup := context.AfterFunc(ctx, func() { _ = h.Cancel(context.Background()) })
	if !stopStartup() && ctx.Err() != nil {
		_ = h.Cancel(context.Background())
	}
	go func() {
		timer := time.NewTimer(req.Limits.Timeout)
		defer timer.Stop()
		select {
		case <-timer.C:
			_ = h.Cancel(context.Background())
		case <-h.done:
		}
	}()
	go h.finish()
	return h, nil
}

type claudeExecHandle struct {
	codexExecHandle
	cancelRequested, interrupted bool // guarded by mu
}

func (h *claudeExecHandle) Cancel(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.mu.Lock()
	h.cancelRequested = true
	h.mu.Unlock()
	return h.run.stop()
}

func (h *claudeExecHandle) readStream(stdout io.Reader) error {
	model := h.requestedModel
	scan := bufio.NewScanner(stdout)
	scan.Buffer(make([]byte, 4096), 1<<20)
	unterminated := false
	scan.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		advance, token, err := bufio.ScanLines(data, atEOF)
		unterminated = atEOF && token != nil && advance == len(data) && len(data) > 0 && data[len(data)-1] != '\n'
		return advance, token, err
	})
	result := harness.Result{State: harness.StateUnknown}
	initialized, terminal, failed, invalid := false, false, false, false
	truncated := false
	total := 0
	progress := func(summary string) {
		select {
		case h.events <- harness.Event{Kind: harness.EventProgress, Summary: summary}:
		default: // A slow consumer never holds up collection or cancellation.
		}
	}
	checkModel := func(actual string) {
		if actual != "" {
			result.Model = actual
			failed = failed || actual != model
		}
	}
	for scan.Scan() {
		total += len(scan.Bytes()) + 1
		var ev struct {
			Type, Subtype     string
			SessionID         string `json:"session_id"`
			Model             string
			IsError           bool `json:"is_error"`
			Tools             []json.RawMessage
			MCPServers        []json.RawMessage `json:"mcp_servers"`
			PermissionDenials []json.RawMessage `json:"permission_denials"`
			Message           struct {
				Model   string
				Content []struct{ Type string }
			}
			Usage *struct {
				Input  int64 `json:"input_tokens"`
				Output int64 `json:"output_tokens"`
			}
			Cost       *float64 `json:"total_cost_usd"`
			ModelUsage map[string]json.RawMessage
		}
		// Explicit tags cover snake_case fields that encoding/json does not map.
		parseErr := json.Unmarshal(scan.Bytes(), &ev)
		fragment, passiveFragment := false, false
		if total <= 4<<20 && unterminated && parseErr != nil &&
			errors.Is(json.NewDecoder(strings.NewReader(scan.Text())).Decode(&ev), io.ErrUnexpectedEOF) {
			// Retain completed fields and nested blocks before considering a
			// cancellation. Unmarshal does not populate an incomplete document.
			decoder := json.NewDecoder(strings.NewReader(scan.Text()))
			decoder.UseNumber()
			partial, passiveTail, _ := claudePartialValue(decoder, "", 0)
			encoded, err := json.Marshal(partial)
			if err == nil && json.Unmarshal(encoded, &ev) == nil {
				fragment = true
				passiveFragment = passiveTail && ev.Type == "assistant"
			}
		}
		if total > 4<<20 || parseErr != nil && !fragment || ev.Type == "" {
			invalid = true
			break
		}
		if terminal || ev.SessionID != "" && initialized && ev.SessionID != h.NativeSession() {
			invalid = true
			break
		}
		checkModel(ev.Model)
		// Only passive assistant content is supported. Inspect every message,
		// including user tool results, and refuse new block types by default.
		for _, content := range ev.Message.Content {
			switch content.Type {
			case "text", "thinking", "redacted_thinking":
			default:
				failed = true
			}
		}
		switch ev.Type {
		case "system":
			if ev.Subtype == "init" {
				if initialized || ev.SessionID == "" || ev.Model == "" {
					invalid = true
					break
				}
				failed = failed || len(ev.Tools) != 0 || len(ev.MCPServers) != 0
				// Missing or null inventories do not prove tools are disabled.
				if !failed && (ev.Tools == nil || ev.MCPServers == nil) {
					invalid = true
					break
				}
				initialized = true
				h.mu.Lock()
				h.session = ev.SessionID
				h.mu.Unlock()
				progress("Claude Code started")
			} else {
				invalid = true
			}
		case "assistant":
			if !initialized || ev.SessionID == "" {
				invalid = true
				break
			}
			checkModel(ev.Message.Model)
			if !fragment {
				progress("Claude Code progress")
			}
		case "user":
			// Print-mode input arrives on stdin. A user stream event is
			// unsupported; a tool-result block above is an explicit failure.
			if !failed {
				invalid = true
			}
		case "result":
			terminal = true
			invalid = !initialized || ev.SessionID == ""
			failed = failed || ev.IsError || ev.Subtype != "success" || len(ev.PermissionDenials) != 0
			for actual := range ev.ModelUsage {
				checkModel(actual)
			}
			if ev.Usage != nil || ev.Cost != nil {
				usage := &harness.Usage{CostUSD: ev.Cost, Provider: h.provider, Model: result.Model}
				if ev.Usage != nil {
					usage.InputTokens, usage.OutputTokens = ev.Usage.Input, ev.Usage.Output
				}
				result.Usage = harness.NormalizeUsage(usage)
			}
		default:
			// Unknown events can carry tool activity or other unsupported work.
			if !failed {
				invalid = true
			}
		}
		if fragment {
			truncated = passiveFragment && !invalid && !failed
			invalid = invalid || !failed // A prefix cannot establish success.
			break
		}
		if invalid || failed {
			break
		}
	}
	invalid = invalid || scan.Err() != nil
	h.mu.Lock()
	h.result, h.invalid, h.failed, h.completed = result, invalid, failed, initialized && terminal
	// Snapshot the external request before parser rejection can stop the owner.
	// A later Cancel cannot relabel an earlier invalid-output cleanup.
	h.interrupted = truncated && h.cancelRequested
	h.mu.Unlock()
	if invalid || failed {
		// The owner stops, drains output, and confirms tree exit before finish.
		return errors.New("unsupported Claude Code stream")
	}
	return nil
}

// claudePartialValue retains every completed token in a truncated JSON value.
// Only interrupted passive strings or missing closing delimiters qualify for
// cancellation; incomplete identity/model/type fields and excessive depth refuse.
// Object members stay in document order, including duplicates: decoding into
// the event must preserve encoding/json's struct merge and case-folding rules.
func claudePartialValue(d *json.Decoder, field string, depth int) (any, bool, error) {
	if depth > 64 {
		return nil, false, errors.New("Claude Code fragment exceeds nesting limit")
	}
	token, err := d.Token()
	if err != nil {
		passive := field == "text" || field == "thinking" || field == "signature"
		return nil, passive && errors.Is(err, io.ErrUnexpectedEOF), err
	}
	switch token {
	case json.Delim('{'):
		object := json.RawMessage{'{'}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return append(object, '}'), false, err
			}
			name, ok := key.(string)
			if !ok {
				return append(object, '}'), false, errors.New("invalid Claude Code fragment key")
			}
			value, passive, err := claudePartialValue(d, name, depth+1)
			encoded, encodeErr := json.Marshal(value)
			if encodeErr != nil {
				return append(object, '}'), false, encodeErr
			}
			if len(object) > 1 {
				object = append(object, ',')
			}
			encodedKey, _ := json.Marshal(name)
			object = append(object, encodedKey...)
			object = append(object, ':')
			object = append(object, encoded...)
			if err != nil {
				return append(object, '}'), passive, err
			}
		}
		_, err := d.Token()
		return append(object, '}'), errors.Is(err, io.EOF), err
	case json.Delim('['):
		array := make([]any, 0)
		for d.More() {
			value, passive, err := claudePartialValue(d, "", depth+1)
			array = append(array, value)
			if err != nil {
				return array, passive, err
			}
		}
		_, err := d.Token()
		return array, errors.Is(err, io.EOF), err
	default:
		return token, false, nil
	}
}

func (h *claudeExecHandle) finish() {
	t := <-h.run.done
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case t.containment != workerContained:
		h.result.State = harness.StateUnknown
	case h.interrupted && !h.failed && t.stopped && t.exit.Killed:
		h.result.State = harness.StateCancelled
	case h.invalid:
		h.result.State = harness.StateUnknown
	case h.failed:
		h.result.State = harness.StateFailed
	case h.completed && t.exit.Success:
		h.result.State = harness.StateSucceeded
	case t.stopped && t.exit.Killed:
		h.result.State = harness.StateCancelled
	case !t.exit.Success:
		h.result.State = harness.StateFailed
	default:
		h.result.State = harness.StateUnknown
	}
	h.result.Success = h.result.State == harness.StateSucceeded
	h.result.NativeSession = h.session
	h.result.Containment = t.containment
	close(h.events)
	close(h.done)
}
