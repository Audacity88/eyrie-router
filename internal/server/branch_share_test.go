package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/gitsafe"
)

// gitT runs git in dir for test setup.
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", append([]string{"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "-C", dir}, args...)...)
	c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// shareRepo makes a repo with a base commit on main and one commit on
// spike/x. Returns repo, base sha, head sha.
func shareRepo(t *testing.T) (string, string, string) {
	t.Helper()
	repo := t.TempDir()
	gitT(t, repo, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644)
	gitT(t, repo, "add", ".")
	gitT(t, repo, "commit", "-qm", "base")
	base := gitT(t, repo, "rev-parse", "HEAD")
	gitT(t, repo, "checkout", "-qb", "spike/x")
	os.WriteFile(filepath.Join(repo, "b.txt"), []byte("b\n"), 0o644)
	gitT(t, repo, "add", ".")
	gitT(t, repo, "commit", "-qm", "change")
	head := gitT(t, repo, "rev-parse", "HEAD")
	gitT(t, repo, "checkout", "-q", "main") // the branch need not be checked out
	return repo, base, head
}

// localRemote stands in for ssh: runs the remote command with sh here.
func localRemote(t *testing.T) (calls *[]string) {
	t.Helper()
	var got []string
	var mu sync.Mutex
	orig := runRemote
	runRemote = func(ctx context.Context, t shareTarget, cmd string, stdin io.Reader) ([]byte, error) {
		mu.Lock()
		got = append(got, t.SSHDest)
		mu.Unlock()
		c := exec.CommandContext(ctx, "/bin/sh", "-c", cmd)
		c.Stdin = stdin
		return c.Output()
	}
	t.Cleanup(func() { runRemote = orig })
	return &got
}

func TestShareBranchRemoteBundleClonesAtHead(t *testing.T) {
	repo, base, head := shareRepo(t)
	calls := localRemote(t)
	dir := filepath.Join(t.TempDir(), "reviewer's workspace")
	res, err := shareBranch(context.Background(), repo, "spike/x", base, "coordinator",
		shareTarget{SSHDest: "mini", Dir: dir, Host: "mini"})
	if err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 || (*calls)[0] != "mini" {
		t.Fatalf("remote calls %v, want one to mini", *calls)
	}
	if res.Head != head || res.Base != base || len(res.SHA256) != 64 || res.Bytes == 0 {
		t.Fatalf("result %+v", res)
	}
	if !strings.HasPrefix(res.Path, filepath.Join(dir, "eyrie-share")+"/") {
		t.Fatalf("bundle path %s not under %s/eyrie-share", res.Path, dir)
	}
	data, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != res.SHA256 {
		t.Fatal("transferred bytes differ from reported checksum")
	}
	gitT(t, repo, "bundle", "verify", res.Path)
	if _, err := os.Stat(res.Path + ".part"); !os.IsNotExist(err) {
		t.Fatalf(".part left behind: %v", err)
	}
	// The bundle alone reproduces the branch, base included.
	clone := filepath.Join(t.TempDir(), "c")
	cloneCmd := strings.Replace(res.CloneCmd, "<dir>", shellQuote(clone), 1)
	if out, err := exec.Command("/bin/sh", "-c", cloneCmd).CombinedOutput(); err != nil {
		t.Fatalf("suggested clone command: %v\n%s", err, out)
	}
	if got := gitT(t, clone, "rev-parse", "HEAD"); got != head {
		t.Fatalf("clone HEAD %s, want %s", got, head)
	}
	if got := gitT(t, clone, "diff", "--name-only", base+"..HEAD"); got != "b.txt" {
		t.Fatalf("diff base..HEAD = %q, want b.txt", got)
	}
	note := shareNote(res, "coordinator")
	for _, want := range []string{"spike/x", head[:12], "@coordinator", "git clone -b 'spike/x' ", "git diff " + base[:12]} {
		if !strings.Contains(note, want) {
			t.Errorf("note %q lacks %q", note, want)
		}
	}
}

