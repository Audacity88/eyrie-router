package adapter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/BurntSushi/toml"
	"github.com/google/uuid"
)

// codexConfig is the on-disk config for Eyrie agents powered by Codex App Server.
// Eyrie owns identity and routing; Codex owns one or more persisted runtime threads.
type codexConfig struct {
	BinaryPath       string            `json:"binary_path,omitempty"`
	CWD              string            `json:"cwd,omitempty"`
	CodexHome        string            `json:"codex_home,omitempty"`
	InstructionsPath string            `json:"instructions_path,omitempty"`
	Model            string            `json:"model,omitempty"`
	Effort           string            `json:"effort,omitempty"`
	Personality      string            `json:"personality,omitempty"`
	ApprovalPolicy   string            `json:"approval_policy,omitempty"`
	Sandbox          string            `json:"sandbox,omitempty"`
	NetworkAccess    bool              `json:"network_access"`
	ThreadID         string            `json:"thread_id,omitempty"`
	Threads          map[string]string `json:"threads,omitempty"`
	ContextPending   map[string]string `json:"context_pending,omitempty"` // session -> thread awaiting successful context delivery
	// StartPending survives ambiguous creation until the session is reset.
	StartPending map[string]bool `json:"thread_start_pending,omitempty"`
}

// CodexAdapter implements Agent by launching Codex App Server as the runtime
// behind an Eyrie-owned agent identity.
type CodexAdapter struct {
	id            string
	name          string
	configPath    string
	workspacePath string

	mu  sync.Mutex
	cfg codexConfig
}

// CodexTargetBinding carries the caller's validated routing constraints through
// the configuration reload at dispatch. It grants no execution authorization.
type CodexTargetBinding struct {
	SessionKey string
	// ThreadID is optional. Unpinned targets use the adapter's captured session
	// mapping, which must still match the reloaded dispatch configuration.
	ThreadID    string
	ConfigModel string
	Model       string
}

type codexTargetBindingKey struct{}

var ErrCodexTargetChanged = errors.New("codex: target binding changed before dispatch")

// WithCodexTargetBinding also applies to SendMessage and ContextStreamer: all
// Codex turn paths converge on streamMessage before any process is launched.
func WithCodexTargetBinding(ctx context.Context, binding CodexTargetBinding) context.Context {
	return context.WithValue(ctx, codexTargetBindingKey{}, binding)
}

func checkCodexTargetConfig(ctx context.Context, cfg codexConfig, sessionKey string) error {
	b, bound := ctx.Value(codexTargetBindingKey{}).(CodexTargetBinding)
	if !bound {
		return nil
	}
	if codexSessionKey(sessionKey) != codexSessionKey(b.SessionKey) || cfg.Model == "" ||
		(cfg.Model != b.ConfigModel && cfg.Model != b.Model) ||
		codexConfigThread(cfg, sessionKey) != b.ThreadID {
		return ErrCodexTargetChanged
	}
	return nil
}

func codexConfigThread(cfg codexConfig, sessionKey string) string {
	key := codexSessionKey(sessionKey)
	if thread := cfg.Threads[key]; thread != "" {
		return thread
	}
	if key == "default" {
		return cfg.ThreadID
	}
	return ""
}

// In-flight turns live in a process-wide registry keyed by agent id and
// session, not on the adapter: discovery builds a new CodexAdapter on every
// lookup, so the instance that serves Stop or Interrupt is usually not the
// one that started the turn.
var (
	codexRunsMu sync.Mutex
	codexRuns   = map[codexRunKey]*codexRun{}
	// Stop closes turn admission before scanning runs. Discovery creates
	// fresh adapters, so only an explicit successful Start/Restart clears it.
	codexStopped = map[string]bool{}
)

// Most recent opened session, for the shared diagnostic freshness signal.
// Prompt selection uses codexThread's result directly, before turn/start.
var codexSessionOpens sync.Map // codexRunKey -> bool

// Discovery creates separate adapters that share a config file. Serialize
// read/modify/write so concurrent sessions retain each other's context receipts.
var codexConfigMu sync.Mutex

type codexRunKey struct{ agent, session string }

// codexLastTurn records when each agent's most recent turn ended, so Status
// can report LastTask across adapter instances.
var codexLastTurn = map[string]time.Time{}

const codexTaskPreviewMax = 80

// codexTaskPreview is the first line of a prompt, trimmed to
// codexTaskPreviewMax runes. Status is served on the loopback management API
// only; it never leaves the machine.
func codexTaskPreview(message string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(message), "\n")
	line = strings.TrimSpace(line)
	if r := []rune(line); len(r) > codexTaskPreviewMax {
		line = string(r[:codexTaskPreviewMax-1]) + "…"
	}
	return line
}

// codexRun is one in-flight turn: the app-server process serving it and the
// ids turn/interrupt needs. done closes when the stream goroutine exits.
type codexRun struct {
	agentName      string
	done           chan struct{}
	startedAt      time.Time
	task           string    // short preview of the prompt, for the status view
	mailboxAttempt string    // immutable attempt ID, independent of the session
	lastProgress   time.Time // guarded by mu; explicit runtime events only
	approvalState  string    // guarded by mu; no approval text
	mailboxOutcome string    // guarded by mu; only terminal runtime evidence sets failed/handled

	mu       sync.Mutex
	client   *codexRPCClient
	threadID string
	turnID   string
	killFn   func()
	killed   bool // Interrupt had to force-kill; the stream must end in an error
	stopping bool // Interrupt arrived before the process existed
	killedC  chan struct{}
}

// killedCh closes when kill is called.
func (r *codexRun) killedCh() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.killedC == nil {
		r.killedC = make(chan struct{})
		if r.killed {
			close(r.killedC)
		}
	}
	return r.killedC
}

func (r *codexRun) setThread(c *codexRPCClient, threadID string) {
	r.mu.Lock()
	r.client, r.threadID = c, threadID
	r.mu.Unlock()
}

// interruptTarget returns what turn/interrupt needs, or ok=false if the turn
// hasn't started far enough to be interrupted politely.
func (r *codexRun) interruptTarget() (c *codexRPCClient, threadID, turnID string, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.client, r.threadID, r.turnID, r.client != nil && r.turnID != ""
}

func (r *codexRun) setKill(f func()) {
	r.mu.Lock()
	r.killFn = f
	stop := r.stopping
	r.mu.Unlock()
	if stop {
		r.kill()
	}
}

// kill force-ends the run's app server. Before the process exists it marks
// the run so setKill kills it the moment it starts.
func (r *codexRun) kill() {
	r.mu.Lock()
	if !r.killed && r.killedC != nil {
		close(r.killedC)
	}
	r.killed = true
	f := r.killFn
	if f == nil {
		r.stopping = true
	}
	r.mu.Unlock()
	if f != nil {
		f()
	}
}

func (r *codexRun) wasKilled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.killed
}

func (r *codexRun) setTurnID(id string) {
	if id == "" {
		return
	}
	r.mu.Lock()
	if r.turnID == "" {
		r.turnID = id
	}
	r.mu.Unlock()
}

func (r *codexRun) currentTurnID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.turnID
}

// How long Interrupt waits for the turn to end after turn/interrupt before it
// kills the app-server process. Variables so tests can shorten them.
var (
	codexInterruptRequestTimeout = 5 * time.Second
	codexInterruptGrace          = 10 * time.Second
)

// CodexRuntimeID keeps execution evidence shared across mailbox and discovery
// adapters. Visible names are labels when a storage identity is available.
func CodexRuntimeID(instanceID, name, configPath string) string {
	if instanceID != "" {
		return instanceID
	}
	if configPath != "" {
		return "codex:" + filepath.Clean(config.ExpandHome(configPath))
	}
	return name
}

func NewCodexAdapter(id, name, configPath, workspacePath string) *CodexAdapter {
	a := &CodexAdapter{
		id:            id,
		name:          name,
		configPath:    config.ExpandHome(configPath),
		workspacePath: config.ExpandHome(workspacePath),
	}
	_ = a.loadConfig()
	return a
}

// NewCodexMailboxAdapter requires valid persisted configuration. Unattended
// mailbox delivery must not fall back to defaults if an instance was removed
// or its configuration cannot be read.
func NewCodexMailboxAdapter(id, name, configPath, workspacePath string) (*CodexAdapter, error) {
	if configPath == "" {
		return nil, errors.New("codex: mailbox configuration is required")
	}
	a := &CodexAdapter{id: id, name: name, configPath: configPath, workspacePath: workspacePath}
	if err := a.loadConfig(); err != nil {
		return nil, errors.New("codex: mailbox configuration unavailable")
	}
	return a, nil
}

func (a *CodexAdapter) ID() string        { return a.id }
func (a *CodexAdapter) Name() string      { return a.name }
func (a *CodexAdapter) Framework() string { return FrameworkCodex }
func (a *CodexAdapter) BaseURL() string   { return "" }

func (a *CodexAdapter) Health(_ context.Context) (*HealthStatus, error) {
	bin := a.binaryPath()
	if !filepath.IsAbs(bin) {
		resolved := config.LookPathEnriched(bin)
		if resolved != bin {
			return &HealthStatus{Alive: true}, nil
		}
		if _, err := exec.LookPath(bin); err != nil {
			return &HealthStatus{Alive: false}, nil
		}
		return &HealthStatus{Alive: true}, nil
	}
	if filepath.IsAbs(bin) {
		if _, err := os.Stat(bin); err != nil {
			return &HealthStatus{Alive: false}, nil
		}
	}
	return &HealthStatus{Alive: true}, nil
}

