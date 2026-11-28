package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/project"
)

func nameParticipants() []projectParticipant {
	return []projectParticipant{
		{name: "native-captain", role: "captain", agent: adapter.DiscoveredAgent{Name: "native-captain", DisplayName: "Captain A", InstanceID: "id-captain"}},
		{name: "native-worker", role: "talon", agent: adapter.DiscoveredAgent{Name: "native-worker", DisplayName: "Riley", InstanceID: "id-worker"}},
	}
}

func TestAgentHandleAndAmbiguousMentions(t *testing.T) {
	ps := nameParticipants()
	for _, ref := range []string{"captain-a", "CAPTAIN-A", "captain", "native-captain"} {
		i, err := mentionedParticipant(ps, ref)
		if i != 0 || err != nil {
			t.Fatalf("%s: index %d, %v", ref, i, err)
		}
	}
	if got := agentHandle(adapter.DiscoveredAgent{Name: "native", DisplayName: "  Captain   A "}); got != "captain-a" {
		t.Fatal(got)
	}
	if got := agentHandle(adapter.DiscoveredAgent{Name: "native", DisplayName: "   "}); got != "native" {
		t.Fatal(got)
	}
	ps[1].agent.DisplayName = " captain-a "
	if i, err := mentionedParticipant(ps, "captain-a"); i != -1 || err == nil {
		t.Fatal("duplicate normalized display names routed")
	}
	ps = append(nameParticipants(), projectParticipant{name: "third", role: "talon"})
	if _, err := mentionedParticipant(ps, "talon"); err == nil {
		t.Fatal("ambiguous role routed")
	}
	// A visible name cannot shadow a different participant's native name.
	ps[1].agent.DisplayName = ps[0].name
	if _, err := mentionedParticipant(ps, ps[0].name); err == nil {
		t.Fatal("native/display collision routed")
	}
}

func TestDefaultRespondentUsesRosterReference(t *testing.T) {
	ps := nameParticipants()
	disc := discovery.Result{}
	for _, p := range ps {
		disc.Agents = append(disc.Agents, discovery.AgentResult{Agent: p.agent, Alive: true})
	}
	proj := &project.Project{OrchestratorID: "id-captain", RoleAgentIDs: []string{"id-worker"}}
	if got := defaultRespondent(proj, ps, disc, nil); got == nil || got.name != ps[0].name {
		t.Fatal("legacy captain default lost")
	}
	proj.DefaultRespondentID = "id-worker"
	if got := defaultRespondent(proj, ps, disc, nil); got == nil || got.name != ps[1].name {
		t.Fatal("configured respondent ignored")
	}
	for _, ref := range []string{"Riley", "guest-worker", "missing"} {
		proj.DefaultRespondentID = ref
		if got := defaultRespondent(proj, ps, disc, nil); got == nil || got.name != ps[0].name {
			t.Fatalf("non-roster reference %q did not fall back to captain", ref)
		}
	}
	proj.DefaultRespondentID = "id-worker"
	if defaultRespondent(proj, ps[:1], disc, nil) != nil {
		t.Fatal("unavailable respondent fell back to captain")
	}
}

