package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/manager"
	"github.com/Audacity88/eyrie-router/internal/project"
)

func serverTargetFixture() project.TargetBinding {
	return project.TargetBinding{
		AgentID: "agent-1", DisplayName: "Captain", MachineID: "machine-a",
		Runtime: "codex", RuntimeInstanceID: "runtime-1", RuntimeAlias: "same-name",
		ProjectID: "project-1", NativeSessionID: "session-1", NativeThreadID: "thread-1",
		Role: "captain", Origin: "managed", ConfigModel: "model-alias", OfferingID: "offering-1",
		ModelMapping: project.ModelMapping{State: "mapped", Model: "exact-model"},
	}
}

func TestTargetRuntimeResolutionNeverUsesFirstNameMatch(t *testing.T) {
	b := serverTargetFixture()
	disc := discovery.Result{Agents: []discovery.AgentResult{
		{Agent: adapter.DiscoveredAgent{Name: b.RuntimeAlias, DisplayName: b.DisplayName, Framework: "codex", InstanceID: "wrong-runtime", ConfigPath: "/tmp/other/config.json"}, Alive: true},
		{Agent: adapter.DiscoveredAgent{Name: b.RuntimeAlias, DisplayName: b.DisplayName, Framework: "codex", InstanceID: b.RuntimeInstanceID, ConfigPath: "/tmp/managed/config.json"}, Alive: true},
	}}
	got, err := resolveBoundRuntime(b, disc)
	if err != nil || got.Agent.InstanceID != b.RuntimeInstanceID {
		t.Fatalf("got %+v %v", got, err)
	}
	disc.Agents = append(disc.Agents, disc.Agents[1])
	if _, err := resolveBoundRuntime(b, disc); !errors.Is(err, project.ErrTargetAmbiguous) {
		t.Fatalf("duplicate runtime: %v", err)
	}
	if _, err := resolveBoundRuntime(b, discovery.Result{Agents: disc.Agents[:1]}); !errors.Is(err, project.ErrTargetMissing) {
		t.Fatalf("name-only fallback: %v", err)
	}
	b.Origin, b.ConfigPath = "discovered", "/tmp/external/config.json"
	disc.Agents[0].Agent.InstanceID = ""
	disc.Agents[0].Agent.ConfigPath = "/tmp/default/config.json"
	disc.Agents[1].Agent.InstanceID = ""
	disc.Agents[1].Agent.ConfigPath = b.ConfigPath
	got, err = resolveBoundRuntime(b, discovery.Result{Agents: disc.Agents[:2]})
	if err != nil || got.Agent.ConfigPath != b.ConfigPath {
		t.Fatalf("external runtime collapsed: %+v %v", got, err)
	}
}

