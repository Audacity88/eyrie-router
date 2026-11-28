package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/project"
)

func sharedNativeNameProject(t *testing.T) (*project.Project, discovery.Result, project.TargetBinding, project.TargetBinding) {
	t.Helper()
	captain := localCaptainBinding(t)
	captain.RuntimeAlias, captain.ConfigPath = "default", "/tmp/captain/config.json"
	worker := captain
	worker.AgentID, worker.Role = "worker-agent", "worker"
	worker.RuntimeInstanceID, worker.ConfigPath = "worker-runtime", "/tmp/worker/config.json"
	captain.DisplayName, worker.DisplayName = "Captain A", "Riley Jr."
	worker.NativeSessionID, worker.NativeThreadID = "worker-session", "worker-thread"
	worker.AuthorAliases = []string{"approved-worker"}
	proj := &project.Project{
		ID: captain.ProjectID, OrchestratorID: captain.AgentID,
		RoleAgentIDs: []string{worker.AgentID}, DefaultRespondentID: worker.AgentID,
		TargetBindings: []project.TargetBinding{captain, worker},
	}
	disc := captainDiscovery(captain)
	disc.Agents[0].Agent.DisplayName = captain.DisplayName
	w := captainDiscovery(worker).Agents[0]
	w.Agent.ConfigPath, w.Agent.DisplayName = worker.ConfigPath, worker.DisplayName
	disc.Agents = append(disc.Agents, w)
	return proj, disc, captain, worker
}

func TestProbeEYName97435BoundWorkerSharingCaptainNativeName(t *testing.T) {
	proj, disc, captain, worker := sharedNativeNameProject(t)
	if _, err := resolveBoundRuntime(worker, disc); err != nil {
		t.Fatal(err)
	}
	participants := resolveProjectParticipants(proj, disc, nil)
	if len(participants) != 2 {
		t.Fatalf("distinct bound runtimes sharing a native name lost from roster: %+v", participants)
	}
	got := defaultRespondent(proj, participants, disc, nil)
	if got == nil || got.binding == nil || got.binding.AgentID != worker.AgentID {
		t.Fatalf("bound worker default respondent lost: %+v", got)
	}
	for _, ref := range []string{worker.AgentID, worker.RuntimeInstanceID, "APPROVED-WORKER"} {
		proj.RoleAgentIDs = []string{ref, worker.AgentID, captain.RuntimeInstanceID}
		proj.DefaultRespondentID = ref
		participants = resolveProjectParticipants(proj, disc, nil)
		got = defaultRespondent(proj, participants, disc, nil)
		if len(participants) != 2 || got == nil || got.agent.InstanceID != worker.RuntimeInstanceID {
			t.Fatalf("roster alias %q lost or duplicated a runtime: %+v", ref, participants)
		}
	}
	for i, p := range participants {
		if p.name != p.agent.InstanceID {
			t.Fatal("shared name used for chat sender/listener/context identity")
		}
		if index, err := mentionedParticipant(participants, parseMention("@"+p.handle())); err != nil || index != i {
			t.Fatalf("generated handle did not select runtime %d: %d %v", i, index, err)
		}
		if err := validateExternalSender(p.name, proj, disc, nil); err == nil {
			t.Fatal("external sender could impersonate a runtime chat key")
		}
	}
	if _, err := mentionedParticipant(participants, "default"); err == nil {
		t.Fatal("shared native name routed to one runtime")
	}
	// Older rosters can use runtime IDs without an approved target map.
	proj.TargetBindings = nil
	proj.OrchestratorID, proj.RoleAgentIDs = captain.RuntimeInstanceID, []string{worker.RuntimeInstanceID}
	proj.DefaultRespondentID = worker.RuntimeInstanceID
	participants = resolveProjectParticipants(proj, disc, nil)
	if got := defaultRespondent(proj, participants, disc, nil); got == nil || got.agent.InstanceID != worker.RuntimeInstanceID {
		t.Fatalf("legacy runtime-ID default collapsed to a native name: %+v", got)
	}
	disc.Agents[1].Alive = false
	if got := defaultRespondent(proj, resolveProjectParticipants(proj, disc, nil), disc, nil); got != nil {
		t.Fatal("down worker default fell back to its same-name captain")
	}
	disc.Agents[1].Agent.DisplayName = captain.DisplayName
	if _, err := mentionedParticipant(resolveProjectParticipants(proj, disc, nil, true), "captain-a"); err == nil {
		t.Fatal("inactive same-name worker no longer reserved its visible handle")
	}
}

