package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/google/uuid"
)

const stampedBody = `schema_version = 3
default_provider = "openrouter"
default_model = "claude-sonnet-4"
[autonomy]
level = "full"
[http_request]
enabled = true
allowed_domains = ["localhost"]
allow_private_hosts = ["localhost", "fixture-host"]
[gateway]
paired_tokens = ["fixture-pairing-marker"]
`
const migratedBody = `schema_version = 3
[acp]
default_agent = "default"
[agents.default]
model_provider = "openrouter.default"
risk_profile = "custom"
[providers.models.openrouter.default]
model = "anthropic/claude-sonnet-4"
[risk_profiles.custom]
level = "supervised"
[http_request]
enabled = true
allowed_private_hosts = ["localhost"]
`

type fixtureKeys map[string]string

func (k fixtureKeys) Get(p string) string { return k[p] }

// The fake owns migration and encrypted persistence. Eyrie never writes the
// generated plaintext marker to disk, argv, reports, or error messages.
type fixtureZeroClaw struct {
	t           *testing.T
	binary      string
	version     string
	calls       []string
	keys        map[string]string
	fail        string
	marker      string
	migrateNoop bool
	patchNoop   bool
	moveLink    func()
}

func installFixtureZeroClaw(t *testing.T) *fixtureZeroClaw {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex-fixture"))
	binary := filepath.Join(home, "fixture-binary")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 99\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.ZeroClawBinaryEnv, binary)
	resolved, err := filepath.EvalSymlinks(binary)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixtureZeroClaw{t: t, binary: resolved, version: "zeroclaw 0.8.5 (fixture build)", keys: map[string]string{}, marker: uuid.NewString()}
	oldExec, oldProcesses := zeroClawExec, zeroClawProcesses
	t.Cleanup(func() { zeroClawExec = oldExec; zeroClawProcesses = oldProcesses })
	zeroClawExec = f.exec
	zeroClawProcesses = func(context.Context) (string, error) { return "", nil }
	return f
}

func (f *fixtureZeroClaw) exec(_ context.Context, binary, dir string, stdin []byte, args ...string) (string, error) {
	if binary != f.binary {
		f.t.Fatal("operation switched ZeroClaw binaries")
	}
	call := strings.Join(args, " ")
	if strings.Contains(call, f.marker) {
		f.t.Fatal("plaintext marker in argv")
	}
	f.calls = append(f.calls, call)
	if call == f.fail {
		return f.marker, errors.New(f.marker)
	}
	path := filepath.Join(dir, "config.toml")
	switch call {
	case "--version":
		if f.moveLink != nil {
			f.moveLink()
			f.moveLink = nil
		}
		return f.version, nil
	case "config migrate":
		cfg, err := readTOMLMap(path)
		if err != nil {
			return "", err
		}
		if f.migrateNoop || tomlInt(cfg, "schema_version") >= 3 {
			return "already migrated", nil
		}
		provider := tomlString(cfg, "default_provider")
		model := tomlString(cfg, "default_model")
		delete(cfg, "default_provider")
		delete(cfg, "default_model")
		delete(cfg, "autonomy")
		cfg["schema_version"] = int64(3)
		cfg["agents"] = map[string]any{"default": map[string]any{"model_provider": provider + ".default"}}
		cfg["providers"] = map[string]any{"models": map[string]any{provider: map[string]any{"default": map[string]any{"model": model}}}}
		if err := config.WriteTOMLAtomic(path, cfg); err != nil {
			return "", err
		}
		if _, err := os.Stat(filepath.Join(dir, "workspace")); err == nil {
			if err := os.MkdirAll(filepath.Join(dir, "agents", "default"), 0o700); err != nil {
				return "", err
			}
			if err := os.Rename(filepath.Join(dir, "workspace"), filepath.Join(dir, "agents", "default", "workspace")); err != nil {
				return "", err
			}
		}
		return "migrated", nil
	case "config patch -":
		var ops []map[string]string
		if err := json.Unmarshal(stdin, &ops); err != nil {
			return "", err
		}
		if len(ops) != 1 || ops[0]["op"] != "add" || ops[0]["path"] != "/providers/models/openrouter/default/api_key" || ops[0]["value"] != f.marker {
			f.t.Fatal("unexpected stdin patch")
		}
		if f.patchNoop {
			return "no change", nil
		}
		cfg, err := readTOMLMap(path)
		if err != nil {
			return "", err
		}
		prof := tomlTable(tomlTable(tomlTable(tomlTable(cfg, "providers"), "models"), "openrouter"), "default")
		prof["api_key"] = "enc2:fixture-ciphertext"
		if err := config.WriteTOMLAtomic(path, cfg); err != nil {
			return "", err
		}
		f.keys[dir] = f.marker
		return f.marker, nil // even successful output must not reach the report
	case "config get providers.models.openrouter.default.api_key":
		status := " is not set"
		if f.keys[dir] != "" {
			status = " is set"
		}
		return "providers.models.openrouter.default.api_key" + status + " (encrypted secret)", nil
	}
	return "", fmt.Errorf("unexpected fixture command")
}

