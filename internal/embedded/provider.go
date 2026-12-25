// Package embedded implements the EyrieClaw embedded agent — an agent that
// runs inside the Eyrie process as a goroutine rather than as a separate
// framework process. It calls LLM APIs directly and executes tools as Go
// functions, streaming responses through the standard adapter.ChatEvent model.
//
// The provider layer is pluggable: LLMProvider is the interface, and
// OpenAICompatProvider is the first implementation (covers OpenRouter,
// OpenAI, Ollama, and any OpenAI-compatible endpoint).
//
// # Exec sandbox: threat model and boundary
//
// The exec tool runs a human-approved shell command in the workspace inside
// an OS sandbox (bwrap on Linux, Seatbelt on macOS). The command, and every
// file it writes, is treated as hostile. What the sandbox guarantees, and
// what it does not, is fixed here so reviews judge against one boundary.
//
// In scope, guaranteed (fail closed: when a guarantee cannot be kept, exec is
// refused or the call fails and the workspace is marked unsafe):
//
//   - (a) Containment. The command cannot read or write outside the workspace
//     and its private temp directory, and nothing it starts outlives the call:
//     every descendant is killed, and the call fails if one might survive.
//     On macOS the call's processes are found by a per-call marker pair
//     the profile lets them see one of and not the other (exec_mark_darwin.go);
//     the pair is made in a fresh 0700 directory inside Eyrie's private
//     marker directory (~/.eyrie/exec-marks, gitsafe.ExecMarkDir; never
//     under TMPDIR), which exec refuses as, or inside, any workspace, so no
//     grant covers a marker; and the profile also denies the negative marker
//     and any write to the marker directory last (Round 15, Astra on 39a2f04).
//     The only reads outside the workspace are installed program files
//     (Round 14, exec_hostpaths.go): system roots that root owns and nobody
//     else can write (/bin, /usr/bin, /usr/lib, /System/Library, the Xcode
//     and Command Line Tools bundles, and on Linux /usr/* and the /lib
//     links), each re-checked on every call and dropped when it fails, plus
//     on macOS the Homebrew kegs of homebrewFormulae (go) and their receipt
//     dependencies. Homebrew is the one user-owned grant: only the
//     versioned keg under Cellar/<name>/ and the opt/ and bin/ links that
//     resolve into it, never the prefix, never a keg's etc/, var/ or
//     .bottle/, and the prefix's etc/ and var/ (configuration, service data,
//     databases) are denied by name. It is read and exec only; the command
//     cannot write it, and the user who owns it is outside this boundary.
//     /etc (beyond /etc/gitconfig on macOS), /usr/local, /opt, /home, /var,
//     share/ and lib/ of any user-owned prefix are never granted.
//     On Linux the command runs in new user, mount, PID, network, IPC, UTS
//     and cgroup namespaces with no capabilities (empty bounding set),
//     no_new_privs, no network beyond loopback, and read-only / and /proc
//     (TestLinuxSandboxHardeningFlags pins the bwrap flags; the zz_probe4
//     runtime probes check the result).
//   - (b) Eyrie's own host git. Every git command Eyrie runs on the host
//     (internal/gitsafe) ignores repository and environment config that names
//     programs: hooks, core.fsmonitor, pagers, editors, ssh, credential and
//     diff programs. It never runs a workspace-controlled program.
//   - (c) Git metadata and what git config makes host git run or read.
//     The command cannot create or modify git metadata (a .git entry, a
//     gitdir/commondir target, a linked worktree's admin directory, a bare
//     repository) of the workspace repository, of any repository inside it,
//     or of the repositories enclosing it, and cannot finish a repository
//     from a directory that already holds HEAD (every such directory is
//     read-only; HEAD in the workspace root refuses). Nor can it create or
//     modify what that metadata and its git config reach in the workspace:
//     anything a symlink anywhere in a git directory points to (config,
//     config.worktree, hooks/, objects/, refs/, info/),
//     objects/info/alternates, included config files (include.path,
//     includeIf), hooks directories (core.hooksPath, the default hooks
//     directory, husky's parent); and git config that makes host git run
//     or read a program or file (repository, global and system config) is
//     held to one conservative rule (Round 12). A program setting
//     (core.fsmonitor, core.sshCommand, core.editor, core.pager, pager.*,
//     credential helpers, aliases, diff, merge and filter drivers,
//     textconv, gpg and ssh signing programs, askpass, proxies, browsers,
//     send-email, trailer and hook commands, and the rest of git's
//     documented program keys) is accepted only as one program token,
//     alone or followed by pure flags of the shape -x or --flag (no "=",
//     no path separator, no value; Eyrie assumes such a flag takes no
//     value, which is what makes it safe to accept). Anything else
//     refuses exec: an argument with a value or path, a short-flag
//     cluster (-FRX), shell syntax or expansion, a variable as a program,
//     a relative program path, a shell, interpreter, program wrapper or
//     project runner even alone (core.pager=sh runs git's output; env,
//     xargs, npx, make, uv run what their arguments or directory name),
//     git options that change config or the repository, and an ext::
//     URL. The one deviation is a short exact allowlist of forms that are
//     everyone's global config (git-lfs clean/smudge/filter-process with
//     git's %f, gh auth git-credential). A program named by an absolute or
//     "~" path, or found by name on Eyrie's PATH (git, the programs git
//     runs by default: less, vi, ssh, gpg, gpgsm, ssh-keygen, and the
//     git-credential- and git- programs git derives from config), goes
//     through the canonical resolver: if it is inside the workspace, or
//     does not exist yet and would be created inside it (a symlink into
//     the workspace included), exec refuses. A PATH entry that is
//     relative or inside the workspace refuses. A path setting
//     (core.excludesFile, core.attributesFile, commit.template,
//     init.templateDir, mailmap, user.signingKey for every gpg.format
//     unless it is a key ID or an inline ssh key, gpg.ssh.allowedSignersFile
//     and revocationFile, TLS and cookie files, trace2 targets, and the
//     rest of git's documented path keys) refuses when it is relative
//     (relative to wherever host git runs) or resolves inside the
//     workspace. Any absolute or "~" path in a key Eyrie does not know is
//     still protected (kept read-only), as are repositories local remote
//     URLs name (remote.*.url, url.*.insteadOf, file://), which are
//     discovered and evaluated like any other. Usability cost, accepted
//     for a rule with no grammar to get wrong: these refuse and need a
//     wrapper script outside the workspace (or unsetting) instead: "!"
//     aliases with arguments, difftool and mergetool commands using
//     $LOCAL and $REMOTE, credential helpers with options (cache
//     --timeout=..., store --file ...), ssh -i or -o in core.sshCommand,
//     pager or editor options with values or clustered (less -FRX: write
//     less -F -R -X), an email or uid user.signingKey, a hex key ID with
//     gpg.format=ssh, relative excludes, attributes, template and other
//     path files, and any interpreter or wrapper as a program. A program
//     is classified by its name, by that name without a trailing version
//     (tclsh8.5, python3.12, guile-3.0), and by the file it resolves to
//     (Round 15, Astra on d250df1); programs that run commands read from
//     their input (m4, dc, sqlite3, psql, gdb, mail, at, crontab, ...)
//     count as interpreters. Editors (vim, ed, ex, nano, emacs and
//     similar) read piped data as keystrokes or commands, so they are
//     accepted, alone or with flags, only where git gives them the
//     user's terminal: core.editor, sequence.editor and the diff/merge
//     tool settings; as a pager, filter, helper or any other program
//     setting (or a link resolving to one) they refuse. Round 15 fix
//     cycle 2 (Astra on 81f7d95: /usr/bin/erb as filter.<x>.clean ran
//     Ruby from a file the command wrote): no list of programs that read
//     their input as code can be complete, so every program a setting
//     names, and the file it resolves to, must be on an allowlist.
//     Fix cycle 3 (Astra on 39a2f04: git-apply --unsafe-paths as a clean
//     filter wrote outside the workspace; ssh-keygen -D as textconv loads
//     git's file argument as a native library): what a program does with
//     what git gives it depends on the program, what git runs it for and
//     its flags, so the allowlist is of (program, role, flags)
//     (programSpecs, settingRole, programAllowed, refuseUnlisted). The
//     role is fixed by the setting: editor, diff/merge tool, pager,
//     textconv, filter, external diff, signer, ssh key command, ssh,
//     askpass, credential helper, alias, remote helper. A program is
//     accepted only for its listed roles (less, delta, bat and other pagers
//     as a pager; hexdump, strings, plutil, zcat and similar as textconv;
//     git-lfs (its exact install commands), nbstripout and cat as a
//     filter; gpg, gpgsm, ssh-keygen, smimesign, gitsign, op-ssh-sign as
//     gpg.program; ssh, plink as core.sshCommand; listed credential helpers
//     (osxkeychain, manager, libsecret, cache, store, wincred, gh and glab
//     auth git-credential); git-remote-http(s)/ftp(s); editors and diff/
//     merge tools only as an editor or tool), and only with its own listed
//     flags (less -F -R -X ..., code --wait, vim -f, ssh -v ...). git-* is
//     no blanket: git-apply, git-upload-pack and every other git program
//     refuse in every role except an alias, which runs only when the owner
//     types it and keeps the git command it names with pure flags. A
//     setting with flags must also resolve to the program it names
//     (sameProgram), since the flags were checked for that name. Names
//     match exactly (allowName, Round 16, ZeroClaw on 15aa4e4): no case,
//     extension, version or prefix folding, for the name a setting gives
//     and for the base name of the file it resolves to, so a wrapper such
//     as macOS's less.sh (vim) or less.exe is not less; Debian names
//     (vim.basic, nano-tiny, batcat, gpg2) are listed as such. Every
//     other program setting (hooks, fsmonitor, external merge drivers,
//     proxies, send-email, browser and man programs, tar filters and the
//     like) refuses exec when it names any program. Cost: any program,
//     role or flag not listed refuses exec, including a user's own pager,
//     filter or helper scripts, exiftool and pdftotext textconv, iconv
//     and other value-taking flags, core.gitProxy and diff.external
//     programs other than difft; versioned or differently cased names of
//     an allowed program (emacs-29.1, Less); "!git <command> ..." shell
//     aliases (a git command word is not a flag; "alias.x = log --all"
//     works); there is no override today.
//     Classification is by name: a renamed copy of another program under
//     an allowed name, including a non-git program installed as a git-*
//     helper name, is not recognized (the owner put it
//     there; the command cannot create it outside the workspace). Protection is computed in
//     two phases: first every git
//     directory is discovered to a fixed point (the workspace tree,
//     enclosing repositories, external gitdirs, commondirs, linked
//     worktree admin directories, and, inside every git directory walked,
//     in the workspace or outside it, each directory that looks like a
//     repository and each .git entry: nested bare repositories, submodule
//     git directories, repositories inside objects/ or worktrees/), then
//     the config of each repository is evaluated against every worktree
//     that shares it and the union is protected, so the result does not
//     depend on discovery order; a repository found in what that config
//     reaches is discovered and evaluated in turn. Together the workspace
//     scan and the git directory walks cover the whole workspace tree. One
//     resolver decides every such path the way the kernel does (symlinks
//     followed hop by hop, ".." applied to the directory reached, "~" and
//     "~user" expanded as git does), and decides whether the workspace
//     contains it by file identity, not spelling. Every git-format file
//     Eyrie parses is read exactly as git reads it, and any byte git
//     could read differently refuses exec: .git pointer, commondir and
//     gitdir files (exactly "gitdir: ", only trailing CR and LF removed;
//     whitespace or a control character in the path, a NUL, a second
//     line, a near-miss prefix), alternates lines, and config (a NUL).
//     The sandbox protects
//     paths, not files, so exec is refused when any file the protection
//     logic reads or follows has more than one hard link: each .git
//     pointer file (in the workspace, enclosing it, or nested), commondir
//     and gitdir file, config and config.worktree, include and alternates
//     file, each symlink hop, and every file in a git directory or
//     protected tree (Eyrie does not hunt for the other links). A program
//     or file config names outside the workspace may have several links
//     (system programs often do); it refuses only when one of them is in
//     the workspace, and the sandbox cannot create new links to files
//     outside. Anywhere in the workspace (Round 13), a non-directory entry
//     with a second hard link, and any device node, socket or FIFO, refuses
//     exec: the other name may be outside the workspace, or git metadata,
//     and a special file reaches outside by itself. The cost: hard-linked
//     trees (pnpm stores, cp -al copies, node_modules installed with hard
//     links, objects of a local clone) refuse until replaced by copies.
//     Entries the command creates during a call are refused by the next
//     call's scan; during the call they cannot reach outside files, which
//     the sandbox does not expose. One reader
//     (readGitFile) and the resolver apply this, so no path bypasses it. A
//     protected directory whose contents Eyrie cannot inspect refuses exec
//     too. A workspace symlink on the way, a
//     path Eyrie cannot resolve (including any "%(prefix)/" path, which
//     depends on which git installation runs), config it cannot read with
//     certainty, and any inspection limit reached refuse exec too. On
//     Linux a missing protected path refuses (bwrap cannot keep it from
//     being created); macOS denies creating it. Git metadata that appears
//     during the call, on every platform (macOS also denies creating it),
//     fails the call and is quarantined, a concurrent clone by another
//     tool included, and a failed quarantine taints the workspace.
//   - (d) Eyrie's own state (Round 15, ZeroClaw TS-1). The command cannot
//     write Eyrie's exec taint records or the rest of its state directory
//     (~/.eyrie: keys, tokens, config), so it cannot delete or forge the
//     marks that keep unsafe workspaces refused. Exec refuses a workspace
//     whose tree holds the exec taint directory or ~/.eyrie (HOME itself,
//     a folder above HOME, ~/.eyrie itself, a folder a symlinked ~/.eyrie
//     points into), and a workspace inside the taint directory, wherever
//     the registry places it (gitsafe.ExecStateDirs). refuseStateOverlap
//     (exec_paths.go) decides this by file identity, never spelling: each
//     directory's real location is resolved and the workspace root's
//     device and inode are looked for among its ancestors, so a symlink, a
//     bind mount or another letter case cannot hide the overlap; a
//     directory that does not exist yet is checked at its nearest existing
//     ancestor (the command could create it), and one that cannot be
//     resolved refuses. It runs before the approval, after it, and in
//     every protection pass. Workspaces inside ~/.eyrie but outside the
//     taint directory (instance workspaces under ~/.eyrie/instances) stay
//     allowed. Taint records are written atomically into a 0700 directory;
//     a record Eyrie cannot read refuses its own workspace (and paths in
//     it) by the path digest in its file name, and refuses nothing else,
//     so one bad file cannot stop every exec (it does not refuse a folder
//     that contains its workspace: a digest cannot be inverted). A taint
//     refusal (gitsafe.TaintedError) names the marked folder only relative
//     to the refused workspace ("this workspace", a workspace-relative
//     folder inside it, "a folder that contains this workspace") and shows
//     the record's reason only for this workspace's own record and only
//     when it cannot spell an outside path; eyrie exec-taint list shows
//     the rest to the operator. The cost: HOME and folders above it
//     cannot be exec workspaces; use a project directory.
//
// Out of scope, by design: workspace files that other host tools later run
// on purpose. Package scripts (npm, make, Makefiles), IDE tasks and launch
// configs, .envrc, gitattributes files (which select drivers config
// defines; the drivers are protected), hook managers other than git's own
// hooks (pre-commit, lefthook) and the scripts a hook calls, and the
// files an accepted outside program reads on its own (an editor's or
// ssh's own config, or a file a flag defaults to in the directory git
// runs in, as vim -S loads Session.vim): the program is outside the
// workspace and takes no argument Eyrie did not accept, its behavior is
// its own. The
// command may edit any of these, exactly as any coding agent edits files.
// Also out of scope: the host tool's own environment (the PATH, HOME and
// GIT_* variables host git runs with; Eyrie checks its own PATH and
// config), repositories elsewhere on the host that neither enclose the
// workspace nor are named by the metadata or config above (Eyrie cannot
// enumerate every repository on the host), even when their own config
// names a workspace path; and directory hard links, which only HFS+ Time
// Machine volumes make. Treat a workspace an agent has touched as
// untrusted content: review the changes before running the project's
// tooling on it.
//
// Errors and logs (Rounds 12-13): no refusal, error or log line includes a
// git config value, file contents, a symlink target, an environment value,
// raw OS error text, or a path outside the workspace, since all of it can
// reach the model. Every error is built by the gitsafe.Errorf family,
// whose arguments are typed (constant labels, counts, workspace-relative
// paths, modes; a cause shows only its errno class), and the tool returns
// gitsafe.Sanitize of it; a lint test keeps it so (exec_errlint_test.go).
// A path outside the workspace is named by how it was reached ("the git
// directory named by .git"), never spelled.
package embedded

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// ErrChatNotDelivered proves a provider failed before sending the prompt.
// Unclassified transport errors may have delivered a request and must not
// release a one-shot continuation.
var ErrChatNotDelivered = errors.New("prompt not delivered")

