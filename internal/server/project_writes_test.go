package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/manager"
	"github.com/Audacity88/eyrie-router/internal/persona"
	"github.com/Audacity88/eyrie-router/internal/project"
)

func projectWriteFixture(t *testing.T) (*Server, *project.Project) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	ps, err := project.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	is, err := instance.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	cs, err := project.NewChatStore()
	if err != nil {
		t.Fatal(err)
	}
	p, err := ps.Create(project.CreateRequest{Name: "original"})
	if err != nil {
		t.Fatal(err)
	}
	return &Server{projectStore: ps, instanceStore: is, chatStore: cs, events: NewEventBus()}, p
}

func TestProjectWriteCreateCaptainReconciliation(t *testing.T) {
	for _, mode := range []string{"unrelated-edits", "replacement", "persistence-failure", "cleanup-failure", "deleted-project"} {
		t.Run(mode, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			p.OrchestratorID = "original-captain"
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			projectDir := filepath.Join(os.Getenv("HOME"), ".eyrie", "projects")
			var created *instance.Instance
			provision := func(req instance.CreateRequest, pers *persona.Persona) (*instance.Instance, error) {
				var err error
				created, err = instance.NewProvisioner(s.instanceStore).Provision(req, pers)
				if err != nil {
					return nil, err
				}
				// Intervene after the handler's project read and provisioning,
				// before its captain link. Only temporary embedded instances exist.
				fresh, err := s.projectStore.Get(p.ID)
				if err != nil {
					t.Fatal(err)
				}
				fresh.Name = "concurrent name"
				if mode == "replacement" {
					fresh.OrchestratorID = "replacement-captain"
				}
				if err := s.projectStore.Save(*fresh); err != nil {
					t.Fatal(err)
				}
				if err := s.projectStore.AddAgent(p.ID, "concurrent-worker"); err != nil {
					t.Fatal(err)
				}
				b := serverTargetFixture()
				b.ProjectID = p.ID
				fresh, err = s.projectStore.Get(p.ID)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := s.projectStore.SetTargetBindings(p.ID, fresh.Revision, []project.TargetBinding{b}, nil); err != nil {
					t.Fatal(err)
				}
				if mode == "persistence-failure" || mode == "cleanup-failure" {
					if err := os.Chmod(projectDir, 0500); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(projectDir, 0755) })
				}
				if mode == "cleanup-failure" {
					dir := s.instanceStore.Dir(created.ID)
					if err := os.Chmod(dir, 0500); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(dir, 0755) })
				}
				if mode == "deleted-project" {
					if err := s.projectStore.Delete(p.ID); err != nil {
						t.Fatal(err)
					}
				}
				return created, nil
			}
			events := s.events.Subscribe(p.ID)
			defer s.events.Unsubscribe(p.ID, events)
			// Request auto-start on failures to verify linkage rejects before it.
			autoStart := mode != "unrelated-edits"
			body, err := json.Marshal(instance.CreateRequest{Name: "new-captain", Framework: "embedded", HierarchyRole: instance.RoleCaptain, ProjectID: p.ID, AutoStart: &autoStart})
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			s.createInstance(w, httptest.NewRequest("POST", "/api/instances", strings.NewReader(string(body))), provision)
			wantStatus := http.StatusInternalServerError
			if mode == "unrelated-edits" {
				wantStatus = http.StatusCreated
			} else if mode == "replacement" {
				wantStatus = http.StatusConflict
			}
			if w.Code != wantStatus {
				t.Fatalf("create: %d %s, want %d", w.Code, w.Body.String(), wantStatus)
			}
			got, err := s.projectStore.Get(p.ID)
			if mode == "deleted-project" {
				if !errors.Is(err, project.ErrNotFound) {
					t.Fatalf("deleted project restored: %+v, %v", got, err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				wantCaptain := "original-captain"
				if mode == "replacement" {
					wantCaptain = "replacement-captain"
				} else if mode == "unrelated-edits" {
					wantCaptain = created.ID
				}
				if got.Name != "concurrent name" || got.OrchestratorID != wantCaptain ||
					!reflect.DeepEqual(got.RoleAgentIDs, []string{"concurrent-worker"}) || len(got.TargetBindings) != 1 {
					t.Fatalf("creation lost intervening fields: %+v", got)
				}
			}
			messages, err := s.chatStore.Messages(p.ID, 0)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "unrelated-edits" {
				if len(events) != 1 || len(messages) != 1 {
					t.Fatal("successful creation did not publish effects")
				}
				if _, err := s.instanceStore.Get(created.ID); err != nil {
					t.Fatalf("linked instance missing: %v", err)
				}
				return
			}
			var response struct {
				Error         string `json:"error"`
				InstanceID    string `json:"instance_id"`
				CaptainLinked *bool  `json:"captain_linked"`
				Cleanup       string `json:"cleanup"`
				Recovery      string `json:"recovery"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if response.Error == "" || response.InstanceID != created.ID || response.CaptainLinked == nil || *response.CaptainLinked ||
				response.Recovery == "" || len(events) != 0 || len(messages) != 0 || created.Status != instance.StatusCreated {
				t.Fatalf("failed link reported success or started instance: %s", w.Body.String())
			}
			if mode == "cleanup-failure" {
				if response.Cleanup != "failed" {
					t.Fatalf("cleanup failure hidden: %s", w.Body.String())
				}
				if _, err := os.Stat(s.instanceStore.Dir(created.ID)); err != nil {
					t.Fatalf("failed cleanup fixture missing: %v", err)
				}
			} else {
				if response.Cleanup != "deleted" {
					t.Fatalf("cleanup outcome missing: %s", w.Body.String())
				}
				if _, err := os.Stat(s.instanceStore.Dir(created.ID)); !os.IsNotExist(err) {
					t.Fatalf("unlinked instance files remain: %v", err)
				}
			}
		})
	}
}

func addProjectWriteInstance(t *testing.T, s *Server, p *project.Project, id string) {
	t.Helper()
	// Embedded lifecycle management has no external process. These fixtures
	// cannot reach a service even when the production delete handler is used.
	if err := s.instanceStore.Save(instance.Instance{ID: id, Name: id, Framework: "embedded", Status: instance.StatusStopped}); err != nil {
		t.Fatal(err)
	}
	if err := s.projectStore.AddAgent(p.ID, id); err != nil {
		t.Fatal(err)
	}
}

func TestProjectWriteResetPreservesInterveningEdits(t *testing.T) {
	for _, lookupFailure := range []bool{false, true} {
		name := "success"
		if lookupFailure {
			name = "partial-failure"
		}
		t.Run(name, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			addProjectWriteInstance(t, s, p, "removed")
			if err := s.projectStore.AddAgent(p.ID, "already-missing"); err != nil {
				t.Fatal(err)
			}
			if lookupFailure {
				addProjectWriteInstance(t, s, p, "failed")
				if err := os.WriteFile(filepath.Join(s.instanceStore.Dir("failed"), "instance.json"), []byte("invalid fixture"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			b := serverTargetFixture()
			b.ProjectID = p.ID
			stopCalls := 0
			stop := func(context.Context, string, string, manager.LifecycleAction) error {
				stopCalls++
				fresh, err := s.projectStore.Get(p.ID)
				if err != nil {
					return err
				}
				fresh.Name = "concurrent name"
				if err := s.projectStore.Save(*fresh); err != nil {
					return err
				}
				fresh, err = s.projectStore.Get(p.ID)
				if err != nil {
					return err
				}
				if _, err := s.projectStore.SetTargetBindings(p.ID, fresh.Revision, []project.TargetBinding{b}, nil); err != nil {
					return err
				}
				return s.projectStore.AddAgent(p.ID, "concurrent-worker")
			}
			events := s.events.Subscribe(p.ID)
			defer s.events.Unsubscribe(p.ID, events)
			r := httptest.NewRequest("POST", "/reset", nil)
			r.SetPathValue("id", p.ID)
			w := httptest.NewRecorder()
			s.resetProject(w, r, func(context.Context) discovery.Result { return discovery.Result{} }, stop)
			wantStatus := http.StatusOK
			wantRoster := []string{"concurrent-worker"}
			if lookupFailure {
				wantStatus = http.StatusInternalServerError
				wantRoster = []string{"failed", "concurrent-worker"}
			}
			if w.Code != wantStatus || stopCalls != 1 {
				t.Fatalf("reset: %d %s, stop calls %d", w.Code, w.Body.String(), stopCalls)
			}
			got, err := s.projectStore.Get(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Name != "concurrent name" || len(got.TargetBindings) != 1 ||
				got.TargetBindings[0].AgentID != b.AgentID || !reflect.DeepEqual(got.RoleAgentIDs, wantRoster) {
				t.Fatalf("reset lost concurrent fields or retained deleted entries: %+v", got)
			}
			if _, err := s.instanceStore.Get("removed"); !errors.Is(err, instance.ErrNotFound) {
				t.Fatalf("instance was not deleted: %v", err)
			}
			if lookupFailure && len(events) != 0 {
				t.Fatal("failed reset published success")
			}
		})
	}
}

func TestProjectWriteResetReconciliationFailure(t *testing.T) {
	s, p := projectWriteFixture(t)
	addProjectWriteInstance(t, s, p, "removed")
	r := httptest.NewRequest("POST", "/reset", nil)
	r.SetPathValue("id", p.ID)
	w := httptest.NewRecorder()
	stop := func(context.Context, string, string, manager.LifecycleAction) error {
		return os.WriteFile(filepath.Join(os.Getenv("HOME"), ".eyrie", "projects", p.ID+".json"), []byte("invalid fixture"), 0600)
	}
	s.resetProject(w, r, func(context.Context) discovery.Result { return discovery.Result{} }, stop)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("cleanup failure reported success: %d %s", w.Code, w.Body.String())
	}
	if _, err := s.instanceStore.Get("removed"); !errors.Is(err, instance.ErrNotFound) {
		t.Fatalf("test did not reach deletion before cleanup failed: %v", err)
	}
}

func TestProjectWriteDeletePreservesInterveningEdits(t *testing.T) {
	for _, captain := range []string{"removed", "replacement"} {
		t.Run(captain, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			addProjectWriteInstance(t, s, p, "removed")
			fresh, err := s.projectStore.Get(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			fresh.OrchestratorID = "removed"
			if err := s.projectStore.Save(*fresh); err != nil {
				t.Fatal(err)
			}
			listed, err := s.projectStore.List()
			if err != nil {
				t.Fatal(err)
			}
			// Intervene after deletion's List snapshot, before reference cleanup.
			fresh, err = s.projectStore.Get(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			fresh.Name, fresh.OrchestratorID = "concurrent name", captain
			if err := s.projectStore.Save(*fresh); err != nil {
				t.Fatal(err)
			}
			b := serverTargetFixture()
			b.ProjectID = p.ID
			fresh, err = s.projectStore.Get(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.projectStore.SetTargetBindings(p.ID, fresh.Revision, []project.TargetBinding{b}, nil); err != nil {
				t.Fatal(err)
			}
			if err := s.projectStore.AddAgent(p.ID, "concurrent-worker"); err != nil {
				t.Fatal(err)
			}
			if err := s.clearInstanceProjectReferences(listed, "removed"); err != nil {
				t.Fatal(err)
			}
			got, err := s.projectStore.Get(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantCaptain := captain
			if captain == "removed" {
				wantCaptain = ""
			}
			if got.Name != "concurrent name" || got.OrchestratorID != wantCaptain ||
				len(got.TargetBindings) != 1 || !reflect.DeepEqual(got.RoleAgentIDs, []string{"concurrent-worker"}) {
				t.Fatalf("delete cleanup lost concurrent edits: %+v", got)
			}
			r := httptest.NewRequest("DELETE", "/instance", nil)
			r.SetPathValue("id", "removed")
			w := httptest.NewRecorder()
			s.handleDeleteInstance(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("delete: %d %s", w.Code, w.Body.String())
			}
			if _, err := s.instanceStore.Get("removed"); !errors.Is(err, instance.ErrNotFound) {
				t.Fatalf("instance not deleted: %v", err)
			}
		})
	}
}

func TestProjectWriteDeleteCleanupFailure(t *testing.T) {
	s, p := projectWriteFixture(t)
	addProjectWriteInstance(t, s, p, "removed")
	listed, err := s.projectStore.List()
	if err != nil {
		t.Fatal(err)
	}
	projectPath := filepath.Join(os.Getenv("HOME"), ".eyrie", "projects", p.ID+".json")
	if err := os.WriteFile(projectPath, []byte("invalid fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.clearInstanceProjectReferences(listed, "removed"); err == nil {
		t.Fatal("reference cleanup ignored a read failure")
	}
	// Force List itself to fail, rather than allowing its existing malformed
	// record filtering to skip this fixture.
	if err := os.Rename(filepath.Dir(projectPath), filepath.Dir(projectPath)+"-backup"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Dir(projectPath), []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("DELETE", "/instance", nil)
	r.SetPathValue("id", "removed")
	w := httptest.NewRecorder()
	s.handleDeleteInstance(w, r)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("delete ignored cleanup failure: %d %s", w.Code, w.Body.String())
	}
	if _, err := s.instanceStore.Get("removed"); err != nil {
		t.Fatalf("instance deleted despite failed reference cleanup: %v", err)
	}
}

type projectWriteBody struct {
	io.Reader
	beforeRead func()
}

func (b *projectWriteBody) Read(p []byte) (int, error) {
	if b.beforeRead != nil {
		fn := b.beforeRead
		b.beforeRead = nil
		fn()
	}
	return b.Reader.Read(p)
}

func (b *projectWriteBody) Close() error { return nil }

func TestProjectWriteUpdatePreservesUnsubmittedFields(t *testing.T) {
	for _, sameField := range []bool{false, true} {
		name := "unrelated"
		if sameField {
			name = "same-field"
		}
		t.Run(name, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			b := serverTargetFixture()
			b.ProjectID = p.ID
			r := httptest.NewRequest("PUT", "/project", nil)
			r.SetPathValue("id", p.ID)
			r.Body = &projectWriteBody{Reader: strings.NewReader(`{"name":"edited"}`), beforeRead: func() {
				if _, err := s.projectStore.SetTargetBindings(p.ID, p.Revision, []project.TargetBinding{b}, nil); err != nil {
					t.Fatal(err)
				}
				if err := s.projectStore.AddAgent(p.ID, "concurrent-worker"); err != nil {
					t.Fatal(err)
				}
				fresh, err := s.projectStore.Get(p.ID)
				if err != nil {
					t.Fatal(err)
				}
				fresh.Goal = "concurrent goal"
				if sameField {
					fresh.Name = "winner"
				}
				if err := s.projectStore.Save(*fresh); err != nil {
					t.Fatal(err)
				}
			}}
			w := httptest.NewRecorder()
			s.updateProject(w, r, func(*project.Project) { t.Fatal("unexpected briefing") })
			wantStatus, wantName := http.StatusOK, "edited"
			if sameField {
				wantStatus, wantName = http.StatusConflict, "winner"
			}
			if w.Code != wantStatus {
				t.Fatalf("update: %d %s", w.Code, w.Body.String())
			}
			got, err := s.projectStore.Get(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Name != wantName || got.Goal != "concurrent goal" ||
				len(got.TargetBindings) != 1 || got.TargetBindings[0].AgentID != b.AgentID ||
				!reflect.DeepEqual(got.RoleAgentIDs, []string{"concurrent-worker"}) {
				t.Fatalf("update lost intervening fields: %+v", got)
			}
			if !sameField {
				var response project.Project
				if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(&response, got) {
					t.Fatalf("response differs from persisted project: %+v", response)
				}
			}
		})
	}
}

func TestProjectWriteCaptainEffectsAfterPersistence(t *testing.T) {
	for _, mode := range []string{"success", "unrelated", "conflict", "invalid", "storage-failure"} {
		t.Run(mode, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			body := `{"orchestrator_id":"proposed"}`
			if mode == "invalid" {
				body = `{"orchestrator_id":"proposed","progress":101}`
			}
			r := httptest.NewRequest("PUT", "/project", nil)
			r.SetPathValue("id", p.ID)
			r.Body = &projectWriteBody{Reader: strings.NewReader(body), beforeRead: func() {
				if mode == "unrelated" {
					if _, err := s.projectStore.SetTargetBindings(p.ID, p.Revision, nil, nil); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "conflict" {
					winner := "winner"
					if _, err := s.projectStore.UpdateFields(*p, project.FieldUpdates{OrchestratorID: &winner}); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "storage-failure" {
					// Replace only the fixture record with a directory so the
					// locked store read fails before persistence.
					path := filepath.Join(os.Getenv("HOME"), ".eyrie", "projects", p.ID+".json")
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
				}
			}}
			briefings := 0
			w := httptest.NewRecorder()
			s.updateProject(w, r, func(assigned *project.Project) {
				briefings++
				persisted, err := s.projectStore.Get(p.ID)
				if err != nil || persisted.OrchestratorID != assigned.OrchestratorID || persisted.Revision != assigned.Revision {
					t.Fatalf("briefing ran before persistence: %+v, %v", persisted, err)
				}
			})
			wantStatus, wantBriefings := http.StatusOK, 1
			if mode == "conflict" {
				wantStatus, wantBriefings = http.StatusConflict, 0
			} else if mode == "invalid" {
				wantStatus, wantBriefings = http.StatusBadRequest, 0
			} else if mode == "storage-failure" {
				wantStatus, wantBriefings = http.StatusInternalServerError, 0
			}
			messages, err := s.chatStore.Messages(p.ID, 0)
			if err != nil {
				t.Fatal(err)
			}
			if w.Code != wantStatus || briefings != wantBriefings || len(messages) != wantBriefings {
				t.Fatalf("assignment effects: status %d, briefings %d, messages %d", w.Code, briefings, len(messages))
			}
			if mode == "conflict" || mode == "invalid" {
				wantCaptain := ""
				if mode == "conflict" {
					wantCaptain = "winner"
				}
				persisted, err := s.projectStore.Get(p.ID)
				if err != nil || persisted.OrchestratorID != wantCaptain {
					t.Fatalf("rejected assignment was persisted: %+v, %v", persisted, err)
				}
			}
		})
	}
}