// Status reports the configured model and provider without network calls.
// The provider is Codex's top-level model_provider from the config.toml
// the app-server reads (CODEX_HOME, which Eyrie sets to cfg.CodexHome),
// "openai" (Codex's default) when that file sets none. When binary_path
// is an ssh wrapper the app-server runs on another machine with that
// machine's config, which Status cannot read cheaply: Provider is then
// "" (unknown), not a guess. ProviderStatus is "" because nothing is probed.
func (a *CodexAdapter) Status(_ context.Context) (*AgentStatus, error) {
	cfg := a.currentConfig()
	provider := ""
	route, err := SSHWrapperRoute(a.commandPath())
	if err == nil && route.Dest == "" {
		provider = "openai"
		if cfg.CodexHome != "" {
			var top struct {
				ModelProvider string `toml:"model_provider"`
			}
			if _, err := toml.DecodeFile(filepath.Join(config.ExpandHome(cfg.CodexHome), "config.toml"), &top); err == nil && top.ModelProvider != "" {
				provider = top.ModelProvider
			}
		}
	}
	st := &AgentStatus{
		Provider:  provider,
		Model:     cfg.Model,
		Channels:  []string{"codex-app-server"},
		BusyState: "idle",
	}
	st.Execution = a.executionSnapshot()
	busy, task, last := a.runSnapshot()
	if busy {
		st.BusyState = "busy"
		st.CurrentTask = task
	}
	if !last.IsZero() {
		st.LastTask = &last
	}
	return st, nil
}

// SSHWrapperHost returns the ssh destination when path is a small shell
// script that execs ssh (Coordinator's codex-mini wrapper forwards the
// app-server's stdio to the remote machine), else "". Reads at most 16 KB of a
// local file; no network. An empty host does not prove a local route;
// callers deciding locality must check SSHWrapperRoute's error.
func SSHWrapperHost(path string) string {
	r, _ := SSHWrapperRoute(path)
	return r.Dest
}

// SSHRoute is how a wrapper script reaches its host: the ssh options
// before the destination (-p 2222, -J jump, -F file, -o K=V, ...) and the
// destination itself. Dest is "" when the script does not exec ssh.
type SSHRoute struct {
	Opts []string
	Dest string
}

// SSHWrapperRoute parses the ssh command in a wrapper script, keeping
// shell word boundaries (quotes, backslashes), so `-F '/tmp/ssh config'`
// stays one argument. The error is set when the route cannot be
// reproduced by passing these words to ssh: shell expansion ($VAR, $(...),
// backticks) in an option or the destination, unbalanced quotes, or flags
// that change what ssh does with stdin or the command (-N -f -n -s -W -O
// -G -V). Shell separators, preceding commands, interpreter arguments, and
// execution prefixes other than exec are refused: they can change the cwd,
// environment, or program without that change appearing in the ssh argv.
// Dest is still filled in when known, for callers that only name
// the host.
func SSHWrapperRoute(path string) (SSHRoute, error) {
	f, err := openWorkerRegularFile(path)
	if err != nil {
		return SSHRoute{}, err
	}
	defer f.Close()
	buf := make([]byte, (16<<10)+1)
	n, readErr := io.ReadFull(f, buf)
	text := string(buf[:n])
	if !strings.HasPrefix(text, "#!") {
		return SSHRoute{}, nil
	}
	if n > 16<<10 || readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
		return SSHRoute{}, fmt.Errorf("wrapper in %s cannot be completely inspected", path)
	}
	// Join backslash continuations, then read one command line at a time.
	text = strings.ReplaceAll(text, "\\\n", " ")
	interpreter, ierr := shellWords(strings.TrimSpace(strings.SplitN(text, "\n", 2)[0][2:]))
	var environmentErr error
	if ierr != nil || len(interpreter) != 1 {
		environmentErr = fmt.Errorf("wrapper in %s uses unsupported interpreter arguments", path)
	} else {
		switch filepath.Base(interpreter[0].text) {
		case "sh", "bash", "dash", "zsh":
		default:
			environmentErr = fmt.Errorf("wrapper in %s uses an unsupported shell interpreter", path)
		}
	}
	precedingCommand := false
	for _, line := range strings.Split(text, "\n") {
		words, werr := shellWords(line)
		for _, word := range words {
			if word.expands && strings.Contains(word.text, "ssh") {
				return SSHRoute{}, fmt.Errorf("wrapper in %s has an unresolved SSH expansion", path)
			}
		}
		cmd := commandIndex(words)
		for i, w := range words {
			if filepath.Base(w.text) != "ssh" {
				continue
			}
			// A quoted "ssh" is the program only in command position
			// (exec "/usr/bin/ssh" ...); elsewhere it may be an argument
			// (echo "ssh"). Unquoted, any position counts, as before
			// (timeout 30 ssh ...). Unsure means refuse, never "local".
			if w.quoted && i != cmd {
				return SSHRoute{}, fmt.Errorf("%s names ssh in quotes outside command position; cannot tell where it runs", path)
			}
			// Even when later syntax prevents transfer, the parsed prefix
			// may identify a remote destination for Status and inventory.
			route, err := sshRouteFrom(path, words[i+1:])
			if precedingCommand {
				err = errors.Join(err, fmt.Errorf("wrapper in %s has preceding shell commands; cannot reproduce its execution environment", path))
			}
			if i != 0 && !(i == 1 && words[0].text == "exec" && !words[0].quoted && !words[0].expands) {
				err = errors.Join(err, fmt.Errorf("wrapper in %s has an unsupported execution prefix; cannot reproduce its execution environment", path))
			}
			err = errors.Join(err, environmentErr)
			if werr != nil {
				err = errors.Join(err, fmt.Errorf("wrapper line in %s: %w", path, werr))
			}
			return route, err
		}
		if werr != nil {
			// A separator before ssh hides it from the simple-command
			// parser. Scan the remainder before classifying this as local.
			// Local control flow alone is not an SSH route error.
			all, scanErr := shellScanWords(line)
			if scanErr != nil {
				return SSHRoute{}, fmt.Errorf("wrapper line in %s: %w", path, scanErr)
			}
			for _, word := range all {
				if filepath.Base(word.text) == "ssh" || word.expands && strings.Contains(word.text, "ssh") {
					return SSHRoute{}, fmt.Errorf("wrapper line in %s: %w", path, werr)
				}
			}
		}
		if len(words) != 0 {
			precedingCommand = true
		}
	}
	return SSHRoute{}, nil
}

// commandIndex returns the index of the program word in a simple command:
// the first word after leading exec, command, nohup, env and NAME=value
// assignments; -1 when there is none.
func commandIndex(words []shellWord) int {
	for i, w := range words {
		if w.assignment {
			continue
		}
		if w.quoted {
			return i
		}
		switch w.text {
		case "exec", "command", "nohup", "env":
			continue
		}
		return i
	}
	return -1
}

func isShellName(s string) bool {
	for i, c := range s {
		if !(c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || i > 0 && c >= '0' && c <= '9') {
			return false
		}
	}
	return s != ""
}

// sshArgLetters are ssh flags that take an argument.
const sshArgLetters = "BbcDEeFIiJLlmOoPpQRSWw"

// sshRefusedLetters change what ssh does with stdin or the remote command.
const sshRefusedLetters = "NfnsWOGV"

func sshRouteFrom(path string, words []shellWord) (SSHRoute, error) {
	var r SSHRoute
	var problem error
	note := func(err error) {
		if problem == nil {
			problem = err
		}
	}
	for j := 0; j < len(words); j++ {
		w := words[j]
		if w.expands {
			note(fmt.Errorf("ssh route in %s uses shell expansion (%s)", path, w.text))
		}
		if w.text == "--" {
			j++
			if j < len(words) {
				r.Dest = words[j].text
				if words[j].expands {
					note(fmt.Errorf("ssh route in %s uses shell expansion (%s)", path, words[j].text))
				}
			}
			break
		}
		if !strings.HasPrefix(w.text, "-") || len(w.text) < 2 {
			r.Dest = w.text
			break
		}
		r.Opts = append(r.Opts, w.text)
		flags := w.text[1:]
		for k := 0; k < len(flags); k++ {
			c := flags[k]
			if strings.IndexByte(sshRefusedLetters, c) >= 0 {
				note(fmt.Errorf("ssh route in %s uses -%c, which changes how the command or stdin is handled", path, c))
			}
			if strings.IndexByte(sshArgLetters, c) >= 0 {
				if k == len(flags)-1 && j+1 < len(words) { // argument is the next word
					j++
					r.Opts = append(r.Opts, words[j].text)
					if words[j].expands {
						note(fmt.Errorf("ssh route in %s uses shell expansion (%s)", path, words[j].text))
					}
				}
				break // the rest of this word is the argument
			}
		}
	}
	if r.Dest == "" {
		if problem == nil {
			problem = fmt.Errorf("ssh route in %s has no destination", path)
		}
		return SSHRoute{}, problem
	}
	return r, problem
}

// shellWord is one word of a shell command line after quote removal.
type shellWord struct {
	text       string
	quoted     bool // some part was quoted (so it is not a bare command name)
	expands    bool // contains $ or ` outside single quotes
	operator   bool // unquoted shell control or redirection operator
	assignment bool // an unquoted NAME= prefix, before any quoted value
}

// shellWords splits one line into words the way a POSIX shell would
// before expansion: single quotes are literal, double quotes keep
// backslash escapes for $ ` " \, an unquoted backslash escapes the next
// character, an unquoted # starts a comment at a word start, and an
// unquoted ; | & < > ( ) is refused. Expansion is only detected.
func shellWords(line string) ([]shellWord, error) {
	return lexShellWords(line, false)
}