func TestTargetDiscoveredIDsPreserveApprovedAliasMapping(t *testing.T) {
	dir := t.TempDir()
	paths := []string{filepath.Join(dir, "legacy-a", "config.toml"), filepath.Join(dir, "legacy-b", "config.toml")}
	disc := discovery.Result{}
	for _, path := range paths {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("[gateway]\nport = 42617\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		disc.Agents = append(disc.Agents, discovery.AgentResult{Agent: adapter.DiscoveredAgent{
			Name: "zeroclaw", DisplayName: "Same Name", Framework: "zeroclaw",
			ConfigPath: path, InstanceID: discovery.ConfigInstanceID(path),
		}, Alive: true})
	}
	b := serverTargetFixture()
	b.Runtime, b.RuntimeAlias, b.Origin = "zeroclaw", "zeroclaw", "discovered"
	b.ConfigPath, b.RuntimeInstanceID = paths[1], disc.Agents[1].Agent.InstanceID
	b.AuthorAliases = []string{"approved-guest"}
	p := project.Project{ID: b.ProjectID, TargetBindings: []project.TargetBinding{b}}
	bound, err := p.ResolveTarget("approved-guest")
	if err != nil || bound.RuntimeInstanceID != b.RuntimeInstanceID {
		t.Fatalf("approved alias mapping changed: %v", err)
	}
	got, err := resolveBoundRuntime(*bound, disc)
	if err != nil || got.Agent.ConfigPath != paths[1] {
		t.Fatalf("duplicate native names collapsed: %v", err)
	}
	b.RuntimeInstanceID = disc.Agents[0].Agent.InstanceID
	if _, err := resolveBoundRuntime(b, disc); !errors.Is(err, project.ErrTargetMissing) {
		t.Fatal("mismatched ID and config path routed")
	}
	// Existing approved external bindings keep their explicit path selector.
	b.RuntimeInstanceID = "external-binding-before-EY-ID1"
	if _, err := resolveBoundRuntime(b, disc); err != nil {
		t.Fatalf("legacy external binding failed: %v", err)
	}
	link := filepath.Join(dir, "alias.toml")
	if err := os.Symlink(paths[1], link); err != nil {
		t.Fatal(err)
	}
	b.ConfigPath, b.RuntimeInstanceID = link, disc.Agents[1].Agent.InstanceID
	if _, err := resolveBoundRuntime(b, disc); err != nil {
		t.Fatalf("canonical config alias failed: %v", err)
	}
	disc.Agents = append(disc.Agents, disc.Agents[1])
	if _, err := resolveBoundRuntime(b, disc); !errors.Is(err, project.ErrTargetAmbiguous) {
		t.Fatal("duplicate binding match routed")
	}
	if got := resolveProjectParticipants(&project.Project{OrchestratorID: "zeroclaw", RoleAgentIDs: []string{"zeroclaw"}}, disc, nil); len(got) != 0 {
		t.Fatal("legacy project chat selected a duplicate name")
	}
}

type targetAdapterSpy struct {
	adapter.Agent
	model           string
	session, thread string
	sentSession     string
	calls           int
	statusCalls     int
	starts          int
}

func (a *targetAdapterSpy) Status(context.Context) (*adapter.AgentStatus, error) {
	a.statusCalls++
	return &adapter.AgentStatus{Model: a.model}, nil
}

func (a *targetAdapterSpy) Start(context.Context) error {
	a.starts++
	return nil
}
func (a *targetAdapterSpy) CheckTargetSession(session, thread string) error {
	if session != a.session || thread != a.thread {
		return errors.New("thread changed")
	}
	return nil
}

func (a *targetAdapterSpy) StreamMessage(_ context.Context, _ string, session string) (<-chan adapter.ChatEvent, error) {
	a.sentSession = session
	a.calls++
	ch := make(chan adapter.ChatEvent)
	close(ch)
	return ch, nil
}

func TestTargetPreflightRefusesModelAndThreadDrift(t *testing.T) {
	b := serverTargetFixture()
	a := &targetAdapterSpy{model: b.ConfigModel, session: b.NativeSessionID, thread: b.NativeThreadID}
	if _, err := streamTargetMessage(context.Background(), b, a, "bounded task"); err != nil {
		t.Fatal(err)
	}
	if a.calls != 1 || a.sentSession != b.NativeSessionID {
		t.Fatal("message did not use the bound native session")
	}
	a.model = "different-model"
	if _, err := streamTargetMessage(context.Background(), b, a, "bounded task"); !errors.Is(err, project.ErrTargetBlocked) {
		t.Fatal("model drift allowed")
	}
	a.model, a.thread = b.ModelMapping.Model, "different-thread"
	if _, err := streamTargetMessage(context.Background(), b, a, "bounded task"); !errors.Is(err, project.ErrTargetBlocked) {
		t.Fatal("thread drift allowed")
	}
	if a.calls != 1 {
		t.Fatal("preflight failure sent a message")
	}
}