func TestShareBranchRejectsChecksumMismatch(t *testing.T) {
	repo, _, _ := shareRepo(t)
	orig := runRemote
	runRemote = func(ctx context.Context, _ shareTarget, cmd string, stdin io.Reader) ([]byte, error) {
		io.Copy(io.Discard, stdin)
		return []byte("deadbeef\nabc refs/heads/spike/x\n"), nil
	}
	t.Cleanup(func() { runRemote = orig })
	_, err := shareBranch(context.Background(), repo, "spike/x", "", "coordinator", shareTarget{SSHDest: "mini", Dir: "/x", Host: "mini"})
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("err = %v, want checksum mismatch", err)
	}
}

func TestShareBranchValidatesInput(t *testing.T) {
	repo, _, head := shareRepo(t)
	calls := localRemote(t)
	remote := shareTarget{SSHDest: "mini", Dir: t.TempDir(), Host: "mini"}
	cases := []struct{ repo, branch, base, want string }{
		{"relative/path", "spike/x", "", "absolute"},
		{t.TempDir(), "spike/x", "", "not a git checkout"},
		{repo, "--upload-pack=x", "", "invalid branch"},
		{repo, "nope", "", "not found"},
		{repo, head, "", "not found"}, // a sha is not a branch
		{repo, "spike/x", "nope", "base"},
	}
	for _, c := range cases {
		_, err := shareBranch(context.Background(), c.repo, c.branch, c.base, "coordinator", remote)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("shareBranch(%q, %q, %q) err = %v, want %q", c.repo, c.branch, c.base, err, c.want)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("invalid input reached the remote: %v", *calls)
	}
}

func TestShareBranchLocalTargetCopiesNothing(t *testing.T) {
	repo, _, head := shareRepo(t)
	calls := localRemote(t)
	res, err := shareBranch(context.Background(), repo, "spike/x", "", "fable", shareTarget{Host: "this machine"})
	if err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 0 || res.Path != repo || res.SHA256 != "" || res.Head != head {
		t.Fatalf("local share %+v, calls %v", res, *calls)
	}
}

func TestParticipantShareTarget(t *testing.T) {
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "codex-mini")
	os.WriteFile(wrapper, []byte("#!/bin/sh\nexec /usr/bin/ssh -T -o BatchMode=yes user@mini 'codex app-server'\n"), 0o755)
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(body), 0o644)
		return p
	}
	remoteCfg := write("remote.json", `{"binary_path":"`+wrapper+`","cwd":"/Users/example/.codex-eyrie/workspace"}`)
	noCwd := write("nocwd.json", `{"binary_path":"`+wrapper+`"}`)
	localCfg := write("local.json", `{"binary_path":"/bin/sh","cwd":"/tmp/w"}`)

	got, err := participantShareTarget(adapter.DiscoveredAgent{Name: "coordinator", Framework: adapter.FrameworkCodex, ConfigPath: remoteCfg})
	if err != nil || got.SSHDest != "user@mini" || got.Dir != "/Users/example/.codex-eyrie/workspace" || got.Host != "mini" {
		t.Fatalf("remote codex: %+v, %v", got, err)
	}
	if want := []string{"-T", "-o", "BatchMode=yes"}; strings.Join(got.SSHOpts, " ") != strings.Join(want, " ") {
		t.Fatalf("route opts %q, want %q", got.SSHOpts, want)
	}
	if _, err := participantShareTarget(adapter.DiscoveredAgent{Name: "coordinator", Framework: adapter.FrameworkCodex, ConfigPath: noCwd}); err == nil || !strings.Contains(err.Error(), "cwd") {
		t.Fatalf("remote codex without cwd: err = %v", err)
	}
	if got, err := participantShareTarget(adapter.DiscoveredAgent{Framework: adapter.FrameworkCodex, ConfigPath: localCfg}); err != nil || got.SSHDest != "" {
		t.Fatalf("local codex: %+v, %v", got, err)
	}
	if got, err := participantShareTarget(adapter.DiscoveredAgent{Framework: adapter.FrameworkZeroClaw, Host: "127.0.0.1"}); err != nil || got.SSHDest != "" {
		t.Fatalf("local zeroclaw: %+v, %v", got, err)
	}
	if _, err := participantShareTarget(adapter.DiscoveredAgent{Name: "far", Framework: adapter.FrameworkZeroClaw, Host: "10.0.0.9"}); err == nil {
		t.Fatal("remote gateway agent without an ssh route: want error")
	}
}

