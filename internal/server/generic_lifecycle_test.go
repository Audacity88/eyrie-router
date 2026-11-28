package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/manager"
	"github.com/Audacity88/eyrie-router/internal/persona"
	"github.com/Audacity88/eyrie-router/internal/project"
)

func TestProbeEYID1GenericStartBypassesBlockedBinding(t *testing.T) {
	for _, route := range []string{"instance", "agent-id", "agent-name"} {
		for _, action := range []string{"start", "restart"} {
			t.Run(route+"/"+action, func(t *testing.T) {
				s, p := projectWriteFixture(t)
				t.Setenv("OPENROUTER_API_KEY", "")
				path := filepath.Join(t.TempDir(), "config.json")
				if err := os.WriteFile(path, []byte(`{"provider":"openrouter","model":"model-alias","tools":[]}`), 0o600); err != nil {
					t.Fatal(err)
				}
				inst := instance.Instance{ID: "runtime-" + filepath.Base(filepath.Dir(path)), Name: "native-captain", Framework: adapter.FrameworkEmbedded, ConfigPath: path, Status: instance.StatusStopped}
				if err := s.instanceStore.Save(inst); err != nil {
					t.Fatal(err)
				}
				b := localCaptainBinding(t)
				b.ProjectID, b.RuntimeInstanceID, b.RuntimeAlias, b.Runtime = p.ID, inst.ID, inst.Name, inst.Framework
				b.ConfigPath, b.NativeThreadID, b.MachineID = path, "", b.MachineID+"-foreign"
				p.TargetBindings = []project.TargetBinding{b}
				if err := s.projectStore.Save(*p); err != nil {
					t.Fatal(err)
				}
				a := discovery.NewAgent(adapter.DiscoveredAgent{Name: inst.Name, InstanceID: inst.ID, Framework: inst.Framework, ConfigPath: path})
				t.Cleanup(func() { _ = a.Stop(context.Background()) })
				r := httptest.NewRequest("POST", "/target/launch", nil)
				r.SetPathValue("id", p.ID)
				r.SetPathValue("target", b.AgentID)
				r.SetPathValue("action", "launch")
				w := httptest.NewRecorder()
				s.handleProjectTargetAction(w, r)
				if w.Code != http.StatusConflict {
					t.Fatalf("target launch: %d %s", w.Code, w.Body.String())
				}
				r = httptest.NewRequest("POST", "/generic/"+action, nil)
				r.Header.Set("Origin", "http://localhost:7200")
				r.Header.Set("Sec-Fetch-Site", "same-origin")
				r.SetPathValue("action", action)
				w = httptest.NewRecorder()
				if route == "instance" {
					r.SetPathValue("id", inst.ID)
					s.handleInstanceAction(w, r)
				} else {
					ref := inst.ID
					if route == "agent-name" {
						ref = inst.Name
					}
					r.SetPathValue("name", ref)
					s.handleAgentAction(w, r)
				}
				stored, err := s.instanceStore.Get(inst.ID)
				if err != nil {
					t.Fatal(err)
				}
				if w.Code != http.StatusConflict || a.(*adapter.EmbeddedAdapter).IsRunning() || stored.Status != instance.StatusStopped {
					t.Fatalf("blocked binding bypass: HTTP %d, running=%v, status=%s", w.Code, a.(*adapter.EmbeddedAdapter).IsRunning(), stored.Status)
				}
			})
		}
	}
}

