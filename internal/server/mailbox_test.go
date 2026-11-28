package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/gitsafe"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/mailbox"
)

// The adapter launches this test executable instead of a native Codex session.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "app-server" && os.Getenv("EYRIE_MAILBOX_IDENTITY_FIXTURE") != "" {
		serveMailboxIdentityFixture()
		os.Exit(0)
	}
	// Keep exec taint records of tests out of the real ~/.eyrie.
	dir, err := os.MkdirTemp("", "eyrie-taint-test-")
	if err != nil {
		panic(err)
	}
	restore := gitsafe.SetTaintDirForTesting(dir)
	code := m.Run()
	restore()
	os.RemoveAll(dir)
	os.Exit(code)
}

func serveMailboxIdentityFixture() {
	path := os.Getenv("EYRIE_MAILBOX_IDENTITY_FIXTURE")
	log, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer log.Close()
	scanner := bufio.NewScanner(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(scanner.Bytes(), &req) != nil || len(req.ID) == 0 {
			continue
		}
		_, _ = log.WriteString(req.Method + "\n")
		result := map[string]any{}
		switch req.Method {
		case "thread/resume":
			result["thread"] = map[string]any{"id": "saved-thread"}
		case "turn/start":
			result["turn"] = map[string]any{"id": "fixture-turn"}
		}
		_ = enc.Encode(map[string]any{"id": req.ID, "result": result})
		if req.Method == "turn/start" {
			for {
				if _, err := os.Stat(path + ".complete"); err == nil {
					break
				}
				time.Sleep(time.Millisecond)
			}
			_ = enc.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{
				"turn": map[string]any{"id": "fixture-turn", "status": "completed"}}})
		}
	}
}