func TestParticipantShareTargetLocalLauncherControlFlow(t *testing.T) {
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "local-codex")
	body := "#!/bin/sh\nset -eu\nif [ -d . ] && true; then\n  :; :\nfi\nexec /local/codex \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "local.json")
	data, err := json.Marshal(codexShareConfig{BinaryPath: wrapper, CWD: dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := participantShareTarget(adapter.DiscoveredAgent{Framework: adapter.FrameworkCodex, ConfigPath: cfgPath})
	if err != nil || got.SSHDest != "" || got.Host != "this machine" {
		t.Fatalf("local control flow target = %+v, %v", got, err)
	}
}

// Two branches whose names fold to the same slug, shared at the same
// commit, land in different files, and both clone commands keep working.
func TestShareBranchSlugCollisionKeepsBothBundles(t *testing.T) {
	repo, _, head := shareRepo(t)
	gitT(t, repo, "branch", "spike-x", "spike/x")
	localRemote(t)
	remote := shareTarget{SSHDest: "mini", Dir: t.TempDir(), Host: "mini"}
	a, err := shareBranch(context.Background(), repo, "spike/x", "", "coordinator", remote)
	if err != nil {
		t.Fatal(err)
	}
	b, err := shareBranch(context.Background(), repo, "spike-x", "", "coordinator", remote)
	if err != nil {
		t.Fatal(err)
	}
	if a.Path == b.Path {
		t.Fatalf("spike/x and spike-x share %s", a.Path)
	}
	for _, r := range []*branchShare{a, b} {
		clone := filepath.Join(t.TempDir(), "c")
		gitT(t, filepath.Dir(clone), "clone", "-q", "-b", r.Branch, r.Path, clone)
		if got := gitT(t, clone, "rev-parse", "HEAD"); got != head {
			t.Fatalf("%s: clone HEAD %s, want %s", r.Branch, got, head)
		}
	}
}

// Concurrent shares of one branch each stage their own file; all succeed
// and leave one complete bundle and no staging files.
func TestShareBranchConcurrentSharesDoNotInterfere(t *testing.T) {
	repo, _, _ := shareRepo(t)
	localRemote(t)
	remote := shareTarget{SSHDest: "mini", Dir: t.TempDir(), Host: "mini"}
	var wg sync.WaitGroup
	errs := make([]error, 6)
	paths := make([]string, 6)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, err := shareBranch(context.Background(), repo, "spike/x", "", "coordinator", remote)
			errs[i] = err
			if r != nil {
				paths[i] = r.Path
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("share %d: %v", i, err)
		}
		if paths[i] != paths[0] {
			t.Fatalf("same content, different paths: %s vs %s", paths[i], paths[0])
		}
	}
	entries, _ := os.ReadDir(filepath.Join(remote.Dir, "eyrie-share"))
	if len(entries) != 1 || entries[0].Name() != filepath.Base(paths[0]) {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("eyrie-share holds %v, want only %s", names, filepath.Base(paths[0]))
	}
	gitT(t, repo, "bundle", "verify", paths[0])
}

// The far side refuses a bundle whose checksum is not the one sent, and
// leaves nothing behind.
func TestRemoteShareScriptRejectsWrongChecksum(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "eyrie-share")
	file := filepath.Join(dir, "x.bundle")
	cmd := remoteShareScript(dir, file, strings.Repeat("0", 64), "abc refs/heads/x")
	c := exec.Command("/bin/sh", "-c", cmd)
	c.Stdin = strings.NewReader("not a bundle")
	out, err := c.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "checksum mismatch") {
		t.Fatalf("err = %v, out %q; want checksum mismatch", err, out)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("left behind: %v", entries)
	}
}

