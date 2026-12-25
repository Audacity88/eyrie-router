package discovery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/bridge"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/mailbox"
)

func codexLifecycleFixture(t *testing.T, status instance.InstanceStatus, available bool) (*instance.Store, instance.Instance) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := filepath.Join(home, "codex-fixture")
	if available {
		// Discovery must only inspect this file, never execute it.
		if err := os.WriteFile(bin, []byte("fixture binary"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("EYRIE_CODEX_BINARY", bin)
	store, err := instance.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	inst := instance.Instance{ID: "managed-codex", Name: "recipient", Framework: adapter.FrameworkCodex,
		Status: status, StatusUpdatedAt: time.Now().Add(-time.Minute), CreatedAt: time.Now().Add(-time.Hour),
		CreatedBy: "fixture-owner", ParentID: "fixture-parent", ConfigPath: filepath.Join(home, "config.json")}
	data, err := json.Marshal(map[string]string{"binary_path": bin, "codex_home": filepath.Join(home, "codex-home")})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inst.ConfigPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(inst); err != nil {
		t.Fatal(err)
	}
	return store, inst
}

func TestCodexDiscoveryPreservesManagedLifecycle(t *testing.T) {
	for _, status := range []instance.InstanceStatus{instance.StatusCreated, instance.StatusStopped, instance.StatusError, instance.StatusStarting, instance.StatusRunning, ""} {
		for _, available := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/available=%t", status, available), func(t *testing.T) {
				store, inst := codexLifecycleFixture(t, status, available)
				meta := filepath.Join(store.Dir(inst.ID), "instance.json")
				before, err := os.ReadFile(meta)
				if err != nil {
					t.Fatal(err)
				}
				for scan := range 3 {
					for _, discover := range []func(context.Context, config.Config) Result{Run, Observe} {
						result := discover(t.Context(), config.Config{})
						if !available {
							if len(result.Agents) != 0 {
								t.Fatalf("unavailable binary discovered: %+v", result)
							}
						} else {
							wantAlive := status == instance.StatusRunning || status == instance.StatusStarting
							if len(result.Agents) != 1 || result.Agents[0].Agent.InstanceID != inst.ID || result.Agents[0].Alive != wantAlive {
								t.Fatalf("scan %d: %+v, want managed alive=%t", scan, result, wantAlive)
							}
						}
					}
					// A fresh store and discovery call have no cached lifecycle state.
					store, err = instance.NewStore()
					if err != nil {
						t.Fatal(err)
					}
					after, err := os.ReadFile(meta)
					if err != nil || string(after) != string(before) {
						t.Fatalf("discovery changed lifecycle/ownership metadata: %v", err)
					}
					if available {
						// A missing managed record must not fall back to binary availability.
						if probeAgent(t.Context(), adapter.DiscoveredAgent{Framework: adapter.FrameworkCodex, InstanceID: "missing", ConfigPath: inst.ConfigPath}, inst.Name) {
							t.Fatal("missing managed instance reported alive")
						}
					}
				}
			})
		}
	}
}

// The mailbox worker uses real discovery observations and a fixture runtime.
// No adapter lifecycle method or binary is executed.
type discoveryMailboxFixture struct {
	alive bool
	busy  *atomic.Bool
	calls *atomic.Int32
	seen  chan<- struct{}
}

func (a discoveryMailboxFixture) Health(context.Context) (*adapter.HealthStatus, error) {
	return &adapter.HealthStatus{Alive: a.alive}, nil
}

func (a discoveryMailboxFixture) Status(context.Context) (*adapter.AgentStatus, error) {
	state := "idle"
	if a.busy.Load() {
		state = "busy"
	}
	a.seen <- struct{}{}
	return &adapter.AgentStatus{BusyState: state}, nil
}

func (a discoveryMailboxFixture) StreamMailboxAttempt(context.Context, string, string, string) (<-chan adapter.ChatEvent, error) {
	a.calls.Add(1)
	ch := make(chan adapter.ChatEvent, 1)
	ch <- adapter.ChatEvent{Type: "done"}
	close(ch)
	return ch, nil
}

func (a discoveryMailboxFixture) MailboxAttemptStatus(context.Context, string) (string, error) {
	return "handled", nil
}

func TestCodexDiscoveryMailboxHeldUntilEligibleIdle(t *testing.T) {
	for _, status := range []instance.InstanceStatus{instance.StatusCreated, instance.StatusStopped} {
		t.Run(string(status), func(t *testing.T) {
			store, inst := codexLifecycleFixture(t, status, true)
			path := filepath.Join(t.TempDir(), "mailbox.db")
			var busy atomic.Bool
			var calls atomic.Int32
			seen := make(chan struct{}, 16)
			openWorker := func() (*mailbox.Store, *bridge.MailboxIngress) {
				st, err := mailbox.Open(path, mailbox.Options{})
				if err != nil {
					t.Fatal(err)
				}
				worker := bridge.NewMailboxIngress(st, func(ctx context.Context, name string) (bridge.MailboxAgent, error) {
					result := Run(ctx, config.Config{})
					if len(result.Agents) != 1 || result.Agents[0].Agent.Name != name {
						return nil, fmt.Errorf("fixture recipient unavailable")
					}
					return discoveryMailboxFixture{result.Agents[0].Alive, &busy, &calls, seen}, nil
				})
				t.Cleanup(func() { worker.Close(); _ = st.Close() })
				return st, worker
			}
			st, worker := openWorker()
			// Use the ingress payload format without an HTTP listener or credentials.
			content, _ := json.Marshal([]string{inst.Name, "fixture-sender", "mailbox", "fixture work"})
			hash := sha256.Sum256(content)
			body, _ := json.Marshal(map[string]string{"session_key": "mailbox", "text": "fixture work", "content_sha256": hex.EncodeToString(hash[:])})
			if _, _, err := st.Enqueue(t.Context(), "queued-work", inst.Name, "fixture-sender", string(body)); err != nil {
				t.Fatal(err)
			}
			waitProbe := func() {
				select {
				case <-seen:
				case <-time.After(5 * time.Second):
					t.Fatal("mailbox worker did not probe fixture")
				}
			}
			assertQueued := func() {
				msg, err := st.Get(t.Context(), "queued-work")
				if err != nil || msg.State != mailbox.Queued || msg.Attempts != 0 || calls.Load() != 0 {
					t.Fatalf("held work was dispatched: %+v, calls=%d, err=%v", msg, calls.Load(), err)
				}
			}
			worker.Start()
			waitProbe()
			waitProbe() // repeat scan, no wake hint
			worker.Close()
			assertQueued()
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			st, worker = openWorker()
			worker.Start()
			waitProbe() // worker and store restart still hold the lifecycle
			worker.Close()
			assertQueued()
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			// Simulate only the persisted result of a permitted start, no live start.
			if err := store.UpdateStatus(inst.ID, instance.StatusRunning); err != nil {
				t.Fatal(err)
			}
			busy.Store(true)
			st, worker = openWorker()
			worker.Start()
			waitProbe()
			assertQueued()
			busy.Store(false)
			waitProbe() // eligible idle transition, no new ingress or start
			deadline := time.Now().Add(5 * time.Second)
			for {
				msg, err := st.Get(t.Context(), "queued-work")
				if err == nil && msg.State == mailbox.Handled && msg.Attempts == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("eligible idle work did not complete: %+v %v", msg, err)
				}
				time.Sleep(5 * time.Millisecond)
			}
			worker.Close()
			if calls.Load() != 1 {
				t.Fatalf("dispatch calls=%d, want 1", calls.Load())
			}
		})
	}
}