func providerDo(client *http.Client, req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, errors.Join(ErrChatNotDelivered, err)
	}
	var connected atomic.Bool
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	}))
	resp, err := client.Do(req)
	var op *net.OpError
	// A dial failure after a redirect or retry cannot prove that the first
	// request was not accepted. Release only before any connection existed.
	if !connected.Load() && errors.As(err, &op) && op.Op == "dial" {
		err = errors.Join(ErrChatNotDelivered, err)
	}
	return resp, err
}

// Message represents a chat message in the OpenAI chat completions format.
type Message struct {
	Role       string     `json:"role"` // "system", "user", "assistant", "tool"
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"` // set when Role == "tool"
	Name       string     `json:"name,omitempty"`
}

// ToolDef defines a tool the model can invoke, matching the OpenAI tool format.
type ToolDef struct {
	Type     string       `json:"type"` // always "function"
	Function ToolFunction `json:"function"`
}

// ToolFunction describes the function within a ToolDef.
type ToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// ToolCall represents a tool invocation returned by the model.
type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"` // "function"
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"` // raw JSON string
	} `json:"function"`
}

// Response is the parsed result of an LLM chat completion.
type Response struct {
	Content      string     `json:"content"`
	ToolCalls    []ToolCall `json:"tool_calls,omitempty"`
	FinishReason string     `json:"finish_reason"`
	InputTokens  int        `json:"input_tokens,omitempty"`
	OutputTokens int        `json:"output_tokens,omitempty"`
}

