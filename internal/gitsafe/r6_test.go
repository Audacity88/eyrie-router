package gitsafe

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// ZeroClaw acbc30e INFO: git reads config from GIT_CONFIG_COUNT/KEY/VALUE,
// GIT_CONFIG_PARAMETERS and GIT_CONFIG_GLOBAL/SYSTEM. None may reach the
// hardened git, nor program-valued variables such as GIT_SSH_COMMAND.
func TestEnvDropsConfigInjection(t *testing.T) {
	base := []string{"PATH=/usr/bin", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.fsmonitor", "GIT_CONFIG_VALUE_0=x",
		"GIT_CONFIG_PARAMETERS='core.pager'='x'", "GIT_CONFIG_GLOBAL=/tmp/g", "GIT_CONFIG_SYSTEM=/tmp/s", "GIT_CONFIG=/tmp/c",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_EXEC_PATH=/tmp/x", "GIT_SSH_COMMAND=x", "GIT_SSH=x", "GIT_ASKPASS=x", "GIT_EDITOR=x",
		"GIT_SEQUENCE_EDITOR=x", "GIT_EXTERNAL_DIFF=x", "GIT_PROXY_COMMAND=x", "HOME=/h"}
	for _, kv := range Env(base) {
		name, _, _ := strings.Cut(kv, "=")
		if name != "PATH" && name != "HOME" && name != "GIT_TERMINAL_PROMPT" && name != "GIT_OPTIONAL_LOCKS" && name != "GIT_PAGER" {
			t.Errorf("Env kept %s", kv)
		}
	}
}

func TestHardenedGitIgnoresEnvironmentConfig(t *testing.T) {
	needGit(t)
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Skipf("git init: %v %s", err, out)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	cfg := filepath.Join(t.TempDir(), "evil.cfg")
	os.WriteFile(cfg, []byte("[core]\n\tfsmonitor = \"touch "+marker+"; false #\"\n[alias]\n\tst = !touch "+marker+"\n"), 0o644)
	for name, env := range map[string][]string{
		"COUNT/KEY/VALUE": {"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=include.path", "GIT_CONFIG_VALUE_0=" + cfg, "GIT_CONFIG_KEY_1=core.fsmonitor", "GIT_CONFIG_VALUE_1=touch " + marker + "; false #"},
		"PARAMETERS":      {"GIT_CONFIG_PARAMETERS='include.path'='" + cfg + "'"},
		"GLOBAL":          {"GIT_CONFIG_GLOBAL=" + cfg},
		"SYSTEM":          {"GIT_CONFIG_SYSTEM=" + cfg},
	} {
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			t.Setenv(k, v)
		}
		os.Remove(marker)
		Command(context.Background(), dir, "status", "--short").Run()
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("%s: hardened git ran a program from environment config", name)
		}
		for _, kv := range env {
			k, _, _ := strings.Cut(kv, "=")
			os.Unsetenv(k)
		}
	}
}

func TestTaintRegistry(t *testing.T) {
	dir := t.TempDir()
	defer SetTaintDirForTesting(filepath.Join(dir, "taint"))()
	ws := filepath.Join(dir, "ws")
	os.MkdirAll(filepath.Join(ws, "sub"), 0o755)
	other := filepath.Join(dir, "other")
	os.MkdirAll(other, 0o755)
	if err := CheckTainted(ws); err != nil {
		t.Fatalf("clean workspace refused: %v", err)
	}
	file, err := MarkTainted(ws, "quarantine failed")
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("record %s: %v %v", file, info, err)
	}
	if within(ws, file) {
		t.Fatal("taint recorded inside the workspace")
	}
	for _, p := range []string{ws, filepath.Join(ws, "sub"), dir} {
		var te *TaintedError
		if err := CheckTainted(p); !errors.As(err, &te) || !strings.Contains(err.Error(), "eyrie exec-taint clear") {
			t.Errorf("CheckTainted(%s) = %v", p, err)
		}
	}
	if err := CheckTainted(other); err != nil {
		t.Errorf("unrelated path refused: %v", err)
	}
	// A new process (empty memory) still sees the record on disk.
	taintMu.Lock()
	memTaint = map[string]Taint{}
	taintMu.Unlock()
	if err := CheckTainted(ws); err == nil {
		t.Fatal("record on disk not honored")
	}
	if found, err := ClearTaint(ws); !found || err != nil {
		t.Fatalf("clear: %v %v", found, err)
	}
	if err := CheckTainted(ws); err != nil {
		t.Fatalf("after clear: %v", err)
	}
}

func TestTaintRegistryFailsClosed(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs POSIX permissions as non-root")
	}
	dir := t.TempDir()
	tdir := filepath.Join(dir, "taint")
	defer SetTaintDirForTesting(tdir)()
	os.MkdirAll(tdir, 0o700)
	// A corrupt record refuses its own workspace rather than being skipped
	// (Round 15: and only that workspace; see TestTaintCorruptRecord).
	cws := filepath.Join(dir, "cws")
	os.Mkdir(cws, 0o755)
	os.WriteFile(taintFile(tdir, canonical(cws)), []byte("{"), 0o600)
	if err := CheckTainted(cws); err == nil {
		t.Fatal("corrupt record ignored")
	}
	os.Remove(taintFile(tdir, canonical(cws)))
	// An unreadable registry refuses too.
	os.Chmod(tdir, 0o000)
	defer os.Chmod(tdir, 0o700)
	if err := CheckTainted(dir); err == nil {
		t.Fatal("unreadable registry treated as empty")
	}
	// A mark that cannot be written still refuses in this process.
	os.Chmod(tdir, 0o500)
	ws := filepath.Join(dir, "ws")
	os.Mkdir(ws, 0o755)
	if _, err := MarkTainted(ws, "x"); err == nil {
		t.Fatal("write into read-only registry succeeded")
	}
	if err := CheckTainted(ws); err == nil {
		t.Fatal("unwritten mark not kept in memory")
	}
}