func TestDefaultRespondentResolvesApprovedBindings(t *testing.T) {
	for _, mode := range []string{"stable-id", "alias", "alias-case", "ambiguous-alias", "id-alias-collision", "invalid-binding", "unavailable-binding", "display-name", "runtime-alias"} {
		t.Run(mode, func(t *testing.T) {
			b := localCaptainBinding(t)
			b.AuthorAliases = []string{"approved-captain"}
			proj := &project.Project{ID: b.ProjectID, OrchestratorID: b.AuthorAliases[0], TargetBindings: []project.TargetBinding{b}}
			disc := captainDiscovery(b)
			participants := resolveProjectParticipants(proj, disc, nil)
			ref := b.AuthorAliases[0]
			want := true
			switch mode {
			case "stable-id":
				ref = b.AgentID
			case "alias-case":
				ref = strings.ToUpper(ref)
			case "ambiguous-alias", "id-alias-collision":
				duplicate := b
				duplicate.AgentID = "other-agent"
				if mode == "id-alias-collision" {
					ref = b.AgentID
					duplicate.AuthorAliases = []string{ref}
				}
				proj.TargetBindings = append(proj.TargetBindings, duplicate)
				want = false
			case "invalid-binding":
				proj.TargetBindings[0].ProjectID = "other-project"
				want = false
			case "unavailable-binding":
				participants = nil
				want = false
			case "display-name":
				ref = b.DisplayName
				want = false
			case "runtime-alias":
				ref = b.RuntimeAlias
				want = false
			}
			// The selected reference is a roster member, but an unbound native
			// name must never shadow its approved binding or rescue a refusal.
			proj.RoleAgentIDs = []string{ref}
			proj.DefaultRespondentID = ref
			shadow := projectParticipant{name: ref, role: "talon", agent: adapter.DiscoveredAgent{Name: ref, InstanceID: "unrelated-runtime"}}
			if mode != "display-name" && mode != "runtime-alias" {
				participants = append([]projectParticipant{shadow}, participants...)
				disc.Agents = append(disc.Agents, discovery.AgentResult{Agent: shadow.agent, Alive: true})
			}
			got := defaultRespondent(proj, participants, disc, nil)
			if want {
				if got == nil || got.binding == nil || got.binding.AgentID != b.AgentID || got.agent.InstanceID != b.RuntimeInstanceID {
					t.Fatalf("approved binding routed to %+v", got)
				}
			} else if got != nil {
				t.Fatalf("refused reference routed to %+v", got)
			}
		})
	}
}

func TestBoundWorkerDiscoveryAndDispatchRefuseUnsafeBindings(t *testing.T) {
	for _, selector := range []string{"stable-id", "author-alias", "runtime-id"} {
		for _, mode := range []string{"track-only", "unmapped", "other-machine", "invalid", "ambiguous", "id-alias-collision", "unavailable", "wrong-runtime", "model-drift", "thread-drift"} {
			t.Run(selector+"/"+mode, func(t *testing.T) {
				b := localCaptainBinding(t)
				b.Role, b.AuthorAliases = "worker", []string{"approved-worker"}
				ref := b.AgentID
				switch selector {
				case "author-alias":
					ref = b.AuthorAliases[0]
				case "runtime-id":
					ref = b.RuntimeInstanceID
				}
				disc := captainDiscovery(b)
				proj := &project.Project{ID: b.ProjectID, RoleAgentIDs: []string{ref}, DefaultRespondentID: ref}
				switch mode {
				case "track-only":
					b.Origin = "track-only"
				case "unmapped":
					b.ModelMapping = project.ModelMapping{State: "unmapped"}
				case "other-machine":
					b.MachineID += "-other"
				case "invalid":
					b.ProjectID = "other-project"
				case "ambiguous":
					proj.TargetBindings = append(proj.TargetBindings, b)
				case "id-alias-collision":
					duplicate := b
					duplicate.AgentID, duplicate.AuthorAliases = "other-agent", []string{b.AgentID, b.AuthorAliases[0]}
					proj.TargetBindings = append(proj.TargetBindings, duplicate)
				case "unavailable":
					disc.Agents[0].Alive = false
				case "wrong-runtime":
					disc.Agents[0].Agent.InstanceID = "wrong-runtime"
				}
				proj.TargetBindings = append(proj.TargetBindings, b)
				// An unbound native-name shadow must not rescue an approved
				// reference when its binding is blocked or unavailable.
				if selector != "runtime-id" || (mode != "model-drift" && mode != "thread-drift") {
					disc.Agents = append(disc.Agents, discovery.AgentResult{Alive: true, Agent: adapter.DiscoveredAgent{Name: ref, InstanceID: "shadow-runtime"}})
				}
				participants := resolveProjectParticipants(proj, disc, nil)
				got := defaultRespondent(proj, participants, disc, nil)
				if mode != "model-drift" && mode != "thread-drift" {
					if got != nil || len(participants) != 0 {
						t.Fatalf("unsafe worker binding reached roster/default: %+v", participants)
					}
					return
				}
				if got == nil || got.binding == nil {
					t.Fatal("live worker binding was lost before dispatch preflight")
				}
				spy := captainSpy(b)
				if mode == "model-drift" {
					spy.model = "wrong-model"
				} else {
					spy.thread = "wrong-thread"
				}
				// Fresh lookup candidates must enforce the same binding even
				// before it has been attached to a participant.
				for _, attached := range []bool{true, false} {
					p := *got
					if !attached {
						p.binding = nil
					}
					if _, err := sendParticipantWithContext(context.Background(), proj, p, &spy, adapter.ContextMessage{Delta: "reply"}); !errors.Is(err, project.ErrTargetBlocked) {
						t.Fatalf("dispatch bypassed binding attached=%t: %v", attached, err)
					}
				}
				if spy.calls != 0 {
					t.Fatal("refused worker reached StreamMessage")
				}
			})
		}
	}
}