// shellScanWords scans beyond control operators. It does not make the
// command replayable; it lets admission inspect the whole launcher.
func shellScanWords(line string) ([]shellWord, error) {
	return lexShellWords(line, true)
}

func lexShellWords(line string, scan bool) ([]shellWord, error) {
	var words []shellWord
	var cur strings.Builder
	var w shellWord
	inWord := false
	flush := func() {
		if inWord {
			w.text = cur.String()
			words = append(words, w)
		}
		cur.Reset()
		w = shellWord{}
		inWord = false
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == ' ' || c == '\t':
			flush()
		case c == '#' && !inWord:
			flush()
			return words, nil
		case strings.IndexByte(";|&<>()", c) >= 0:
			flush()
			if !scan {
				return words, fmt.Errorf("unsupported shell separator %q", c)
			}
			op := string(c)
			if i+1 < len(line) {
				pair := line[i : i+2]
				switch pair {
				case "&&", "||", ">>", "<<", ">&", "<&", ";;":
					op = pair
					i++
				}
			}
			words = append(words, shellWord{text: op, operator: true})
		case c == '\\':
			inWord, w.quoted = true, true
			if i+1 < len(line) {
				i++
				cur.WriteByte(line[i])
			}
		case c == '\'':
			inWord, w.quoted = true, true
			end := strings.IndexByte(line[i+1:], '\'')
			if end < 0 {
				return words, errors.New("unbalanced single quote")
			}
			cur.WriteString(line[i+1 : i+1+end])
			i += end + 1
		case c == '"':
			inWord, w.quoted = true, true
			closed := false
			for i++; i < len(line); i++ {
				d := line[i]
				if d == '"' {
					closed = true
					break
				}
				if d == '\\' && i+1 < len(line) && strings.IndexByte("$`\"\\", line[i+1]) >= 0 {
					i++
					cur.WriteByte(line[i])
					continue
				}
				if d == '$' || d == '`' {
					w.expands = true
				}
				cur.WriteByte(d)
			}
			if !closed {
				return words, errors.New("unbalanced double quote")
			}
		case c == '$' && i+1 < len(line) && (line[i+1] == '(' || line[i+1] == '{'):
			// $(...) or ${...}: keep it in the word, only mark it.
			inWord, w.expands = true, true
			open, closer := line[i+1], byte(')')
			if open == '{' {
				closer = '}'
			}
			depth := 0
			j := i + 1
			for ; j < len(line); j++ {
				if line[j] == open {
					depth++
				} else if line[j] == closer {
					depth--
					if depth == 0 {
						break
					}
				}
			}
			if j >= len(line) {
				return words, errors.New("unbalanced $" + string(open))
			}
			cur.WriteString(line[i : j+1])
			i = j
		default:
			if c == '=' && !w.quoted && !w.expands && isShellName(cur.String()) {
				w.assignment = true
			}
			inWord = true
			if c == '$' || c == '`' {
				w.expands = true
			}
			cur.WriteByte(c)
		}
	}
	flush()
	return words, nil
}

// CodexCommandPath resolves a Codex binary_path the way the adapter runs
// it: "" means "codex"; a bare name is looked up in the enriched dirs,
// then PATH. Returns the input when nothing is found.
func CodexCommandPath(binaryPath string) string {
	bin := config.ExpandHome(binaryPath)
	if bin == "" {
		bin = "codex"
	}
	if filepath.IsAbs(bin) {
		return bin
	}
	if resolved := config.LookPathEnriched(bin); resolved != bin {
		return resolved
	}
	if resolved, err := exec.LookPath(bin); err == nil {
		return resolved
	}
	return bin
}

func (a *CodexAdapter) Config(_ context.Context) (*AgentConfig, error) {
	if a.configPath == "" {
		return nil, fmt.Errorf("no config path available")
	}
	data, err := os.ReadFile(a.configPath)
	if err != nil {
		return nil, fmt.Errorf("reading codex config: %w", err)
	}
	return &AgentConfig{Raw: string(data), Format: "json"}, nil
}

func (a *CodexAdapter) Start(context.Context) error {
	if err := a.ensureBinary(); err != nil {
		return err
	}
	codexRunsMu.Lock()
	delete(codexStopped, a.id)
	codexRunsMu.Unlock()
	return nil
}