func repairFixture(t *testing.T, body string) (*Store, *Instance) {
	t.Helper()
	store := &Store{dir: filepath.Join(t.TempDir(), "instances")}
	dir := store.Dir("fixture")
	ws := filepath.Join(dir, "workspace")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "IDENTITY.md"), []byte("fixture identity"), 0o600); err != nil {
		t.Fatal(err)
	}
	inst := &Instance{ID: "fixture", Name: "fixture-instance", Framework: adapter.FrameworkZeroClaw, Status: StatusStopped, ConfigPath: filepath.Join(dir, "config.toml"), WorkspacePath: ws}
	if err := os.WriteFile(inst.ConfigPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(*inst); err != nil {
		t.Fatal(err)
	}
	return store, inst
}
func fileBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func markerAbsent(t *testing.T, marker string, rep *RepairReport, err error) {
	t.Helper()
	if strings.Contains(fmt.Sprint(rep, err), marker) {
		t.Fatal("plaintext marker escaped into report or error")
	}
}

func TestRepairStampedBodyAndIdempotence(t *testing.T) {
	f := installFixtureZeroClaw(t)
	store, inst := repairFixture(t, stampedBody)
	before := fileBytes(t, inst.ConfigPath)
	rep, err := RepairZeroClaw(context.Background(), store, inst, RepairOptions{Keys: fixtureKeys{"openrouter": f.marker}, Now: time.Unix(1, 0)})
	markerAbsent(t, f.marker, rep, err)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Backups) != 2 {
		t.Fatal("missing backups")
	}
	if !reflect.DeepEqual(fileBytes(t, rep.Backups[0]), before) {
		t.Fatal("backup does not preserve original config")
	}
	for _, p := range rep.Backups {
		st, err := os.Stat(p)
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatal("backup permissions")
		}
	}
	cfg, err := readTOMLMap(inst.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if !isZeroClawV3(cfg) || zeroClawAgentFor(cfg) != "default" {
		t.Fatal("migration did not produce a selectable V3 agent")
	}
	prof := tomlTable(tomlTable(tomlTable(tomlTable(cfg, "providers"), "models"), "openrouter"), "default")
	if prof["model"] != "anthropic/claude-sonnet-4" || prof["api_key"] != "enc2:fixture-ciphertext" {
		t.Fatal("provider configuration not migrated and encrypted")
	}
	hr := tomlTable(cfg, "http_request")
	if !reflect.DeepEqual(hr["allowed_private_hosts"], []any{"localhost", "fixture-host"}) || hr["allow_private_hosts"] != nil {
		t.Fatal("HTTP host list was not repaired")
	}
	if pairedTokenCount(cfg) != 1 {
		t.Fatal("gateway pairing lost")
	}
	ws := filepath.Join(filepath.Dir(inst.ConfigPath), "agents", "default", "workspace")
	saved, err := store.Get(inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	if inst.WorkspacePath != ws || saved.WorkspacePath != ws {
		t.Fatal("workspace metadata not updated")
	}
	if string(fileBytes(t, filepath.Join(ws, "IDENTITY.md"))) != "fixture identity" {
		t.Fatal("identity lost")
	}
	after := fileBytes(t, inst.ConfigPath)
	rep, err = RepairZeroClaw(context.Background(), store, inst, RepairOptions{Keys: fixtureKeys{}, Now: time.Unix(2, 0)})
	markerAbsent(t, f.marker, rep, err)
	if err != nil || len(rep.Changes) != 0 || !reflect.DeepEqual(fileBytes(t, inst.ConfigPath), after) {
		t.Fatal("second repair was not idempotent")
	}
	if strings.Contains(string(after), f.marker) {
		t.Fatal("plaintext marker persisted")
	}
	// The same backup timestamp cannot overwrite recovery evidence.
	_, err = RepairZeroClaw(context.Background(), store, inst, RepairOptions{Keys: fixtureKeys{}, Now: time.Unix(1, 0)})
	if err == nil || !reflect.DeepEqual(fileBytes(t, rep.Backups[0]), after) {
		t.Fatal("backup collision not rejected")
	}
}

func TestRepairAlreadyMigratedAndRewrite(t *testing.T) {
	f := installFixtureZeroClaw(t)
	store, inst := repairFixture(t, migratedBody)
	f.keys[filepath.Dir(inst.ConfigPath)] = f.marker
	before := fileBytes(t, inst.ConfigPath)
	rep, err := RepairZeroClaw(context.Background(), store, inst, RepairOptions{Keys: fixtureKeys{}})
	markerAbsent(t, f.marker, rep, err)
	if err != nil || len(rep.Changes) != 0 || !reflect.DeepEqual(before, fileBytes(t, inst.ConfigPath)) {
		t.Fatal("already migrated instance changed")
	}
	if strings.Contains(strings.Join(f.calls, "\n"), "config migrate") || strings.Contains(strings.Join(f.calls, "\n"), "config patch") {
		t.Fatal("kept key was rewritten")
	}
	rep, err = RepairZeroClaw(context.Background(), store, inst, RepairOptions{Keys: fixtureKeys{"openrouter": f.marker}, RewriteKey: true})
	markerAbsent(t, f.marker, rep, err)
	if err != nil || len(rep.Changes) != 1 {
		t.Fatal("explicit key rewrite failed")
	}
}

func TestRepairMissingAuthAndBinaryFailures(t *testing.T) {
	for _, failure := range []string{"missing-auth", "wrong-version", "old-version", "config migrate", "config patch -", "config get providers.models.openrouter.default.api_key", "no-migration", "no-patch"} {
		t.Run(failure, func(t *testing.T) {
			f := installFixtureZeroClaw(t)
			store, inst := repairFixture(t, stampedBody)
			keys := fixtureKeys{"openrouter": f.marker}
			switch failure {
			case "missing-auth":
				keys = fixtureKeys{}
			case "wrong-version":
				f.version = "other-tool 0.8.5 " + f.marker
			case "old-version":
				f.version = "zeroclaw 0.7.0"
			case "no-migration":
				f.migrateNoop = true
			case "no-patch":
				f.patchNoop = true
			default:
				f.fail = failure
			}
			before := fileBytes(t, inst.ConfigPath)
			rep, err := RepairZeroClaw(context.Background(), store, inst, RepairOptions{Keys: keys})
			markerAbsent(t, f.marker, rep, err)
			if err == nil {
				t.Fatal("failure accepted")
			}
			if failure == "wrong-version" || failure == "old-version" {
				if len(rep.Backups) != 0 || !reflect.DeepEqual(before, fileBytes(t, inst.ConfigPath)) {
					t.Fatal("wrong binary changed files")
				}
			} else if len(rep.Backups) != 2 {
				t.Fatal("partial repair lost recovery backups")
			}
			if strings.Contains(string(fileBytes(t, inst.ConfigPath)), f.marker) {
				t.Fatal("plaintext persisted on failure")
			}
			if failure == "missing-auth" {
				saved, err := store.Get(inst.ID)
				if err != nil || !strings.Contains(saved.WorkspacePath, "agents/default/workspace") {
					t.Fatal("partial repair left stale workspace")
				}
			}
		})
	}
}

func TestRepairRefusesRunningOrUnknownDaemon(t *testing.T) {
	for _, kind := range []string{"status", "starting", "pid", "process", "inspection-failed"} {
		t.Run(kind, func(t *testing.T) {
			f := installFixtureZeroClaw(t)
			store, inst := repairFixture(t, stampedBody)
			switch kind {
			case "status":
				inst.Status = StatusRunning
			case "starting":
				inst.Status = StatusStarting
			case "pid":
				inst.PID = 123
			case "process":
				zeroClawProcesses = func(context.Context) (string, error) {
					return "/different/build daemon --config-dir='" + filepath.Dir(inst.ConfigPath) + "' --port 123", nil
				}
			case "inspection-failed":
				zeroClawProcesses = func(context.Context) (string, error) { return "", errors.New("fixture denial") }
			}
			if err := store.Save(*inst); err != nil {
				t.Fatal(err)
			}
			stale := *inst
			stale.Status = StatusStopped
			stale.PID = 0
			before := fileBytes(t, inst.ConfigPath)
			rep, err := RepairZeroClaw(context.Background(), store, &stale, RepairOptions{Keys: fixtureKeys{}})
			if err == nil || len(rep.Backups) != 0 || len(f.calls) != 0 || !reflect.DeepEqual(before, fileBytes(t, inst.ConfigPath)) {
				t.Fatal("unsafe repair proceeded")
			}
		})
	}
}

func TestRepairPinsBinaryAcrossSymlinkChange(t *testing.T) {
	f := installFixtureZeroClaw(t)
	store, inst := repairFixture(t, migratedBody)
	link := filepath.Join(t.TempDir(), "current")
	if err := os.Symlink(f.binary, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.ZeroClawBinaryEnv, link)
	f.moveLink = func() {
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/nonexistent-fixture-binary", link); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := RepairZeroClaw(context.Background(), store, inst, RepairOptions{Keys: fixtureKeys{"openrouter": f.marker}})
	markerAbsent(t, f.marker, rep, err)
	if err != nil || rep.Binary != f.binary {
		t.Fatal("operation did not pin the executable")
	}
}

func TestProvisionZeroClawDeliversEncryptedKey(t *testing.T) {
	f := installFixtureZeroClaw(t)
	store := &Store{dir: filepath.Join(t.TempDir(), "instances")}
	inst := &Instance{ID: "fixture", Name: "fixture-captain", Framework: adapter.FrameworkZeroClaw, Port: 43000, ConfigPath: filepath.Join(store.Dir("fixture"), "config.toml"), WorkspacePath: filepath.Join(store.Dir("fixture"), "workspace")}
	if err := os.MkdirAll(inst.WorkspacePath, 0o700); err != nil {
		t.Fatal(err)
	}
	p := NewProvisioner(store).WithKeys(fixtureKeys{"openrouter": f.marker})
	if err := p.generateZeroClawConfig(inst, "openrouter", "claude-sonnet-4"); err != nil {
		t.Fatal(err)
	}
	if err := p.prepareZeroClawInstance(inst); err != nil {
		t.Fatal(err)
	}
	cfg, err := readTOMLMap(inst.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if !isZeroClawV3(cfg) || f.keys[filepath.Dir(inst.ConfigPath)] != f.marker {
		t.Fatal("new instance not migrated and keyed")
	}
	hr := tomlTable(cfg, "http_request")
	if hr["allow_private_hosts"] != nil || !reflect.DeepEqual(hr["allowed_private_hosts"], []any{"localhost"}) || hr["enabled"] != true {
		t.Fatal("HTTP template is malformed")
	}
	if !strings.Contains(inst.WorkspacePath, "agents/default/workspace") {
		t.Fatal("new workspace not followed")
	}
	if strings.Contains(string(fileBytes(t, inst.ConfigPath)), f.marker) {
		t.Fatal("plaintext persisted")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(inst.ConfigPath), ".secret_key")); !os.IsNotExist(err) {
		t.Fatal("Eyrie copied a parent secret key")
	}
}

func TestProvisionZeroClawFailureLeavesNoInstance(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip("full provisioning requires a localhost socket: " + err.Error())
	}
	listener.Close()

	for _, kind := range []string{"missing-auth", "wrong-binary", "migration"} {
		t.Run(kind, func(t *testing.T) {
			f := installFixtureZeroClaw(t)
			store := &Store{dir: filepath.Join(t.TempDir(), "instances")}
			keys := fixtureKeys{"openrouter": f.marker}
			if kind == "missing-auth" {
				keys = fixtureKeys{}
			} else if kind == "wrong-binary" {
				f.version = "other-tool 1.0.0"
			} else {
				f.fail = "config migrate"
			}
			_, err := NewProvisioner(store).WithKeys(keys).Provision(CreateRequest{Name: "fixture-captain", Framework: adapter.FrameworkZeroClaw}, nil)
			markerAbsent(t, f.marker, nil, err)
			if err == nil {
				t.Fatal("failed preparation succeeded")
			}
			entries, err := os.ReadDir(store.dir)
			if err != nil || len(entries) != 0 {
				t.Fatal("failed provisioning left an instance")
			}
		})
	}
}

func TestFixHTTPRequestPrivateHosts(t *testing.T) {
	cases := []struct {
		in        map[string]any
		want      []any
		boolValue any
	}{
		{map[string]any{"allow_private_hosts": []any{"localhost", "fixture-host"}}, []any{"localhost", "fixture-host"}, nil},
		{map[string]any{"allow_private_hosts": []any{"fixture-host"}, "allowed_private_hosts": []any{"a", "a"}}, []any{"a", "fixture-host", "localhost"}, nil},
		{map[string]any{"allow_private_hosts": false}, []any{"localhost"}, false},
	}
	for _, tc := range cases {
		cfg := map[string]any{"http_request": tc.in}
		if fixHTTPRequestPrivateHosts(cfg) == "" {
			t.Fatal("no change")
		}
		if !reflect.DeepEqual(tc.in["allowed_private_hosts"], tc.want) || tc.in["allow_private_hosts"] != tc.boolValue {
			t.Fatal("incorrect HTTP repair")
		}
		if fixHTTPRequestPrivateHosts(cfg) != "" {
			t.Fatal("HTTP repair not idempotent")
		}
	}
}

func TestBulkMigrationUsesGuardedRepair(t *testing.T) {
	f := installFixtureZeroClaw(t)
	store, inst := repairFixture(t, migratedBody)
	inst.Status = StatusRunning
	if err := store.Save(*inst); err != nil {
		t.Fatal(err)
	}
	before := fileBytes(t, inst.ConfigPath)
	result := migrateInstance(store, *inst)
	if result.Error == "" || len(f.calls) != 0 || !reflect.DeepEqual(before, fileBytes(t, inst.ConfigPath)) {
		t.Fatal("bulk migration bypassed daemon refusal")
	}
	inst.Status = StatusStopped
	if err := store.Save(*inst); err != nil {
		t.Fatal(err)
	}
	f.keys[filepath.Dir(inst.ConfigPath)] = f.marker
	result = migrateInstance(store, *inst)
	if result.Error != "" || !result.Skipped {
		t.Fatal("bulk migration did not reuse idempotent repair")
	}
	backups, err := filepath.Glob(inst.ConfigPath + ".bak.*")
	if err != nil || len(backups) != 1 {
		t.Fatal("bulk migration did not back up config")
	}
	if strings.Contains(fmt.Sprint(result), f.marker) {
		t.Fatal("bulk report contains plaintext marker")
	}
}
