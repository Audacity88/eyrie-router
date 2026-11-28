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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/manager"
	"github.com/Audacity88/eyrie-router/internal/persona"
)

// Exercise concurrent managed lifecycle routes. The fixture binary cannot
// execute, so checking admission never starts Codex.
func TestCodexConcurrentLifecycleStress(t *testing.T) {
	for _, routes := range [][2]string{{"agents", "agents"}, {"instances", "instances"}, {"agents", "instances"}, {"instances", "agents"}} {
		t.Run(routes[0]+"-stop/"+routes[1]+"-start", func(t *testing.T) {
			s, inst := codexHandlerFixture(t, instance.StatusRunning)
			s.mux.HandleFunc("POST /api/instances/{id}/{action}", s.handleInstanceAction)
			a := discovery.NewAgent(adapter.DiscoveredAgent{InstanceID: inst.ID, Name: inst.Name,
				Framework: inst.Framework, ConfigPath: inst.ConfigPath}).(*adapter.CodexAdapter)
			path := func(route, action string) string {
				key := inst.Name
				if route == "instances" {
					key = inst.ID
				}
				return "/api/" + route + "/" + key + "/" + action
			}
			for iteration := range 200 {
				gate := make(chan struct{})
				var wg sync.WaitGroup
				responses := [2]*httptest.ResponseRecorder{httptest.NewRecorder(), httptest.NewRecorder()}
				for i, action := range []string{"stop", "start"} {
					wg.Go(func() {
						<-gate
						s.mux.ServeHTTP(responses[i], httptest.NewRequest(http.MethodPost, path(routes[i], action), nil))
					})
				}
				close(gate)
				wg.Wait()
				for _, w := range responses {
					if w.Code != http.StatusOK {
						t.Fatalf("iteration %d: lifecycle HTTP %d %s", iteration, w.Code, w.Body.String())
					}
				}
				got, err := s.instanceStore.Get(inst.ID)
				if err != nil {
					t.Fatal(err)
				}
				ch, err := a.StreamMailboxAttempt(t.Context(), "fixture admission", "mailbox", "fixture-attempt")
				if ch != nil || err == nil {
					t.Fatal("non-executable fixture unexpectedly started a turn")
				}
				held := errors.Is(err, adapter.ErrMailboxStopped)
				if held != (got.Status == instance.StatusStopped) {
					t.Fatalf("iteration %d: persisted=%s admission held=%v: %v", iteration, got.Status, held, err)
				}
				if !held && !errors.Is(err, adapter.ErrMailboxNotAccepted) {
					t.Fatalf("iteration %d: unexpected fixture dispatch error: %v", iteration, err)
				}
			}
		})
	}
}