// Stop interrupts every in-flight turn this adapter started, killing any
// app-server process that doesn't end within the grace period, and holds later
// turns until an explicit Start/Restart. Codex has no
// long-lived process of its own between turns, so there is nothing else to stop.
func (a *CodexAdapter) Stop(ctx context.Context) error {
	codexRunsMu.Lock()
	codexStopped[a.id] = true
	var keys []string
	for k := range codexRuns {
		if k.agent == a.id {
			keys = append(keys, k.session)
		}
	}
	codexRunsMu.Unlock()
	var errs []error
	for _, k := range keys {
		if err := a.Interrupt(ctx, k); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
func (a *CodexAdapter) Restart(ctx context.Context) error { return a.Start(ctx) }

func (a *CodexAdapter) TailLogs(ctx context.Context) (<-chan LogEntry, error) {
	ch := make(chan LogEntry)
	close(ch)
	return ch, ctx.Err()
}

func (a *CodexAdapter) TailActivity(ctx context.Context) (<-chan ActivityEvent, error) {
	ch := make(chan ActivityEvent)
	close(ch)
	return ch, ctx.Err()
}

func (a *CodexAdapter) Sessions(context.Context) ([]Session, error) {
	cfg := a.currentConfig()
	var sessions []Session
	seen := map[string]bool{}
	add := func(key string) {
		if key == "" {
			key = "default"
		}
		if seen[key] {
			return
		}
		seen[key] = true
		sessions = append(sessions, Session{Key: key, Title: key, Channel: "codex"})
	}
	if cfg.ThreadID != "" {
		add("default")
	}
	for key, threadID := range cfg.Threads {
		if threadID != "" {
			add(key)
		}
	}
	for key, pending := range cfg.StartPending {
		if pending {
			add(key)
		}
	}
	return sessions, nil
}

func (a *CodexAdapter) ChatHistory(context.Context, string, int) ([]ChatMessage, error) {
	return nil, nil
}

// CheckTargetSession verifies an existing native thread association without
// seeding or migrating the runtime's session map.
func (a *CodexAdapter) CheckTargetSession(sessionKey, threadID string) error {
	cfg := a.currentConfig()
	bound := codexConfigThread(cfg, sessionKey)
	if threadID == "" || bound != threadID {
		return errors.New("native session/thread binding is missing or changed")
	}
	return nil
}

func (a *CodexAdapter) SendMessage(ctx context.Context, message, sessionKey string) (*ChatMessage, error) {
	ch, err := a.StreamMessage(ctx, message, sessionKey)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	for event := range ch {
		switch event.Type {
		case "delta":
			b.WriteString(event.Content)
		case "done":
			if event.Content != "" {
				return &ChatMessage{Role: "assistant", Content: event.Content, Timestamp: time.Now()}, nil
			}
			return &ChatMessage{Role: "assistant", Content: b.String(), Timestamp: time.Now()}, nil
		case "error":
			return nil, errors.New(event.Error)
		}
	}
	// The stream closed without a terminal event: the turn's outcome is
	// unknown, so it is not a reply.
	return nil, errors.New("codex: turn ended without a result")
}

func (a *CodexAdapter) StreamMessage(ctx context.Context, message, sessionKey string) (<-chan ChatEvent, error) {
	return a.streamMessage(ctx, message, "", sessionKey, false, "")
}

// StreamMessageContext selects the bounded brief on the thread actually
// opened, without starting a turn to discover whether it needs context.
func (a *CodexAdapter) StreamMessageContext(ctx context.Context, m ContextMessage, sessionKey string) (<-chan ChatEvent, error) {
	return a.streamMessage(ctx, m.Delta, m.Full, sessionKey, false, "")
}

func (a *CodexAdapter) SessionFresh(sessionKey string) bool {
	fresh, ok := codexSessionOpens.Load(a.runKey(sessionKey))
	return ok && fresh.(bool)
}

// ErrMailboxBusy means no mailbox turn was started. The caller can hold the
// message without consuming a delivery attempt.
var ErrMailboxBusy = errors.New("codex: agent is busy")

// ErrMailboxStopped means Stop prevented registration before any turn launched.
// Interactive turns use the same guard. Mailbox callers must hold the message
// without consuming a delivery attempt.
var ErrMailboxStopped = errors.New("codex: agent is stopped")

// StreamMailboxMessage reserves an idle agent across all its sessions before
// starting a mailbox turn. The status check alone cannot close this race.
func (a *CodexAdapter) StreamMailboxMessage(ctx context.Context, message, sessionKey string) (<-chan ChatEvent, error) {
	return a.streamMessage(ctx, message, "", sessionKey, true, "")
}

func (a *CodexAdapter) streamMessage(ctx context.Context, message, full, sessionKey string, idleOnly bool, attemptID string) (stream <-chan ChatEvent, retErr error) {
	mayHaveStarted := false
	defer func() {
		if retErr != nil && mayHaveStarted {
			retErr = errors.Join(ErrChatDeliveryUnknown, retErr)
		}
		if retErr != nil && !mayHaveStarted && !errors.Is(retErr, ErrMailboxBusy) && !errors.Is(retErr, ErrMailboxStopped) {
			// Interactive Continue needs the same pre-delivery evidence as
			// mailbox callers. Never mark an uncertain turn/start response.
			if idleOnly {
				retErr = errors.Join(ErrMailboxNotAccepted, retErr)
			} else {
				retErr = errors.Join(ErrChatNotDispatched, retErr)
			}
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := a.ensureBinary(); err != nil {
		return nil, err
	}

	// Reserve the session before launching anything, so a second concurrent
	// turn is refused without starting (and leaking) another app server.
	run := &codexRun{agentName: a.name, done: make(chan struct{}), startedAt: time.Now(), task: codexTaskPreview(message), mailboxAttempt: attemptID}
	if err := a.registerRunMode(sessionKey, run, idleOnly); err != nil {
		return nil, err
	}
	launched := false
	defer func() {
		if !launched {
			if mayHaveStarted {
				run.setMailboxOutcome("unknown")
			} else {
				run.setMailboxOutcome("failed")
			}
			a.unregisterRun(sessionKey, run)
			close(run.done)
		}
	}()
	// Discovery may have built this adapter before a reset or another turn.
	// Reload only after reserving the session; ResetSession refuses active runs.
	cfg, err := a.loadDispatchConfig(ctx, sessionKey)
	if err != nil {
		if _, bound := ctx.Value(codexTargetBindingKey{}).(CodexTargetBinding); bound {
			// Missing config must not fall back to the cached validated target.
			// Parser errors can contain config text, so return only the sentinel.
			return nil, ErrCodexTargetChanged
		}
		if idleOnly {
			return nil, errors.New("codex: mailbox configuration unavailable")
		}
		if !os.IsNotExist(err) {
			return nil, err
		}
	}
	if cfg.CWD == "" {
		cfg.CWD = "."
	}

	cmd := exec.CommandContext(ctx, CodexCommandPath(config.ExpandHome(cfg.BinaryPath)), "app-server")
	cmd.Dir = cfg.CWD
	// Own process group, so a kill reaches the shells and tools Codex spawns,
	// not just the app server.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killCodexGroup(cmd) }
	if err := a.prepareCodexRuntime(cfg); err != nil {
		return nil, err
	}
	cmd.Env = codexProcessEnv(config.EnrichedEnv(), cfg)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("codex app-server stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("codex app-server stdout: %w", err)
	}
	stderr := &lockedBuffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting codex app-server: %w", err)
	}
	// The kill path (Interrupt's forced fallback, Stop) also shuts the RPC
	// client down: during startup a full notification buffer would otherwise
	// keep readLoop blocked, so the pending turn/start never fails, abort
	// never runs, and the session stays registered.
	var clientMu sync.Mutex
	var client *codexRPCClient
	run.setKill(func() {
		_ = killCodexGroup(cmd)
		clientMu.Lock()
		c := client
		clientMu.Unlock()
		if c != nil {
			c.shutdown()
		}
	})

	// abort ends the app server on an early error exit. Wait reaps the child
	// and closes its pipes; Kill alone leaves a zombie per failed attempt.
	abort := func() {
		_ = killCodexGroup(cmd)
		clientMu.Lock()
		c := client
		clientMu.Unlock()
		if c != nil {
			c.shutdown() // unblock readLoop so Wait's pipe copy can finish
		}
		_ = cmd.Wait()
	}

	clientMu.Lock()
	client = newCodexRPCClient(stdin, stdout)
	clientMu.Unlock()
	go client.readLoop()

	if _, err := client.request(ctx, "initialize", map[string]any{
		"clientInfo": map[string]any{
			"name":    "eyrie",
			"version": "0.1",
		},
		"capabilities": map[string]any{
			"experimentalApi": true,
		},
	}); err != nil {
		abort()
		return nil, fmt.Errorf("codex initialize: %w", err)
	}
	_ = client.notify("initialized", map[string]any{})

	threadID, fresh, err := a.codexThread(ctx, client, sessionKey, cfg)
	if err != nil {
		abort()
		return nil, err
	}
	run.setThread(client, threadID)
	if err := ctx.Err(); err != nil {
		abort()
		return nil, err
	}
	if run.wasKilled() {
		abort()
		return nil, errors.New("codex: interrupted before dispatch")
	}
	codexSessionOpens.Store(a.runKey(sessionKey), fresh)
	if fresh && full != "" {
		message = full
	}
	mayHaveStarted = true
	result, err := client.request(ctx, "turn/start", codexTurnStartParams(threadID, message, cfg))
	if err != nil {
		if codexTurnStartRejected(err) {
			mayHaveStarted = false
		}
		abort()
		return nil, fmt.Errorf("codex turn/start: %w", err)
	}
	run.setTurnID(codexTurnIDFromResult(result))
	run.recordProgress()

	launched = true
	ch := make(chan ChatEvent, 64)
	go runCodexStream(ctx, stderr, client, run, ch,
		func() { _ = killCodexGroup(cmd); _ = cmd.Wait() },
		func() {
			run.mu.Lock()
			delivered := run.mailboxOutcome == "handled"
			run.mu.Unlock()
			if delivered && fresh && full != "" {
				// Keep FULL pending on rejection, cancellation or an unknown
				// outcome. A failed save also keeps it pending for retry.
				_ = a.updateConfig(func(next *codexConfig) {
					key := codexSessionKey(sessionKey)
					if next.ContextPending[key] == threadID {
						delete(next.ContextPending, key)
					}
				})
			}
			a.unregisterRun(sessionKey, run)
			close(run.done)
		},
		codexTerminalDeliveryTimeout)
	return ch, nil
}

// Interrupt cancels the session's in-flight turn: it sends turn/interrupt,
// waits up to codexInterruptGrace for the turn to end, and kills the
// app-server process if it hasn't. No active turn is not an error.
func (a *CodexAdapter) Interrupt(ctx context.Context, sessionKey string) error {
	run := a.activeRun(sessionKey)
	if run == nil {
		return nil
	}
	var reqErr error
	if client, threadID, turnID, ok := run.interruptTarget(); ok {
		rctx, cancel := context.WithTimeout(ctx, codexInterruptRequestTimeout)
		_, reqErr = client.request(rctx, "turn/interrupt", map[string]any{"threadId": threadID, "turnId": turnID})
		cancel()
	} else {
		reqErr = errors.New("turn id not known yet")
	}
	wait := codexInterruptGrace
	if reqErr != nil {
		// The app server didn't take the interrupt; don't wait for a turn end
		// that may never come.
		wait = 0
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-run.done:
		return nil
	case <-timer.C:
	case <-ctx.Done():
	}
	run.kill()
	select {
	case <-run.done:
	case <-time.After(codexInterruptGrace):
		return fmt.Errorf("codex session %q: process killed but stream did not end", codexSessionKey(sessionKey))
	}
	return nil
}

func codexSessionKey(k string) string {
	if k == "" {
		return "default"
	}
	return k
}

func (a *CodexAdapter) runKey(sessionKey string) codexRunKey {
	return codexRunKey{agent: a.id, session: codexSessionKey(sessionKey)}
}

func (a *CodexAdapter) registerRun(sessionKey string, run *codexRun) error {
	return a.registerRunMode(sessionKey, run, false)
}

func (a *CodexAdapter) registerRunMode(sessionKey string, run *codexRun, idleOnly bool) error {
	k := a.runKey(sessionKey)
	codexRunsMu.Lock()
	defer codexRunsMu.Unlock()
	if codexStopped[k.agent] {
		return ErrMailboxStopped
	}
	if idleOnly {
		for key := range codexRuns {
			if key.agent == k.agent {
				return ErrMailboxBusy
			}
		}
	}
	if codexRuns[k] != nil {
		return fmt.Errorf("codex session %q already has a turn in flight", k.session)
	}
	codexRuns[k] = run
	return nil
}

func (a *CodexAdapter) unregisterRun(sessionKey string, run *codexRun) {
	k := a.runKey(sessionKey)
	codexRunsMu.Lock()
	defer codexRunsMu.Unlock()
	if codexRuns[k] == run {
		delete(codexRuns, k)
		recordCodexMailboxOutcomeLocked(k.agent, run)
		codexLastTurn[k.agent] = time.Now()
		codexLastExecution[k.agent] = run.executionStatus(k.session, false)
	}
}

// runSnapshot reports whether this agent has a turn in flight, a description
// of the oldest one (and how many more are running), and the most recent
// activity time: the newest in-flight start, else when the last turn ended.
func (a *CodexAdapter) runSnapshot() (busy bool, task string, last time.Time) {
	codexRunsMu.Lock()
	defer codexRunsMu.Unlock()
	var oldest *codexRun
	var oldestKey string
	n := 0
	for k, r := range codexRuns {
		if k.agent != a.id {
			continue
		}
		n++
		if oldest == nil || r.startedAt.Before(oldest.startedAt) || (r.startedAt.Equal(oldest.startedAt) && k.session < oldestKey) {
			oldest, oldestKey = r, k.session
		}
		if r.startedAt.After(last) {
			last = r.startedAt
		}
	}
	if n == 0 {
		return false, "", codexLastTurn[a.id]
	}
	task = "session " + oldestKey
	if oldest.task != "" {
		task += ": " + oldest.task
	}
	if !oldest.startedAt.IsZero() {
		task += " (since " + oldest.startedAt.UTC().Format(time.RFC3339) + ")"
	}
	if n > 1 {
		task += fmt.Sprintf(" +%d more", n-1)
	}
	return true, task, last
}

func (a *CodexAdapter) activeRun(sessionKey string) *codexRun {
	codexRunsMu.Lock()
	defer codexRunsMu.Unlock()
	return codexRuns[a.runKey(sessionKey)]
}

func (a *CodexAdapter) CreateSession(_ context.Context, name string) (*Session, error) {
	key := strings.TrimSpace(name)
	if key == "" {
		key = "codex-" + uuid.NewString()
	}
	return &Session{Key: key, Title: key, Channel: "codex"}, nil
}

func (a *CodexAdapter) ResetSession(_ context.Context, sessionKey string) error {
	sessionKey = codexSessionKey(sessionKey)
	codexRunsMu.Lock()
	defer codexRunsMu.Unlock()
	if codexRuns[a.runKey(sessionKey)] != nil {
		return fmt.Errorf("codex session %q has a turn in flight; interrupt it before resetting", sessionKey)
	}
	return a.updateConfig(func(cfg *codexConfig) {
		if sessionKey == "" || sessionKey == "default" {
			cfg.ThreadID = ""
		}
		if cfg.Threads != nil {
			delete(cfg.Threads, sessionKey)
		}
		delete(cfg.ContextPending, sessionKey)
		delete(cfg.StartPending, sessionKey)
	})
}

func (a *CodexAdapter) DeleteSession(ctx context.Context, sessionKey string) error {
	return a.ResetSession(ctx, sessionKey)
}

func (a *CodexAdapter) Personality(context.Context) (*Personality, error) {
	files := map[string]string{}
	for _, name := range identityFiles {
		path := filepath.Join(a.workspacePath, name)
		if data, err := os.ReadFile(path); err == nil {
			files[name] = string(data)
		}
	}
	return &Personality{Name: a.name, IdentityFiles: files}, nil
}

func (a *CodexAdapter) Capabilities() AgentCapabilities {
	return AgentCapabilities{CommanderCapable: true}
}

func (a *CodexAdapter) binaryPath() string {
	cfg := a.currentConfig()
	if cfg.BinaryPath != "" {
		return config.ExpandHome(cfg.BinaryPath)
	}
	return "codex"
}

func (a *CodexAdapter) ensureBinary() error {
	bin := a.binaryPath()
	if filepath.IsAbs(bin) {
		if _, err := os.Stat(bin); err != nil {
			return fmt.Errorf("codex binary not found at %s: %w", bin, err)
		}
		return nil
	}
	if config.LookPathEnriched(bin) == bin {
		if _, err := exec.LookPath(bin); err != nil {
			return fmt.Errorf("codex binary not found in PATH: %w", err)
		}
	}
	return nil
}

func (a *CodexAdapter) commandPath() string {
	return CodexCommandPath(a.binaryPath())
}

func (a *CodexAdapter) currentConfig() codexConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	cfg := cloneCodexConfig(a.cfg)
	applyCodexConfigDefaults(&cfg, a.workspacePath, a.configPath)
	return cfg
}

func cloneCodexConfig(cfg codexConfig) codexConfig {
	cfg.Threads = maps.Clone(cfg.Threads)
	cfg.ContextPending = maps.Clone(cfg.ContextPending)
	cfg.StartPending = maps.Clone(cfg.StartPending)
	return cfg
}

func (a *CodexAdapter) loadConfig() error {
	codexConfigMu.Lock()
	defer codexConfigMu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.loadConfigLocked()
}

func (a *CodexAdapter) loadConfigLocked() error {
	return a.loadTargetConfigLocked(context.Background(), "")
}

// Validate and copy the same launch snapshot under the configuration locks.
// Validate the raw model before legacy defaults can hide a removed model.
func (a *CodexAdapter) loadDispatchConfig(ctx context.Context, sessionKey string) (codexConfig, error) {
	codexConfigMu.Lock()
	defer codexConfigMu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if b, bound := ctx.Value(codexTargetBindingKey{}).(CodexTargetBinding); bound && b.ThreadID == "" {
		// Capture before reloading: a legitimate earlier turn may have saved a
		// thread, but a reset or remap since preflight must still be refused.
		b.ThreadID = codexConfigThread(a.cfg, sessionKey)
		ctx = WithCodexTargetBinding(ctx, b)
	}
	err := a.loadTargetConfigLocked(ctx, sessionKey)
	return cloneCodexConfig(a.cfg), err
}

func (a *CodexAdapter) loadTargetConfigLocked(ctx context.Context, sessionKey string) error {
	if a.configPath == "" {
		if err := checkCodexTargetConfig(ctx, a.cfg, sessionKey); err != nil {
			return err
		}
		applyCodexConfigDefaults(&a.cfg, a.workspacePath, a.configPath)
		return nil
	}
	data, err := os.ReadFile(a.configPath)
	if err != nil {
		applyCodexConfigDefaults(&a.cfg, a.workspacePath, a.configPath)
		return err
	}
	var cfg codexConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		applyCodexConfigDefaults(&a.cfg, a.workspacePath, a.configPath)
		return err
	}
	if err := checkCodexTargetConfig(ctx, cfg, sessionKey); err != nil {
		return err
	}
	applyCodexConfigDefaults(&cfg, a.workspacePath, a.configPath)
	a.cfg = cfg
	return nil
}

func (a *CodexAdapter) updateConfig(mut func(*codexConfig)) error {
	codexConfigMu.Lock()
	defer codexConfigMu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.loadConfigLocked(); err != nil && !os.IsNotExist(err) {
		return err
	}
	next := cloneCodexConfig(a.cfg)
	mut(&next)
	applyCodexConfigDefaults(&next, a.workspacePath, a.configPath)
	if a.configPath == "" {
		a.cfg = next
		return nil
	}
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(a.configPath), 0o755); err != nil {
		return err
	}
	// Replace only a complete file. A failed write must retain the saved
	// mappings and the creation marker, including in this adapter's memory.
	f, err := os.CreateTemp(filepath.Dir(a.configPath), ".codex-config-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(append(data, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), a.configPath); err != nil {
		return err
	}
	a.cfg = next
	return nil
}