func TestGenericLifecycleIdentityAndStop(t *testing.T) {
	s, p := projectWriteFixture(t)
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(filepath.Dir(path), "alias.json")
	if err := os.Symlink(path, alias); err != nil {
		t.Fatal(err)
	}
	b := localCaptainBinding(t)
	b.ProjectID, b.ConfigPath = p.ID, path
	p.TargetBindings = []project.TargetBinding{b}
	if err := s.projectStore.Save(*p); err != nil {
		t.Fatal(err)
	}
	for _, d := range []adapter.DiscoveredAgent{
		{InstanceID: b.RuntimeInstanceID, Name: "renamed"},
		{InstanceID: discovery.ConfigInstanceID(path), Name: b.RuntimeAlias, ConfigPath: path},
		{InstanceID: "legacy-runtime", Name: "other-alias", ConfigPath: alias},
	} {
		for _, action := range []manager.LifecycleAction{manager.ActionStart, manager.ActionRestart} {
			if err := s.checkGenericLifecycle(d, action); !errors.Is(err, project.ErrTargetBlocked) {
				t.Fatalf("identity bypass for %+v: %v", d, err)
			}
		}
		if err := s.checkGenericLifecycle(d, manager.ActionStop); err != nil {
			t.Fatalf("stop denied: %v", err)
		}
	}
	// A duplicate native name is not proof that two runtimes share a binding.
	other := adapter.DiscoveredAgent{InstanceID: "other-instance", Name: b.RuntimeAlias, ConfigPath: filepath.Join(t.TempDir(), "config.json")}
	if err := s.checkGenericLifecycle(other, manager.ActionStart); err != nil {
		t.Fatalf("unbound same-name runtime refused: %v", err)
	}
	// Managed bindings need not record a config path. Their storage metadata
	// still protects the same config reached through a discovered ID.
	if err := s.instanceStore.Save(instance.Instance{ID: b.RuntimeInstanceID, Name: b.RuntimeAlias, ConfigPath: path}); err != nil {
		t.Fatal(err)
	}
	p, err := s.projectStore.Get(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	p.TargetBindings[0].ConfigPath = ""
	if err := s.projectStore.Save(*p); err != nil {
		t.Fatal(err)
	}
	if err := s.checkGenericLifecycle(adapter.DiscoveredAgent{InstanceID: discovery.ConfigInstanceID(alias), ConfigPath: alias}, manager.ActionRestart); !errors.Is(err, project.ErrTargetBlocked) {
		t.Fatalf("managed config alias bypass: %v", err)
	}
}

func TestGenericLifecycleSiblingPaths(t *testing.T) {
	for _, route := range []string{"agent-fallback", "commander", "create-auto-start", "legacy-brief"} {
		t.Run(route, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(`{"model":"model-alias"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			inst := instance.Instance{ID: "runtime-" + filepath.Base(filepath.Dir(path)), Name: "native-captain", Framework: adapter.FrameworkEmbedded, ConfigPath: path, Status: instance.StatusStopped}
			if route == "agent-fallback" {
				inst.Framework = "not-installed-fixture"
			}
			if err := s.instanceStore.Save(inst); err != nil {
				t.Fatal(err)
			}
			b := localCaptainBinding(t)
			b.ProjectID, b.RuntimeInstanceID, b.RuntimeAlias, b.ConfigPath = p.ID, inst.ID, inst.Name, path
			b.MachineID += "-foreign"
			p.TargetBindings = []project.TargetBinding{b}
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			switch route {
			case "agent-fallback":
				for _, ref := range []string{inst.ID, inst.Name} {
					for _, action := range []string{"start", "restart"} {
						r := httptest.NewRequest("POST", "/agents/action", nil)
						r.SetPathValue("name", ref)
						r.SetPathValue("action", action)
						w = httptest.NewRecorder()
						s.handleAgentAction(w, r)
						if w.Code != http.StatusConflict {
							t.Fatalf("fallback %s %s: %d %s", ref, action, w.Code, w.Body.String())
						}
					}
				}
			case "commander":
				if err := s.restartAgentByName(context.Background(), inst.ID); !errors.Is(err, project.ErrTargetBlocked) {
					t.Fatalf("commander bypass: %v", err)
				}
			case "create-auto-start":
				r := httptest.NewRequest("POST", "/instances", strings.NewReader(`{"auto_start":true}`))
				s.createInstance(w, r, func(instance.CreateRequest, *persona.Persona) (*instance.Instance, error) { return &inst, nil })
				var response struct{ Warning string }
				if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
				if w.Code != http.StatusCreated || !strings.Contains(response.Warning, project.ErrTargetBlocked.Error()) {
					t.Fatalf("auto-start bypass: %d %s", w.Code, w.Body.String())
				}
			case "legacy-brief":
				// The caller's project has no binding, but another project owns
				// this runtime. A legacy briefing must not bypass that binding.
				legacy, err := s.projectStore.Create(project.CreateRequest{Name: "legacy"})
				if err != nil {
					t.Fatal(err)
				}
				legacy.OrchestratorID = inst.ID
				if err := s.projectStore.Save(*legacy); err != nil {
					t.Fatal(err)
				}
				r := httptest.NewRequest("POST", "/brief", nil)
				r.SetPathValue("id", legacy.ID)
				s.briefCaptain(w, r, func(context.Context) discovery.Result { return discovery.Result{} },
					func(adapter.DiscoveredAgent) adapter.Agent { t.Fatal("refused start reached adapter"); return nil },
					func(context.Context, string, string, manager.LifecycleAction, []string) error {
						t.Fatal("refused start reached manager")
						return nil
					})
				if w.Code != http.StatusConflict {
					t.Fatalf("legacy briefing bypass: %d %s", w.Code, w.Body.String())
				}
			}
		})
	}
}

func TestGenericLifecycleBindingCheckFailure(t *testing.T) {
	s, _ := projectWriteFixture(t)
	d := adapter.DiscoveredAgent{InstanceID: "runtime"}
	dir := filepath.Join(os.Getenv("HOME"), ".eyrie", "projects")
	if err := os.Rename(dir, dir+"-backup"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, action := range []manager.LifecycleAction{manager.ActionStart, manager.ActionRestart} {
		if err := s.checkGenericLifecycle(d, action); !errors.Is(err, project.ErrTargetBlocked) {
			t.Fatalf("project read failure permitted %s: %v", action, err)
		}
	}
	if err := s.checkGenericLifecycle(d, manager.ActionStop); err != nil {
		t.Fatalf("project read failure blocked stop: %v", err)
	}
}