// Hold Stop inside turn/interrupt to force Start between the admission change
// and status persistence. Neither route may complete Start until Stop exits.
func TestProbeEYD1ConcurrentStopStartSplitsLifecycle(t *testing.T) {
	for _, stopRoute := range []string{"agents", "instances", "delete", "reset"} {
		for _, startRoute := range []string{"agents", "instances", "restart", "commander", "target"} {
			t.Run(stopRoute+"-stop/"+startRoute+"-start", func(t *testing.T) {
				// Bound runtimes launch through their project target. Generic routes use unbound runtimes.
				s, inst, p := codexCaptainFixture(t, startRoute == "target")
				destructive := stopRoute == "delete" || stopRoute == "reset"
				s.events = NewEventBus()
				s.mux.HandleFunc("DELETE /api/instances/{id}", s.handleDeleteInstance)
				s.mux.HandleFunc("POST /api/projects/{id}/reset", s.handleProjectReset)
				if stopRoute == "reset" {
					if err := s.projectStore.AddAgent(p.ID, inst.ID); err != nil {
						t.Fatal(err)
					}
				}
				s.mux.HandleFunc("POST /api/instances/{id}/{action}", s.handleInstanceAction)
				interruptPath := filepath.Join(t.TempDir(), "interrupt.json")
				releasePath := filepath.Join(t.TempDir(), "release")
				t.Setenv("EYRIE_CODEX_INTERRUPT_FIXTURE", interruptPath)
				t.Setenv("EYRIE_CODEX_RELEASE_FIXTURE", releasePath)
				fixture := strings.Replace(codexMailboxStopFixture,
					`printf '{"id":%s,"result":{}}`,
					`while [ ! -f "$EYRIE_CODEX_RELEASE_FIXTURE" ]; do sleep 0.01; done
            printf '{"id":%s,"result":{}}`, 1)
				if err := os.WriteFile(os.Getenv("EYRIE_CODEX_BINARY"), []byte(fixture), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(filepath.Dir(inst.ConfigPath), "workspace"), 0o700); err != nil {
					t.Fatal(err)
				}
				a := discovery.NewAgent(adapter.DiscoveredAgent{InstanceID: inst.ID, Name: inst.Name,
					Framework: inst.Framework, ConfigPath: inst.ConfigPath}).(*adapter.CodexAdapter)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				ch, err := a.StreamMailboxAttempt(ctx, "fixture work", "mailbox", "concurrent-stop")
				if err != nil {
					t.Fatal(err)
				}
				drained := make(chan struct{})
				go func() {
					defer close(drained)
					for range ch {
					}
				}()
				t.Cleanup(func() { cancel(); <-drained })
				stopPath := "/api/agents/" + inst.Name + "/stop"
				if stopRoute == "instances" {
					stopPath = "/api/instances/" + inst.ID + "/stop"
				}
				stopMethod := http.MethodPost
				if stopRoute == "delete" {
					stopPath, stopMethod = "/api/instances/"+inst.ID, http.MethodDelete
				}
				if stopRoute == "reset" {
					stopPath = "/api/projects/" + p.ID + "/reset"
				}
				stopDone := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					w := httptest.NewRecorder()
					s.mux.ServeHTTP(w, httptest.NewRequest(stopMethod, stopPath, nil).WithContext(ctx))
					stopDone <- w
				}()
				for {
					if _, err := os.Stat(interruptPath); err == nil {
						break
					}
					select {
					case <-ctx.Done():
						t.Fatal("Stop never reached fixture turn")
					case <-time.After(time.Millisecond):
					}
				}
				startDone := make(chan error, 1)
				go func() {
					if startRoute == "commander" {
						err := s.restartAgentByName(ctx, inst.Name)
						if destructive && err != nil && err.Error() == "failed to persist instance lifecycle" {
							err = nil
						}
						startDone <- err
						return
					}
					startPath := "/api/agents/" + inst.Name + "/start"
					if startRoute == "instances" {
						startPath = "/api/instances/" + inst.ID + "/start"
					}
					if startRoute == "target" {
						startPath = "/api/projects/" + p.ID + "/targets/" + p.OrchestratorID + "/launch"
					}
					if startRoute == "restart" {
						startPath = "/api/instances/" + inst.ID + "/restart"
					}
					w := httptest.NewRecorder()
					s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, startPath, nil).WithContext(ctx))
					wantCode := http.StatusOK
					if destructive {
						wantCode = http.StatusInternalServerError
					}
					if w.Code != wantCode {
						startDone <- errors.New(w.Body.String())
						return
					}
					startDone <- nil
				}()
				early := false
				select {
				case err := <-startDone:
					early = true
					if err != nil {
						t.Error(err)
					}
				case <-time.After(100 * time.Millisecond):
				}
				if err := os.WriteFile(releasePath, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				select {
				case w := <-stopDone:
					if w.Code != http.StatusOK {
						t.Fatalf("Stop HTTP %d %s", w.Code, w.Body.String())
					}
				case <-ctx.Done():
					t.Fatal("Stop did not finish")
				}
				if !early {
					select {
					case err := <-startDone:
						if err != nil {
							t.Fatal(err)
						}
					case <-ctx.Done():
						t.Fatal("Start did not finish after Stop")
					}
				}
				<-drained
				got, err := s.instanceStore.Get(inst.ID)
				if destructive {
					if !errors.Is(err, instance.ErrNotFound) {
						t.Fatalf("deleted instance remains: %+v %v", got, err)
					}
					if next, err := a.StreamMailboxAttempt(ctx, "stale fixture", "next-mailbox", "after-delete"); next != nil || !errors.Is(err, adapter.ErrMailboxStopped) {
						if next != nil {
							cancel()
							for range next {
							}
						}
						t.Fatalf("waiting Start reopened deleted admission: %v %v", next, err)
					}
					if st, err := a.Status(ctx); err != nil || st.BusyState != "idle" {
						t.Fatalf("deleted run slot retained: %+v %v", st, err)
					}
					if early {
						t.Fatal("Start completed while deletion was still changing lifecycle")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				// Check a stale adapter as well as persisted discovery eligibility.
				next, err := a.StreamMailboxAttempt(ctx, "fixture work", "next-mailbox", "after-start")
				if next != nil {
					cancel()
					for range next {
					}
				}
				held := errors.Is(err, adapter.ErrMailboxStopped)
				if held != (got.Status == instance.StatusStopped) {
					t.Errorf("split lifecycle: persisted=%s admission held=%v: %v", got.Status, held, err)
				}
				if early {
					t.Fatal("Start completed while Stop was still changing lifecycle")
				}
				if got.Status != instance.StatusRunning || held {
					t.Fatalf("serialized Start did not enable idle instance: %s %v", got.Status, err)
				}
				assertCodexHandlerLifecycle(t, s, inst, instance.StatusRunning)
			})
		}
	}
}