func (a *CodexAdapter) codexThread(ctx context.Context, client *codexRPCClient, sessionKey string, cfg codexConfig) (string, bool, error) {
	if sessionKey == "" {
		sessionKey = "default"
	}
	if cfg.StartPending[sessionKey] {
		return "", false, fmt.Errorf("codex session %q has an unresolved thread/start; repair config storage and explicitly reset the session before starting a new thread", sessionKey)
	}
	threadID := codexConfigThread(cfg, sessionKey)
	if threadID != "" {
		// A saved thread that can't be resumed is an error, not a cue to start
		// over: silently minting a new thread drops the conversation's context
		// and leaves the caller believing it continued. Starting fresh is an
		// explicit choice, made through ResetSession.
		if _, err := client.request(ctx, "thread/resume", map[string]any{"threadId": threadID}); err != nil {
			return "", false, &CodexResumeError{SessionKey: sessionKey, ThreadID: threadID, Err: err}
		}
		return threadID, cfg.ContextPending[sessionKey] == threadID, nil
	}

	// Record intent before creation so even a lost response or failed mapping
	// save cannot make a retry silently create another thread after restart.
	if err := a.updateConfig(func(next *codexConfig) {
		if next.StartPending == nil {
			next.StartPending = map[string]bool{}
		}
		next.StartPending[sessionKey] = true
	}); err != nil {
		return "", false, fmt.Errorf("codex session %q could not save thread/start intent; repair config storage and retry: %w", sessionKey, err)
	}
	result, err := client.request(ctx, "thread/start", codexThreadStartParams(cfg))
	if err != nil {
		return "", false, fmt.Errorf("codex thread/start for session %q is unresolved; explicitly reset the session before starting a new thread: %w", sessionKey, err)
	}
	threadID = codexThreadIDFromResult(result)
	if threadID == "" {
		return "", false, fmt.Errorf("codex thread/start for session %q did not include thread id; explicitly reset the session before starting a new thread", sessionKey)
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if err := a.updateConfig(func(next *codexConfig) {
		if next.Threads == nil {
			next.Threads = map[string]string{}
		}
		next.Threads[sessionKey] = threadID
		if next.ContextPending == nil {
			next.ContextPending = map[string]string{}
		}
		next.ContextPending[sessionKey] = threadID
		if sessionKey == "default" {
			next.ThreadID = threadID
		}
		delete(next.StartPending, sessionKey)
	}); err != nil {
		return "", false, fmt.Errorf("codex created thread %s for session %q but could not save its mapping; repair config storage and explicitly reset the session before starting a new thread: %w", strconv.QuoteToASCII(threadID), sessionKey, err)
	}
	return threadID, true, nil
}

// CodexResumeError reports that a session's saved Codex thread could not be
// resumed. The saved mapping is left in place; ResetSession clears it so the
// next message starts a new thread.
type CodexResumeError struct {
	SessionKey string
	ThreadID   string
	Err        error
}

func (e *CodexResumeError) Error() string {
	return fmt.Sprintf("codex thread/resume failed for session %q (thread %s): %v; reset the session to start a new thread", e.SessionKey, strconv.QuoteToASCII(e.ThreadID), e.Err)
}

func (e *CodexResumeError) Unwrap() error { return e.Err }

// killCodexGroup kills the app server and everything it started. Killing
// the process group (Setpgid at launch) isn't enough: a tool can call
// setsid or setpgid and leave the group.
//
// So it freezes the tree first. Every pid ever seen as a descendant is
// kept, in a set that only grows, and each newly seen pid gets SIGSTOP the
// moment it's found. Then it re-scans, until a scan turns up nothing new.
// At that point every known process is stopped, so none can fork, and any
// child forked before its parent stopped has been found by a later scan.
// Then every pid in the set, every group they lead, and the original group
// get SIGKILL. A pid that has since been reparented (its parent exited
// before being stopped) is still in the set, so it still gets killed.
//
// Limit: a process that double-forked and was reparented to launchd before
// the first scan is no longer a descendant and is not found. That needs an
// OS-level supervisor.
func killCodexGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	root := cmd.Process.Pid
	known := map[int]bool{}
	var order []int
	for round := 0; round < codexFreezeMaxRounds; round++ {
		fresh := 0
		for _, pid := range codexDescendants(root, known) {
			if !known[pid] {
				known[pid] = true
				order = append(order, pid)
				_ = syscall.Kill(pid, syscall.SIGSTOP)
				fresh++
			}
		}
		if fresh == 0 && round > 0 {
			break
		}
	}
	for _, pid := range order {
		if pgid, err := syscall.Getpgid(pid); err == nil && pgid == pid {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	if err := syscall.Kill(-root, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return cmd.Process.Kill()
	}
	return nil
}

// codexFreezeMaxRounds bounds the freeze loop. Each round stops every newly
// found process, so a tree stops growing after its depth in rounds; 64 is
// far past any real tool tree.
const codexFreezeMaxRounds = 64

// codexDescendants returns root and every live process whose parent chain
// reaches root or any pid in known (so children of a stopped process whose
// own parent already exited are still found). From `ps -A -o pid=,ppid=`.
// If ps fails it returns just root, and the group kill still applies.
func codexDescendants(root int, known map[int]bool) []int {
	out, err := exec.Command("/bin/ps", "-A", "-o", "pid=,ppid=").Output()
	if err != nil {
		return []int{root}
	}
	children := map[int][]int{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		pid, e1 := strconv.Atoi(f[0])
		ppid, e2 := strconv.Atoi(f[1])
		if e1 == nil && e2 == nil {
			children[ppid] = append(children[ppid], pid)
		}
	}
	seen := map[int]bool{root: true}
	tree := []int{root}
	for pid := range known {
		if !seen[pid] {
			seen[pid] = true
			tree = append(tree, pid)
		}
	}
	for i := 0; i < len(tree); i++ {
		for _, c := range children[tree[i]] {
			if !seen[c] {
				seen[c] = true
				tree = append(tree, c)
			}
		}
	}
	return tree
}

// lockedBuffer collects the app server's stderr. os/exec copies into it from
// its own goroutine while the stream reads it, so it needs a lock.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Len()
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// How long a finished turn waits for a stalled consumer to take its terminal
// event before dropping it. The channel then closes without a terminal
// event, which SendMessage treats as a failure.
const codexTerminalDeliveryTimeout = 30 * time.Second

// runCodexStream owns a turn from launch to the end. The order matters:
//  1. run the event loop until it has a terminal outcome (it never sends one);
//  2. reap: kill the process group and wait for it;
//  3. release: unregister the run and close run.done, so Stop and Status see
//     the session free only once nothing it owned is still alive;
//  4. deliver the terminal event, waiting for a slow consumer (bounded), then
//     close the channel.
//
// Delivery comes last, so a stalled consumer can no longer hold a live
// process or leave Stop believing the session is idle while it still runs.
func runCodexStream(ctx context.Context, stderr *lockedBuffer, client *codexRPCClient, run *codexRun, ch chan<- ChatEvent, reap, release func(), deliveryTimeout time.Duration) {
	defer close(ch)
	term := runCodexEventLoop(ctx, stderr, client, run, ch)
	if run != nil && term.Type == "done" {
		run.setMailboxOutcome("handled")
	}
	client.shutdown() // nobody reads the RPC channels from here on
	reap()
	release()
	t := time.NewTimer(deliveryTimeout)
	defer t.Stop()
	select {
	case ch <- term:
	case <-ctx.Done():
	case <-t.C:
	}
}

// runCodexEventLoop forwards a turn's events and returns its terminal event,
// which it never sends itself. Every way out yields a terminal: "done" only
// for turn/completed with a successful status, and an error for anything
// else (interrupt, cancellation, server exit, consumer gone).
func runCodexEventLoop(ctx context.Context, stderr *lockedBuffer, client *codexRPCClient, run *codexRun, ch chan<- ChatEvent) ChatEvent {
	deliveryFailure := errors.New("Codex approval response delivery failed; turn ended")
	// Cancellation reaches emit and synchronous sends as well as the outer
	// receive loop, so a stalled consumer or writer cannot defer teardown.
	ctx, cancelDelivery := context.WithCancelCause(ctx)
	defer cancelDelivery(nil)
	var killed <-chan struct{}
	if run != nil {
		killed = run.killedCh()
	}
	interrupted := ChatEvent{Type: "error", Error: "Codex turn interrupted"}
	// emit delivers an event unless the turn is being torn down: a stalled
	// reader must not pin this goroutine after a cancel or kill.
	emit := func(e ChatEvent) bool {
		select {
		case ch <- e:
			return true
		case <-ctx.Done():
			return false
		case <-killed:
			return false
		}
	}
	// ended is the outcome when the stream stops without turn/completed.
	ended := func() ChatEvent {
		switch {
		case context.Cause(ctx) == deliveryFailure:
			return ChatEvent{Type: "error", Error: deliveryFailure.Error()}
		case run != nil && run.wasKilled():
			return interrupted
		case ctx.Err() != nil:
			return ChatEvent{Type: "error", Error: ctx.Err().Error()}
		case stderr.Len() > 0:
			return ChatEvent{Type: "error", Error: strconv.QuoteToASCII(strings.TrimSpace(stderr.String()))}
		default:
			return ChatEvent{Type: "error", Error: "Codex app server exited before the turn completed"}
		}
	}

	var full strings.Builder
	var inputTokens, outputTokens int
	approver := ApproverFrom(ctx)
	approvalCtx, endApprovals := context.WithCancel(ctx)
	defer func() {
		endApprovals()
		if run != nil {
			run.mu.Lock()
			if run.approvalState == "pending" {
				run.approvalState = "denied"
			}
			run.mu.Unlock()
		}
	}()
	items := map[string]map[string]any{}
	// handle processes one notification; it returns a terminal event and
	// true when the turn has ended.
	handle := func(note codexRPCMessage) (ChatEvent, bool) {
		if note.Method == "item/started" {
			if item := codexItem(note.Params); codexMapString(item, "id") != "" {
				items[codexMapString(item, "id")] = item
			}
		}
		switch note.Method {
		case "thread/tokenUsage/updated":
			if input, output := codexUsageFromParams(note.Params); input > 0 || output > 0 {
				inputTokens = input
				outputTokens = output
			}
			return ChatEvent{}, false
		case "turn/started":
			if run != nil {
				run.setTurnID(codexTurnIDFromResult(note.Params))
				run.recordProgress()
			}
			return ChatEvent{}, false
		case "turn/completed":
			if run != nil && run.mailboxAttempt != "" {
				turnID := codexTurnIDFromResult(note.Params)
				if turnID == "" || turnID != run.currentTurnID() {
					return ChatEvent{}, false
				}
			}
			if run != nil {
				run.recordProgress()
			}
			if errMsg := codexTurnError(note.Params); errMsg != "" {
				if run != nil {
					run.setMailboxOutcome(codexMailboxFailureOutcome(note.Params))
				}
				return ChatEvent{Type: "error", Error: errMsg}, true
			}
			return ChatEvent{Type: "done", Content: full.String(), InputTokens: inputTokens, OutputTokens: outputTokens}, true
		}
		event, ok := codexChatEventFromNotification(note.Method, note.Params)
		if !ok {
			return ChatEvent{}, false
		}
		if run != nil {
			run.recordProgress()
		}
		if event.Type == "delta" {
			full.WriteString(event.Content)
		}
		if !emit(event) {
			return ended(), true
		}
		return ChatEvent{}, false
	}
	for {
		select {
		case <-ctx.Done():
			return ended()
		case <-killed:
			return interrupted
		case msg, ok := <-client.incoming:
			if !ok {
				// Buffered messages, including completion just before EOF,
				// are delivered before this closed-channel receive.
				return ended()
			}
			if len(msg.ID) == 0 {
				if term, done := handle(msg); done {
					return term
				}
				continue
			}
			if approver != nil && codexIsApprovalRequest(msg.Method) {
				name := "codex"
				if run != nil {
					name = run.agentName
				}
				areq := codexApprovalRequest(name, msg.Method, msg.Params, items)
				if run != nil {
					run.mu.Lock()
					if run.approvalState != "denied" {
						run.approvalState = "pending"
					}
					run.mu.Unlock()
				}
				go func(msg codexRPCMessage, areq ApprovalRequest) {
					dec, err := approver(approvalCtx, areq)
					if err != nil || approvalCtx.Err() != nil || !contains(areq.Options, dec.Decision) {
						dec = ApprovalDecision{Decision: ApprovalDeny, Reason: "Approval unavailable."}
					}
					if run != nil {
						run.mu.Lock()
						if dec.Decision == ApprovalDeny {
							run.approvalState = "denied"
						} else if run.approvalState != "denied" {
							run.approvalState = "approved"
						}
						run.mu.Unlock()
					}
					responseCtx := approvalCtx
					if dec.Decision != ApprovalDeny && !dec.ExpiresAt.IsZero() {
						var cancel context.CancelFunc
						responseCtx, cancel = context.WithDeadline(responseCtx, dec.ExpiresAt)
						defer cancel()
					}
					if err := client.send(responseCtx, map[string]any{"id": json.RawMessage(msg.ID), "result": codexApprovalResponse(msg.Method, msg.Params, dec)}); err != nil {
						if run != nil {
							run.mu.Lock()
							run.approvalState = "denied"
							run.mu.Unlock()
						}
						// send may have started writing before expiry. Cancel all
						// loop operations and reap the turn without retrying it.
						cancelDelivery(deliveryFailure)
					}
				}(msg, areq)
				continue
			}
			event, response := codexChatEventFromServerRequest(msg.Method, msg.Params)
			if run != nil && codexIsApprovalRequest(msg.Method) {
				run.mu.Lock()
				run.approvalState = "denied"
				run.mu.Unlock()
			}
			if event.Type != "" && !emit(event) {
				return ended()
			}
			if err := client.send(approvalCtx, map[string]any{"id": json.RawMessage(msg.ID), "result": response}); err != nil {
				if context.Cause(ctx) == deliveryFailure {
					return ended()
				}
				return ChatEvent{Type: "error", Error: "Codex server request response delivery failed; turn ended"}
			}
		}
	}
}

func applyCodexConfigDefaults(cfg *codexConfig, workspacePath, configPath string) {
	if cfg.BinaryPath == "" {
		cfg.BinaryPath = "codex"
	}
	if cfg.CWD == "" {
		cfg.CWD = workspacePath
	}
	if cfg.Model == "" {
		cfg.Model = "gpt-5.4"
	}
	if cfg.Effort == "" {
		cfg.Effort = "medium"
	}
	if cfg.ApprovalPolicy == "" {
		cfg.ApprovalPolicy = "untrusted"
	}
	if cfg.Sandbox == "" {
		cfg.Sandbox = "workspaceWrite"
	}
	if cfg.CodexHome == "" {
		if configPath != "" {
			cfg.CodexHome = filepath.Join(filepath.Dir(configPath), "codex-home")
		} else if workspacePath != "" {
			cfg.CodexHome = filepath.Join(filepath.Dir(workspacePath), "codex-home")
		}
	}
	if cfg.InstructionsPath == "" && workspacePath != "" {
		cfg.InstructionsPath = filepath.Join(workspacePath, "AGENTS.md")
	}
}

func (a *CodexAdapter) prepareCodexRuntime(cfg codexConfig) error {
	if cfg.CodexHome == "" {
		return nil
	}
	if err := os.MkdirAll(cfg.CodexHome, 0o700); err != nil {
		return fmt.Errorf("creating codex home %s: %w", cfg.CodexHome, err)
	}
	if err := seedCodexAuth(cfg.CodexHome); err != nil {
		return fmt.Errorf("seeding codex auth: %w", err)
	}
	return nil
}

func codexProcessEnv(base []string, cfg codexConfig) []string {
	if cfg.CodexHome == "" {
		return base
	}
	entry := "CODEX_HOME=" + config.ExpandHome(cfg.CodexHome)
	out := make([]string, 0, len(base)+1)
	replaced := false
	for _, item := range base {
		if strings.HasPrefix(item, "CODEX_HOME=") {
			if !replaced {
				out = append(out, entry)
				replaced = true
			}
			continue
		}
		out = append(out, item)
	}
	if !replaced {
		out = append(out, entry)
	}
	return out
}

func seedCodexAuth(codexHome string) error {
	sourceHome := sourceCodexHome()
	if sourceHome == "" || sourceHome == codexHome {
		return nil
	}
	return copyFileIfMissing(
		filepath.Join(sourceHome, "auth.json"),
		filepath.Join(codexHome, "auth.json"),
		0o600,
	)
}

func sourceCodexHome() string {
	if env := os.Getenv("CODEX_HOME"); env != "" {
		return config.ExpandHome(env)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".codex")
}

func copyFileIfMissing(src, dst string, perm os.FileMode) error {
	if _, err := os.Stat(dst); err == nil {
		return nil
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	data, err := os.ReadFile(src)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	return os.WriteFile(dst, data, perm)
}

func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

type codexRPCClient struct {
	in         io.WriteCloser
	out        io.Reader
	writes     chan codexWrite
	writerOnce sync.Once
	nextID     int
	pendingMu  sync.Mutex
	pending    map[string]chan codexRPCMessage
	closed     bool // output ended; guarded by pendingMu
	stop       chan struct{}
	stopOnce   sync.Once
	// A single FIFO preserves wire order between notifications and server
	// requests. Draining separate channels can move later deltas or even
	// turn/completed ahead of an unanswered approval request.
	incoming chan codexRPCMessage
}

type codexRPCMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *codexRPCError  `json:"error,omitempty"`
}

// codexRPCError retains rejection evidence without flattening it into transport errors.
type codexRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *codexRPCError) Error() string { return strconv.QuoteToASCII(e.Message) }

func newCodexRPCClient(in io.WriteCloser, out io.Reader) *codexRPCClient {
	return &codexRPCClient{
		in:       in,
		out:      out,
		pending:  map[string]chan codexRPCMessage{},
		incoming: make(chan codexRPCMessage, 128),
		stop:     make(chan struct{}),
		writes:   make(chan codexWrite),
	}
}

func (c *codexRPCClient) readLoop() {
	defer close(c.incoming)
	// When the app server's output ends (exit or kill), no response will ever
	// arrive: fail every pending request instead of leaving it to its context.
	defer c.failPending()
	scanner := bufio.NewScanner(c.out)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var msg codexRPCMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		if len(msg.ID) > 0 && (len(msg.Result) > 0 || msg.Error != nil) {
			c.pendingMu.Lock()
			ch := c.pending[string(msg.ID)]
			delete(c.pending, string(msg.ID))
			c.pendingMu.Unlock()
			if ch != nil {
				ch <- msg
				close(ch)
			}
			continue
		}
		if msg.Method != "" {
			if !c.deliver(c.incoming, msg) {
				return
			}
		}
	}
}