func TestSharedNativeNameChatForwardingKeepsRuntimeSessionsAndCursors(t *testing.T) {
	for _, route := range []string{"default", "forward", "dynamic", "expected", "expected-shadow", "stop"} {
		t.Run(route, func(t *testing.T) {
			s, saved := projectWriteFixture(t)
			proj, disc, captainBinding, workerBinding := sharedNativeNameProject(t)
			proj.ID = saved.ID
			for i := range proj.TargetBindings {
				proj.TargetBindings[i].ProjectID = proj.ID
			}
			if route == "expected-shadow" {
				proj.TargetBindings[1].RuntimeAlias = captainBinding.RuntimeInstanceID
				disc.Agents[1].Agent.Name = captainBinding.RuntimeInstanceID
			}
			captain := &briefingContextAgent{targetAdapterSpy: captainSpy(captainBinding).targetAdapterSpy, replies: []string{"@riley-jr please reply [LISTENING]", "@captain-a self"}}
			worker := &briefingContextAgent{targetAdapterSpy: captainSpy(workerBinding).targetAdapterSpy, replies: []string{"worker reply"}}
			var active sync.Map
			stopSpy := &boundWorkerStopSpy{captainAdapterSpy: captainSpy(workerBinding)}
			discoveries := 0
			o := &ChatOrchestrator{chatStore: s.chatStore, instanceStore: s.instanceStore, activeChats: &active,
				cfg: func(context.Context) discovery.Result {
					discoveries++
					if route == "dynamic" && discoveries == 1 {
						return discovery.Result{Agents: disc.Agents[:1]}
					}
					return disc
				},
				newAgent: func(a adapter.DiscoveredAgent) adapter.Agent {
					if a.InstanceID == captainBinding.RuntimeInstanceID {
						return captain
					}
					if a.InstanceID != workerBinding.RuntimeInstanceID {
						t.Fatalf("unexpected runtime %q", a.InstanceID)
					}
					if route == "stop" {
						return stopSpy
					}
					return worker
				},
			}
			stopSpy.stop = func() { value, _ := active.Load(proj.ID); value.(context.CancelFunc)() }
			if route == "forward" || route == "dynamic" || route == "expected" || route == "expected-shadow" {
				proj.DefaultRespondentID = ""
			}
			if route == "dynamic" {
				proj.RoleAgentIDs = nil
				if err := s.instanceStore.Save(instance.Instance{ID: workerBinding.RuntimeInstanceID, Name: workerBinding.RuntimeAlias, Framework: workerBinding.Runtime, DisplayName: workerBinding.DisplayName, ProjectID: proj.ID}); err != nil {
					t.Fatal(err)
				}
			}
			if route == "expected" || route == "expected-shadow" {
				captain.replies = []string{"captain reply"}
				o.expect = []string{captainBinding.RuntimeInstanceID, workerBinding.RuntimeInstanceID}
			}
			for _, b := range []project.TargetBinding{captainBinding, workerBinding} {
				key := proj.ID + "\x00" + b.RuntimeInstanceID
				sentSinceStart.Delete(key)
				t.Cleanup(func() { sentSinceStart.Delete(key) })
			}
			t.Cleanup(func() { sentSinceStart.Delete(proj.ID + "\x00" + captainBinding.RuntimeAlias) })
			err := o.RunProjectChat(context.Background(), proj, "start", NewDiscardSSEWriter())
			if route == "stop" {
				if err != nil || stopSpy.calls != 1 || stopSpy.sentSession != workerBinding.NativeSessionID || stopSpy.interrupted != workerBinding.NativeSessionID || len(captain.prompts) != 0 {
					t.Fatalf("stop reached wrong session/runtime: %v %+v", err, stopSpy)
				}
			} else {
				if err != nil || len(worker.prompts) != 1 || worker.sentSession != workerBinding.NativeSessionID {
					t.Fatalf("worker dispatch/session: %v %+v", err, worker)
				}
				wantCaptainTurns := 0
				if route == "forward" || route == "dynamic" {
					wantCaptainTurns = 2
				}
				if route == "expected" || route == "expected-shadow" {
					wantCaptainTurns = 1
				}
				if len(captain.prompts) != wantCaptainTurns || (wantCaptainTurns > 0 && captain.sentSession != captainBinding.NativeSessionID) {
					t.Fatalf("captain forwarding/listener/self-forward: %+v", captain)
				}
				if (route == "forward" || route == "dynamic") && (!strings.Contains(worker.prompts[0].Delta, "[captain-a (captain)]") || !strings.Contains(captain.prompts[1].Delta, "[riley-jr (talon)]: worker reply")) {
					t.Fatal("same-name runtimes shared a context cursor or lost visible labels")
				}
			}
			if _, ok := active.Load(proj.ID); ok {
				t.Fatal("chat slot was not freed")
			}
		})
	}
}