// The share uses the runtime's route: a wrapper found on PATH (binary_path
// "codex-mini") and its -p / -J options; a route built from shell
// expansion is refused.
func TestParticipantShareTargetFollowsWrapperRoute(t *testing.T) {
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "codex-mini"), []byte("#!/bin/sh\nexec ssh -T -p 2222 -J jump \\\n  -o BatchMode=yes mini codex app-server\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "codex-env"), []byte("#!/bin/sh\nexec ssh -T \"$CODEX_HOST\" codex app-server\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "codex-quoted"), []byte("#!/bin/sh\nexec \"/usr/bin/ssh\" -T mini codex app-server\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "codex-unsure"), []byte("#!/bin/sh\nexec runner \"ssh\" mini codex\n"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfgDir := t.TempDir()
	cfg := func(name, binary string) string {
		p := filepath.Join(cfgDir, name)
		os.WriteFile(p, []byte(`{"binary_path":"`+binary+`","cwd":"/Users/example/w"}`), 0o644)
		return p
	}
	got, err := participantShareTarget(adapter.DiscoveredAgent{Name: "coordinator", Framework: adapter.FrameworkCodex, ConfigPath: cfg("a.json", "codex-mini")})
	if err != nil {
		t.Fatal(err)
	}
	if got.SSHDest != "mini" || strings.Join(got.SSHOpts, " ") != "-T -p 2222 -J jump -o BatchMode=yes" {
		t.Fatalf("route %+v", got)
	}
	args := strings.Join(sshArgs(got, "true"), " ")
	if !strings.Contains(args, "-p 2222 -J jump") || !strings.HasSuffix(args, "-- mini true") ||
		strings.Index(args, "BatchMode=yes") > strings.Index(args, "-p 2222") {
		t.Fatalf("ssh args %q: want our options first, then the route, then -- dest", args)
	}
	if _, err := participantShareTarget(adapter.DiscoveredAgent{Name: "m2", Framework: adapter.FrameworkCodex, ConfigPath: cfg("b.json", "codex-env")}); err == nil || !strings.Contains(err.Error(), "shell expansion") {
		t.Fatalf("expanded route: err = %v, want refusal", err)
	}
	// A quoted ssh in command position is remote, never "this machine";
	// a quoted ssh elsewhere is refused rather than called local.
	if got, err := participantShareTarget(adapter.DiscoveredAgent{Name: "m4", Framework: adapter.FrameworkCodex, ConfigPath: cfg("d.json", "codex-quoted")}); err != nil || got.SSHDest != "mini" {
		t.Fatalf("quoted exec: %+v, %v; want remote mini", got, err)
	}
	if _, err := participantShareTarget(adapter.DiscoveredAgent{Name: "m5", Framework: adapter.FrameworkCodex, ConfigPath: cfg("e.json", "codex-unsure")}); err == nil || !strings.Contains(err.Error(), "command position") {
		t.Fatalf("quoted ssh argument: err = %v, want refusal", err)
	}
	if _, err := participantShareTarget(adapter.DiscoveredAgent{Name: "m3", Framework: adapter.FrameworkCodex, ConfigPath: cfg("c.json", "no-such-codex-binary")}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing binary: err = %v, want not found", err)
	}
}

