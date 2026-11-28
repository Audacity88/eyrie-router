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

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/manager"
	"github.com/Audacity88/eyrie-router/internal/project"
)

func localCaptainBinding(t *testing.T) project.TargetBinding {
	t.Helper()
	b := serverTargetFixture()
	var err error
	b.MachineID, err = os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func captainDiscovery(b project.TargetBinding) discovery.Result {
	return discovery.Result{Agents: []discovery.AgentResult{{Alive: true, Agent: adapter.DiscoveredAgent{
		Name: b.RuntimeAlias, InstanceID: b.RuntimeInstanceID, Framework: b.Runtime, ConfigPath: "/tmp/captain/config.json",
	}}}}
}

type captainAdapterSpy struct{ targetAdapterSpy }

func (a *captainAdapterSpy) SendMessage(_ context.Context, _ string, session string) (*adapter.ChatMessage, error) {
	a.calls++
	a.sentSession = session
	return &adapter.ChatMessage{}, nil
}

type captainContextSpy struct{ captainAdapterSpy }

func (a *captainContextSpy) StreamMessageContext(_ context.Context, _ adapter.ContextMessage, session string) (<-chan adapter.ChatEvent, error) {
	a.calls++
	a.sentSession = session
	return closedEvents(), nil
}

func captainSpy(b project.TargetBinding) captainAdapterSpy {
	return captainAdapterSpy{targetAdapterSpy{model: b.ConfigModel, session: b.NativeSessionID, thread: b.NativeThreadID}}
}

func TestLegacyCaptainResolutionRejectsNameCollisions(t *testing.T) {
	s, proj := projectWriteFixture(t)
	const captainID = "11111111-1111-4111-8111-111111111111"
	if err := s.instanceStore.Save(instance.Instance{ID: captainID, Name: "zeroclaw", Framework: "zeroclaw"}); err != nil {
		t.Fatal(err)
	}
	standard := discovery.AgentResult{Alive: true, Agent: adapter.DiscoveredAgent{Name: "zeroclaw", Framework: "zeroclaw"}}
	managed := standard
	managed.Agent.InstanceID = captainID
	idNamed := standard
	idNamed.Agent.Name = captainID
	for _, tc := range []struct {
		name    string
		ref     string
		agents  []discovery.AgentResult
		wantID  string
		wantErr error
	}{
		{"same-name-before-id", captainID, []discovery.AgentResult{standard, managed}, captainID, nil},
		{"id-named-before-id", captainID, []discovery.AgentResult{idNamed, managed}, captainID, nil},
		{"unique-name", "zeroclaw", []discovery.AgentResult{managed}, captainID, nil},
		{"ambiguous-name", "zeroclaw", []discovery.AgentResult{standard, managed}, "", project.ErrTargetAmbiguous},
		{"duplicate-id", captainID, []discovery.AgentResult{managed, managed}, "", project.ErrTargetAmbiguous},
		{"missing-id", captainID, []discovery.AgentResult{standard}, "", project.ErrTargetMissing},
		{"missing-id-with-id-named-agent", captainID, []discovery.AgentResult{idNamed}, "", project.ErrTargetMissing},
		{"empty-reference", "", []discovery.AgentResult{standard}, "", project.ErrTargetMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disc := discovery.Result{Agents: tc.agents}
			for _, store := range []*instance.Store{s.instanceStore, nil} {
				proj.OrchestratorID = tc.ref
				got, err := resolveCaptainAgent(proj, disc, store)
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("resolution: %v, want %v", err, tc.wantErr)
				}
				if tc.wantErr != nil {
					if got != nil {
						t.Fatal("rejected reference selected an agent")
					}
				} else if got == nil || got.Agent.InstanceID != tc.wantID {
					t.Fatal("resolution selected the wrong instance")
				}
				// Both captain and roster dispatch must use the same identity rules.
				for _, role := range []string{"captain", "talon"} {
					proj.OrchestratorID, proj.RoleAgentIDs = tc.ref, nil
					if role == "talon" {
						proj.OrchestratorID, proj.RoleAgentIDs = "", []string{tc.ref}
					}
					participants := resolveProjectParticipants(proj, disc, store)
					if tc.wantErr != nil {
						if len(participants) != 0 {
							t.Fatalf("rejected %s selected a participant", role)
						}
					} else if len(participants) != 1 || participants[0].role != role || participants[0].agent.InstanceID != tc.wantID {
						t.Fatalf("%s selected the wrong participant", role)
					}
				}
				proj.RoleAgentIDs = nil
			}
		})
	}
}