// deliver hands a message to the stream, unless the client is being shut
// down. Without the stop arm, a full buffer whose reader has gone (turn
// interrupted, startup aborted) would block readLoop forever, and its
// deferred failPending would never release callers still waiting on a
// response.
func (c *codexRPCClient) deliver(ch chan codexRPCMessage, msg codexRPCMessage) bool {
	select {
	case ch <- msg:
		return true
	case <-c.stop:
		return false
	}
}

// shutdown tells readLoop to stop delivering. Safe to call more than once.
func (c *codexRPCClient) shutdown() {
	c.stopOnce.Do(func() { close(c.stop) })
}

func (c *codexRPCClient) failPending() {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	c.closed = true
	for k, ch := range c.pending {
		close(ch)
		delete(c.pending, k)
	}
}

func (c *codexRPCClient) request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.pendingMu.Lock()
	if c.closed {
		c.pendingMu.Unlock()
		return nil, io.ErrUnexpectedEOF
	}
	c.nextID++
	id := c.nextID
	key := strconv.Itoa(id)
	ch := make(chan codexRPCMessage, 1)
	c.pending[key] = ch
	c.pendingMu.Unlock()
	if err := c.send(ctx, map[string]any{"id": id, "method": method, "params": params}); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, key)
		c.pendingMu.Unlock()
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case msg, ok := <-ch:
		if !ok {
			return nil, io.ErrUnexpectedEOF
		}
		if msg.Error != nil {
			return nil, msg.Error
		}
		return msg.Result, nil
	}
}