func TestInternalChatKeysCannotBeShadowedByNativeNames(t *testing.T) {
	proj, disc, captain, _ := sharedNativeNameProject(t)
	proj.TargetBindings[1].RuntimeAlias = captain.RuntimeInstanceID
	disc.Agents[1].Agent.Name = captain.RuntimeInstanceID
	participants := resolveProjectParticipants(proj, disc, nil, true)
	if index, err := chatReferenceParticipant(participants, captain.RuntimeInstanceID); index != 0 || err != nil {
		t.Fatalf("server-held listener key shadowed: %d %v", index, err)
	}
	if _, err := mentionedParticipant(participants, captain.RuntimeInstanceID); err == nil {
		t.Fatal("ambiguous user mention routed as an internal key")
	}
	// Removing the owner from discovery still reserves its binding identity.
	disc.Agents = disc.Agents[1:]
	if index, err := chatReferenceParticipant(resolveProjectParticipants(proj, disc, nil, true), captain.RuntimeInstanceID); index != -1 || err != nil {
		t.Fatalf("absent server-held identity adopted a native shadow: %d %v", index, err)
	}
	s, saved := projectWriteFixture(t)
	proj.ID = saved.ID
	for i := range proj.TargetBindings {
		proj.TargetBindings[i].ProjectID = proj.ID
	}
	o := &ChatOrchestrator{chatStore: s.chatStore, expect: []string{captain.RuntimeInstanceID}, cfg: func(context.Context) discovery.Result { return disc }, newAgent: func(adapter.DiscoveredAgent) adapter.Agent {
		t.Fatal("absent expected target dispatched to shadow/default")
		return nil
	}}
	if err := o.RunProjectChat(context.Background(), proj, "reply", NewDiscardSSEWriter()); err == nil {
		t.Fatal("absent expected target was accepted")
	}
	o.expect = nil
	s.chatStore.SetListening(proj.ID, captain.RuntimeInstanceID)
	if err := o.RunProjectChat(context.Background(), proj, "listener reply", NewDiscardSSEWriter()); err == nil || !strings.Contains(err.Error(), "listener identity") {
		t.Fatalf("absent listener dispatched to a native shadow/default: %v", err)
	}
}

func TestShareBranchRefusesSharedNativeNameBeforeTransfer(t *testing.T) {
	s, saved := projectWriteFixture(t)
	proj, disc, _, _ := sharedNativeNameProject(t)
	proj.ID, proj.Status, proj.Name = saved.ID, saved.Status, saved.Name
	proj.Revision = saved.Revision
	for i := range proj.TargetBindings {
		proj.TargetBindings[i].ProjectID = proj.ID
	}
	if err := s.projectStore.Save(*proj); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/", strings.NewReader(`{"to":"default","repo":"/tmp/unused","branch":"unused"}`))
	r.SetPathValue("id", proj.ID)
	w := httptest.NewRecorder()
	s.shareBranchWithDiscovery(w, r, func(context.Context) discovery.Result { return disc })
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "ambiguous") {
		t.Fatalf("ambiguous branch recipient reached transfer: %d %s", w.Code, w.Body.String())
	}
}