func TestLegacyCaptainAmbiguityPrecedesMissingStoredID(t *testing.T) {
	for _, id := range []string{"legacy-managed", "11111111-1111-4111-8111-111111111111"} {
		t.Run(id, func(t *testing.T) {
			s, proj := projectWriteFixture(t)
			if err := s.instanceStore.Save(instance.Instance{ID: id, Name: "zeroclaw", Framework: "zeroclaw"}); err != nil {
				t.Fatal(err)
			}
			disc := discovery.Result{Agents: []discovery.AgentResult{
				{Agent: adapter.DiscoveredAgent{Name: "zeroclaw", InstanceID: "old"}},
				{Agent: adapter.DiscoveredAgent{Name: "zeroclaw", InstanceID: "live-one"}, Alive: true},
				{Agent: adapter.DiscoveredAgent{Name: "zeroclaw", InstanceID: "live-two"}, Alive: true},
			}}
			for _, ref := range []string{id, "zeroclaw"} {
				proj.OrchestratorID = ref
				got, err := resolveCaptainAgent(proj, disc, s.instanceStore)
				if got != nil || !errors.Is(err, discovery.ErrAgentAmbiguous) || !errors.Is(err, project.ErrTargetAmbiguous) || errors.Is(err, project.ErrTargetMissing) {
					t.Fatalf("ambiguous %q eligible for fallback: %+v, %v", ref, got, err)
				}
				for _, role := range []string{"captain", "talon"} {
					proj.OrchestratorID, proj.RoleAgentIDs = ref, nil
					if role == "talon" {
						proj.OrchestratorID, proj.RoleAgentIDs = "", []string{ref}
					}
					if got := resolveProjectParticipants(proj, disc, s.instanceStore); len(got) != 0 {
						t.Fatalf("ambiguous %s entered the roster: %+v", role, got)
					}
				}
			}
			proj.OrchestratorID, proj.RoleAgentIDs = id, nil
			if err := s.projectStore.Save(*proj); err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest("POST", "/captain/brief", nil)
			r.SetPathValue("id", proj.ID)
			w := httptest.NewRecorder()
			s.briefCaptain(w, r, func(context.Context) discovery.Result { return disc },
				func(adapter.DiscoveredAgent) adapter.Agent {
					t.Fatal("ambiguous captain constructed an adapter")
					return nil
				}, func(context.Context, string, string, manager.LifecycleAction, []string) error {
					t.Fatal("ambiguous captain launched a process")
					return nil
				})
			if w.Code != http.StatusConflict {
				t.Fatalf("ambiguous captain briefing: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

type legacyCaptainBriefingSpy struct {
	captainAdapterSpy
	resets int
}

func (a *legacyCaptainBriefingSpy) Sessions(context.Context) ([]adapter.Session, error) {
	return []adapter.Session{{Key: "eyrie-captain-briefing", Title: "eyrie-captain-briefing"}}, nil
}

func (a *legacyCaptainBriefingSpy) ResetSession(context.Context, string) error {
	a.resets++
	return nil
}

func (a *legacyCaptainBriefingSpy) CreateSession(_ context.Context, name string) (*adapter.Session, error) {
	return &adapter.Session{Key: name}, nil
}

func TestLegacyCaptainBriefingUsesExactInstanceID(t *testing.T) {
	s, proj := projectWriteFixture(t)
	const captainID = "11111111-1111-4111-8111-111111111111"
	proj.OrchestratorID = captainID
	if err := s.projectStore.Save(*proj); err != nil {
		t.Fatal(err)
	}
	if err := s.instanceStore.Save(instance.Instance{ID: captainID, Name: "zeroclaw", Framework: "zeroclaw"}); err != nil {
		t.Fatal(err)
	}
	disc := discovery.Result{Agents: []discovery.AgentResult{
		{Alive: true, Agent: adapter.DiscoveredAgent{Name: "zeroclaw", Framework: "zeroclaw"}},
		{Alive: true, Agent: adapter.DiscoveredAgent{Name: "zeroclaw", Framework: "zeroclaw", InstanceID: captainID}},
	}}
	spy := &legacyCaptainBriefingSpy{}
	r := httptest.NewRequest("POST", "/captain/brief", nil)
	r.SetPathValue("id", proj.ID)
	w := httptest.NewRecorder()
	s.briefCaptain(w, r, func(context.Context) discovery.Result { return disc },
		func(agent adapter.DiscoveredAgent) adapter.Agent {
			if agent.InstanceID != captainID {
				t.Fatal("briefing constructed an adapter for the same-name standard agent")
			}
			return spy
		}, func(context.Context, string, string, manager.LifecycleAction, []string) error {
			t.Fatal("running captain must not be started")
			return nil
		})
	if w.Code != http.StatusOK || spy.resets != 1 || spy.calls != 1 || spy.sentSession != "eyrie-captain-briefing" {
		t.Fatalf("briefing: status=%d resets=%d sends=%d session=%q", w.Code, spy.resets, spy.calls, spy.sentSession)
	}
}

func TestCaptainBindingRestrictionsBeforeDiscoveryAndDispatch(t *testing.T) {
	for _, mode := range []string{"track-only", "unmapped", "other-machine"} {
		t.Run(mode, func(t *testing.T) {
			s, proj := projectWriteFixture(t)
			b := localCaptainBinding(t)
			b.ProjectID, b.ConfigPath = proj.ID, "/tmp/captain/config.json"
			switch mode {
			case "track-only":
				b.Origin = "track-only"
			case "unmapped":
				b.ModelMapping = project.ModelMapping{State: "unmapped"}
			case "other-machine":
				b.MachineID += "-other"
			}
			proj.OrchestratorID, proj.TargetBindings = b.AgentID, []project.TargetBinding{b}
			// A duplicate roster entry must not rediscover a refused captain.
			proj.RoleAgentIDs = []string{b.RuntimeInstanceID}
			if err := s.projectStore.Save(*proj); err != nil {
				t.Fatal(err)
			}
			disc := captainDiscovery(b)
			if _, err := resolveCaptainAgent(proj, disc, nil); !errors.Is(err, project.ErrTargetBlocked) {
				t.Fatalf("resolution allowed: %v", err)
			}
			if participants := resolveProjectParticipants(proj, disc, nil); len(participants) != 0 {
				t.Fatalf("roster bypass: %+v", participants)
			}
			r := httptest.NewRequest("POST", "/brief", nil)
			r.SetPathValue("id", proj.ID)
			w := httptest.NewRecorder()
			// Nil server config must never reach discovery.
			s.handleBriefCaptain(w, r)
			if w.Code != http.StatusConflict {
				t.Fatalf("manual briefing allowed: %d %s", w.Code, w.Body.String())
			}
			spy := captainSpy(b)
			p := projectParticipant{agent: disc.Agents[0].Agent, binding: &b}
			for _, bound := range []bool{true, false} {
				if !bound {
					p.binding = nil // mid-chat discovery must enforce the same binding
				}
				if _, err := sendParticipantWithContext(context.Background(), proj, p, &spy, adapter.ContextMessage{Delta: "task"}); !errors.Is(err, project.ErrTargetBlocked) {
					t.Fatalf("chat dispatch allowed: %v", err)
				}
			}
			if err := streamCaptainBriefing(context.Background(), &b, &spy, b.AgentID, "brief", NewDiscardSSEWriter()); !errors.Is(err, project.ErrTargetBlocked) {
				t.Fatalf("streamed briefing allowed: %v", err)
			}
			if err := sendCaptainBriefing(context.Background(), &b, &spy, "brief"); !errors.Is(err, project.ErrTargetBlocked) {
				t.Fatalf("background briefing allowed: %v", err)
			}
			if spy.calls != 0 || spy.statusCalls != 0 {
				t.Fatalf("refused binding reached adapter: %+v", spy)
			}
		})
	}
}

func TestCaptainBindingPreflightAndPinnedSession(t *testing.T) {
	for _, mode := range []string{"valid", "model-drift", "thread-drift"} {
		t.Run(mode, func(t *testing.T) {
			b := localCaptainBinding(t)
			proj := &project.Project{ID: b.ProjectID, OrchestratorID: b.AgentID, TargetBindings: []project.TargetBinding{b}}
			participants := resolveProjectParticipants(proj, captainDiscovery(b), nil)
			if len(participants) != 1 || participants[0].binding == nil {
				t.Fatalf("binding lost: %+v", participants)
			}
			spy := &captainContextSpy{captainSpy(b)}
			switch mode {
			case "model-drift":
				spy.model = "other-model"
			case "thread-drift":
				spy.thread = "other-thread"
			}
			_, chatErr := sendParticipantWithContext(context.Background(), proj, participants[0], spy, adapter.ContextMessage{Delta: "delta", Full: "full"})
			w := httptest.NewRecorder()
			sse, _ := NewSSEWriter(w)
			streamErr := streamCaptainBriefing(context.Background(), &b, spy, b.AgentID, "brief", sse)
			sendErr := sendCaptainBriefing(context.Background(), &b, spy, "brief")
			for _, err := range []error{chatErr, streamErr, sendErr} {
				if mode == "valid" && err != nil {
					t.Fatal(err)
				}
				if mode != "valid" && !errors.Is(err, project.ErrTargetBlocked) {
					t.Fatalf("drift allowed: %v", err)
				}
			}
			if mode == "valid" {
				if spy.calls != 3 || spy.sentSession != b.NativeSessionID || !strings.Contains(w.Body.String(), `"session_key":"`+b.NativeSessionID+`"`) {
					t.Fatalf("wrong session: calls=%d session=%q SSE=%s", spy.calls, spy.sentSession, w.Body.String())
				}
			} else if spy.calls != 0 {
				t.Fatal("preflight failure sent work")
			}
		})
	}
	// Legacy references still use the project chat and briefing session keys.
	b := localCaptainBinding(t)
	spy := captainSpy(b)
	proj := &project.Project{ID: "legacy-project"}
	if _, err := sendParticipantWithContext(context.Background(), proj, projectParticipant{}, &spy, adapter.ContextMessage{Delta: "task"}); err != nil {
		t.Fatal(err)
	}
	if spy.sentSession != proj.ID {
		t.Fatal("legacy chat session changed")
	}
	if err := sendCaptainBriefing(context.Background(), nil, &spy, "brief"); err != nil || spy.sentSession != "eyrie-captain-briefing" {
		t.Fatalf("legacy briefing session changed: %v %q", err, spy.sentSession)
	}
}

func TestCaptainStartupRejectsMetadataConfigAndThreadDrift(t *testing.T) {
	for _, mode := range []string{"alias", "framework", "config-path", "config-model", "thread"} {
		t.Run(mode, func(t *testing.T) {
			s, proj := projectWriteFixture(t)
			b := localCaptainBinding(t)
			b.ProjectID = proj.ID
			b.ConfigPath = filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(b.ConfigPath, []byte(`{"model":"model-alias"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			inst := instance.Instance{ID: b.RuntimeInstanceID, Name: b.RuntimeAlias, Framework: b.Runtime, ConfigPath: b.ConfigPath, Status: instance.StatusStopped}
			spy := captainSpy(b)
			switch mode {
			case "alias":
				inst.Name = "other-name"
			case "framework":
				inst.Framework = "zeroclaw"
			case "config-path":
				inst.ConfigPath = filepath.Join(t.TempDir(), "other.json")
			case "config-model":
				if err := os.WriteFile(b.ConfigPath, []byte(`{"model":"other-model"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			case "thread":
				spy.thread = "other-thread"
			}
			proj.OrchestratorID, proj.TargetBindings = b.AgentID, []project.TargetBinding{b}
			if err := s.projectStore.Save(*proj); err != nil {
				t.Fatal(err)
			}
			if err := s.instanceStore.Save(inst); err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest("POST", "/brief", nil)
			r.SetPathValue("id", proj.ID)
			w := httptest.NewRecorder()
			executions := 0
			disc := discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{
				Name: inst.Name, Framework: inst.Framework, InstanceID: inst.ID, ConfigPath: inst.ConfigPath,
			}}}}
			s.briefCaptain(w, r, func(context.Context) discovery.Result { return disc },
				func(adapter.DiscoveredAgent) adapter.Agent { return &spy },
				func(context.Context, string, string, manager.LifecycleAction, []string) error {
					executions++
					return nil
				})
			if w.Code != http.StatusConflict || spy.starts != 0 || executions != 0 {
				t.Fatalf("mismatch started a process: status=%d starts=%d executions=%d body=%s", w.Code, spy.starts, executions, w.Body.String())
			}
		})
	}
}

func TestCaptainStartupAndBriefingUseValidatedBinding(t *testing.T) {
	s, proj := projectWriteFixture(t)
	b := localCaptainBinding(t)
	b.ProjectID = proj.ID
	b.ConfigPath = filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(b.ConfigPath, []byte(`{"model":"model-alias"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	inst := instance.Instance{ID: b.RuntimeInstanceID, Name: b.RuntimeAlias, Framework: b.Runtime, ConfigPath: b.ConfigPath, Status: instance.StatusStopped}
	proj.OrchestratorID, proj.TargetBindings = b.AgentID, []project.TargetBinding{b}
	if err := s.projectStore.Save(*proj); err != nil {
		t.Fatal(err)
	}
	if err := s.instanceStore.Save(inst); err != nil {
		t.Fatal(err)
	}
	spy := captainSpy(b)
	disc := captainDiscovery(b)
	disc.Agents[0].Agent.ConfigPath = b.ConfigPath
	r := httptest.NewRequest("POST", "/brief", nil)
	r.SetPathValue("id", proj.ID)
	w := httptest.NewRecorder()
	s.briefCaptain(w, r, func(context.Context) discovery.Result {
		disc.Agents[0].Alive = spy.starts > 0
		return disc
	}, func(adapter.DiscoveredAgent) adapter.Agent { return &spy },
		func(context.Context, string, string, manager.LifecycleAction, []string) error {
			t.Fatal("Codex startup must use its adapter")
			return nil
		})
	if w.Code != http.StatusOK || spy.starts != 1 || spy.calls != 1 || spy.sentSession != b.NativeSessionID {
		t.Fatalf("validated startup/briefing failed: status=%d starts=%d sends=%d session=%q body=%s", w.Code, spy.starts, spy.calls, spy.sentSession, w.Body.String())
	}
}