func TestVisibleNamesInBriefingAndContextPreserveCursor(t *testing.T) {
	ps := nameParticipants()
	text, err := renderBriefing("routing-rules.md", BriefingContext{AgentName: ps[0].name, AgentHandle: ps[0].handle(), Participants: ps})
	if err != nil || !strings.Contains(text, "@captain-a") || !strings.Contains(text, "@riley") || strings.Contains(text, "native-") {
		t.Fatalf("briefing %q: %v", text, err)
	}
	text, err = renderBriefing("talon-project-chat.md", BriefingContext{CaptainName: ps[0].handle()})
	if err != nil || !strings.Contains(text, "@captain-a") {
		t.Fatalf("captain handoff %q: %v", text, err)
	}
	log := []project.ChatMessage{msg("1", ps[0].name, "captain", "earlier"), msg("2", ps[1].name, "talon", "reply")}
	names := map[string]string{ps[0].name: ps[0].handle(), ps[1].name: ps[1].handle()}
	got := unseenContextLines(log, ps[0].name, "", names)
	if !reflect.DeepEqual(got, []string{"[riley (talon)]: reply"}) || log[0].Sender != ps[0].name {
		t.Fatalf("cursor or stored sender changed: %v", got)
	}
}

func TestBoundCaptainNamesAndDefaultRespondent(t *testing.T) {
	b := localCaptainBinding(t)
	proj := &project.Project{ID: b.ProjectID, OrchestratorID: b.AgentID, DefaultRespondentID: b.AgentID, TargetBindings: []project.TargetBinding{b}}
	disc := captainDiscovery(b)
	disc.Agents[0].Agent.DisplayName = "Riley Jr."
	participants := resolveProjectParticipants(proj, disc, nil)
	got := defaultRespondent(proj, participants, disc, nil)
	if got == nil || got.binding == nil || got.binding.AgentID != b.AgentID || got.name != b.RuntimeInstanceID || got.agent.Name != b.RuntimeAlias {
		t.Fatalf("default respondent lost the stable captain binding: %+v", got)
	}
	mention := parseMention("@" + got.handle())
	if index, err := mentionedParticipant(participants, mention); index != 0 || err != nil {
		t.Fatalf("bound captain generated mention did not route: %d %v", index, err)
	}
	// A stopped captain still contributes to collision checks, but cannot be
	// selected as the default respondent while it is unavailable.
	disc.Agents[0].Alive = false
	worker := nameParticipants()[1].agent
	worker.DisplayName = "Riley Jr"
	disc.Agents = append(disc.Agents, discovery.AgentResult{Agent: worker, Alive: true})
	proj.RoleAgentIDs = []string{worker.InstanceID}
	participants = resolveProjectParticipants(proj, disc, nil)
	if defaultRespondent(proj, participants, disc, nil) != nil {
		t.Fatal("unavailable bound captain resolved as another participant")
	}
	if index, err := mentionedParticipant(resolveProjectParticipants(proj, disc, nil, true), mention); index != -1 || err == nil {
		t.Fatalf("stopped bound captain's display-name collision routed: %d %v", index, err)
	}
}