// LLMProvider is the interface for calling an LLM chat completions API.
// Implementations handle serialization, HTTP transport, and response parsing.
type LLMProvider interface {
	// Chat sends messages to the LLM and returns the complete response.
	Chat(ctx context.Context, messages []Message, tools []ToolDef, model string, opts map[string]any) (*Response, error)

	// ChatStream sends messages and calls onDelta for each text chunk.
	// Tool calls are accumulated and returned in the final Response.
	ChatStream(ctx context.Context, messages []Message, tools []ToolDef, model string, opts map[string]any, onDelta func(delta string)) (*Response, error)
}

// OpenAICompatProvider implements LLMProvider using raw HTTP against any
// OpenAI-compatible chat completions endpoint. This avoids pulling in the
// openai-go SDK (which adds significant dependency weight) in favor of a
// lean implementation following PicoClaw's proven pattern.
type OpenAICompatProvider struct {
	apiKey string
	apiBase string // e.g. "https://openrouter.ai/api/v1"
	client *http.Client
}

// NewOpenAICompatProvider creates a provider for the given base URL and key.
func NewOpenAICompatProvider(apiKey, apiBase string) *OpenAICompatProvider {
	return &OpenAICompatProvider{
		apiKey:  apiKey,
		apiBase: strings.TrimRight(apiBase, "/"),
		client: &http.Client{
			// 3-minute timeout for non-streaming requests. Streaming uses a
			// separate client without Timeout so long responses aren't killed.
			Timeout: 3 * time.Minute,
		},
	}
}