// send queues one message for the writer goroutine and waits until it has
// been written, the context ends, or the client shuts down, whichever comes
// first. The write itself may block (a server that stops reading fills the
// stdin pipe), but only the writer goroutine waits on it: callers, and
// Interrupt's timeout in particular, are never held by a stuck write.
func (c *codexRPCClient) send(ctx context.Context, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	w := codexWrite{data: data, done: make(chan error, 1), ctx: ctx}
	c.startWriter()
	select {
	case c.writes <- w:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.stop:
		return io.ErrClosedPipe
	}
	select {
	case err := <-w.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-c.stop:
		return io.ErrClosedPipe
	}
}

type codexWrite struct {
	data []byte
	done chan error
	ctx  context.Context
}

// startWriter starts the single goroutine that owns stdin. Writes go out in
// order, one at a time. It exits on shutdown; a write still blocked then
// returns once the process dies and the pipe closes.
func (c *codexRPCClient) startWriter() {
	c.writerOnce.Do(func() {
		go func() {
			for {
				select {
				case w := <-c.writes:
					if w.ctx != nil && w.ctx.Err() != nil {
						w.done <- w.ctx.Err()
						continue
					}
					_, err := c.in.Write(w.data)
					w.done <- err
				case <-c.stop:
					return
				}
			}
		}()
	})
}

func (c *codexRPCClient) notify(method string, params any) error {
	return c.send(context.Background(), map[string]any{"method": method, "params": params})
}

func (c *codexRPCClient) respond(id json.RawMessage, result any) error {
	return c.send(context.Background(), map[string]any{"id": json.RawMessage(id), "result": result})
}

func codexThreadStartParams(cfg codexConfig) map[string]any {
	params := map[string]any{}
	if cfg.CWD != "" {
		params["cwd"] = cfg.CWD
	}
	if cfg.Model != "" {
		params["model"] = cfg.Model
	}
	if cfg.Personality != "" {
		params["personality"] = cfg.Personality
	}
	if cfg.ApprovalPolicy != "" {
		params["approvalPolicy"] = cfg.ApprovalPolicy
	}
	if cfg.Sandbox != "" {
		params["sandbox"] = codexThreadSandboxMode(cfg.Sandbox)
	}
	return params
}

func codexThreadSandboxMode(sandbox string) string {
	switch sandbox {
	case "workspaceWrite":
		return "workspace-write"
	case "readOnly":
		return "read-only"
	case "dangerFullAccess":
		return "danger-full-access"
	default:
		return sandbox
	}
}

func codexTurnStartParams(threadID, message string, cfg codexConfig) map[string]any {
	params := map[string]any{
		"threadId": threadID,
		"input": []map[string]string{
			{"type": "text", "text": message},
		},
	}
	if cfg.CWD != "" {
		params["cwd"] = cfg.CWD
	}
	if cfg.Model != "" {
		params["model"] = cfg.Model
	}
	if cfg.Effort != "" {
		params["effort"] = cfg.Effort
	}
	if cfg.Personality != "" {
		params["personality"] = cfg.Personality
	}
	if cfg.ApprovalPolicy != "" {
		params["approvalPolicy"] = cfg.ApprovalPolicy
	}
	if policy := codexSandboxPolicy(cfg); policy != nil {
		params["sandboxPolicy"] = policy
	}
	return params
}

