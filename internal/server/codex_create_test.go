package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/persona"
	"github.com/Audacity88/eyrie-router/internal/project"
)

// Recreates the round-16 probe without its unavailable private branch.
func TestProbeEYD1R15CreateTalonPersistFailureOrphansRoster(t *testing.T) {
	for _, role := range []instance.HierarchyRole{instance.RoleTalon, instance.RoleCaptain} {
		t.Run(string(role), func(t *testing.T) {
			s, inst := codexHandlerFixture(t, instance.StatusCreated)
			ps, err := project.NewStore()
			if err != nil {
				t.Fatal(err)
			}
			p, err := ps.Create(project.CreateRequest{Name: "create-failure-fixture"})
			if err != nil {
				t.Fatal(err)
			}
			cs, err := project.NewChatStore()
			if err != nil {
				t.Fatal(err)
			}
			s.projectStore, s.chatStore, s.events = ps, cs, NewEventBus()
			inst.ProjectID, inst.HierarchyRole = p.ID, role
			inst.WorkspacePath = t.TempDir()
			if err := s.instanceStore.Save(inst); err != nil {
				t.Fatal(err)
			}
			events := s.events.Subscribe(p.ID)
			defer s.events.Unsubscribe(p.ID, events)
			dir := s.instanceStore.Dir(inst.ID)
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			provision := func(instance.CreateRequest, *persona.Persona) (*instance.Instance, error) {
				if err := os.Chmod(dir, 0o500); err != nil {
					t.Fatal(err)
				}
				if err := s.instanceStore.UpdateStatus(inst.ID, instance.StatusRunning); err == nil {
					t.Fatal("fixture did not deny lifecycle writes")
				}
				return &inst, nil
			}
			body := `{"auto_start":true,"hierarchy_role":"` + string(role) + `","project_id":"` + p.ID + `"}`
			w := httptest.NewRecorder()
			s.createInstance(w, httptest.NewRequest(http.MethodPost, "/api/instances", strings.NewReader(body)), provision)
			if w.Code != http.StatusInternalServerError || w.Body.String() != "{\"error\":\"failed to persist instance lifecycle\"}\n" {
				t.Fatalf("unpersisted auto-start: HTTP %d %s", w.Code, w.Body.String())
			}
			got, err := ps.Get(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if role == instance.RoleTalon {
				if len(got.RoleAgentIDs) != 1 || got.RoleAgentIDs[0] != inst.ID {
					t.Fatalf("retained talon omitted from project roster: %v", got.RoleAgentIDs)
				}
			} else if got.OrchestratorID != inst.ID {
				t.Fatalf("retained captain lost project link: %q", got.OrchestratorID)
			}
			data, err := os.ReadFile(filepath.Join(inst.WorkspacePath, "PROJECT.md"))
			if err != nil || !strings.Contains(string(data), inst.Name) {
				t.Fatalf("retained instance missing project context: %v", err)
			}
			messages, err := cs.Messages(p.ID, 0)
			if err != nil || len(messages) != 1 || messages[0].Role != "system" || !strings.Contains(messages[0].Content, "created "+inst.Name) {
				t.Fatalf("creation missing from project chat: %+v %v", messages, err)
			}
			select {
			case event := <-events:
				created, ok := event.Data.(*instance.Instance)
				if event.Type != "agent_created" || event.Agent != inst.Name || !ok || created.ID != inst.ID || created.Status != instance.StatusCreated {
					t.Fatalf("creation event misrepresents retained instance: %+v", event)
				}
			default:
				t.Fatal("retained instance missing creation event")
			}
			assertCodexHandlerLifecycle(t, s, inst, instance.StatusCreated)
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			s.mux.HandleFunc("POST /api/instances/{id}/{action}", s.handleInstanceAction)
			w = httptest.NewRecorder()
			s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/instances/"+inst.ID+"/start", nil))
			if w.Code != http.StatusOK {
				t.Fatalf("explicit start retry: HTTP %d %s", w.Code, w.Body.String())
			}
			assertCodexHandlerLifecycle(t, s, inst, instance.StatusRunning)
			if role == instance.RoleTalon {
				s.mux.HandleFunc("POST /api/projects/{id}/reset", s.handleProjectReset)
				w = runCodexDeleteRoute(s, "/api/projects/"+p.ID+"/reset")
				if w.Code != http.StatusOK {
					t.Fatalf("project reset: HTTP %d %s", w.Code, w.Body.String())
				}
				if _, err := s.instanceStore.Get(inst.ID); !errors.Is(err, instance.ErrNotFound) {
					t.Fatalf("project reset did not delete retained talon: %v", err)
				}
				got, err := ps.Get(p.ID)
				if err != nil || len(got.RoleAgentIDs) != 0 {
					t.Fatalf("project reset did not clear talon roster: %+v %v", got, err)
				}
			}
		})
	}
}

func TestProbeEYD1CreateAutoStartUnpersistedReportsRunning(t *testing.T) {
	s, inst := codexHandlerFixture(t, instance.StatusCreated)
	dir := s.instanceStore.Dir(inst.ID)
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	provision := func(instance.CreateRequest, *persona.Persona) (*instance.Instance, error) {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		if err := s.instanceStore.UpdateStatus(inst.ID, instance.StatusRunning); err == nil {
			t.Fatal("fixture did not deny lifecycle writes")
		}
		return &inst, nil
	}
	w := httptest.NewRecorder()
	s.createInstance(w, httptest.NewRequest(http.MethodPost, "/api/instances", strings.NewReader(`{"auto_start":true}`)), provision)
	if w.Code != http.StatusInternalServerError || w.Body.String() != "{\"error\":\"failed to persist instance lifecycle\"}\n" {
		t.Fatalf("unpersisted auto-start reported success or storage details: HTTP %d %s", w.Code, w.Body.String())
	}
	inst.Status = instance.StatusCreated
	assertCodexHandlerLifecycle(t, s, inst, instance.StatusCreated)
	// A stale adapter also stays held until an explicit start can persist.
	a := discovery.NewAgent(adapter.DiscoveredAgent{InstanceID: inst.ID, Name: inst.Name,
		Framework: inst.Framework, ConfigPath: inst.ConfigPath}).(*adapter.CodexAdapter)
	if ch, err := a.StreamMailboxAttempt(t.Context(), "fixture work", "mailbox", "unpersisted-start"); ch != nil || !errors.Is(err, adapter.ErrMailboxStopped) {
		t.Fatalf("failed auto-start left stale adapter admitting: %v %v", ch, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s.mux.HandleFunc("POST /api/instances/{id}/{action}", s.handleInstanceAction)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/instances/"+inst.ID+"/start", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("explicit start retry: HTTP %d %s", w.Code, w.Body.String())
	}
	assertCodexHandlerLifecycle(t, s, inst, instance.StatusRunning)
}

func TestCodexCreateAutoStartPersistenceFailureDrainsAdmittedTurn(t *testing.T) {
	for _, mode := range []string{"mailbox", "interactive"} {
		t.Run(mode, func(t *testing.T) {
			s, inst := codexHandlerFixture(t, instance.StatusCreated)
			if err := os.WriteFile(os.Getenv("EYRIE_CODEX_BINARY"), []byte(codexMailboxStopFixture), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(filepath.Dir(inst.ConfigPath), "workspace"), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("EYRIE_CODEX_INTERRUPT_FIXTURE", filepath.Join(t.TempDir(), "interrupt.json"))
			a := discovery.NewAgent(adapter.DiscoveredAgent{InstanceID: inst.ID, Name: inst.Name,
				Framework: inst.Framework, ConfigPath: inst.ConfigPath}).(*adapter.CodexAdapter)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var ch <-chan adapter.ChatEvent
			var err error
			// Metadata exposed by provisioning can already have a turn admitted
			// before create reaches its lifecycle lock. Rollback must reap it.
			if mode == "mailbox" {
				ch, err = a.StreamMailboxAttempt(ctx, "fixture work", "mailbox", "create-failure")
			} else {
				ch, err = a.StreamMessage(ctx, "fixture work", "interactive")
			}
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				for range ch {
				}
			}()
			t.Cleanup(func() { cancel(); <-done })
			dir := s.instanceStore.Dir(inst.ID)
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			provision := func(instance.CreateRequest, *persona.Persona) (*instance.Instance, error) { return &inst, nil }
			w := httptest.NewRecorder()
			s.createInstance(w, httptest.NewRequest(http.MethodPost, "/api/instances", strings.NewReader(`{"auto_start":true}`)), provision)
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("unpersisted start: HTTP %d %s", w.Code, w.Body.String())
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("rollback left admitted turn running")
			}
			status, err := a.Status(t.Context())
			if err != nil || status.BusyState != "idle" {
				t.Fatalf("rollback did not release run slot: %+v %v", status, err)
			}
			if ch, err := a.StreamMailboxAttempt(t.Context(), "fixture retry", "other-session", "after-rollback"); ch != nil || !errors.Is(err, adapter.ErrMailboxStopped) {
				t.Fatalf("rollback did not close registration: %v %v", ch, err)
			}
			inst.Status = instance.StatusCreated
			assertCodexHandlerLifecycle(t, s, inst, instance.StatusCreated)
		})
	}
}