func TestSharedNativeNamePeerRemovalPreservesListenerAndContextCursor(t *testing.T) {
	s, saved := projectWriteFixture(t)
	proj, disc, captainBinding, workerBinding := sharedNativeNameProject(t)
	proj.ID = saved.ID
	for i := range proj.TargetBindings {
		proj.TargetBindings[i].ProjectID = proj.ID
	}
	captain := &briefingContextAgent{targetAdapterSpy: captainSpy(captainBinding).targetAdapterSpy, replies: []string{"first reply [LISTENING]", "second reply"}}
	o := &ChatOrchestrator{chatStore: s.chatStore,
		cfg: func(context.Context) discovery.Result { return disc },
		newAgent: func(a adapter.DiscoveredAgent) adapter.Agent {
			if a.InstanceID != captainBinding.RuntimeInstanceID {
				t.Fatalf("listener moved to runtime %q", a.InstanceID)
			}
			return captain
		},
	}
	key := proj.ID + "\x00" + captainBinding.RuntimeInstanceID
	sentSinceStart.Delete(key)
	t.Cleanup(func() { sentSinceStart.Delete(key) })
	if err := o.RunProjectChat(context.Background(), proj, "@captain-a first", NewDiscardSSEWriter()); err != nil {
		t.Fatal(err)
	}
	if got := s.chatStore.Listener(proj.ID); got != captainBinding.RuntimeInstanceID {
		t.Fatalf("listener stored mutable native key %q", got)
	}
	// The second runtime disappears. A listener must still beat its project
	// default, and its own previous response must still advance its cursor.
	disc.Agents = disc.Agents[:1]
	proj.DefaultRespondentID = workerBinding.AgentID
	if err := o.RunProjectChat(context.Background(), proj, "next", NewDiscardSSEWriter()); err != nil {
		t.Fatal(err)
	}
	if len(captain.prompts) != 2 || captain.prompts[1].Delta != "[user]: next" {
		t.Fatalf("listener or context identity changed after peer removal: %+v", captain.prompts)
	}
	// Old persisted name-only listeners cannot choose one of two runtimes.
	_, disc, _, _ = sharedNativeNameProject(t)
	s.chatStore.SetListening(proj.ID, "default")
	if err := o.RunProjectChat(context.Background(), proj, "legacy listener", NewDiscardSSEWriter()); err == nil || !strings.Contains(err.Error(), "listener identity") {
		t.Fatalf("ambiguous legacy listener silently used the default: %v", err)
	}
	if len(captain.prompts) != 2 {
		t.Fatal("ambiguous listener dispatched")
	}
}

func TestProbeEYName2fa0BoundTargetSurvivesNativeNameCollision(t *testing.T) {
	for _, role := range []string{"captain", "worker"} {
		for _, origin := range []string{"managed", "discovered"} {
			t.Run(role+"/"+origin, func(t *testing.T) {
				b := localCaptainBinding(t)
				b.Role, b.Origin, b.RuntimeAlias = role, origin, "default"
				b.ConfigPath = filepath.Join(t.TempDir(), "config.json")
				if origin == "discovered" {
					b.RuntimeInstanceID = discovery.ConfigInstanceID(b.ConfigPath)
				}
				proj := &project.Project{ID: b.ProjectID, TargetBindings: []project.TargetBinding{b}, DefaultRespondentID: b.AgentID}
				if role == "captain" {
					proj.OrchestratorID = b.AgentID
				} else {
					proj.RoleAgentIDs = []string{b.AgentID}
				}
				disc := captainDiscovery(b)
				disc.Agents[0].Agent.ConfigPath = b.ConfigPath
				disc.Agents[0].Agent.DisplayName = "Riley Jr."
				shadow := disc.Agents[0]
				shadow.Agent.InstanceID, shadow.Agent.ConfigPath = "unrelated-runtime", filepath.Join(t.TempDir(), "config.json")
				disc.Agents = append([]discovery.AgentResult{shadow}, disc.Agents...)
				if _, err := resolveBoundRuntime(b, disc); err != nil {
					t.Fatal(err)
				}
				if handles := agentHandles(disc); handles[b.RuntimeInstanceID] != "riley-jr" || handles[b.RuntimeAlias] != "" {
					t.Fatalf("stable handle lost or ambiguous native name published: %v", handles)
				}
				participants := resolveProjectParticipants(proj, disc, nil)
				if len(participants) != 1 || participants[0].binding == nil || participants[0].agent.InstanceID != b.RuntimeInstanceID {
					t.Fatalf("bound %s lost to an unrelated native-name collision: %+v", role, participants)
				}
				got := defaultRespondent(proj, participants, disc, nil)
				if got == nil || got.binding == nil || got.binding.AgentID != b.AgentID {
					t.Fatalf("bound default respondent lost: %+v", got)
				}
				if i, err := mentionedParticipant(participants, parseMention("@"+got.handle())); i != 0 || err != nil {
					t.Fatalf("generated mention lost the bound runtime: %d %v", i, err)
				}
				spy := captainSpy(b)
				if _, err := sendParticipantWithContext(context.Background(), proj, *got, &spy, adapter.ContextMessage{Delta: "reply"}); err != nil {
					t.Fatal(err)
				}
				if spy.calls != 1 || spy.sentSession != b.NativeSessionID {
					t.Fatal("dispatch did not preserve the bound session")
				}
			})
		}
	}
}

