package server

// Share a git branch with a project participant using its existing SSH route.
// The bundle includes full history and is staged, checked, and renamed in the
// participant's workspace. Local participants read the existing checkout.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/gitsafe"
	"github.com/Audacity88/eyrie-router/internal/project"
)

// shareTarget is where a participant can read files Eyrie hands it.
type shareTarget struct {
	SSHDest  string   // ssh destination; "" means this machine
	SSHOpts  []string // the runtime wrapper's ssh options (-p, -J, -F, -o ...)
	LocalDir string   // local working directory used to launch the runtime wrapper
	Dir      string   // absolute directory on that machine the agent works in
	Host     string   // for messages: "mini", "this machine"
}

// participantShareTarget derives the share target from what Eyrie knows
// about the agent. Only Codex instances name a working directory (cwd in
// their config.json) and, through an ssh wrapper binary, a remote host.
// Gateway agents on this machine read the worktree directly; agents on
// other hosts Eyrie has no ssh route to are refused rather than guessed.
func participantShareTarget(a adapter.DiscoveredAgent) (shareTarget, error) {
	if a.Framework == adapter.FrameworkCodex {
		cfg, err := readCodexShareConfig(a.ConfigPath)
		if err != nil {
			return shareTarget{}, err
		}
		// Same executable the adapter runs (bare names resolve on PATH), and
		// the same ssh route its wrapper uses: options such as -p, -J, -F
		// decide which machine a destination alias reaches.
		bin := adapter.CodexCommandPath(cfg.BinaryPath)
		if !filepath.IsAbs(bin) {
			return shareTarget{}, fmt.Errorf("%s: codex binary %q not found, so where it runs is unknown", a.Name, bin)
		}
		route, err := adapter.SSHWrapperRoute(bin)
		if err != nil {
			return shareTarget{}, fmt.Errorf("%s: %w; cannot reproduce its route, share by hand", a.Name, err)
		}
		if route.Dest == "" {
			return shareTarget{Host: "this machine"}, nil
		}
		dest := route.Dest
		// The adapter launches the wrapper from cwd locally. Use that same
		// directory for SSH options such as -F ./ssh_config and -i ./identity.
		// It also supplies cwd to the remote app-server, so it is the target dir.
		if !path.IsAbs(cfg.CWD) {
			return shareTarget{}, fmt.Errorf("%s runs on %s but its config sets no absolute cwd; set cwd in %s", a.Name, dest, a.ConfigPath)
		}
		return shareTarget{SSHDest: dest, SSHOpts: route.Opts, LocalDir: cfg.CWD, Dir: path.Clean(cfg.CWD), Host: dest[strings.LastIndex(dest, "@")+1:]}, nil
	}
	switch strings.ToLower(strings.Trim(a.Host, "[]")) {
	case "", "127.0.0.1", "localhost", "::1", "0.0.0.0":
		return shareTarget{Host: "this machine"}, nil
	}
	return shareTarget{}, fmt.Errorf("%s runs on %s and Eyrie has no ssh route to it", a.Name, a.Host)
}

type codexShareConfig struct {
	BinaryPath string `json:"binary_path"`
	CWD        string `json:"cwd"`
}

func readCodexShareConfig(configPath string) (codexShareConfig, error) {
	var cfg codexShareConfig
	if configPath == "" {
		return cfg, errors.New("codex agent has no config path")
	}
	data, err := os.ReadFile(config.ExpandHome(configPath))
	if err != nil {
		return cfg, fmt.Errorf("reading codex config: %w", err)
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parsing codex config: %w", err)
	}
	cfg.BinaryPath = config.ExpandHome(cfg.BinaryPath)
	return cfg, nil
}

// branchShare is the result of one share.
type branchShare struct {
	To       string `json:"to"`
	Host     string `json:"host"`
	Branch   string `json:"branch"`
	Head     string `json:"head"`
	Base     string `json:"base,omitempty"`
	Path     string `json:"path"`             // bundle path on the target, or the worktree for local agents
	SHA256   string `json:"sha256,omitempty"` // bundle checksum, verified on the target
	Bytes    int64  `json:"bytes,omitempty"`  // bundle size
	CloneCmd string `json:"clone_cmd"`        // what the participant runs
	DiffCmd  string `json:"diff_cmd,omitempty"`
}

// sshArgs builds the ssh argv for t: our non-interactive options first
// (for -o settings ssh keeps the first value, so the wrapper cannot turn a
// TTY or password prompt back on), then the wrapper's route options, then
// a final -T (the last -t/-T flag wins, so a wrapper's -tt cannot force a
// PTY onto the binary transfer), then "--" so a destination can never be
// read as an option.
func sshArgs(t shareTarget, cmd string) []string {
	args := []string{"-T", "-o", "RequestTTY=no", "-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=4"}
	args = append(args, t.SSHOpts...)
	return append(args, "-T", "--", t.SSHDest, cmd)
}