func (p *OpenAICompatProvider) buildBody(messages []Message, tools []ToolDef, model string, opts map[string]any) map[string]any {
	body := map[string]any{
		"model":    model,
		"messages": messages,
	}
	if len(tools) > 0 {
		body["tools"] = tools
		body["tool_choice"] = "auto"
	}
	if temp, ok := opts["temperature"]; ok {
		body["temperature"] = temp
	}
	if maxTok, ok := opts["max_tokens"]; ok {
		body["max_tokens"] = maxTok
	}
	return body
}

// Chat sends a non-streaming chat completion request.
func (p *OpenAICompatProvider) Chat(ctx context.Context, messages []Message, tools []ToolDef, model string, opts map[string]any) (*Response, error) {
	body := p.buildBody(messages, tools, model, opts)

	jsonData, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshaling request: %w", errors.Join(ErrChatNotDelivered, err))
	}

	req, err := http.NewRequestWithContext(ctx, "POST", p.apiBase+"/chat/completions", bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", errors.Join(ErrChatNotDelivered, err))
	}
	req.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}

	resp, err := providerDo(p.client, req)
	if err != nil {
		return nil, fmt.Errorf("sending request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("API returned %d: %s", resp.StatusCode, string(respBody))
	}

	return parseNonStreamResponse(respBody)
}

