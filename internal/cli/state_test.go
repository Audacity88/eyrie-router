package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/approvals"
	"github.com/Audacity88/eyrie-router/internal/bridge"
	"github.com/Audacity88/eyrie-router/internal/projectstate"
	"github.com/spf13/cobra"
)

func runStateCommand(args ...string) (string, string, error) {
	cmd := newStateCommand()
	var out, warnings bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&warnings)
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), warnings.String(), err
}

func TestStateAgentLifecycle(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	out, warning, err := runStateCommand("agent", "add", "probe")
	if err != nil {
		t.Fatal(err)
	}
	key := strings.TrimSpace(out)
	if !strings.HasPrefix(key, "eys_") || strings.Count(out, key) != 1 || strings.Count(out, "\n") != 1 {
		t.Fatal("add must print only one key line")
	}
	if !strings.Contains(warning, "shown once") || strings.Contains(warning, key) || strings.Count(warning, "\n") != 1 {
		t.Fatal("expected one warning line without the key")
	}
	path, err := projectstate.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := projectstate.Open(path, projectstate.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if agent, err := store.Authenticate(ctx, key); err != nil || agent != "probe" {
		t.Fatalf("printed key did not authenticate as probe: %v", err)
	}
	hash := sha256.Sum256([]byte(key))
	for _, revoked := range []bool{false, true} {
		if revoked {
			if _, _, err := runStateCommand("agent", "revoke", "probe"); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Authenticate(ctx, key); !errors.Is(err, projectstate.ErrUnauthorized) {
				t.Fatalf("revoked key accepted: %v", err)
			}
		}
		listed, _, err := runStateCommand("agent", "list")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(listed, key) || strings.Contains(listed, hex.EncodeToString(hash[:])) {
			t.Fatal("list exposed credential material")
		}
		var agents []map[string]json.RawMessage
		if err := json.Unmarshal([]byte(listed), &agents); err != nil {
			t.Fatal(err)
		}
		wantFields := 2
		if revoked {
			wantFields = 3
		}
		if len(agents) != 1 || len(agents[0]) != wantFields || string(agents[0]["id"]) != `"probe"` || agents[0]["created_at"] == nil || (agents[0]["revoked_at"] != nil) != revoked {
			t.Fatal("list must contain ID, creation time, and revocation time only for revoked agents")
		}
		var metadata []projectstate.AgentInfo
		if err := json.Unmarshal([]byte(listed), &metadata); err != nil {
			t.Fatal(err)
		}
		if metadata[0].CreatedAt.IsZero() || metadata[0].RevokedAt.IsZero() == revoked {
			t.Fatal("incorrect lifecycle timestamps")
		}
	}
	if _, _, err := runStateCommand("agent", "add", "probe"); !errors.Is(err, projectstate.ErrExists) {
		t.Fatalf("revoked identity reused: %v", err)
	}
}

func TestStateProjectCreate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, _, err := runStateCommand("project", "create", "demo", "Demonstration project"); err != nil {
		t.Fatal(err)
	}
	path, err := projectstate.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := projectstate.Open(path, projectstate.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	record, err := store.Get(context.Background(), "demo")
	if err != nil || record.Project.Title != "Demonstration project" || record.Project.Version != 0 || len(record.Sections) != 0 {
		t.Fatalf("created project differs: %+v, %v", record, err)
	}
	for _, args := range [][]string{
		{"project", "create", "demo", "Duplicate"},
		{"project", "create", "../bad", "Bad"},
		{"project", "create", "missing-title"},
		{"agent", "add", "dan"},
		{"agent", "revoke", "unknown"},
		{"owners", "set", "demo", "probe"},
	} {
		if _, _, err := runStateCommand(args...); err == nil {
			t.Fatalf("accepted invalid command %q", args)
		}
	}
}

func TestStateCommandRegistered(t *testing.T) {
	cmd, args, err := rootCmd.Find([]string{"state", "agent", "list"})
	if err != nil || cmd.Name() != "list" || len(args) != 0 {
		t.Fatalf("state command not registered: %v", err)
	}
}

// Exercise production attachment with the same on-disk inbox the dashboard
// uses, rather than substituting a separate approval service for bridge writes.
func TestBridgeStateAttachmentUsesLocalApprovalInbox(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	path, err := projectstate.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := projectstate.Open(path, projectstate.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	key, err := store.RegisterAgent(ctx, "bridge-bot")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateProject(ctx, "attached", "Attached project", "dan"); err != nil {
		t.Fatal(err)
	}
	bs := bridge.NewServer(bridge.Config{}, nil, nil, nil)
	closeState := attachBridgeState(bs, bridge.Config{StateEnabled: true})
	defer closeState()
	call := func(path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/bridge/v1/state/projects/attached/"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		bs.Handler().ServeHTTP(w, r)
		return w
	}
	request := call("owners/request", `{"target":"state","owners":["bridge-bot"]}`)
	if request.Code != 202 {
		t.Fatalf("owner request status %d", request.Code)
	}
	var pending struct {
		ID string `json:"approval_id"`
	}
	if err := json.Unmarshal(request.Body.Bytes(), &pending); err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	inbox, err := approvals.Open(filepath.Join(home, ".eyrie", "approvals", "approvals.db"), approvals.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer inbox.Close()
	req, err := inbox.Get(ctx, pending.ID)
	if err != nil || req.State != approvals.Requested || req.Actor != "bridge-bot" || req.Project != "attached" {
		t.Fatalf("request not in local inbox: %v", err)
	}
	if _, err := inbox.Decide(ctx, pending.ID, true, "dan", approvals.ViaLocalUI); err != nil {
		t.Fatal(err)
	}
	applied := call("owners/apply", fmt.Sprintf(`{"approval_id":%q,"target":"state","owners":["bridge-bot"]}`, pending.ID))
	if applied.Code != 200 {
		t.Fatalf("owner apply status %d", applied.Code)
	}
	rec, err := store.Get(ctx, "attached")
	if err != nil || rec.Project.Version != 1 || len(rec.Sections) != 1 || rec.Sections[0].Name != "owners" || !strings.Contains(rec.Sections[0].Body, "bridge-bot") {
		t.Fatalf("approved ownership not written: %v", err)
	}
}

func TestBridgeStateAttachmentDisabledOrOpenFailure(t *testing.T) {
	for _, mode := range []string{"disabled", "state-failure", "approval-failure"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			switch mode {
			case "state-failure":
				if err := os.MkdirAll(filepath.Join(home, ".eyrie", "state", "state.db"), 0700); err != nil {
					t.Fatal(err)
				}
			case "approval-failure":
				if err := os.MkdirAll(filepath.Join(home, ".eyrie", "approvals", "approvals.db"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(previous)
			bs := bridge.NewServer(bridge.Config{BridgeTokenSHA256: bridge.HashToken("eyb_local_test")}, nil, nil, nil)
			closeState := attachBridgeState(bs, bridge.Config{StateEnabled: mode != "disabled"})
			defer closeState()
			r := httptest.NewRequest("GET", "/bridge/v1/state/projects", nil)
			r.Header.Set("Authorization", "Bearer eys_invalid")
			w := httptest.NewRecorder()
			bs.Handler().ServeHTTP(w, r)
			if w.Code != 401 && w.Code != 404 {
				t.Fatalf("disabled state status %d", w.Code)
			}
			r = httptest.NewRequest("GET", "/bridge/v1/fs/roots", nil)
			r.Header.Set("Authorization", "Bearer eyb_local_test")
			w = httptest.NewRecorder()
			bs.Handler().ServeHTTP(w, r)
			if w.Code != 404 {
				t.Fatalf("chief route stopped working: %d", w.Code)
			}
			if mode == "disabled" {
				if _, err := os.Stat(filepath.Join(home, ".eyrie")); !os.IsNotExist(err) {
					t.Fatal("disabled attachment created local state")
				}
				if logs.Len() != 0 {
					t.Fatal("disabled attachment should be silent")
				}
			} else {
				if !strings.Contains(logs.String(), "bridge state disabled") || strings.Contains(logs.String(), home) {
					t.Fatal("failure diagnostic missing or contains raw path")
				}
			}
		})
	}
}

func TestBridgeCheckReportsStateEnabled(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			path := filepath.Join(t.TempDir(), "bridge.toml")
			t.Setenv("EYRIE_BRIDGE_CONFIG", path)
			data := fmt.Sprintf("bridge_token_sha256 = %q\nstate_enabled = %v\n", bridge.HashToken("eyb_test_config"), enabled)
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := &cobra.Command{}
			var out bytes.Buffer
			cmd.SetOut(&out)
			if err := bridgeCheckCmd.RunE(cmd, nil); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), fmt.Sprintf("state enabled: %v", enabled)) {
				t.Fatal("bridge check omitted state setting")
			}
		})
	}
}