// shareSSHCommand uses the runtime's local execution directory so relative
// route options refer to the same files as when the adapter starts its wrapper.
func shareSSHCommand(ctx context.Context, t shareTarget, cmd string) *exec.Cmd {
	c := exec.CommandContext(ctx, "/usr/bin/ssh", sshArgs(t, cmd)...)
	c.Dir = t.LocalDir
	return c
}

// runRemote runs cmd on t's machine over ssh with stdin. Tests replace it.
var runRemote = func(ctx context.Context, t shareTarget, cmd string, stdin io.Reader) ([]byte, error) {
	dest := t.SSHDest
	c := shareSSHCommand(ctx, t, cmd)
	c.Stdin = stdin
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		return out.Bytes(), fmt.Errorf("ssh %s: %w: %s", dest, err, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

var shareSlugRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func gitOut(ctx context.Context, repo string, args ...string) (string, error) {
	// Hardened: the repo may be a workspace an agent or sandboxed command
	// wrote, so its config must not make host git run programs.
	c := gitsafe.Command(ctx, repo, args...)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// shareBranch bundles branch from repo and places it where the target can
// read it. base, if set, only feeds the suggested diff command.
func shareBranch(ctx context.Context, repo, branch, base, to string, t shareTarget) (*branchShare, error) {
	if !filepath.IsAbs(repo) {
		return nil, fmt.Errorf("repo must be an absolute path, got %q", repo)
	}
	// A workspace where a sandboxed command left git metadata Eyrie could
	// not neutralize stays off limits until the user clears the mark.
	if err := gitsafe.CheckTainted(repo); err != nil {
		return nil, err
	}
	if t.SSHDest != "" && !path.IsAbs(t.Dir) {
		return nil, fmt.Errorf("target directory must be an absolute path, got %q", t.Dir)
	}
	if _, err := gitOut(ctx, repo, "rev-parse", "--show-toplevel"); err != nil {
		return nil, fmt.Errorf("%s is not a git checkout: %w", repo, err)
	}
	if _, err := gitOut(ctx, repo, "check-ref-format", "--branch", branch); err != nil || strings.HasPrefix(branch, "-") {
		return nil, fmt.Errorf("invalid branch name %q", branch)
	}
	head, err := gitOut(ctx, repo, "rev-parse", "--verify", "--end-of-options", "refs/heads/"+branch+"^{commit}")
	if err != nil {
		return nil, fmt.Errorf("branch %q not found in %s", branch, repo)
	}
	res := &branchShare{To: to, Host: t.Host, Branch: branch, Head: head}
	if base != "" {
		b, err := gitOut(ctx, repo, "rev-parse", "--verify", "--end-of-options", base+"^{commit}")
		if err != nil {
			return nil, fmt.Errorf("base %q not found in %s", base, repo)
		}
		if _, err := gitOut(ctx, repo, "merge-base", "--is-ancestor", b, head); err != nil {
			return nil, fmt.Errorf("base %s is not an ancestor of %s", b[:12], branch)
		}
		res.Base = b
		res.DiffCmd = fmt.Sprintf("git diff %s..%s", b[:12], head[:12])
	}

	if t.SSHDest == "" {
		// Same machine: the participant can read the repo itself.
		res.Path = repo
		res.CloneCmd = fmt.Sprintf("git -C %s log -1 %s", shellQuote(repo), head[:12])
		return res, nil
	}

	tmp, err := os.MkdirTemp("", "eyrie-share-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	slug := strings.Trim(shareSlugRe.ReplaceAllString(branch, "-"), "-.")
	local := filepath.Join(tmp, slug+".bundle")
	if _, err := gitOut(ctx, repo, "bundle", "create", local, "refs/heads/"+branch); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(local)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	res.SHA256 = hex.EncodeToString(sum[:])
	res.Bytes = int64(len(data))

	repoName := shareSlugRe.ReplaceAllString(filepath.Base(repo), "-")
	dir := path.Join(t.Dir, "eyrie-share")
	// The name carries the bundle checksum: the slug folds "spike/x" and
	// "spike-x" together, but their bundles differ (each names its ref), so
	// two branches never share a file. Same content, same name: a repeat
	// share replaces the file with identical bytes.
	file := path.Join(dir, fmt.Sprintf("%s-%s-%s-%s.bundle", repoName, slug, head[:12], res.SHA256[:12]))
	cmd := remoteShareScript(dir, file, res.SHA256, head+" refs/heads/"+branch)
	out, err := runRemote(ctx, t, cmd, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 || strings.TrimSpace(lines[0]) != res.SHA256 {
		return nil, fmt.Errorf("bundle checksum on %s does not match (got %q)", t.Host, strings.TrimSpace(string(out)))
	}
	matchedHead := false
	for _, line := range lines[1:] {
		if line == head+" refs/heads/"+branch {
			matchedHead = true
		}
	}
	if !matchedHead {
		return nil, fmt.Errorf("bundle on %s does not list %s at %s", t.Host, branch, head[:12])
	}
	res.Path = file
	res.CloneCmd = fmt.Sprintf("git clone -b %s %s <dir>", shellQuote(branch), shellQuote(file))
	return res, nil
}

// remoteShareScript receives the bundle on stdin into a staging file of
// its own (mktemp: concurrent shares never write the same file), checks
// the checksum and that the bundle lists wantHead, and only then renames
// it into place. Any failure removes the staging file and exits non-zero.
// On success it prints the checksum and the bundle's heads.
func remoteShareScript(dir, file, sum, wantHead string) string {
	return fmt.Sprintf(`set -e; umask 022; d=%s; f=%s; mkdir -p "$d"; `+
		`t=$(mktemp "$d/.incoming.XXXXXX"); trap 'rm -f "$t"' EXIT; cat > "$t"; `+
		`s=$({ shasum -a 256 "$t" 2>/dev/null || sha256sum "$t"; } | cut -d' ' -f1); `+
		`[ "$s" = %s ] || { echo "checksum mismatch: $s" >&2; exit 3; }; `+
		`h=$(%[5]s bundle list-heads "$t"); printf '%%s\n' "$h" | grep -Fx -- %[4]s >/dev/null || { echo "bundle lacks the branch head: $h" >&2; exit 4; }; `+
		`chmod 644 "$t"; mv -f "$t" "$f"; trap - EXIT; echo "$s"; %[5]s bundle list-heads "$f"`,
		shellQuote(dir), shellQuote(file), shellQuote(sum), shellQuote(wantHead), gitsafe.Shell())
}

// shareNote is the chat line the participant sees on its next turn.
func shareNote(r *branchShare, handle string) string {
	if r.SHA256 == "" {
		s := fmt.Sprintf("branch %s at %s shared with @%s on %s: read it in %s", r.Branch, r.Head[:12], handle, r.Host, r.Path)
		if r.DiffCmd != "" {
			s += "; review with " + r.DiffCmd
		}
		return s
	}
	s := fmt.Sprintf("branch %s at %s shared with @%s on %s (bundle, %d bytes, sha256 %s verified there): %s",
		r.Branch, r.Head[:12], handle, r.Host, r.Bytes, r.SHA256[:12], r.CloneCmd)
	if r.DiffCmd != "" {
		s += ", then " + r.DiffCmd
	}
	return s
}

// handleShareBranch shares a branch with one project participant.
// POST /api/projects/{id}/share-branch {"to", "repo", "branch", "base"?}
func (s *Server) handleShareBranch(w http.ResponseWriter, r *http.Request) {
	s.shareBranchWithDiscovery(w, r, func(ctx context.Context) discovery.Result {
		return discovery.Observe(ctx, s.cfg)
	})
}

func (s *Server) shareBranchWithDiscovery(w http.ResponseWriter, r *http.Request, discover func(context.Context) discovery.Result) {
	projectID := r.PathValue("id")
	var body struct {
		To     string `json:"to"`
		Repo   string `json:"repo"`
		Branch string `json:"branch"`
		Base   string `json:"base"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	if body.To == "" || body.Repo == "" || body.Branch == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "to, repo and branch are required"})
		return
	}
	proj, err := s.projectStore.Get(projectID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, project.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	parts := resolveProjectParticipants(proj, discover(ctx), s.instanceStore)
	var target *projectParticipant
	for i := range parts {
		if parts[i].name == body.To || parts[i].agent.Name == body.To || discovery.AgentID(parts[i].agent) == body.To {
			if target != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ambiguous participant; use a stable runtime ID"})
				return
			}
			target = &parts[i]
		}
	}
	if target == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("%q is not a live participant of this project", body.To)})
		return
	}
	t, err := participantShareTarget(target.agent)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	res, err := shareBranch(ctx, body.Repo, body.Branch, body.Base, target.agent.Name, t)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	s.injectSystemMessage(projectID, shareNote(res, target.handle()))
	writeJSON(w, http.StatusOK, res)
}