func codexSandboxPolicy(cfg codexConfig) map[string]any {
	switch cfg.Sandbox {
	case "workspaceWrite":
		policy := map[string]any{
			"type":          "workspaceWrite",
			"networkAccess": cfg.NetworkAccess,
		}
		if cfg.CWD != "" {
			policy["writableRoots"] = []string{cfg.CWD}
		}
		return policy
	case "readOnly":
		return map[string]any{"type": "readOnly"}
	case "":
		return nil
	default:
		return map[string]any{"type": cfg.Sandbox}
	}
}

func codexThreadIDFromResult(result json.RawMessage) string {
	var payload map[string]any
	if err := json.Unmarshal(result, &payload); err != nil {
		return ""
	}
	for _, key := range []string{"threadId", "id"} {
		if s, _ := payload[key].(string); s != "" {
			return s
		}
	}
	if thread, _ := payload["thread"].(map[string]any); thread != nil {
		if s, _ := thread["id"].(string); s != "" {
			return s
		}
	}
	return ""
}

func codexChatEventFromNotification(method string, params json.RawMessage) (ChatEvent, bool) {
	switch method {
	case "error":
		if msg := codexErrorMessage(params); msg != "" {
			return ChatEvent{Type: "error", Error: strconv.QuoteToASCII(msg)}, true
		}
	case "item/agentMessage/delta":
		if delta := codexString(params, "delta", "text", "content"); delta != "" {
			return ChatEvent{Type: "delta", Content: delta}, true
		}
	case "item/started":
		item := codexItem(params)
		itemType := codexMapString(item, "type")
		if codexVisibleItemType(itemType) {
			return ChatEvent{
				Type:   "tool_start",
				Tool:   itemType,
				ToolID: codexMapString(item, "id"),
				Args:   codexToolArgs(item),
			}, true
		}
	case "item/completed":
		item := codexItem(params)
		itemType := codexMapString(item, "type")
		if codexVisibleItemType(itemType) {
			success := codexItemSuccess(item)
			return ChatEvent{
				Type:    "tool_result",
				Tool:    itemType,
				ToolID:  codexMapString(item, "id"),
				Output:  codexItemOutput(item),
				Success: &success,
			}, true
		}
	}
	return ChatEvent{}, false
}

func codexVisibleItemType(itemType string) bool {
	if itemType == "" {
		return false
	}
	switch itemType {
	case "commandExecution", "fileChange", "mcpToolCall", "dynamicToolCall", "collabToolCall", "webSearch", "imageView", "plan", "reasoning", "enteredReviewMode", "exitedReviewMode", "contextCompaction":
		return true
	default:
		return strings.Contains(strings.ToLower(itemType), "tool")
	}
}

func codexItemSuccess(item map[string]any) bool {
	switch strings.ToLower(codexMapString(item, "status")) {
	case "failed", "error", "declined", "cancelled", "canceled":
		return false
	default:
		return true
	}
}

func codexChatEventFromServerRequest(method string, params json.RawMessage) (ChatEvent, map[string]any) {
	switch method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		return ChatEvent{
			Type:  "error",
			Error: "Codex requested approval; Eyrie declined automatically because this runtime slice does not auto-approve actions.",
		}, map[string]any{"decision": "decline"}
	case "item/permissions/requestApproval":
		return ChatEvent{
			Type:  "error",
			Error: "Codex requested additional permissions; Eyrie returned an empty grant because this runtime slice does not auto-approve actions.",
		}, map[string]any{"permissions": map[string]any{}, "scope": "turn"}
	case "item/tool/requestUserInput":
		return ChatEvent{
			Type:  "error",
			Error: "Codex requested user input; Eyrie returned no answers because interactive tool prompts are not wired in this runtime slice.",
		}, map[string]any{"answers": map[string]any{}}
	case "execCommandApproval", "applyPatchApproval":
		return ChatEvent{
			Type:  "error",
			Error: "Codex requested approval; Eyrie denied automatically because this runtime slice does not auto-approve actions.",
		}, map[string]any{"decision": codexLegacyDenied("Approval unavailable.")}
	default:
		return ChatEvent{}, map[string]any{}
	}
}

// codexTurnStatusIsFailure: the app-server protocol's TurnStatus is
// completed | interrupted | failed | inProgress. "cancelled" is kept for older
// servers. An interrupted turn must not be reported as done.
func codexTurnStatusIsFailure(status string) bool {
	return status == "failed" || status == "interrupted" || status == "cancelled"
}

// codexTurnIDFromResult reads turn.id from a turn/start response or a
// turn/started notification.
func codexTurnIDFromResult(raw json.RawMessage) string {
	var payload struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
		TurnID string `json:"turnId"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return ""
	}
	if payload.Turn.ID != "" {
		return payload.Turn.ID
	}
	return payload.TurnID
}

// codexTurnError returns "" only for a turn/completed that explicitly says
// status "completed" with no error. Anything else, whether a failure
// status, an error object, a missing, unknown or in-progress status, or an
// unparseable payload, is an error, so a turn is never reported done by
// default.
func codexTurnError(params json.RawMessage) string {
	var payload map[string]any
	if err := json.Unmarshal(params, &payload); err != nil {
		return "Codex turn/completed payload could not be parsed"
	}
	status, hasStatus := "", false
	if turn, _ := payload["turn"].(map[string]any); turn != nil {
		if errMap, _ := turn["error"].(map[string]any); errMap != nil {
			if msg, _ := errMap["message"].(string); msg != "" {
				return strconv.QuoteToASCII(msg)
			}
			return "Codex turn reported an error"
		}
		status, hasStatus = turn["status"].(string)
	}
	if !hasStatus {
		status, hasStatus = payload["status"].(string)
	}
	switch {
	case !hasStatus || status == "":
		return "Codex turn/completed carried no status"
	case status == "completed":
		return ""
	case codexTurnStatusIsFailure(status):
		return "Codex turn " + status
	default:
		return "Codex turn ended with unexpected status " + strconv.QuoteToASCII(status)
	}
}

func codexItem(params json.RawMessage) map[string]any {
	var payload map[string]any
	if err := json.Unmarshal(params, &payload); err != nil {
		return nil
	}
	if item, _ := payload["item"].(map[string]any); item != nil {
		return item
	}
	return payload
}

func codexToolArgs(item map[string]any) map[string]any {
	args := map[string]any{}
	for _, key := range []string{"command", "cwd", "tool", "arguments", "query", "action", "path", "status", "changes"} {
		if val, ok := item[key]; ok {
			args[key] = val
		}
	}
	return args
}

func codexItemOutput(item map[string]any) string {
	if output := codexFileChangesOutput(item); output != "" {
		return output
	}
	for _, key := range []string{"aggregatedOutput", "output", "content", "text", "review", "summary"} {
		if s, _ := item[key].(string); s != "" {
			return s
		}
	}
	if contentItems, ok := item["contentItems"]; ok {
		if data, err := json.MarshalIndent(contentItems, "", "  "); err == nil {
			return string(data)
		}
	}
	return ""
}

func codexFileChangesOutput(item map[string]any) string {
	changes, _ := item["changes"].([]any)
	if len(changes) == 0 {
		return ""
	}
	var b strings.Builder
	for i, raw := range changes {
		change, _ := raw.(map[string]any)
		if change == nil {
			continue
		}
		if i > 0 && b.Len() > 0 {
			b.WriteString("\n\n")
		}
		path := codexMapString(change, "path")
		kind := codexMapString(change, "kind")
		switch {
		case path != "" && kind != "":
			b.WriteString(path)
			b.WriteByte(' ')
			b.WriteString(kind)
		case path != "":
			b.WriteString(path)
		case kind != "":
			b.WriteString(kind)
		}
		if diff := codexMapString(change, "diff"); diff != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(diff)
		}
	}
	return b.String()
}

func codexString(raw json.RawMessage, keys ...string) string {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	for _, key := range keys {
		if s, _ := payload[key].(string); s != "" {
			return s
		}
	}
	if item, _ := payload["item"].(map[string]any); item != nil {
		for _, key := range keys {
			if s, _ := item[key].(string); s != "" {
				return s
			}
		}
	}
	return ""
}

func codexErrorMessage(raw json.RawMessage) string {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	if errMap, _ := payload["error"].(map[string]any); errMap != nil {
		if msg, _ := errMap["message"].(string); msg != "" {
			return msg
		}
	}
	if msg, _ := payload["message"].(string); msg != "" {
		return msg
	}
	return ""
}

func codexUsageFromParams(raw json.RawMessage) (int, int) {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return 0, 0
	}
	for _, candidate := range []map[string]any{
		payload,
		codexMap(payload, "usage"),
		codexMap(payload, "tokenUsage"),
		codexMap(payload, "tokens"),
	} {
		if candidate == nil {
			continue
		}
		input := codexMapInt(candidate, "inputTokens", "input_tokens", "input")
		output := codexMapInt(candidate, "outputTokens", "output_tokens", "output")
		if input > 0 || output > 0 {
			return input, output
		}
	}
	return 0, 0
}

func codexMap(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	child, _ := m[key].(map[string]any)
	return child
}

func codexMapInt(m map[string]any, keys ...string) int {
	for _, key := range keys {
		switch v := m[key].(type) {
		case float64:
			return int(v)
		case int:
			return v
		case json.Number:
			if n, err := v.Int64(); err == nil {
				return int(n)
			}
		}
	}
	return 0
}

func codexMapString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}