func TestVisibleNamesPreserveFreshAndLegacyContext(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cs, err := project.NewChatStore()
	if err != nil {
		t.Fatal(err)
	}
	const projectID = "visible-context"
	for _, m := range []project.ChatMessage{
		msg("1", "user", "user", "start"),
		msg("2", "native-captain", "captain", "reply"),
		msg("3", "native-worker", "talon", "next"),
	} {
		if err := cs.Append(projectID, m); err != nil {
			t.Fatal(err)
		}
	}
	o := &ChatOrchestrator{chatStore: cs, handles: map[string]string{"native-captain": "riley-jr", "native-worker": "sam"}}
	full := []string{"[user]: start", "[riley-jr (captain)]: reply", "[sam (talon)]: next"}
	delta := []string{"[sam (talon)]: next"}
	key := projectID + "\x00native-captain"
	t.Cleanup(func() { sentSinceStart.Delete(key) })
	for _, aware := range []bool{false, true} {
		sentSinceStart.Delete(key)
		var agent adapter.Agent = &recAgent{}
		if aware {
			agent = &ctxAgent{}
		}
		first := o.unseenFor(projectID, "native-captain", "", nil, agent)
		want := full
		if aware {
			want = delta
		}
		if !reflect.DeepEqual(first.Full, full) || !reflect.DeepEqual(first.Delta, want) || !reflect.DeepEqual(first.Fallback, full) {
			t.Fatalf("first context aware=%t: %+v", aware, first)
		}
		later := o.unseenFor(projectID, "native-captain", "", nil, agent)
		if !reflect.DeepEqual(later.Full, full) || !reflect.DeepEqual(later.Delta, delta) || !reflect.DeepEqual(later.Fallback, delta) {
			t.Fatalf("later context aware=%t: %+v", aware, later)
		}
	}
}

func TestDefaultRespondentSettingPersistsAndRejectsNames(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store, err := project.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	proj, err := store.Create(project.CreateRequest{Name: "names"})
	if err != nil {
		t.Fatal(err)
	}
	proj.OrchestratorID = "id-captain"
	proj.RoleAgentIDs = []string{"id-worker"}
	if err := store.Save(*proj); err != nil {
		t.Fatal(err)
	}
	s := &Server{projectStore: store}
	for _, tc := range []struct {
		ref    string
		status int
	}{
		{"id-worker", http.StatusOK}, {"Riley", http.StatusBadRequest}, {"guest-worker", http.StatusBadRequest}, {"missing", http.StatusBadRequest}, {"", http.StatusOK},
	} {
		r := httptest.NewRequest("PUT", "/", strings.NewReader(`{"default_respondent_id":"`+tc.ref+`"}`))
		r.SetPathValue("id", proj.ID)
		w := httptest.NewRecorder()
		s.handleUpdateProject(w, r)
		if w.Code != tc.status {
			t.Fatalf("%q: %d %s", tc.ref, w.Code, w.Body.String())
		}
		fresh, err := project.NewStore()
		if err != nil {
			t.Fatal(err)
		}
		saved, err := fresh.Get(proj.ID)
		if err != nil {
			t.Fatal(err)
		}
		expected := "id-worker"
		if tc.ref == "" {
			expected = ""
		}
		if saved.DefaultRespondentID != expected {
			t.Fatalf("saved %q, want %q", saved.DefaultRespondentID, expected)
		}
	}
}