// The runtime would select relative SSH config after the wrapper's cd.
// Sharing must refuse before any transfer, rather than replay from cfg.CWD.
func TestParticipantShareTargetRejectsWrapperEnvironmentChanges(t *testing.T) {
	for _, body := range []string{
		"#!/bin/sh\ncd /other/configs\nexec ssh -F ./ssh_config mini codex app-server\n",
		"#!/bin/sh\ncd ../other/configs\nexec ssh -F./ssh_config mini codex app-server\n",
		"#!/bin/sh\nexport HOME=/other/home\nexec ssh mini codex app-server\n",
		"#!/bin/sh\nHOME=/other/home exec ssh mini codex app-server\n",
		"#!/bin/sh\nexec env -C /other/configs ssh -F ./ssh_config mini codex app-server\n",
		"#!/bin/bash -l\nexec ssh -F ./ssh_config mini codex app-server\n",
	} {
		wrapper := filepath.Join(t.TempDir(), "codex-remote")
		if err := os.WriteFile(wrapper, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		data, err := json.Marshal(codexShareConfig{BinaryPath: wrapper, CWD: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := participantShareTarget(adapter.DiscoveredAgent{Framework: adapter.FrameworkCodex, ConfigPath: cfgPath})
		if err == nil || !strings.Contains(err.Error(), "cannot reproduce") || got.SSHDest != "" {
			t.Fatalf("unreproducible wrapper permitted transfer: %+v, %v", got, err)
		}
	}
}

// A wrapper's -tt or RequestTTY=force must not reach the transfer: ssh -G
// (resolves the config, makes no connection) reports requesttty no.
func TestSSHArgsKeepTransferWithoutTTY(t *testing.T) {
	if _, err := os.Stat("/usr/bin/ssh"); err != nil {
		t.Skip("no /usr/bin/ssh")
	}
	empty := filepath.Join(t.TempDir(), "ssh_config")
	os.WriteFile(empty, nil, 0o600)
	resolve := func(args []string) string {
		out, err := exec.Command("/usr/bin/ssh", append([]string{"-G", "-F", empty}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("ssh -G %v: %v\n%s", args, err, out)
		}
		return "\n" + string(out)
	}
	tgt := shareTarget{SSHDest: "example.invalid", SSHOpts: []string{"-tt", "-o", "RequestTTY=force", "-p", "2222"}}
	cfg := resolve(sshArgs(tgt, "true"))
	// OpenSSH prints the "no" value as "false" (9.x) or "no".
	if !strings.Contains(cfg, "\nport 2222\n") || !(strings.Contains(cfg, "\nrequesttty false\n") || strings.Contains(cfg, "\nrequesttty no\n")) {
		t.Fatalf("ssh -G: want requesttty off and port 2222 (route kept), got:%s", cfg)
	}
	// Control: without the final -T the wrapper's -tt would win.
	if ctl := resolve([]string{"-T", "-tt", "example.invalid"}); !strings.Contains(ctl, "\nrequesttty force\n") {
		t.Fatalf("control: -T then -tt should force a TTY, got:%s", ctl)
	}
}

func TestShareSSHCommandUsesRuntimeDirectory(t *testing.T) {
	if _, err := os.Stat("/usr/bin/ssh"); err != nil {
		t.Skip("no /usr/bin/ssh")
	}
	runtimeDir, serverDir := t.TempDir(), t.TempDir()
	for dir, host := range map[string]string{runtimeDir: "runtime-route.invalid", serverDir: "wrong-route.invalid"} {
		cfg := "Host scratch.invalid\n  HostName " + host + "\n  Port 2222\n"
		if err := os.WriteFile(filepath.Join(dir, "ssh_config"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(serverDir)
	for _, opts := range []string{"-F ./ssh_config -i ./fixture-identity", "-F./ssh_config -i./fixture-identity"} {
		wrapper := filepath.Join(t.TempDir(), "codex-scratch")
		if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec ssh "+opts+" scratch.invalid codex app-server\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		data, err := json.Marshal(codexShareConfig{BinaryPath: wrapper, CWD: runtimeDir})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
			t.Fatal(err)
		}
		target, err := participantShareTarget(adapter.DiscoveredAgent{Framework: adapter.FrameworkCodex, ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		// -G only resolves the scratch config. It never connects, executes the
		// wrapper or remote command, or reads the nonexistent identity file.
		c := shareSSHCommand(context.Background(), target, "true")
		c.Args = append([]string{c.Path, "-G"}, c.Args[1:]...)
		if c.Dir != runtimeDir {
			t.Fatalf("SSH cwd %q, want runtime cwd %q", c.Dir, runtimeDir)
		}
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("scratch ssh -G: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "hostname runtime-route.invalid\n") ||
			!strings.Contains(string(out), "Identity file ./fixture-identity not accessible") {
			t.Fatalf("relative route options resolved incorrectly: %s", out)
		}
		c = shareSSHCommand(context.Background(), target, "true")
		c.Args = append([]string{c.Path, "-G"}, c.Args[1:]...)
		c.Dir = serverDir
		if out, err := c.CombinedOutput(); err != nil || !strings.Contains(string(out), "hostname wrong-route.invalid\n") {
			t.Fatalf("control cwd did not select the other config: %v\n%s", err, out)
		}
	}
}

func TestRemoteShareScriptRejectsWrongHead(t *testing.T) {
	repo, _, head := shareRepo(t)
	bundle := filepath.Join(t.TempDir(), "source.bundle")
	gitT(t, repo, "bundle", "create", bundle, "refs/heads/spike/x")
	data, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	for _, want := range []string{strings.Repeat("0", 40) + " refs/heads/spike/x", head + " refs/heads/spike"} {
		dir := filepath.Join(t.TempDir(), "eyrie-share")
		cmd := remoteShareScript(dir, filepath.Join(dir, "bad.bundle"), hex.EncodeToString(sum[:]), want)
		c := exec.Command("/bin/sh", "-c", cmd)
		c.Stdin = bytes.NewReader(data)
		out, err := c.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "bundle lacks the branch head") {
			t.Fatalf("want %s: err = %v, out %q", want, err, out)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatalf("staging or rejected bundle left behind: %v, %v", entries, err)
		}
	}
}

func TestShareBranchRejectsWrongHeadReceipt(t *testing.T) {
	repo, _, head := shareRepo(t)
	orig := runRemote
	runRemote = func(_ context.Context, _ shareTarget, _ string, stdin io.Reader) ([]byte, error) {
		data, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		return []byte(hex.EncodeToString(sum[:]) + "\n" + head + " refs/heads/spike/x-other\n"), nil
	}
	t.Cleanup(func() { runRemote = orig })
	_, err := shareBranch(context.Background(), repo, "spike/x", "", "reviewer", shareTarget{SSHDest: "scratch", Dir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "does not list") {
		t.Fatalf("err = %v, want wrong-head refusal", err)
	}
}

func TestShareBranchRejectsWrongTargetPath(t *testing.T) {
	repo, _, _ := shareRepo(t)
	calls := localRemote(t)
	for _, dir := range []string{"", "relative/workspace"} {
		_, err := shareBranch(context.Background(), repo, "spike/x", "", "reviewer", shareTarget{SSHDest: "scratch", Dir: dir})
		if err == nil || !strings.Contains(err.Error(), "absolute") {
			t.Fatalf("target %q: err = %v", dir, err)
		}
	}
	if len(*calls) != 0 {
		t.Fatal("invalid target path reached the transfer")
	}
	file := filepath.Join(t.TempDir(), "file-not-directory")
	if err := os.WriteFile(file, []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := shareBranch(context.Background(), repo, "spike/x", "", "reviewer", shareTarget{SSHDest: "scratch", Dir: file}); err == nil {
		t.Fatal("transfer to a file must fail")
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "preserve" {
		t.Fatalf("invalid destination changed: %q, %v", data, err)
	}
}

func TestShareBranchHandlerIntegration(t *testing.T) {
	s, p := projectWriteFixture(t)
	if err := s.projectStore.AddAgent(p.ID, "reviewer-instance"); err != nil {
		t.Fatal(err)
	}
	repo, base, head := shareRepo(t)
	workspace := t.TempDir()
	wrapper := filepath.Join(t.TempDir(), "codex-scratch")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec ssh -T -p 2222 -J jump scratch codex app-server\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(t.TempDir(), "config.json")
	data, err := json.Marshal(codexShareConfig{BinaryPath: wrapper, CWD: workspace})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, data, 0o600); err != nil {
		t.Fatal(err)
	}
	agent := adapter.DiscoveredAgent{Name: "reviewer", InstanceID: "reviewer-instance", Framework: adapter.FrameworkCodex, ConfigPath: cfg}
	s.mux = http.NewServeMux()
	s.registerRoutes()
	url := "/api/projects/" + p.ID + "/share-branch"
	if _, pattern := s.mux.Handler(httptest.NewRequest("POST", url, nil)); pattern != "POST /api/projects/{id}/share-branch" {
		t.Fatalf("missing registered route: %q", pattern)
	}
	calls := localRemote(t)
	for _, tc := range []struct {
		to    string
		alive bool
		code  int
	}{
		{"outsider", true, http.StatusBadRequest},
		{"reviewer", false, http.StatusBadRequest},
		{"reviewer", true, http.StatusOK},
		{"reviewer-instance", true, http.StatusOK},
	} {
		body, err := json.Marshal(map[string]string{"to": tc.to, "repo": repo, "branch": "spike/x", "base": base})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", url, bytes.NewReader(body))
		r.SetPathValue("id", p.ID)
		w := httptest.NewRecorder()
		s.shareBranchWithDiscovery(w, r, func(context.Context) discovery.Result {
			return discovery.Result{Agents: []discovery.AgentResult{{Agent: agent, Alive: tc.alive}}}
		})
		if w.Code != tc.code {
			t.Fatalf("%s alive=%v: %d %s", tc.to, tc.alive, w.Code, w.Body.String())
		}
		if tc.code == http.StatusOK {
			var got branchShare
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.To != agent.Name || got.Head != head || got.Base != base || got.SHA256 == "" {
				t.Fatalf("handler result: %+v", got)
			}
		}
	}
	// A valid SSH wrapper with a shell separator must fail before transfer,
	// rather than produce a successful local-path receipt and chat note.
	for _, bodyText := range []string{
		"#!/bin/sh\nset -eu; exec ssh scratch codex app-server\n",
		"#!/bin/sh\nexec ssh scratch codex app-server 2>/dev/null\n",
	} {
		if err := os.WriteFile(wrapper, []byte(bodyText), 0o755); err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(map[string]string{"to": "reviewer", "repo": repo, "branch": "spike/x"})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", url, bytes.NewReader(body))
		r.SetPathValue("id", p.ID)
		w := httptest.NewRecorder()
		s.shareBranchWithDiscovery(w, r, func(context.Context) discovery.Result {
			return discovery.Result{Agents: []discovery.AgentResult{{Agent: agent, Alive: true}}}
		})
		if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "unsupported shell separator") {
			t.Fatalf("separator wrapper: %d %s", w.Code, w.Body.String())
		}
	}
	msgs, err := s.chatStore.Messages(p.ID, 0)
	if err != nil || len(msgs) != 2 || len(*calls) != 2 {
		t.Fatalf("notes=%v, calls=%v, err=%v", msgs, *calls, err)
	}
	for _, m := range msgs {
		if !strings.Contains(m.Content, head[:12]) || !strings.Contains(m.Content, "verified there") {
			t.Fatalf("note lacks verified head evidence: %s", m.Content)
		}
	}
}

// ZeroClaw e9d0a4d N1 (a): host git that Eyrie itself runs on a repository
// an agent could have written must not run its hooks or fsmonitor. The
// control proves plain git does run the planted program.
func TestGitOutIgnoresPlantedRepositoryPrograms(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	cfg, err := os.OpenFile(filepath.Join(repo, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	cfg.WriteString("[core]\n\tfsmonitor = \"touch " + marker + "; false #\"\n")
	cfg.Close()
	if _, err := gitOut(context.Background(), repo, "status", "--porcelain"); err != nil {
		t.Fatalf("hardened status: %v", err)
	}
	if _, err := gitOut(context.Background(), repo, "rev-parse", "--show-toplevel"); err != nil {
		t.Fatalf("hardened rev-parse: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("gitOut ran the planted core.fsmonitor")
	}
	exec.Command("git", "-C", repo, "status", "--porcelain").Run()
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("control: plain git did not run the planted fsmonitor, so the test proves nothing")
	}
}

// A workspace marked unsafe after a failed exec quarantine is refused for
// branch sharing, inside it too, until the mark is cleared.
func TestShareBranchRefusesTaintedWorkspace(t *testing.T) {
	repo, _, _ := shareRepo(t)
	if _, err := gitsafe.MarkTainted(repo, "test"); err != nil {
		t.Fatal(err)
	}
	defer gitsafe.ClearTaint(repo)
	_, err := shareBranch(context.Background(), repo, "spike/x", "", "fable", shareTarget{Host: "this machine"})
	var te *gitsafe.TaintedError
	if !errors.As(err, &te) {
		t.Fatalf("tainted repo shared: %v", err)
	}
	if found, err := gitsafe.ClearTaint(repo); !found || err != nil {
		t.Fatalf("clear: %v %v", found, err)
	}
	if _, err := shareBranch(context.Background(), repo, "spike/x", "", "fable", shareTarget{Host: "this machine"}); err != nil {
		t.Fatalf("after clear: %v", err)
	}
}
