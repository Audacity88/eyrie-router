package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/projectstate"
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
		{"agent", "add", "operator"},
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
