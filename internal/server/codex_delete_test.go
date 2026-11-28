package server

import (
	"context"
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
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/manager"
	"github.com/Audacity88/eyrie-router/internal/project"
)

// Recreates the unavailable round-11 probe with the existing stdio fixture.
// Both destructive routes must stop the storage ID, not the display name.
func TestProbeEYD1R10DeleteLeavesCodexTurnRunning(t *testing.T) {
	for _, route := range []string{"delete", "reset"} {
		for _, entry := range []string{"mailbox", "chat"} {
			for _, availability := range []string{"available", "removed"} {
				t.Run(route+"/"+entry+"/"+availability, func(t *testing.T) {
					s, inst, path := codexDeleteFixture(t, route)
					bin := os.Getenv("EYRIE_CODEX_BINARY")
					if err := os.WriteFile(bin, []byte(codexMailboxStopFixture), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(filepath.Join(filepath.Dir(inst.ConfigPath), "workspace"), 0o700); err != nil {
						t.Fatal(err)
					}
					interruptPath := filepath.Join(t.TempDir(), "interrupt.json")
					t.Setenv("EYRIE_CODEX_INTERRUPT_FIXTURE", interruptPath)
					a := discovery.NewAgent(adapter.DiscoveredAgent{InstanceID: inst.ID, Name: inst.Name,
						Framework: inst.Framework, ConfigPath: inst.ConfigPath}).(*adapter.CodexAdapter)
					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()
					var ch <-chan adapter.ChatEvent
					var err error
					if entry == "mailbox" {
						ch, err = a.StreamMailboxAttempt(ctx, "fixture work", entry, "delete-attempt")
					} else {
						ch, err = a.StreamMessage(ctx, "fixture work", entry)
					}
					if err != nil {
						t.Fatal(err)
					}
					streamDone := make(chan struct{})
					go func() {
						defer close(streamDone)
						for range ch {
						}
					}()
					t.Cleanup(func() {
						cancel()
						select {
						case <-streamDone:
						case <-time.After(5 * time.Second):
							t.Error("fixture stream did not end after cancellation")
						}
					})
					if st, err := a.Status(t.Context()); err != nil || st.BusyState != "busy" {
						t.Fatalf("fixture turn not active: %+v %v", st, err)
					}
					if availability == "removed" {
						if err := os.Remove(bin); err != nil {
							t.Fatal(err)
						}
					}
					w := runCodexDeleteRoute(s, path)
					if w.Code != http.StatusOK {
						t.Fatalf("destroy: HTTP %d %s", w.Code, w.Body.String())
					}
					data, err := os.ReadFile(interruptPath)
					if err != nil {
						t.Fatalf("destroy did not send turn/interrupt: %v", err)
					}
					var request struct {
						Method string
						Params struct{ ThreadID, TurnID string }
					}
					if err := json.Unmarshal(data, &request); err != nil || request.Method != "turn/interrupt" ||
						request.Params.ThreadID != "fixture-thread" || request.Params.TurnID != "fixture-turn" {
						t.Fatalf("wrong interrupt target: %s %v", data, err)
					}
					select {
					case <-streamDone:
					case <-ctx.Done():
						t.Fatal("destroy left turn in flight")
					}
					if st, err := a.Status(t.Context()); err != nil || st.BusyState != "idle" {
						t.Fatalf("destroyed run remains registered: %+v %v", st, err)
					}
					if _, err := s.instanceStore.Get(inst.ID); !errors.Is(err, instance.ErrNotFound) {
						t.Fatalf("instance metadata remains: %v", err)
					}
					if err := os.WriteFile(bin, []byte(codexMailboxStopFixture), 0o700); err != nil {
						t.Fatal(err)
					}
					// A caller resolved before deletion must not launch a new turn,
					// even after binary availability recovers.
					if ch, err := a.StreamMailboxAttempt(ctx, "stale work", "mailbox", "stale-attempt"); ch != nil || !errors.Is(err, adapter.ErrMailboxStopped) {
						t.Fatalf("destroy reopened mailbox admission: %v %v", ch, err)
					}
					fresh := discovery.NewAgent(adapter.DiscoveredAgent{InstanceID: inst.ID, Name: inst.Name,
						Framework: inst.Framework, ConfigPath: inst.ConfigPath})
					if ch, err := fresh.StreamMessage(ctx, "stale work", "chat"); ch != nil || !errors.Is(err, adapter.ErrMailboxStopped) {
						t.Fatalf("destroy reopened interactive admission: %v %v", ch, err)
					}
				})
			}
		}
	}
}

func codexDeleteFixture(t *testing.T, route string) (*Server, instance.Instance, string) {
	t.Helper()
	s, inst := codexHandlerFixture(t, instance.StatusRunning)
	store, err := project.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	p, err := store.Create(project.CreateRequest{Name: "delete-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddAgent(p.ID, inst.ID); err != nil {
		t.Fatal(err)
	}
	s.projectStore, s.events = store, NewEventBus()
	s.mux.HandleFunc("DELETE /api/instances/{id}", s.handleDeleteInstance)
	s.mux.HandleFunc("POST /api/projects/{id}/reset", s.handleProjectReset)
	path := "/api/instances/" + inst.ID
	if route == "reset" {
		path = "/api/projects/" + p.ID + "/reset"
	}
	return s, inst, path
}

func runCodexDeleteRoute(s *Server, path string) *httptest.ResponseRecorder {
	method := http.MethodDelete
	if strings.HasPrefix(path, "/api/projects/") {
		method = http.MethodPost
	}
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}

func TestCodexDeletePersistenceFailureRetainsReferences(t *testing.T) {
	for _, route := range []string{"delete", "reset"} {
		t.Run(route, func(t *testing.T) {
			s, inst, path := codexDeleteFixture(t, route)
			projects, err := s.projectStore.List()
			if err != nil || len(projects) != 1 {
				t.Fatalf("fixture project: %+v %v", projects, err)
			}
			p := projects[0]
			events := s.events.Subscribe(p.ID)
			defer s.events.Unsubscribe(p.ID, events)
			dir := s.instanceStore.Dir(inst.ID)
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			if err := s.instanceStore.UpdateStatus(inst.ID, instance.StatusStopped); err == nil {
				t.Fatal("fixture did not deny lifecycle writes")
			}
			w := runCodexDeleteRoute(s, path)
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("unpersisted destroy reported success: HTTP %d %s", w.Code, w.Body.String())
			}
			got, err := s.instanceStore.Get(inst.ID)
			if err != nil || got.Status != inst.Status || !got.StatusUpdatedAt.Equal(inst.StatusUpdatedAt) {
				t.Fatalf("failed write removed or changed metadata: %+v %v", got, err)
			}
			proj, err := s.projectStore.Get(p.ID)
			if err != nil || len(proj.RoleAgentIDs) != 1 || proj.RoleAgentIDs[0] != inst.ID {
				t.Fatalf("failed destroy removed project references: %+v %v", proj, err)
			}
			if len(events) != 0 {
				t.Fatal("failed destroy published success")
			}
			a, err := s.MailboxTarget(t.Context(), inst.Name)
			if err != nil {
				t.Fatal(err)
			}
			if ch, err := a.StreamMailboxAttempt(t.Context(), "fixture work", "mailbox", "failed-delete"); ch != nil || !errors.Is(err, adapter.ErrMailboxStopped) {
				t.Fatalf("failed destroy reopened admission: %v %v", ch, err)
			}
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if w := runCodexDeleteRoute(s, path); w.Code != http.StatusOK {
				t.Fatalf("destroy retry failed: HTTP %d %s", w.Code, w.Body.String())
			}
			if _, err := s.instanceStore.Get(inst.ID); !errors.Is(err, instance.ErrNotFound) {
				t.Fatalf("retry left metadata: %v", err)
			}
		})
	}
}

func TestCodexDeleteCleanupFailurePersistsStopAcrossRestart(t *testing.T) {
	s, inst, path := codexDeleteFixture(t, "delete")
	// Fail project List after Stop, leaving the instance metadata intact.
	projectDir := filepath.Join(os.Getenv("HOME"), ".eyrie", "projects")
	if err := os.Rename(projectDir, projectDir+"-fixture-backup"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projectDir, []byte("fixture is not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if w := runCodexDeleteRoute(s, path); w.Code != http.StatusInternalServerError {
		t.Fatalf("cleanup failure reported success: HTTP %d %s", w.Code, w.Body.String())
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
}

func TestProjectResetStopFailureRetainsTalon(t *testing.T) {
	s, p := projectWriteFixture(t)
	addProjectWriteInstance(t, s, p, "failed-stop")
	events := s.events.Subscribe(p.ID)
	defer s.events.Unsubscribe(p.ID, events)
	r := httptest.NewRequest(http.MethodPost, "/reset", nil)
	r.SetPathValue("id", p.ID)
	w := httptest.NewRecorder()
	s.resetProject(w, r, func(context.Context) discovery.Result { return discovery.Result{} },
		func(context.Context, string, string, manager.LifecycleAction) error {
			return errors.New("fixture stop failed")
		})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("failed stop reported success: HTTP %d %s", w.Code, w.Body.String())
	}
	if _, err := s.instanceStore.Get("failed-stop"); err != nil {
		t.Fatalf("failed stop removed instance metadata: %v", err)
	}
	got, err := s.projectStore.Get(p.ID)
	if err != nil || len(got.RoleAgentIDs) != 1 || got.RoleAgentIDs[0] != "failed-stop" {
		t.Fatalf("failed stop removed roster entry: %+v %v", got, err)
	}
	if len(events) != 0 {
		t.Fatal("failed stop published reset success")
	}
}