func TestProjectChatRejectsDuplicateDisplayNamesBeforeAdapter(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cs, err := project.NewChatStore()
	if err != nil {
		t.Fatal(err)
	}
	ps := nameParticipants()
	ps[1].agent.DisplayName = "Captain A"
	disc := discovery.Result{}
	for _, p := range ps {
		disc.Agents = append(disc.Agents, discovery.AgentResult{Agent: p.agent, Alive: true})
	}
	o := &ChatOrchestrator{chatStore: cs, cfg: func(context.Context) discovery.Result { return disc }}
	proj := &project.Project{ID: "project", OrchestratorID: "id-captain", RoleAgentIDs: []string{"id-worker"}}
	sse, err := NewSSEWriter(httptest.NewRecorder())
	if err != nil {
		t.Fatal(err)
	}
	for _, display := range []string{"Captain A", "Captain A."} {
		disc.Agents[1].Agent.DisplayName = display
		for _, alive := range []bool{true, false} {
			disc.Agents[1].Alive = alive
			err = o.RunProjectChat(context.Background(), proj, "@"+agentHandle(disc.Agents[1].Agent)+" reply", sse)
			if err == nil || !strings.Contains(err.Error(), "ambiguous") {
				t.Fatalf("ambiguous mention reached adapter with duplicate %q alive=%t: %v", display, alive, err)
			}
		}
	}
}

func TestAgentHandleRoundTripsThroughParserAndResolver(t *testing.T) {
	for _, display := range []string{"Riley Jr.", "Riley Jr,", "Riley Jr!", "Riley Jr?", "Riley Jr;", "Riley Jr:", " Riley Jr.!?;: ", "."} {
		t.Run(display, func(t *testing.T) {
			ps := nameParticipants()
			ps[0].agent.DisplayName = display
			handle := ps[0].handle()
			mentions := parseMentions("@" + handle + " please reply")
			if !reflect.DeepEqual(mentions, []string{handle}) {
				t.Fatalf("handle %q parsed as %q", handle, mentions)
			}
			index, err := mentionedParticipant(ps, mentions[0])
			if err != nil || index != 0 {
				t.Fatalf("generated handle routed to %d: %v", index, err)
			}
		})
	}
	// Normalizing punctuation creates a collision rather than routing to the
	// participant with the formerly shorter handle.
	ps := nameParticipants()
	ps[0].agent.DisplayName, ps[1].agent.DisplayName = "Riley Jr.", "Riley Jr"
	mention := parseMention("@" + ps[0].handle())
	if index, err := mentionedParticipant(ps, mention); index != -1 || err == nil {
		t.Fatalf("punctuation collision routed to %d: %v", index, err)
	}
}

type nameForwardingAgent struct {
	adapter.Agent
	replies  []string
	messages []string
}

func (a *nameForwardingAgent) StreamMessage(_ context.Context, message, _ string) (<-chan adapter.ChatEvent, error) {
	a.messages = append(a.messages, message)
	content := ""
	if len(a.messages) <= len(a.replies) {
		content = a.replies[len(a.messages)-1]
	}
	ch := make(chan adapter.ChatEvent, 1)
	ch <- adapter.ChatEvent{Type: "done", Content: content}
	close(ch)
	return ch, nil
}