func TestMailboxIdentitySharesExecutionWithDiscoveredStatus(t *testing.T) {
	for _, matching := range []bool{false, true} {
		name := "distinct-name-id"
		if matching {
			name = "matching-name-id"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			callsPath := filepath.Join(dir, "calls")
			t.Setenv("EYRIE_MAILBOX_IDENTITY_FIXTURE", callsPath)
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			is, err := instance.NewStore()
			if err != nil {
				t.Fatal(err)
			}
			inst := instance.Instance{ID: name + "-id", Name: "recipient", DisplayName: "Approved alias",
				Framework: adapter.FrameworkCodex, Status: instance.StatusRunning, WorkspacePath: dir,
				ConfigPath: filepath.Join(dir, "config.json")}
			if matching {
				inst.Name = inst.ID
			}
			cfg, _ := json.Marshal(map[string]any{"binary_path": self, "cwd": dir,
				"codex_home": filepath.Join(dir, "runtime"), "threads": map[string]string{"mailbox": "saved-thread"}})
			if err := os.WriteFile(inst.ConfigPath, cfg, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := is.Save(inst); err != nil {
				t.Fatal(err)
			}
			other := inst
			other.ID, other.Name = name+"-other-id", "other-recipient"
			other.ConfigPath = filepath.Join(dir, "other-config.json")
			if err := os.WriteFile(other.ConfigPath, cfg, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := is.Save(other); err != nil {
				t.Fatal(err)
			}
			ms, err := mailbox.Open(filepath.Join(dir, "mailbox.db"), mailbox.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer ms.Close()
			s := &Server{instanceStore: is, mailboxStore: ms}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, _, err := ms.Enqueue(ctx, "request", inst.Name, "sender-label", "fixture prompt"); err != nil {
				t.Fatal(err)
			}
			msg, err := ms.ClaimDelivery(ctx, inst.Name, "fixture-worker", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			a, err := s.MailboxTarget(ctx, inst.Name)
			if err != nil {
				t.Fatal(err)
			}
			if got := a.(*adapter.CodexAdapter); got.ID() != inst.ID || got.Name() != inst.Name {
				t.Fatalf("mailbox identity: id=%q name=%q", got.ID(), got.Name())
			}
			if _, err := s.MailboxTarget(ctx, inst.DisplayName); err == nil {
				t.Fatal("display label resolved as a mailbox target")
			}
			ch, err := a.StreamMailboxAttempt(ctx, msg.Body, "mailbox", msg.LeaseToken)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ms.RecordDelivery(ctx, msg.ID, msg.LeaseToken, "delivered"); err != nil {
				t.Fatal(err)
			}
			checkStatus := func(state string) {
				t.Helper()
				r := httptest.NewRequest("GET", "/api/agents/status", nil).WithContext(ctx)
				r.RemoteAddr = "127.0.0.1:1234"
				w := httptest.NewRecorder()
				s.handleAgentsStatus(w, r)
				var views []agentStatusView
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &views) != nil || len(views) != 2 {
					t.Fatalf("status response: %d %s", w.Code, w.Body.String())
				}
				for _, v := range views {
					if v.DisplayName != inst.DisplayName {
						t.Fatalf("display label lost: %+v", v)
					}
					if v.RuntimeInstanceID == inst.ID {
						if v.Name != inst.Name || v.State != state || v.Busy != (state == "running") ||
							v.AttemptID != msg.LeaseToken || v.SessionID != "mailbox" || v.LastProgress == nil ||
							v.Mailbox == nil || v.Mailbox.AttemptID != msg.LeaseToken {
							t.Fatalf("execution evidence lost: %+v", v)
						}
					} else if v.RuntimeInstanceID != other.ID || v.Name != other.Name || v.AttemptID != "" || v.Mailbox != nil || v.Busy {
						t.Fatalf("duplicate label borrowed evidence: %+v", v)
					}
				}
			}
			checkStatus("running")
			if err := os.WriteFile(callsPath+".complete", nil, 0o600); err != nil {
				t.Fatal(err)
			}
			terminal := ""
			for event := range ch {
				terminal = event.Type
			}
			if terminal != "done" {
				t.Fatalf("mailbox terminal event: %q", terminal)
			}
			discovered := discovery.NewAgent(adapter.DiscoveredAgent{InstanceID: inst.ID, Name: inst.Name,
				Framework: inst.Framework, ConfigPath: inst.ConfigPath}).(*adapter.CodexAdapter)
			if outcome, err := discovered.MailboxAttemptStatus(ctx, msg.LeaseToken); err != nil || outcome != "handled" {
				t.Fatalf("discovered mailbox outcome: %q %v", outcome, err)
			}
			if _, err := ms.RecordDelivery(ctx, msg.ID, msg.LeaseToken, "handled"); err != nil {
				t.Fatal(err)
			}
			checkStatus("idle")
			calls, err := os.ReadFile(callsPath)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(string(calls), "turn/start\n") != 1 || strings.Count(string(calls), "thread/resume\n") != 1 ||
				strings.Contains(string(calls), "thread/start") {
				t.Fatalf("expected one attempt on the saved session: %s", calls)
			}
		})
	}
}

func TestMailboxTargetHoldsStoppedMissingAndInvalidConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	inst := instance.Instance{Name: "recipient", DisplayName: "Display alias", Framework: adapter.FrameworkCodex,
		Status: instance.StatusStopped, ConfigPath: path}
	for _, state := range []instance.InstanceStatus{instance.StatusStopped, instance.StatusError, instance.StatusCreated} {
		inst.Status = state
		if a, err := mailboxInstanceTarget([]instance.Instance{inst}, inst.Name); a != nil || err == nil {
			t.Fatalf("%s instance dispatched: %v %v", state, a, err)
		}
	}
	inst.Status = instance.StatusRunning
	for _, name := range []string{"missing", inst.DisplayName} {
		if a, err := mailboxInstanceTarget([]instance.Instance{inst}, name); a != nil || err == nil {
			t.Fatalf("non-exact target %q resolved: %v %v", name, a, err)
		}
	}
	for _, state := range []instance.InstanceStatus{instance.StatusRunning, instance.StatusStarting} {
		inst.Status = state
		if a, err := mailboxInstanceTarget([]instance.Instance{inst}, inst.Name); a == nil || err != nil {
			t.Fatalf("configured %s target unavailable: %v", state, err)
		}
	}
	inst.Framework = adapter.FrameworkZeroClaw
	if a, err := mailboxInstanceTarget([]instance.Instance{inst}, inst.Name); a != nil || err == nil {
		t.Fatal("unsupported framework dispatched")
	}
	inst.Framework = adapter.FrameworkCodex
	for _, config := range []string{"", path + ".missing"} {
		inst.ConfigPath = config
		if a, err := mailboxInstanceTarget([]instance.Instance{inst}, inst.Name); a != nil || err == nil {
			t.Fatalf("missing configuration dispatched: %v %v", a, err)
		}
	}
	inst.ConfigPath = path
	if err := os.WriteFile(path, []byte(`{broken`), 0o600); err != nil {
		t.Fatal(err)
	}
	if a, err := mailboxInstanceTarget([]instance.Instance{inst}, inst.Name); a != nil || err == nil {
		t.Fatalf("invalid configuration dispatched: %v %v", a, err)
	}
	if a, err := (&Server{}).MailboxTarget(context.Background(), inst.Name); a != nil || err == nil {
		t.Fatal("missing instance store resolved")
	}
}