// ChatStream sends a streaming chat completion request and calls onDelta
// for each text content chunk. Returns the accumulated response with all
// tool calls assembled.
func (p *OpenAICompatProvider) ChatStream(ctx context.Context, messages []Message, tools []ToolDef, model string, opts map[string]any, onDelta func(delta string)) (*Response, error) {
	body := p.buildBody(messages, tools, model, opts)
	body["stream"] = true
	// Request usage in the final stream chunk (OpenAI / OpenRouter support this)
	body["stream_options"] = map[string]any{"include_usage": true}

	jsonData, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshaling request: %w", errors.Join(ErrChatNotDelivered, err))
	}

	req, err := http.NewRequestWithContext(ctx, "POST", p.apiBase+"/chat/completions", bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", errors.Join(ErrChatNotDelivered, err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}

	// Streaming client without Timeout — the http.Client.Timeout covers the
	// entire lifecycle including body reads, which kills long streams.
	// Context cancellation provides the safety net instead.
	streamClient := &http.Client{Transport: p.client.Transport}
	resp, err := providerDo(streamClient, req)
	if err != nil {
		return nil, fmt.Errorf("sending request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("API returned %d: %s", resp.StatusCode, string(respBody))
	}

	return parseStreamResponse(ctx, resp.Body, onDelta)
}

// parseNonStreamResponse parses a non-streaming chat completion response.
func parseNonStreamResponse(data []byte) (*Response, error) {
	var raw struct {
		Choices []struct {
			Message struct {
				Content   string     `json:"content"`
				ToolCalls []ToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parsing response: %w", err)
	}
	if len(raw.Choices) == 0 {
		return nil, fmt.Errorf("no choices in response")
	}
	r := &Response{
		Content:      raw.Choices[0].Message.Content,
		ToolCalls:    raw.Choices[0].Message.ToolCalls,
		FinishReason: raw.Choices[0].FinishReason,
	}
	if raw.Usage != nil {
		r.InputTokens = raw.Usage.PromptTokens
		r.OutputTokens = raw.Usage.CompletionTokens
	}
	return r, nil
}

// parseStreamResponse parses an OpenAI-compatible SSE stream, following
// PicoClaw's proven streaming parser pattern.
func parseStreamResponse(ctx context.Context, reader io.Reader, onDelta func(delta string)) (*Response, error) {
	var textContent strings.Builder
	var finishReason string
	var inputTokens, outputTokens int

	// Tool call assembly: OpenAI streams tool calls as incremental deltas
	// keyed by index within the choices[0].delta.tool_calls array.
	type toolAccum struct {
		id       string
		name     string
		argsJSON strings.Builder
	}
	activeTools := map[int]*toolAccum{}

	scanner := bufio.NewScanner(reader)
	// 1 MB initial buffer, 10 MB max — matches PicoClaw's buffer sizing
	scanner.Buffer(make([]byte, 0, 1024*1024), 10*1024*1024)

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			break
		}

		var chunk struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function *struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
		}

		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue // skip malformed chunks
		}

		if chunk.Usage != nil {
			inputTokens = chunk.Usage.PromptTokens
			outputTokens = chunk.Usage.CompletionTokens
		}

		if len(chunk.Choices) == 0 {
			continue
		}

		choice := chunk.Choices[0]

		if choice.Delta.Content != "" {
			textContent.WriteString(choice.Delta.Content)
			if onDelta != nil {
				onDelta(choice.Delta.Content)
			}
		}

		for _, tc := range choice.Delta.ToolCalls {
			acc, ok := activeTools[tc.Index]
			if !ok {
				acc = &toolAccum{}
				activeTools[tc.Index] = acc
			}
			if tc.ID != "" {
				acc.id = tc.ID
			}
			if tc.Function != nil {
				if tc.Function.Name != "" {
					acc.name = tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					acc.argsJSON.WriteString(tc.Function.Arguments)
				}
			}
		}

		if choice.FinishReason != nil {
			finishReason = *choice.FinishReason
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("streaming read error: %w", err)
	}

	// Assemble tool calls from accumulated deltas. Collect and sort
	// the map keys to handle non-contiguous indices deterministically.
	var toolCalls []ToolCall
	sortedIndices := make([]int, 0, len(activeTools))
	for idx := range activeTools {
		sortedIndices = append(sortedIndices, idx)
	}
	sort.Ints(sortedIndices)
	for _, idx := range sortedIndices {
		acc := activeTools[idx]
		tc := ToolCall{
			ID:   acc.id,
			Type: "function",
		}
		tc.Function.Name = acc.name
		tc.Function.Arguments = acc.argsJSON.String()
		toolCalls = append(toolCalls, tc)
	}

	if finishReason == "" {
		finishReason = "stop"
	}

	return &Response{
		Content:      textContent.String(),
		ToolCalls:    toolCalls,
		FinishReason: finishReason,
		InputTokens:  inputTokens,
		OutputTokens: outputTokens,
	}, nil
}