func TestProjectChatRoutesGeneratedHandle(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cs, err := project.NewChatStore()
	if err != nil {
		t.Fatal(err)
	}
	ps := nameParticipants()
	ps[1].agent.DisplayName = "Riley Jr."
	disc := discovery.Result{}
	for _, p := range ps {
		disc.Agents = append(disc.Agents, discovery.AgentResult{Agent: p.agent, Alive: true})
	}
	worker := &nameForwardingAgent{replies: []string{"worker reply"}}
	proj := &project.Project{ID: "generated-handle", OrchestratorID: ps[0].agent.InstanceID, RoleAgentIDs: []string{ps[1].agent.InstanceID}}
	o := &ChatOrchestrator{chatStore: cs,
		cfg: func(context.Context) discovery.Result { return disc },
		newAgent: func(agent adapter.DiscoveredAgent) adapter.Agent {
			if agent.Name != ps[1].name {
				t.Fatalf("generated handle reached wrong adapter %q", agent.Name)
			}
			return worker
		},
	}
	sentSinceStart.Delete(proj.ID + "\x00" + ps[1].agent.InstanceID)
	t.Cleanup(func() { sentSinceStart.Delete(proj.ID + "\x00" + ps[1].agent.InstanceID) })
	if err := o.RunProjectChat(context.Background(), proj, "@"+ps[1].handle()+" reply", NewDiscardSSEWriter()); err != nil {
		t.Fatal(err)
	}
	if len(worker.messages) != 1 {
		t.Fatalf("worker turns=%d, want one", len(worker.messages))
	}
	messages, err := cs.Messages(proj.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	last := messages[len(messages)-1]
	if last.Sender != ps[1].agent.InstanceID || last.Content != "worker reply" {
		t.Fatalf("wrong stored response: sender=%q content=%q", last.Sender, last.Content)
	}
}

func TestProjectChatForwardsSharedDisplayNamesByNativeIdentity(t *testing.T) {
	for _, dynamic := range []bool{false, true} {
		t.Run(fmt.Sprintf("dynamic=%t", dynamic), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			cs, err := project.NewChatStore()
			if err != nil {
				t.Fatal(err)
			}
			store, err := instance.NewStore()
			if err != nil {
				t.Fatal(err)
			}
			ps := nameParticipants()
			ps[0].agent.DisplayName, ps[1].agent.DisplayName = "Sam", "Sam"
			const projectID = "shared-names"
			proj := &project.Project{ID: projectID, OrchestratorID: ps[0].agent.InstanceID}
			disc := discovery.Result{}
			for _, p := range ps {
				disc.Agents = append(disc.Agents, discovery.AgentResult{Agent: p.agent, Alive: true})
			}
			if !dynamic {
				proj.RoleAgentIDs = []string{ps[1].agent.InstanceID}
			}
			captain := &nameForwardingAgent{replies: []string{"@native-worker please reply [LISTENING]", "@native-captain self"}}
			worker := &nameForwardingAgent{replies: []string{"worker reply"}}
			discoveries := 0
			o := &ChatOrchestrator{chatStore: cs, instanceStore: store,
				cfg: func(context.Context) discovery.Result {
					discoveries++
					if dynamic && discoveries == 1 {
						return discovery.Result{Agents: disc.Agents[:1]}
					}
					return disc
				},
				newAgent: func(agent adapter.DiscoveredAgent) adapter.Agent {
					if agent.Name == ps[0].name {
						return captain
					}
					if agent.Name == ps[1].name {
						return worker
					}
					t.Fatalf("unexpected adapter %q", agent.Name)
					return nil
				},
			}
			if dynamic {
				// Only the fallback discovers this new project member. No provisioning
				// or service is involved; the store and adapters are test fixtures.
				if err := store.Save(instance.Instance{ID: ps[1].agent.InstanceID, Name: ps[1].name, DisplayName: "Sam", ProjectID: projectID}); err != nil {
					t.Fatal(err)
				}
			}
			sentSinceStart.Delete(projectID + "\x00" + ps[0].agent.InstanceID)
			sentSinceStart.Delete(projectID + "\x00" + ps[1].agent.InstanceID)
			t.Cleanup(func() {
				sentSinceStart.Delete(projectID + "\x00" + ps[0].agent.InstanceID)
				sentSinceStart.Delete(projectID + "\x00" + ps[1].agent.InstanceID)
			})
			if err := o.RunProjectChat(context.Background(), proj, "@native-captain start", NewDiscardSSEWriter()); err != nil {
				t.Fatal(err)
			}
			if len(worker.messages) != 1 || len(captain.messages) != 2 {
				t.Fatalf("worker turns=%d, captain turns=%d; want one handoff, one follow-up and no self-forward", len(worker.messages), len(captain.messages))
			}
			if !strings.Contains(worker.messages[0], "[sam (captain)]") || !strings.Contains(captain.messages[1], "[sam (talon)]") {
				t.Fatal("presentation handles missing from forwarded context")
			}
			messages, err := cs.Messages(projectID, 0)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, message := range messages {
				if message.Sender == ps[1].agent.InstanceID && message.Content == "worker reply" {
					found = true
				}
			}
			if !found {
				t.Fatal("forwarded response lost its stable sender identity")
			}
		})
	}
}
