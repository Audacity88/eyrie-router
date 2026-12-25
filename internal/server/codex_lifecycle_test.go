package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/bridge"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/mailbox"
	"github.com/Audacity88/eyrie-router/internal/project"
	"github.com/google/uuid"
)

// A local stdio fixture that completes each turn without running tools.
const codexCaptainBriefFixture = `#!/bin/sh
while IFS= read -r line; do
    case "$line" in *'"id":'*) ;; *) continue ;; esac
    id=${line#*\"id\":}
    id=${id%%,*}
    case "$line" in
        *'"method":"thread/start"'*) result='{"thread":{"id":"fixture-thread"}}' ;;
        *'"method":"turn/start"'*) result='{"turn":{"id":"fixture-turn"}}' ;;
        *) result='{}' ;;
    esac
    printf '{"id":%s,"result":%s}\n' "$id" "$result"
    case "$line" in
        *'"method":"turn/start"'*)
            printf '%s\n' '{"method":"turn/completed","params":{"threadId":"fixture-thread","turn":{"id":"fixture-turn","status":"completed"}}}' ;;
    esac
done
`

func codexCaptainFixture(t *testing.T, bound bool) (*Server, instance.Instance, *project.Project) {
	t.Helper()
	s, inst := codexHandlerFixture(t, instance.StatusRunning)
	if err := os.WriteFile(os.Getenv("EYRIE_CODEX_BINARY"), []byte(codexCaptainBriefFixture), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(filepath.Dir(inst.ConfigPath), "workspace"), 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := project.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	p, err := store.Create(project.CreateRequest{Name: "captain-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	p.OrchestratorID = inst.ID // Unbound captain, storage ID differs from name.
	if bound {
		b := localCaptainBinding(t)
		b.ProjectID, b.RuntimeInstanceID, b.RuntimeAlias = p.ID, inst.ID, inst.Name
		b.ConfigPath = inst.ConfigPath
		p.OrchestratorID, p.TargetBindings = b.AgentID, []project.TargetBinding{b}
	}
	if err := store.Save(*p); err != nil {
		t.Fatal(err)
	}
	s.projectStore = store
	s.mux.HandleFunc("POST /api/projects/{id}/captain/brief", s.handleBriefCaptain)
	return s, inst, p
}

func TestProbeEYD1R9CaptainAutoStartLeavesCodexHold(t *testing.T) {
	for _, bound := range []bool{false, true} {
		name := "unbound"
		if bound {
			name = "bound"
		}
		t.Run(name, func(t *testing.T) {
			s, inst, p := codexCaptainFixture(t, bound)
			w := httptest.NewRecorder()
			s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/agents/"+inst.Name+"/stop", nil))
			if w.Code != http.StatusOK {
				t.Fatalf("stop: HTTP %d %s", w.Code, w.Body.String())
			}
			assertCodexHandlerLifecycle(t, s, inst, instance.StatusStopped)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			w = httptest.NewRecorder()
			s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/projects/"+p.ID+"/captain/brief", nil).WithContext(ctx))
			if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"type":"error"`) || !strings.Contains(w.Body.String(), `"type":"done"`) {
				t.Fatalf("auto-start did not clear the stop hold: HTTP %d %s", w.Code, w.Body.String())
			}
			assertCodexHandlerLifecycle(t, s, inst, instance.StatusRunning)
			a, err := s.MailboxTarget(ctx, inst.Name)
			if err != nil {
				t.Fatal(err)
			}
			ch, err := a.StreamMailboxAttempt(ctx, "fixture work", "mailbox", "captain-start")
			if err != nil {
				t.Fatalf("captain start left mailbox held: %v", err)
			}
			for ev := range ch {
				if ev.Type == "error" {
					t.Fatalf("mailbox fixture failed: %+v", ev)
				}
			}
			assertCodexHandlerLifecycle(t, s, inst, instance.StatusRunning)
		})
	}
}

func TestCodexCaptainAutoStartFailureKeepsLifecycleHeld(t *testing.T) {
	for _, bound := range []bool{false, true} {
		for _, failure := range []string{"binary", "persistence"} {
			name := "unbound/" + failure
			if bound {
				name = "bound/" + failure
			}
			t.Run(name, func(t *testing.T) {
				s, inst, p := codexCaptainFixture(t, bound)
				a := discovery.NewAgent(adapter.DiscoveredAgent{InstanceID: inst.ID, Name: inst.Name,
					Framework: inst.Framework, ConfigPath: inst.ConfigPath})
				if err := a.Stop(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := s.instanceStore.UpdateStatus(inst.ID, instance.StatusStopped); err != nil {
					t.Fatal(err)
				}
				before, err := s.instanceStore.Get(inst.ID)
				if err != nil {
					t.Fatal(err)
				}
				wantCode := http.StatusServiceUnavailable
				dir := s.instanceStore.Dir(inst.ID)
				if failure == "binary" {
					if err := os.Remove(os.Getenv("EYRIE_CODEX_BINARY")); err != nil {
						t.Fatal(err)
					}
				} else {
					wantCode = http.StatusInternalServerError
					if err := os.Chmod(dir, 0o500); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
					if err := s.instanceStore.UpdateStatus(inst.ID, instance.StatusRunning); err == nil {
						t.Fatal("fixture did not deny lifecycle writes")
					}
				}
				w := httptest.NewRecorder()
				s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/projects/"+p.ID+"/captain/brief", nil))
				if w.Code != wantCode || (failure == "persistence" && w.Body.String() != "{\"error\":\"failed to persist instance lifecycle\"}\n") {
					t.Fatalf("failed start reported success or storage details: HTTP %d %s", w.Code, w.Body.String())
				}
				got, err := s.instanceStore.Get(inst.ID)
				if err != nil || got.Status != before.Status || !got.StatusUpdatedAt.Equal(before.StatusUpdatedAt) {
					t.Fatalf("failure changed stored lifecycle: %+v %v", got, err)
				}
				if err := os.WriteFile(os.Getenv("EYRIE_CODEX_BINARY"), []byte(codexCaptainBriefFixture), 0o700); err != nil {
					t.Fatal(err)
				}
				assertCodexHandlerLifecycle(t, s, inst, instance.StatusStopped)
				if err := os.Chmod(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				w = httptest.NewRecorder()
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/projects/"+p.ID+"/captain/brief", nil).WithContext(ctx))
				if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"type":"error"`) {
					t.Fatalf("start retry failed: HTTP %d %s", w.Code, w.Body.String())
				}
				assertCodexHandlerLifecycle(t, s, inst, instance.StatusRunning)
			})
		}
	}
}

func TestProbeEYD1R7InstanceStopUnpersistedReportsOK(t *testing.T) {
	for _, route := range []string{"agents", "instances"} {
		for _, available := range []bool{true, false} {
			name := route + "/available"
			if !available {
				name = route + "/missing-binary"
			}
			t.Run(name, func(t *testing.T) {
				s, inst := codexHandlerFixture(t, instance.StatusRunning)
				s.mux.HandleFunc("POST /api/instances/{id}/{action}", s.handleInstanceAction)
				inst.ProjectID = "fixture-project"
				if err := s.instanceStore.Save(inst); err != nil {
					t.Fatal(err)
				}
				s.events = NewEventBus()
				events := s.events.Subscribe(inst.ProjectID)
				defer s.events.Unsubscribe(inst.ProjectID, events)
				// Keep metadata readable while denying AtomicWrite's temp file.
				dir := s.instanceStore.Dir(inst.ID)
				if err := os.Chmod(dir, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
				if err := s.instanceStore.UpdateStatus(inst.ID, instance.StatusStopped); err == nil {
					t.Fatal("fixture did not deny lifecycle writes")
				}
				if !available {
					if err := os.Remove(os.Getenv("EYRIE_CODEX_BINARY")); err != nil {
						t.Fatal(err)
					}
				}
				path := "/api/agents/" + inst.Name + "/stop"
				if route == "instances" {
					path = "/api/instances/" + inst.ID + "/stop"
				}
				stop := func() *httptest.ResponseRecorder {
					w := httptest.NewRecorder()
					s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
					return w
				}
				w := stop()
				if w.Code != http.StatusInternalServerError || w.Body.String() != "{\"error\":\"failed to persist instance lifecycle\"}\n" {
					t.Fatalf("unpersisted stop reported success: HTTP %d %s", w.Code, w.Body.String())
				}
				got, err := s.instanceStore.Get(inst.ID)
				if err != nil || got.Status != instance.StatusRunning || !got.StatusUpdatedAt.Equal(inst.StatusUpdatedAt) {
					t.Fatalf("failed write changed stored state: %+v %v", got, err)
				}
				select {
				case event := <-events:
					t.Fatalf("failed write published success: %+v", event)
				default:
				}
				// Availability recovery must not reopen admission after the failed write.
				if err := os.WriteFile(os.Getenv("EYRIE_CODEX_BINARY"), []byte("fixture binary"), 0o700); err != nil {
					t.Fatal(err)
				}
				a, err := s.MailboxTarget(t.Context(), inst.Name)
				if err != nil {
					t.Fatal(err)
				}
				if ch, err := a.StreamMailboxAttempt(t.Context(), "fixture work", "mailbox", "attempt"); ch != nil || !errors.Is(err, adapter.ErrMailboxStopped) {
					t.Fatalf("failed persistence reopened mailbox admission: %v %v", ch, err)
				}
				fresh := discovery.NewAgent(adapter.DiscoveredAgent{InstanceID: inst.ID, Name: inst.Name,
					Framework: inst.Framework, ConfigPath: inst.ConfigPath})
				if ch, err := fresh.StreamMessage(t.Context(), "fixture work", "chat"); ch != nil || !errors.Is(err, adapter.ErrMailboxStopped) {
					t.Fatalf("failed persistence reopened interactive admission: %v %v", ch, err)
				}
				// A retry may claim success only once the write succeeds.
				if err := os.Chmod(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if w := stop(); w.Code != http.StatusOK {
					t.Fatalf("stop retry failed: HTTP %d %s", w.Code, w.Body.String())
				}
				assertCodexHandlerLifecycle(t, s, inst, instance.StatusStopped)
				self, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				cmd := exec.CommandContext(t.Context(), self, "-test.run=^TestCodexStoppedLifecycleAfterProcessRestart$", "-test.count=1")
				cmd.Env = append(os.Environ(), "EYRIE_STOP_RESTART_FIXTURE="+inst.ID)
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("restart lost persisted stop: %v\n%s", err, output)
				}
			})
		}
	}
}

func TestCodexStoppedLifecycleAfterProcessRestart(t *testing.T) {
	id := os.Getenv("EYRIE_STOP_RESTART_FIXTURE")
	if id == "" {
		t.Skip("runs in a fresh subprocess after the stop persistence fixture")
	}
	store, err := instance.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	inst, err := store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{instanceStore: store}
	// This process has no codexStopped entry. Discovery and mailbox eligibility
	// must hold the instance using only its persisted lifecycle state.
	assertCodexHandlerLifecycle(t, s, *inst, instance.StatusStopped)
}

func codexHandlerFixture(t *testing.T, status instance.InstanceStatus) (*Server, instance.Instance) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := filepath.Join(home, "codex-fixture")
	// Start only checks availability. This file cannot run an app server.
	if err := os.WriteFile(bin, []byte("fixture binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EYRIE_CODEX_BINARY", bin)
	store, err := instance.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	inst := instance.Instance{ID: uuid.NewString(), Name: "fixture-agent", Framework: adapter.FrameworkCodex,
		Status: status, StatusUpdatedAt: time.Now().Add(-time.Minute), CreatedBy: "fixture-owner",
		ConfigPath: filepath.Join(home, "config.json")}
	data, err := json.Marshal(map[string]any{"binary_path": bin, "model": "model-alias",
		"codex_home": filepath.Join(home, "codex-home"), "threads": map[string]string{"session-1": "thread-1"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inst.ConfigPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(inst); err != nil {
		t.Fatal(err)
	}
	projects, err := project.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{instanceStore: store, projectStore: projects, mux: http.NewServeMux()}
	s.mux.HandleFunc("POST /api/agents/{name}/{action}", s.handleAgentAction)
	s.mux.HandleFunc("POST /api/projects/{id}/targets/{target}/{action}", s.handleProjectTargetAction)
	return s, inst
}

func assertCodexHandlerLifecycle(t *testing.T, s *Server, inst instance.Instance, want instance.InstanceStatus) {
	t.Helper()
	// Reopen persisted state, then repeat discovery as a fresh caller would.
	store, err := instance.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	s.instanceStore = store
	for range 2 {
		got, err := store.Get(inst.ID)
		if err != nil || got.Status != want || got.CreatedBy != inst.CreatedBy {
			t.Fatalf("persisted lifecycle = %+v %v, want %s", got, err, want)
		}
		result := discovery.Run(t.Context(), s.cfg)
		if len(result.Agents) != 1 || result.Agents[0].Alive != (want == instance.StatusRunning) {
			t.Fatalf("discovery disagrees with %s: %+v", want, result)
		}
		a, err := s.MailboxTarget(t.Context(), inst.Name)
		if want == instance.StatusRunning {
			if err != nil || a == nil {
				t.Fatalf("started mailbox target unavailable: %v", err)
			}
			st, err := a.Status(t.Context())
			if err != nil || st.BusyState != "idle" {
				t.Fatalf("started fixture is not eligible idle: %+v %v", st, err)
			}
		} else if err == nil || a != nil {
			t.Fatalf("held mailbox target resolved: %v %v", a, err)
		}
	}
}

func TestCodexAgentActionPersistsLifecycle(t *testing.T) {
	for _, status := range []instance.InstanceStatus{instance.StatusCreated, instance.StatusStopped} {
		for _, action := range []string{"start", "restart"} {
			t.Run(string(status)+"/"+action, func(t *testing.T) {
				s, inst := codexHandlerFixture(t, status)
				assertCodexHandlerLifecycle(t, s, inst, status)
				for _, step := range []struct {
					action string
					status instance.InstanceStatus
				}{{action, instance.StatusRunning}, {"stop", instance.StatusStopped}} {
					w := httptest.NewRecorder()
					s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/agents/"+inst.Name+"/"+step.action, nil))
					if w.Code != http.StatusOK {
						t.Fatalf("%s: %d %s", step.action, w.Code, w.Body.String())
					}
					assertCodexHandlerLifecycle(t, s, inst, step.status)
				}
			})
		}
	}
}

func TestProbeEYD1R8CommanderRestartUnpersistedReportsOK(t *testing.T) {
	for _, status := range []instance.InstanceStatus{instance.StatusCreated, instance.StatusStopped} {
		t.Run(string(status), func(t *testing.T) {
			s, inst := codexHandlerFixture(t, status)
			assertCodexHandlerLifecycle(t, s, inst, status)
			// Keep discovery metadata readable while denying lifecycle writes.
			dir := s.instanceStore.Dir(inst.ID)
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			if err := s.instanceStore.UpdateStatus(inst.ID, instance.StatusRunning); err == nil {
				t.Fatal("fixture did not deny lifecycle writes")
			}
			err := s.restartAgentByName(t.Context(), inst.Name)
			if err == nil || err.Error() != "failed to persist instance lifecycle" {
				t.Fatalf("unpersisted Commander restart reported success or exposed storage details: %v", err)
			}
			got, err := s.instanceStore.Get(inst.ID)
			if err != nil || got.Status != status || !got.StatusUpdatedAt.Equal(inst.StatusUpdatedAt) {
				t.Fatalf("failed write changed stored lifecycle: %+v %v", got, err)
			}
			assertCodexHandlerLifecycle(t, s, inst, status)
			// Retry succeeds only after running can be persisted under the ID,
			// shared by discovery and mailbox despite the name-based request.
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := s.restartAgentByName(t.Context(), inst.Name); err != nil {
				t.Fatalf("Commander restart retry failed: %v", err)
			}
			assertCodexHandlerLifecycle(t, s, inst, instance.StatusRunning)
		})
	}
}

func TestCodexAgentActionFailureDoesNotEnable(t *testing.T) {
	for _, failure := range []string{"binary_missing", "store_missing"} {
		t.Run(failure, func(t *testing.T) {
			s, inst := codexHandlerFixture(t, instance.StatusStopped)
			if failure == "binary_missing" {
				// Discovery's installed binary remains available, but the
				// adapter's configured binary is unavailable.
				data, err := json.Marshal(map[string]string{"binary_path": inst.ConfigPath + ".missing"})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(inst.ConfigPath, data, 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				s.instanceStore = nil
			}
			w := httptest.NewRecorder()
			s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/agents/"+inst.Name+"/start", nil))
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("failed start: %d %s", w.Code, w.Body.String())
			}
			assertCodexHandlerLifecycle(t, s, inst, instance.StatusStopped)
		})
	}
}

func TestCodexTargetLaunchPersistsRunning(t *testing.T) {
	for _, status := range []instance.InstanceStatus{instance.StatusCreated, instance.StatusStopped, instance.StatusStarting} {
		t.Run(string(status), func(t *testing.T) {
			s, inst := codexHandlerFixture(t, status)
			store, err := project.NewStore()
			if err != nil {
				t.Fatal(err)
			}
			p, err := store.Create(project.CreateRequest{Name: "fixture-project"})
			if err != nil {
				t.Fatal(err)
			}
			b := serverTargetFixture()
			b.ProjectID, b.RuntimeInstanceID, b.RuntimeAlias = p.ID, inst.ID, inst.Name
			b.MachineID, err = os.Hostname()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.SetTargetBindings(p.ID, p.Revision, []project.TargetBinding{b}, []project.CatalogOffering{{
				ID: b.OfferingID, Runtime: b.Runtime, Model: b.ModelMapping.Model, ConfigAliases: []string{b.ConfigModel},
			}}); err != nil {
				t.Fatal(err)
			}
			s.projectStore = store
			w := httptest.NewRecorder()
			s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/projects/"+p.ID+"/targets/"+b.AgentID+"/launch", nil))
			if w.Code != http.StatusOK {
				t.Fatalf("launch: %d %s", w.Code, w.Body.String())
			}
			var response struct{ Status string }
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.Status != "running" {
				t.Fatalf("launch response = %s %v", w.Body.String(), err)
			}
			assertCodexHandlerLifecycle(t, s, inst, instance.StatusRunning)
		})
	}
}

// EY-D1: stopping a running managed Codex instance must disable it
// even when its binary is currently unavailable (ssh wrapper unmounted,
// EYRIE_CODEX_BINARY removed). The mailbox resolver reads only the persisted
// status, so a failed stop leaves the instance eligible for dispatch as soon
// as the binary returns.
func TestCodexStopWithBinaryUnavailableDisables(t *testing.T) {
	for _, route := range []string{"agents", "instances"} {
		t.Run(route, func(t *testing.T) {
			s, inst := codexHandlerFixture(t, instance.StatusRunning)
			s.mux.HandleFunc("POST /api/instances/{id}/{action}", s.handleInstanceAction)
			if err := os.Remove(os.Getenv("EYRIE_CODEX_BINARY")); err != nil {
				t.Fatal(err)
			}
			path := "/api/agents/" + inst.Name + "/stop"
			if route == "instances" {
				path = "/api/instances/" + inst.ID + "/stop"
			}
			w := httptest.NewRecorder()
			s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
			got, err := s.instanceStore.Get(inst.ID)
			if err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusOK || got.Status != instance.StatusStopped {
				t.Fatalf("stop with binary unavailable: HTTP %d %s; persisted status %q, want %q",
					w.Code, w.Body.String(), got.Status, instance.StatusStopped)
			}
			if a, err := s.MailboxTarget(t.Context(), inst.Name); err == nil || a != nil {
				t.Fatalf("stopped instance still a mailbox target")
			}
			// Restoring availability must not enable mailbox delivery. Reopen
			// the store and repeat discovery to check the persisted stop.
			if err := os.WriteFile(os.Getenv("EYRIE_CODEX_BINARY"), []byte("fixture binary"), 0o700); err != nil {
				t.Fatal(err)
			}
			assertCodexHandlerLifecycle(t, s, inst, instance.StatusStopped)
			queue, err := mailbox.Open(filepath.Join(t.TempDir(), "mailbox.db"), mailbox.Options{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = queue.Close() })
			content, _ := json.Marshal([]string{inst.Name, "fixture-sender", "mailbox", "fixture work"})
			hash := sha256.Sum256(content)
			body, _ := json.Marshal(map[string]string{"session_key": "mailbox", "text": "fixture work", "content_sha256": hex.EncodeToString(hash[:])})
			if _, _, err := queue.Enqueue(t.Context(), "held-work", inst.Name, "fixture-sender", string(body)); err != nil {
				t.Fatal(err)
			}
			seen := make(chan struct{}, 2)
			worker := bridge.NewMailboxIngress(queue, func(ctx context.Context, name string) (bridge.MailboxAgent, error) {
				a, err := s.MailboxTarget(ctx, name)
				seen <- struct{}{}
				return a, err
			})
			t.Cleanup(worker.Close)
			worker.Start()
			for range 2 {
				select {
				case <-seen:
				case <-time.After(5 * time.Second):
					t.Fatal("mailbox worker did not scan stopped fixture")
				}
			}
			worker.Close()
			msg, err := queue.Get(t.Context(), "held-work")
			if err != nil || msg.State != mailbox.Queued || msg.Attempts != 0 {
				t.Fatalf("stopped fixture dispatched queued work: %+v %v", msg, err)
			}
			w = httptest.NewRecorder()
			s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path[:len(path)-len("stop")]+"start", nil))
			if w.Code != http.StatusOK {
				t.Fatalf("explicit fixture start: HTTP %d %s", w.Code, w.Body.String())
			}
			assertCodexHandlerLifecycle(t, s, inst, instance.StatusRunning)
		})
	}
}