// Pausing after admission opens forces the opposite split: running metadata
// with held admission if Stop can overtake captain auto-start persistence.
func TestCodexCaptainStartSerializesWithStop(t *testing.T) {
	for _, bound := range []bool{false, true} {
		t.Run(map[bool]string{false: "unbound", true: "bound"}[bound], func(t *testing.T) {
			s, inst, p := codexCaptainFixture(t, bound)
			if err := s.instanceStore.UpdateStatus(inst.ID, instance.StatusStopped); err != nil {
				t.Fatal(err)
			}
			opened, release := make(chan struct{}), make(chan struct{})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			briefDone := make(chan struct{})
			go func() {
				defer close(briefDone)
				r := httptest.NewRequest(http.MethodPost, "/brief", nil).WithContext(ctx)
				r.SetPathValue("id", p.ID)
				s.briefCaptain(httptest.NewRecorder(), r, s.runDiscovery, func(d adapter.DiscoveredAgent) adapter.Agent {
					return &pausedCodexLifecycleStart{CodexAdapter: discovery.NewAgent(d).(*adapter.CodexAdapter), opened: opened, release: release}
				}, manager.ExecuteWithConfigEnv)
			}()
			select {
			case <-opened:
			case <-ctx.Done():
				t.Fatal("captain never opened admission")
			}
			stopDone := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				w := httptest.NewRecorder()
				s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/agents/"+inst.Name+"/stop", nil).WithContext(ctx))
				stopDone <- w
			}()
			early := false
			select {
			case w := <-stopDone:
				early = true
				if w.Code != http.StatusOK {
					t.Errorf("Stop HTTP %d %s", w.Code, w.Body.String())
				}
			case <-time.After(100 * time.Millisecond):
			}
			close(release)
			if !early {
				select {
				case w := <-stopDone:
					if w.Code != http.StatusOK {
						t.Fatalf("Stop HTTP %d %s", w.Code, w.Body.String())
					}
				case <-ctx.Done():
					t.Fatal("Stop did not finish after captain Start")
				}
			}
			cancel()
			<-briefDone
			if early {
				t.Error("Stop completed before captain Start persisted lifecycle")
			}
			assertCodexHandlerLifecycle(t, s, inst, instance.StatusStopped)
			a := discovery.NewAgent(adapter.DiscoveredAgent{InstanceID: inst.ID, Name: inst.Name,
				Framework: inst.Framework, ConfigPath: inst.ConfigPath})
			if ch, err := a.StreamMessage(t.Context(), "held fixture", "chat"); ch != nil || !errors.Is(err, adapter.ErrMailboxStopped) {
				t.Fatalf("stopped captain reopened admission: %v %v", ch, err)
			}
		})
	}
}

type pausedCodexLifecycleStart struct {
	*adapter.CodexAdapter
	opened  chan struct{}
	release chan struct{}
}

// Decode pauses after the handler's initial metadata read. A completed Stop
// or Delete must not be overwritten by that old snapshot when rename resumes.
func TestCodexRenamePreservesConcurrentLifecycle(t *testing.T) {
	for _, action := range []string{"stop", "delete"} {
		t.Run(action, func(t *testing.T) {
			s, inst, path := codexDeleteFixture(t, "delete")
			body := &pausedLifecycleBody{Reader: strings.NewReader(`{"name":"renamed-fixture"}`), entered: make(chan struct{}), release: make(chan struct{})}
			r := httptest.NewRequest(http.MethodPatch, "/update", body)
			r.SetPathValue("id", inst.ID)
			w := httptest.NewRecorder()
			done := make(chan struct{})
			go func() { defer close(done); s.handleUpdateInstance(w, r) }()
			<-body.entered
			if action == "stop" {
				stop := httptest.NewRecorder()
				s.mux.ServeHTTP(stop, httptest.NewRequest(http.MethodPost, "/api/agents/"+inst.Name+"/stop", nil))
				if stop.Code != http.StatusOK {
					t.Errorf("Stop HTTP %d %s", stop.Code, stop.Body.String())
				}
			} else if res := runCodexDeleteRoute(s, path); res.Code != http.StatusOK {
				t.Errorf("Delete HTTP %d %s", res.Code, res.Body.String())
			}
			close(body.release)
			<-done
			got, err := s.instanceStore.Get(inst.ID)
			if action == "delete" {
				if w.Code == http.StatusOK || !errors.Is(err, instance.ErrNotFound) {
					t.Fatalf("rename resurrected deleted metadata: HTTP %d %+v %v", w.Code, got, err)
				}
				return
			}
			if w.Code != http.StatusOK || err != nil || got.Name != "renamed-fixture" || got.Status != instance.StatusStopped {
				t.Fatalf("rename lost stopped state: HTTP %d %+v %v", w.Code, got, err)
			}
			inst.Name = got.Name
			assertCodexHandlerLifecycle(t, s, inst, instance.StatusStopped)
		})
	}
}