func TestParticipantTargetNeverAdoptsSameNamedRuntime(t *testing.T) {
	for _, role := range []string{"captain", "worker"} {
		for _, origin := range []string{"managed", "discovered", "legacy-external"} {
			t.Run(role+"/"+origin, func(t *testing.T) {
				b := localCaptainBinding(t)
				b.Role, b.ConfigPath = role, filepath.Join(t.TempDir(), "config.json")
				if origin != "managed" {
					b.Origin = "discovered"
					b.RuntimeInstanceID = discovery.ConfigInstanceID(b.ConfigPath)
					if origin == "legacy-external" {
						b.RuntimeInstanceID = "legacy-external-id"
					}
				}
				proj := &project.Project{ID: b.ProjectID, TargetBindings: []project.TargetBinding{b}}
				if role == "captain" {
					proj.OrchestratorID = b.AgentID
				}
				a := captainDiscovery(b).Agents[0].Agent
				a.ConfigPath = b.ConfigPath
				if origin == "legacy-external" {
					a.InstanceID = ""
				}
				for _, name := range []string{b.RuntimeAlias, b.AgentID, b.RuntimeInstanceID} {
					shadow := a
					shadow.Name, shadow.InstanceID, shadow.ConfigPath = name, "unrelated-runtime", filepath.Join(t.TempDir(), "config.json")
					if got, err := participantTarget(proj, projectParticipant{agent: shadow}); err != nil || got != nil {
						t.Fatalf("unrelated %q adopted the %s binding: %+v %v", name, role, got, err)
					}
				}
				// Metadata drift on the actual runtime must still retain its
				// binding, so dispatch refuses instead of using a legacy session.
				a.Name, a.Framework = "renamed-runtime", "wrong-framework"
				got, err := participantTarget(proj, projectParticipant{agent: a})
				if err != nil || got == nil || got.AgentID != b.AgentID {
					t.Fatalf("runtime identity lost its dispatch guard: %+v %v", got, err)
				}
				spy := captainSpy(b)
				if _, err := sendParticipantWithContext(context.Background(), proj, projectParticipant{agent: a}, &spy, adapter.ContextMessage{Delta: "reply"}); err == nil || spy.calls != 0 {
					t.Fatal("metadata drift bypassed bound dispatch validation")
				}
			})
		}
	}
}

func TestParticipantRosterRuntimeIDCannotShadowApprovedReference(t *testing.T) {
	for _, ref := range []string{"agent-1", "approved-worker", "runtime-1"} {
		t.Run(ref, func(t *testing.T) {
			b := localCaptainBinding(t)
			b.Role, b.AuthorAliases = "worker", []string{"approved-worker"}
			shadow := b
			shadow.AgentID, shadow.RuntimeInstanceID, shadow.AuthorAliases = "other-agent", ref, nil
			proj := &project.Project{ID: b.ProjectID, RoleAgentIDs: []string{ref}, DefaultRespondentID: ref,
				TargetBindings: []project.TargetBinding{b, shadow}}
			if _, err := participantRosterTarget(proj, ref); !errors.Is(err, project.ErrTargetAmbiguous) {
				t.Fatalf("runtime-ID collision did not refuse: %v", err)
			}
			disc := captainDiscovery(b)
			if got := resolveProjectParticipants(proj, disc, nil); len(got) != 0 {
				t.Fatalf("ambiguous roster reference routed: %+v", got)
			}
			p := projectParticipant{name: b.RuntimeAlias, role: "talon", agent: disc.Agents[0].Agent, binding: &b}
			if got := defaultRespondent(proj, []projectParticipant{p}, disc, nil); got != nil {
				t.Fatalf("ambiguous default routed: %+v", got)
			}
		})
	}
}