// Keep the real Codex reload and launch path, changing the saved config only
// after its cached model/thread preflight succeeds.
type reloadTargetAdapter struct {
	*adapter.CodexAdapter
	afterCheck  func()
	afterStatus func()
}

func (a *reloadTargetAdapter) Status(ctx context.Context) (*adapter.AgentStatus, error) {
	status, err := a.CodexAdapter.Status(ctx)
	if err == nil && a.afterStatus != nil {
		a.afterStatus()
	}
	return status, err
}

func (a *reloadTargetAdapter) CheckTargetSession(session, thread string) error {
	if err := a.CodexAdapter.CheckTargetSession(session, thread); err != nil {
		return err
	}
	a.afterCheck()
	return nil
}

func TestBoundCodexPathsRefuseReloadDrift(t *testing.T) {
	for _, path := range []string{"wake", "participant", "stream briefing", "background briefing"} {
		for _, drift := range []string{"reset", "remap", "model", "added thread"} {
			t.Run(path+"/"+drift, func(t *testing.T) {
				dir := t.TempDir()
				t.Setenv("HOME", dir)
				binary := filepath.Join(dir, "fake-codex")
				if err := os.WriteFile(binary, []byte("#!/bin/sh\nprintf started > launched\nexec /bin/sleep 10\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				b := localCaptainBinding(t)
				b.ConfigPath = filepath.Join(dir, "config.json")
				cfg := map[string]any{"binary_path": binary, "cwd": dir, "codex_home": filepath.Join(dir, "runtime"),
					"model": b.ConfigModel, "threads": map[string]string{b.NativeSessionID: b.NativeThreadID}}
				if drift == "added thread" {
					b.NativeThreadID = ""
					delete(cfg, "threads")
				}
				writeConfig := func() {
					t.Helper()
					data, err := json.Marshal(cfg)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(b.ConfigPath, data, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				writeConfig()
				real := adapter.NewCodexAdapter(b.RuntimeInstanceID, b.RuntimeAlias, b.ConfigPath, dir)
				a := &reloadTargetAdapter{CodexAdapter: real, afterCheck: func() {
					switch drift {
					case "reset":
						other := adapter.NewCodexAdapter(b.RuntimeInstanceID, b.RuntimeAlias, b.ConfigPath, dir)
						if err := other.ResetSession(context.Background(), b.NativeSessionID); err != nil {
							t.Fatal(err)
						}
					case "remap":
						cfg["threads"] = map[string]string{b.NativeSessionID: "other-thread"}
						writeConfig()
					case "model":
						cfg["model"] = "other-model"
						writeConfig()
					}
				}}
				if drift == "added thread" {
					a.afterStatus = func() {
						cfg["threads"] = map[string]string{b.NativeSessionID: "added-thread"}
						writeConfig()
					}
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				var err error
				switch path {
				case "wake":
					_, err = streamTargetMessage(ctx, b, a, "task")
				case "participant":
					proj := &project.Project{ID: b.ProjectID}
					p := projectParticipant{binding: &b, agent: adapter.DiscoveredAgent{Framework: b.Runtime,
						Name: b.RuntimeAlias, InstanceID: b.RuntimeInstanceID, ConfigPath: b.ConfigPath}}
					_, err = sendParticipantWithContext(ctx, proj, p, a, adapter.ContextMessage{Delta: "task", Full: "brief"})
				case "stream briefing":
					err = streamCaptainBriefing(ctx, &b, a, b.AgentID, "brief", NewDiscardSSEWriter())
				case "background briefing":
					err = sendCaptainBriefing(ctx, &b, a, "brief")
				}
				if !errors.Is(err, project.ErrTargetBlocked) || !errors.Is(err, adapter.ErrCodexTargetChanged) {
					t.Fatalf("dispatch refusal = %v", err)
				}
				if _, err := os.Stat(filepath.Join(dir, "launched")); !os.IsNotExist(err) {
					t.Fatal("drift launched the fake runtime")
				}
			})
		}
	}
}

func TestTargetHandlersPersistAndRejectBeforeDiscovery(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store, err := project.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	p, err := store.Create(project.CreateRequest{Name: "routing"})
	if err != nil {
		t.Fatal(err)
	}
	b := serverTargetFixture()
	b.ProjectID = p.ID
	b.MachineID, err = os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	b.Origin, b.ConfigPath = "track-only", "/tmp/external/config.json"
	s := &Server{projectStore: store}
	// No discovery, adapter or service can be reached by the refused requests.
	call := func(method, path, body string, fn http.HandlerFunc) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.SetPathValue("id", p.ID)
		w := httptest.NewRecorder()
		fn(w, r)
		return w
	}
	req := map[string]any{"expected_revision": p.Revision, "bindings": []project.TargetBinding{b}, "catalog_offerings": []project.CatalogOffering{{ID: b.OfferingID, Runtime: b.Runtime, Model: b.ModelMapping.Model, ConfigAliases: []string{b.ConfigModel}}}}
	data, _ := json.Marshal(req)
	w := call("PUT", "/targets", string(data), s.handleSetProjectTargets)
	if w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	freshStore, _ := project.NewStore()
	s.projectStore = freshStore
	got, _ := freshStore.Get(p.ID)
	if !reflect.DeepEqual(got.TargetBindings, []project.TargetBinding{b}) {
		t.Fatalf("restart binding: %+v", got.TargetBindings)
	}
	for _, ref := range []string{b.AgentID, "missing", b.DisplayName} {
		for _, action := range []string{"wake", "launch"} {
			r := httptest.NewRequest("POST", "/target-action", strings.NewReader(`{"message":"bounded task"}`))
			r.SetPathValue("id", p.ID)
			r.SetPathValue("target", ref)
			r.SetPathValue("action", action)
			w := httptest.NewRecorder()
			s.handleProjectTargetAction(w, r)
			if w.Code != http.StatusConflict {
				t.Fatalf("%s %s: %d", action, ref, w.Code)
			}
		}
	}
	w = call("PUT", "/targets", `{}`, s.handleSetProjectTargets)
	if w.Code != http.StatusBadRequest {
		t.Fatal("missing map silently cleared bindings")
	}
	data, _ = json.Marshal(map[string]any{"expected_revision": got.Revision, "bindings": []project.TargetBinding{}})
	w = call("PUT", "/targets", string(data), s.handleSetProjectTargets)
	if w.Code != http.StatusOK {
		t.Fatal("explicit clear failed")
	}
}

func TestTargetReplacementRevisionContract(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "new-project"
		if legacy {
			name = "legacy-project"
		}
		t.Run(name, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			projectPath := filepath.Join(os.Getenv("HOME"), ".eyrie", "projects", p.ID+".json")
			if legacy {
				data, err := os.ReadFile(projectPath)
				if err != nil {
					t.Fatal(err)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(data, &fields); err != nil {
					t.Fatal(err)
				}
				delete(fields, "revision")
				data, _ = json.Marshal(fields)
				if err := os.WriteFile(projectPath, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			call := func(method, body string, handler http.HandlerFunc) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, "/api/projects/"+p.ID+"/targets", strings.NewReader(body))
				r.SetPathValue("id", p.ID)
				w := httptest.NewRecorder()
				handler(w, r)
				return w
			}
			read := func() project.Project {
				w := call("GET", "", s.handleGetProject)
				var got project.Project
				if w.Code != http.StatusOK {
					t.Fatalf("GET: %d %s", w.Code, w.Body.String())
				}
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				return got
			}
			first, second := read(), read()
			b := serverTargetFixture()
			b.ProjectID = p.ID
			u := b
			u.AgentID, u.ConfigModel = "unmapped-agent", "unknown-model"
			u.ModelMapping = project.ModelMapping{State: "unmapped"}
			body, _ := json.Marshal(map[string]any{
				"expected_revision": first.Revision,
				"bindings":          []project.TargetBinding{b, u},
				"catalog_offerings": []project.CatalogOffering{{ID: b.OfferingID, Runtime: b.Runtime, Model: b.ModelMapping.Model, ConfigAliases: []string{b.ConfigModel}}},
			})
			w := call("PUT", string(body), s.handleSetProjectTargets)
			var saved project.Project
			if w.Code != http.StatusOK {
				t.Fatalf("PUT: %d %s", w.Code, w.Body.String())
			}
			if err := json.Unmarshal(w.Body.Bytes(), &saved); err != nil {
				t.Fatal(err)
			}
			if saved.Revision != first.Revision+1 || !reflect.DeepEqual(saved.TargetBindings, []project.TargetBinding{b, u}) ||
				!reflect.DeepEqual(saved.UnmappedConfigModels, []string{u.ConfigModel}) || !reflect.DeepEqual(saved, read()) {
				t.Fatalf("replacement/GET did not return the saved revision and mapping: %+v", saved)
			}
			stale, _ := json.Marshal(map[string]any{"expected_revision": second.Revision, "bindings": []project.TargetBinding{b}})
			for _, tc := range []struct {
				name, body string
				status     int
			}{
				{"missing", `{"bindings":[]}`, http.StatusBadRequest},
				{"null", `{"expected_revision":null,"bindings":[]}`, http.StatusBadRequest},
				{"negative", `{"expected_revision":-1,"bindings":[]}`, http.StatusBadRequest},
				{"string", `{"expected_revision":"1","bindings":[]}`, http.StatusBadRequest},
				{"fraction", `{"expected_revision":1.5,"bindings":[]}`, http.StatusBadRequest},
				{"overflow", `{"expected_revision":18446744073709551616,"bindings":[]}`, http.StatusBadRequest},
				{"stale projection", string(stale), http.StatusConflict},
			} {
				t.Run(tc.name, func(t *testing.T) {
					before, err := os.ReadFile(projectPath)
					if err != nil {
						t.Fatal(err)
					}
					w := call("PUT", tc.body, s.handleSetProjectTargets)
					if w.Code != tc.status {
						t.Fatalf("got %d, want %d: %s", w.Code, tc.status, w.Body.String())
					}
					after, err := os.ReadFile(projectPath)
					if err != nil {
						t.Fatal(err)
					}
					if string(before) != string(after) {
						t.Fatal("rejected replacement changed persisted bindings, model projection or revision")
					}
				})
			}
			// Two clients race with the same freshly read revision. Exactly one
			// may clear the map, even when both replacements are identical.
			fresh := read()
			body, _ = json.Marshal(map[string]any{"expected_revision": fresh.Revision, "bindings": []project.TargetBinding{}})
			start := make(chan struct{})
			statuses := make(chan int, 2)
			var wg sync.WaitGroup
			for i := 0; i < 2; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					statuses <- call("PUT", string(body), s.handleSetProjectTargets).Code
				}()
			}
			close(start)
			wg.Wait()
			a, c := <-statuses, <-statuses
			if !((a == http.StatusOK && c == http.StatusConflict) || (c == http.StatusOK && a == http.StatusConflict)) {
				t.Fatalf("same-revision replacements: %d, %d", a, c)
			}
			cleared := read()
			if cleared.Revision != fresh.Revision+1 || len(cleared.TargetBindings) != 0 || len(cleared.UnmappedConfigModels) != 0 {
				t.Fatalf("explicit empty replacement failed: %+v", cleared)
			}
		})
	}
}

func TestTargetLaunchForwardsVaultEnvironmentSource(t *testing.T) {
	b := serverTargetFixture()
	b.Runtime, b.NativeThreadID = adapter.FrameworkZeroClaw, ""
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("default_model = \"model-alias\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Use a non-credential marker to test the EnvSlice supplier contract.
	wantEnv := []string{"EYRIE_TARGET_TEST=present"}
	sourceCalls, launches := 0, 0
	environment := func() []string { sourceCalls++; return wantEnv }
	execute := func(_ context.Context, runtime, configPath string, action manager.LifecycleAction, env []string) error {
		launches++
		if runtime != b.Runtime || configPath != path || action != manager.ActionStart || !reflect.DeepEqual(env, wantEnv) {
			t.Fatal("launch dropped its config, action or supplied environment")
		}
		return nil
	}
	if err := launchTarget(context.Background(), b, path, &targetAdapterSpy{}, environment, execute); err != nil {
		t.Fatal(err)
	}
	if sourceCalls != 1 || launches != 1 {
		t.Fatal("environment source or launch was not called exactly once")
	}
	// A server without a vault still uses the same manager path with nil extras.
	if err := launchTarget(context.Background(), b, path, &targetAdapterSpy{}, nil,
		func(_ context.Context, _, _ string, _ manager.LifecycleAction, env []string) error {
			if env != nil {
				t.Fatal("no-vault launch supplied an environment")
			}
			return nil
		}); err != nil {
		t.Fatal(err)
	}
}

func TestTargetLaunchChecksDiskModelInsteadOfRunningModel(t *testing.T) {
	b := serverTargetFixture()
	b.Runtime, b.NativeThreadID = adapter.FrameworkZeroClaw, ""
	path := filepath.Join(t.TempDir(), "config.toml")
	a := &targetAdapterSpy{model: b.ConfigModel} // the old daemon still reports model A
	launches, sourceCalls := 0, 0
	execute := func(context.Context, string, string, manager.LifecycleAction, []string) error { launches++; return nil }
	environment := func() []string { sourceCalls++; return nil }
	for _, content := range []string{
		"default_model = \"changed-model\"\n",         // launch would use model B
		"[nested]\ndefault_model = \"model-alias\"\n", // no top-level model
		"default_model = [\"model-alias\"]\n",         // wrong type
		"default_model = \"unterminated\n",            // malformed config
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := launchTarget(context.Background(), b, path, a, environment, execute); !errors.Is(err, project.ErrTargetBlocked) {
			t.Fatal("unsafe launch config was accepted")
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := launchTarget(context.Background(), b, path, a, environment, execute); !errors.Is(err, project.ErrTargetBlocked) {
		t.Fatal("missing launch config was accepted")
	}
	if launches != 0 || sourceCalls != 0 || a.statusCalls != 0 || a.starts != 0 {
		t.Fatal("rejected launch reached status, environment or execution")
	}
	// Disk A is safe to launch even if the old daemon reports a different model.
	if err := os.WriteFile(path, []byte("default_model = 'exact-model' # bound model\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.model = "old-model"
	if err := launchTarget(context.Background(), b, path, a, environment, execute); err != nil {
		t.Fatal(err)
	}
	if launches != 1 || a.statusCalls != 0 {
		t.Fatal("launch still relied on the live daemon's model")
	}
}

func TestTargetLaunchConfigFormats(t *testing.T) {
	for _, tc := range []struct{ runtime, content string }{
		{adapter.FrameworkCodex, `{"model":"model-alias"}`},
		{adapter.FrameworkEmbedded, `{"model":"model-alias"}`},
		{adapter.FrameworkOpenClaw, `{"agents":{"defaults":{"model":{"primary":"model-alias"}}}}`},
		{adapter.FrameworkOpenClaw, `{"model":"model-alias"}`}, // provisioned config
		{adapter.FrameworkPicoClaw, `{"model":{"default":"model-alias"}}`},
		{adapter.FrameworkPicoClaw, `{"agents":{"defaults":{"model_name":"model-alias"}}}`}, // provisioned config
		{adapter.FrameworkHermes, "model:\n  default: model-alias\n"},
		{adapter.FrameworkHermes, "model: model-alias\n"}, // provisioned config
	} {
		t.Run(tc.runtime, func(t *testing.T) {
			b := serverTargetFixture()
			b.Runtime = tc.runtime
			path := filepath.Join(t.TempDir(), "config")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := checkTargetLaunchConfig(b, path); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(strings.ReplaceAll(tc.content, "model-alias", "changed-model")), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := checkTargetLaunchConfig(b, path); !errors.Is(err, project.ErrTargetBlocked) {
				t.Fatal("changed config model was accepted")
			}
		})
	}
	// Conflicting explicit model fields cannot hide a changed launch model.
	b := serverTargetFixture()
	b.Runtime = adapter.FrameworkOpenClaw
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"model":"model-alias","agents":{"defaults":{"model":{"primary":"changed-model"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkTargetLaunchConfig(b, path); !errors.Is(err, project.ErrTargetBlocked) {
		t.Fatal("conflicting config model was accepted")
	}
}

func TestTargetAdapterLaunchKeepsThreadVerification(t *testing.T) {
	b := serverTargetFixture()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"model":"model-alias"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &targetAdapterSpy{session: b.NativeSessionID, thread: "changed-thread"}
	if err := launchTarget(context.Background(), b, path, a, nil, nil); !errors.Is(err, project.ErrTargetBlocked) {
		t.Fatal("changed thread was accepted")
	}
	if a.starts != 0 {
		t.Fatal("thread mismatch started adapter")
	}
	a.thread = b.NativeThreadID
	if err := launchTarget(context.Background(), b, path, a, nil, nil); err != nil {
		t.Fatal(err)
	}
	if a.starts != 1 {
		t.Fatal("adapter was not started")
	}
}

func TestTargetEmbeddedLaunchRejectsCachedModelDrift(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, running := range []bool{false, true} {
		name := "stopped"
		if running {
			name = "running"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "config.json")
			writeConfig := func(model string) {
				// This test provider never performs inference or contacts a service.
				data, err := json.Marshal(adapter.EmbeddedConfig{Provider: "custom:eyrie-target-cache-test", Model: model, Workspace: root})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			writeConfig("cached-model")
			d := adapter.DiscoveredAgent{Name: "target-cache-" + root, Framework: adapter.FrameworkEmbedded, ConfigPath: path}
			first := discovery.NewAgent(d)
			real, ok := first.(*adapter.EmbeddedAdapter)
			if !ok {
				t.Fatal("discovery did not return an embedded adapter")
			}
			// Avoid ambient credentials even when preparing a running test adapter.
			real.SetVault(&config.KeyVault{})
			t.Cleanup(func() { _ = real.Stop(context.Background()) })
			if running {
				if err := real.Start(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			writeConfig("bound-model")
			cached := discovery.NewAgent(d)
			if cached != first {
				t.Fatal("test did not exercise discovery's adapter cache")
			}
			b := serverTargetFixture()
			b.Runtime, b.NativeThreadID = adapter.FrameworkEmbedded, ""
			b.ConfigModel, b.ModelMapping.Model = "bound-model", "bound-model"
			if err := checkTargetLaunchConfig(b, path); err != nil {
				t.Fatal(err)
			}
			if err := launchTarget(context.Background(), b, path, cached, nil, nil); !errors.Is(err, project.ErrTargetBlocked) {
				t.Fatal("launch accepted the cached model instead of the bound disk model")
			}
			if real.IsRunning() != running {
				t.Fatal("rejected launch changed adapter lifecycle state")
			}
			// Agreement with the cached model still permits the embedded path.
			writeConfig("cached-model")
			b.ConfigModel, b.ModelMapping.Model = "cached-model", "cached-model"
			if err := launchTarget(context.Background(), b, path, cached, nil, nil); err != nil {
				t.Fatal(err)
			}
			if !real.IsRunning() {
				t.Fatal("matching embedded adapter was not started")
			}
		})
	}
}