type pausedLifecycleBody struct {
	io.Reader
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *pausedLifecycleBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.entered); <-b.release })
	return b.Reader.Read(p)
}

func TestCodexAutoStartKeepsProvisionedIDAfterRename(t *testing.T) {
	s, inst := codexHandlerFixture(t, instance.StatusStopped)
	a := discovery.NewAgent(adapter.DiscoveredAgent{InstanceID: inst.ID, Name: inst.Name, Framework: inst.Framework, ConfigPath: inst.ConfigPath})
	other := inst
	other.ID = "replacement-fixture"
	b := discovery.NewAgent(adapter.DiscoveredAgent{InstanceID: other.ID, Name: other.Name, Framework: other.Framework, ConfigPath: other.ConfigPath})
	if err := a.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := b.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	provision := func(instance.CreateRequest, *persona.Persona) (*instance.Instance, error) {
		renamed := inst
		renamed.Name = "renamed-fixture"
		if err := s.instanceStore.Save(renamed); err != nil {
			return nil, err
		}
		if err := s.instanceStore.Save(other); err != nil {
			return nil, err
		}
		return &inst, nil
	}
	w := httptest.NewRecorder()
	s.createInstance(w, httptest.NewRequest(http.MethodPost, "/api/instances", strings.NewReader(`{"auto_start":true}`)), provision)
	if w.Code != http.StatusCreated {
		t.Fatalf("create HTTP %d %s", w.Code, w.Body.String())
	}
	if ch, err := a.StreamMessage(t.Context(), "fixture", "chat"); ch != nil || errors.Is(err, adapter.ErrMailboxStopped) {
		t.Fatalf("provisioned ID remained held: %v %v", ch, err)
	}
	if ch, err := b.StreamMessage(t.Context(), "fixture", "chat"); ch != nil || !errors.Is(err, adapter.ErrMailboxStopped) {
		t.Fatalf("auto-start reopened replacement ID: %v %v", ch, err)
	}
}

func TestCodexCaptainRollbackStopsExposedInstance(t *testing.T) {
	s, inst, p := codexCaptainFixture(t, false)
	interruptPath := filepath.Join(t.TempDir(), "interrupt.json")
	t.Setenv("EYRIE_CODEX_INTERRUPT_FIXTURE", interruptPath)
	if err := os.WriteFile(os.Getenv("EYRIE_CODEX_BINARY"), []byte(codexMailboxStopFixture), 0o700); err != nil {
		t.Fatal(err)
	}
	a := discovery.NewAgent(adapter.DiscoveredAgent{InstanceID: inst.ID, Name: inst.Name, Framework: inst.Framework, ConfigPath: inst.ConfigPath})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ch, err := a.StreamMessage(ctx, "exposed fixture", "chat")
	if err != nil {
		t.Fatal(err)
	}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for range ch {
		}
	}()
	t.Cleanup(func() { cancel(); <-drained })
	provision := func(instance.CreateRequest, *persona.Persona) (*instance.Instance, error) {
		// The created record became visible and was explicitly started before
		// provisioning returned. Another edit now makes captain linkage fail.
		fresh, err := s.projectStore.Get(p.ID)
		if err != nil {
			return nil, err
		}
		fresh.OrchestratorID = "replacement-captain"
		if err := s.projectStore.Save(*fresh); err != nil {
			return nil, err
		}
		return &inst, nil
	}
	body, err := json.Marshal(instance.CreateRequest{HierarchyRole: instance.RoleCaptain, ProjectID: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.createInstance(w, httptest.NewRequest(http.MethodPost, "/api/instances", strings.NewReader(string(body))), provision)
	if w.Code != http.StatusConflict {
		t.Fatalf("create HTTP %d %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(interruptPath); err != nil {
		t.Fatalf("rollback never interrupted exposed turn: %v", err)
	}
	select {
	case <-drained:
	case <-ctx.Done():
		t.Fatal("rollback left the exposed turn active")
	}
	if _, err := s.instanceStore.Get(inst.ID); !errors.Is(err, instance.ErrNotFound) {
		t.Fatalf("rollback retained metadata: %v", err)
	}
	if st, err := a.Status(t.Context()); err != nil || st.BusyState != "idle" {
		t.Fatalf("rollback retained run slot: %+v %v", st, err)
	}
	if next, err := a.StreamMessage(t.Context(), "stale fixture", "chat"); next != nil || !errors.Is(err, adapter.ErrMailboxStopped) {
		t.Fatalf("rollback reopened deleted ID: %v %v", next, err)
	}
}

func (a *pausedCodexLifecycleStart) Start(ctx context.Context) error {
	if err := a.CodexAdapter.Start(ctx); err != nil {
		return err
	}
	close(a.opened)
	select {
	case <-a.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