func TestProbeEYNameR5AliasCaptainDefaultRespondent(t *testing.T) {
	s, proj := projectWriteFixture(t)
	b := localCaptainBinding(t)
	b.ProjectID = proj.ID
	b.AuthorAliases = []string{"approved-captain"}
	proj.OrchestratorID = b.AuthorAliases[0]
	proj.TargetBindings = []project.TargetBinding{b}
	if err := s.projectStore.Save(*proj); err != nil {
		t.Fatal(err)
	}
	disc := captainDiscovery(b)
	participants := resolveProjectParticipants(proj, disc, nil)
	if got := defaultRespondent(proj, participants, disc, nil); got == nil {
		t.Fatal("unset default lost the live alias-bound captain")
	}
	r := httptest.NewRequest("PUT", "/", strings.NewReader(`{"default_respondent_id":"approved-captain"}`))
	r.SetPathValue("id", proj.ID)
	w := httptest.NewRecorder()
	s.updateProject(w, r, func(*project.Project) {})
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	proj, err := s.projectStore.Get(proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := defaultRespondent(proj, participants, disc, nil)
	if got == nil || got.binding == nil || got.binding.AgentID != b.AgentID {
		t.Fatalf("configured alias lost the live bound captain: %+v", got)
	}
	spy := captainSpy(b)
	o := &ChatOrchestrator{chatStore: s.chatStore,
		cfg:      func(context.Context) discovery.Result { return disc },
		newAgent: func(adapter.DiscoveredAgent) adapter.Agent { return &spy },
	}
	sentSinceStart.Delete(proj.ID + "\x00" + b.RuntimeAlias)
	t.Cleanup(func() { sentSinceStart.Delete(proj.ID + "\x00" + b.RuntimeAlias) })
	if err := o.RunProjectChat(context.Background(), proj, "reply", NewDiscardSSEWriter()); err != nil {
		t.Fatal(err)
	}
	if spy.calls != 1 || spy.sentSession != b.NativeSessionID {
		t.Fatalf("wrong dispatch: calls=%d session=%q", spy.calls, spy.sentSession)
	}
}

func TestProbeEYNameR6BoundWorkerDefaultRespondent(t *testing.T) {
	for _, mode := range []string{"stable-id", "author-alias", "distinct-stable-id", "alias-case", "runtime-id", "native-name"} {
		t.Run(mode, func(t *testing.T) {
			s, proj := projectWriteFixture(t)
			b := localCaptainBinding(t)
			b.ProjectID, b.Role = proj.ID, "worker"
			b.AgentID, b.RuntimeInstanceID, b.RuntimeAlias = "id-worker", "id-worker", "native-worker"
			b.AuthorAliases = []string{"approved-worker"}
			ref := b.AgentID
			if mode == "author-alias" {
				ref = b.AuthorAliases[0]
			}
			if mode == "distinct-stable-id" || mode == "alias-case" || mode == "runtime-id" || mode == "native-name" {
				b.RuntimeInstanceID = "runtime-worker"
			}
			switch mode {
			case "alias-case":
				ref = strings.ToUpper(b.AuthorAliases[0])
			case "runtime-id":
				ref = b.RuntimeInstanceID
			case "native-name":
				ref = b.RuntimeAlias
			}
			proj.OrchestratorID = "id-captain"
			proj.RoleAgentIDs = []string{ref}
			proj.TargetBindings = []project.TargetBinding{b}
			if err := s.projectStore.Save(*proj); err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest("PUT", "/", strings.NewReader(`{"default_respondent_id":"`+ref+`"}`))
			r.SetPathValue("id", proj.ID)
			w := httptest.NewRecorder()
			s.updateProject(w, r, func(*project.Project) {})
			if w.Code != http.StatusOK {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
			proj, err := s.projectStore.Get(proj.ID)
			if err != nil {
				t.Fatal(err)
			}
			disc := captainDiscovery(b)
			captain := nameParticipants()[0].agent
			disc.Agents = append(disc.Agents, discovery.AgentResult{Agent: captain, Alive: true})
			participants := resolveProjectParticipants(proj, disc, nil)
			got := defaultRespondent(proj, participants, disc, nil)
			if got == nil || got.role != "talon" || got.binding == nil || got.binding.AgentID != b.AgentID {
				t.Errorf("live bound worker was not selected: %+v", got)
			}
			spy := captainSpy(b)
			forwarder := &nameForwardingAgent{replies: []string{"@native-worker reply"}}
			o := &ChatOrchestrator{chatStore: s.chatStore,
				cfg: func(context.Context) discovery.Result { return disc },
				newAgent: func(a adapter.DiscoveredAgent) adapter.Agent {
					if a.InstanceID == captain.InstanceID {
						return forwarder
					}
					if a.InstanceID != b.RuntimeInstanceID {
						t.Fatalf("worker selection dispatched to %q", a.InstanceID)
					}
					return &spy
				},
			}
			key := proj.ID + "\x00" + b.RuntimeAlias
			sentSinceStart.Delete(key)
			t.Cleanup(func() {
				sentSinceStart.Delete(key)
				sentSinceStart.Delete(proj.ID + "\x00" + captain.Name)
			})
			for _, message := range []string{"reply", "@native-worker reply", "@native-captain forward"} {
				if err := o.RunProjectChat(context.Background(), proj, message, NewDiscardSSEWriter()); err != nil {
					t.Errorf("%q: %v", message, err)
				}
			}
			if spy.calls != 3 || spy.sentSession != b.NativeSessionID || len(forwarder.messages) != 1 {
				t.Fatalf("wrong worker dispatch: calls=%d session=%q", spy.calls, spy.sentSession)
			}
		})
	}
}

type boundWorkerStopSpy struct {
	captainAdapterSpy
	stop        context.CancelFunc
	interrupted string
}

func (a *boundWorkerStopSpy) StreamMessage(ctx context.Context, message, session string) (<-chan adapter.ChatEvent, error) {
	ch, err := a.captainAdapterSpy.StreamMessage(ctx, message, session)
	a.stop()
	return ch, err
}

func (a *boundWorkerStopSpy) Interrupt(_ context.Context, session string) error {
	a.interrupted = session
	return nil
}

func TestBoundWorkerStopUsesDispatchSessionAndFreesChat(t *testing.T) {
	s, proj := projectWriteFixture(t)
	b := localCaptainBinding(t)
	b.ProjectID, b.Role = proj.ID, "worker"
	proj.RoleAgentIDs, proj.TargetBindings = []string{b.AgentID}, []project.TargetBinding{b}
	proj.DefaultRespondentID = b.AgentID
	var active sync.Map
	spy := &boundWorkerStopSpy{captainAdapterSpy: captainSpy(b)}
	o := &ChatOrchestrator{chatStore: s.chatStore, activeChats: &active,
		cfg: func(context.Context) discovery.Result { return captainDiscovery(b) },
		newAgent: func(adapter.DiscoveredAgent) adapter.Agent {
			cancel, ok := active.Load(proj.ID)
			if !ok {
				t.Fatal("chat was not registered before dispatch")
			}
			spy.stop = cancel.(context.CancelFunc)
			return spy
		},
	}
	key := proj.ID + "\x00" + b.RuntimeAlias
	sentSinceStart.Delete(key)
	t.Cleanup(func() { sentSinceStart.Delete(key) })
	if err := o.RunProjectChat(context.Background(), proj, "reply", NewDiscardSSEWriter()); err != nil {
		t.Fatal(err)
	}
	if spy.calls != 1 || spy.sentSession != b.NativeSessionID || spy.interrupted != b.NativeSessionID {
		t.Fatalf("dispatch/stop identity mismatch: calls=%d sent=%q interrupted=%q", spy.calls, spy.sentSession, spy.interrupted)
	}
	if _, ok := active.Load(proj.ID); ok {
		t.Fatal("stopped worker retained the active chat slot")
	}
}

// PROBE EY-NAME: updateProject enforces "default respondent is a project
// member ID", but other roster mutations leave a dangling reference. Once
// stale, defaultRespondent returns nil and project chat has no respondent
// even though the captain is alive.
func probeProjectWithDefault(t *testing.T) (*Server, *project.Store, *project.Project) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	store, err := project.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	proj, err := store.Create(project.CreateRequest{Name: "probe"})
	if err != nil {
		t.Fatal(err)
	}
	proj.OrchestratorID = "id-captain"
	proj.RoleAgentIDs = []string{"id-worker"}
	proj.DefaultRespondentID = "id-worker"
	if err := store.Save(*proj); err != nil {
		t.Fatal(err)
	}
	cs, err := project.NewChatStore()
	if err != nil {
		t.Fatal(err)
	}
	return &Server{projectStore: store, chatStore: cs, events: NewEventBus()}, store, proj
}

func probeRoutes(t *testing.T, saved *project.Project) {
	t.Helper()
	ps := nameParticipants()[:1] // captain only; worker left the roster
	disc := discovery.Result{Agents: []discovery.AgentResult{{Agent: ps[0].agent, Alive: true}}}
	if saved.DefaultRespondentID != "" && saved.DefaultRespondentID != saved.OrchestratorID {
		member := false
		for _, id := range saved.RoleAgentIDs {
			member = member || id == saved.DefaultRespondentID
		}
		if !member {
			t.Errorf("default_respondent_id %q persisted for a non-member (roster %v, captain %q)", saved.DefaultRespondentID, saved.RoleAgentIDs, saved.OrchestratorID)
		}
	}
	if saved.OrchestratorID == "id-captain" && defaultRespondent(saved, ps, disc, nil) == nil {
		t.Errorf("live captain, but no default respondent: chat replies 'no agent available to respond'")
	}
}

func TestProbeEYNameDefaultRespondentSurvivesRemoveAgents(t *testing.T) {
	_, store, proj := probeProjectWithDefault(t)
	saved, err := store.RemoveAgents(proj.ID, []string{"id-worker"})
	if err != nil {
		t.Fatal(err)
	}
	probeRoutes(t, saved)
}

func TestProbeEYNameDefaultRespondentSurvivesInstanceDelete(t *testing.T) {
	_, store, proj := probeProjectWithDefault(t)
	if err := store.ClearInstanceReferences(proj.ID, "id-worker"); err != nil {
		t.Fatal(err)
	}
	saved, err := store.Get(proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	probeRoutes(t, saved)
}

func TestProbeEYNameDefaultRespondentSurvivesCaptainReplace(t *testing.T) {
	s, store, proj := probeProjectWithDefault(t)
	var err error
	if proj, err = store.Get(proj.ID); err != nil {
		t.Fatal(err)
	}
	proj.DefaultRespondentID = "id-captain"
	if err := store.Save(*proj); err != nil {
		t.Fatal(err)
	}
	if proj, err = store.Get(proj.ID); err != nil {
		t.Fatal(err)
	}
	// Replace the captain only (brief callback stubbed: no live agents).
	r := httptest.NewRequest("PUT", "/", strings.NewReader(`{"orchestrator_id":"id-new-captain"}`))
	r.SetPathValue("id", proj.ID)
	w := httptest.NewRecorder()
	s.updateProject(w, r, func(*project.Project) {})
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	var response project.Project
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.DefaultRespondentID != "" {
		t.Fatalf("captain replacement returned stale default %q", response.DefaultRespondentID)
	}
	saved, err := store.Get(proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	probeRoutes(t, saved)
	newCap := projectParticipant{name: "new-captain", role: "captain"}
	newCap.agent.Name, newCap.agent.InstanceID = "new-captain", "id-new-captain"
	disc := discovery.Result{Agents: []discovery.AgentResult{{Agent: newCap.agent, Alive: true}}}
	if defaultRespondent(saved, []projectParticipant{newCap}, disc, nil) == nil {
		t.Errorf("new captain live, but no default respondent: chat replies 'no agent available to respond'")
	}
}

// Existing files can predate write-time cleanup. Reading one must still route
// to the captain instead of resolving a removed ID through a display alias.
func TestProbeEYNameLegacyStaleDefaultFallsBack(t *testing.T) {
	ps := nameParticipants()
	proj := &project.Project{OrchestratorID: "id-captain", DefaultRespondentID: "id-worker"}
	disc := discovery.Result{Agents: []discovery.AgentResult{{Agent: ps[0].agent, Alive: true}, {Agent: ps[1].agent, Alive: true}}}
	got := defaultRespondent(proj, ps[:1], disc, nil)
	if got == nil || got.name != ps[0].name {
		t.Fatal("stale default prevented live captain from responding")
	}
}