// Exercise the production startup attachment and local CLI against stores
// that Open must refuse, including loss with the creation marker still present.
func TestStateConsumersRefuseDamagedStore(t *testing.T) {
	for _, damage := range []string{"schema", "contents", "lost"} {
		t.Run(damage, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			path, err := projectstate.DefaultPath()
			if err != nil {
				t.Fatal(err)
			}
			store, err := projectstate.Open(path, projectstate.Options{})
			if err != nil {
				t.Fatal(err)
			}
			key, err := store.RegisterAgent(context.Background(), "startup-bot")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.CreateProject(context.Background(), "startup-project", "Private startup title", "dan"); err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			wantErr := projectstate.ErrCorrupt
			if damage == "lost" {
				wantErr = projectstate.ErrStoreLost
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else {
				u := url.URL{Scheme: "file", Path: path, OmitHost: true}
				db, err := sql.Open("sqlite", u.String())
				if err != nil {
					t.Fatal(err)
				}
				query := "DROP TRIGGER changes_no_delete"
				if damage == "contents" {
					query = "UPDATE projects SET version = 99"
				}
				_, execErr := db.Exec(query)
				closeErr := db.Close()
				if execErr != nil || closeErr != nil {
					t.Fatalf("cannot prepare damaged store: %v, %v", execErr, closeErr)
				}
			}
			snapshot := func() map[string]string {
				t.Helper()
				files := make(map[string]string)
				for _, suffix := range []string{"", "-wal", "-shm", "-journal", ".created"} {
					data, err := os.ReadFile(path + suffix)
					if os.IsNotExist(err) {
						continue
					}
					if err != nil {
						t.Fatal(err)
					}
					info, err := os.Stat(path + suffix)
					if err != nil {
						t.Fatal(err)
					}
					files[suffix] = fmt.Sprintf("%v:%x", info.Mode(), sha256.Sum256(data))
				}
				return files
			}
			before := snapshot()
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(previous)
			const chiefToken = "eyb_startup_test"
			bs := bridge.NewServer(bridge.Config{BridgeTokenSHA256: bridge.HashToken(chiefToken)}, nil, nil, nil)
			closeState := attachBridgeState(bs, bridge.Config{StateEnabled: true})
			defer closeState()
			for _, token := range []string{"", key, chiefToken} {
				r := httptest.NewRequest("GET", "/bridge/v1/state/projects", nil)
				if token != "" {
					r.Header.Set("Authorization", "Bearer "+token)
				}
				w := httptest.NewRecorder()
				bs.Handler().ServeHTTP(w, r)
				if w.Code != 401 && w.Code != 404 {
					t.Fatalf("damaged store enabled state routes: status %d", w.Code)
				}
			}
			r := httptest.NewRequest("GET", "/bridge/v1/fs/roots", nil)
			r.Header.Set("Authorization", "Bearer "+chiefToken)
			w := httptest.NewRecorder()
			bs.Handler().ServeHTTP(w, r)
			if w.Code != 404 { // Authenticated chief reaches the unattached FS route.
				t.Fatalf("chief route stopped working: status %d", w.Code)
			}
			if !strings.Contains(logs.String(), "bridge state disabled") || !strings.Contains(logs.String(), "state store open failed") {
				t.Fatal("startup refusal diagnostic missing")
			}
			for _, private := range []string{home, key, "startup-project", "Private startup title"} {
				if strings.Contains(logs.String(), private) {
					t.Fatal("startup diagnostic exposed private store data")
				}
			}
			for _, args := range [][]string{{"agent", "add", "new-bot"}, {"agent", "list"}, {"agent", "revoke", "startup-bot"}, {"project", "create", "new-project", "New project"}} {
				out, warning, err := runStateCommand(args...)
				if !errors.Is(err, wantErr) || out != "" || warning != "" {
					t.Fatal("CLI did not refuse damaged store without output")
				}
			}
			after := snapshot()
			if len(after) != len(before) {
				t.Fatal("store refusal created or removed database files")
			}
			for suffix, fingerprint := range before {
				if after[suffix] != fingerprint {
					t.Fatal("store refusal changed database contents or permissions")
				}
			}
			if _, err := os.Stat(filepath.Join(home, ".eyrie", "approvals")); !os.IsNotExist(err) {
				t.Fatal("state refusal opened approvals store")
			}
		})
	}
}

func TestStateAgentErrorMessages(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, _, err := runStateCommand("agent", "add", "existing-bot"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args    []string
		message string
		cause   error
	}{
		{[]string{"agent", "add", "existing-bot"}, "state: agent already exists", projectstate.ErrAgentExists},
		{[]string{"agent", "revoke", "missing-bot"}, "state: agent not found", projectstate.ErrNotFound},
	} {
		out, warning, err := runStateCommand(tc.args...)
		if !errors.Is(err, tc.cause) || err.Error() != tc.message || out != "" || warning != "" {
			t.Fatalf("%v: output %q, warning %q, error %v", tc.args, out, warning, err)
		}
	}
}
