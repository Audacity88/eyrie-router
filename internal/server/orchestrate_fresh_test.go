package server

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/project"
)

// recAgent records how it was sent to.
type recAgent struct {
	adapter.Agent
	plain []string
	ctxs  []adapter.ContextMessage
}

func (a *recAgent) StreamMessage(_ context.Context, m, _ string) (<-chan adapter.ChatEvent, error) {
	a.plain = append(a.plain, m)
	return closedEvents(), nil
}

type ctxAgent struct{ recAgent }

func (a *ctxAgent) StreamMessageContext(_ context.Context, m adapter.ContextMessage, _ string) (<-chan adapter.ChatEvent, error) {
	a.ctxs = append(a.ctxs, m)
	return closedEvents(), nil
}

func closedEvents() <-chan adapter.ChatEvent {
	ch := make(chan adapter.ChatEvent)
	close(ch)
	return ch
}

// Codex #552 item 4 / #595 (orchestrator half): every send carries both the
// delta and the full window, and an adapter that can tell a fresh session
// gets both, so it chooses on the session it opens.
func TestUnseenForCarriesFullAndDelta(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cs, err := project.NewChatStore()
	if err != nil {
		t.Fatal(err)
	}
	const pid = "proj-ctx-test"
	for _, m := range []project.ChatMessage{
		msg("1", "user", "user", "start"),
		msg("2", "zc", "captain", "first reply"),
		msg("3", "user", "user", "next"),
	} {
		if err := cs.Append(pid, m); err != nil {
			t.Fatal(err)
		}
	}
	full := []string{"[user]: start", "[zc (captain)]: first reply", "[user]: next"}
	delta := []string{"[user]: next"}
	o := &ChatOrchestrator{chatStore: cs}
	sentSinceStart.Delete(pid + "\x00zc")
	t.Cleanup(func() { sentSinceStart.Delete(pid + "\x00zc") })

	first := o.unseenFor(pid, "zc", "", nil, &recAgent{})
	if !reflect.DeepEqual(first.Delta, full) || !reflect.DeepEqual(first.Full, full) {
		t.Fatalf("first send since start = %+v, want full in both", first)
	}
	later := o.unseenFor(pid, "zc", "", nil, &recAgent{})
	if !reflect.DeepEqual(later.Delta, delta) || !reflect.DeepEqual(later.Full, full) {
		t.Fatalf("later send = %+v, want delta and full", later)
	}

	join := func(l []string) string { return "PRE|" + joinLines(l) }
	m := later.wrap(join)

	ca := &ctxAgent{}
	if _, err := sendWithContext(context.Background(), ca, m, pid); err != nil {
		t.Fatal(err)
	}
	if len(ca.ctxs) != 1 || ca.ctxs[0] != m || len(ca.plain) != 0 {
		t.Fatalf("context-capable agent got ctx=%v plain=%v, want both forms once", ca.ctxs, ca.plain)
	}
	pa := &recAgent{}
	if _, err := sendWithContext(context.Background(), pa, m, pid); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(pa.plain, []string{m.Delta}) {
		t.Fatalf("plain agent got %q, want the delta", pa.plain)
	}
	// Equal forms still use the context contract to acknowledge delivery.
	same := first.wrap(join)
	ca2 := &ctxAgent{}
	_, _ = sendWithContext(context.Background(), ca2, same, pid)
	if !reflect.DeepEqual(ca2.ctxs, []adapter.ContextMessage{same}) || len(ca2.plain) != 0 {
		t.Fatalf("identical forms: ctx=%v plain=%v", ca2.ctxs, ca2.plain)
	}
}

func joinLines(l []string) string {
	out := ""
	for i, s := range l {
		if i > 0 {
			out += "\n"
		}
		out += s
	}
	return out
}

func TestFreshSessionBriefPreservesResumedDeltaAfterRestart(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cs, err := project.NewChatStore()
	if err != nil {
		t.Fatal(err)
	}
	const pid = "project-resumed"
	for _, m := range []project.ChatMessage{
		msg("1", "user", "user", "old question"),
		msg("2", "captain", "captain", "old reply"),
		msg("3", "user", "user", "new delta"),
	} {
		if err := cs.Append(pid, m); err != nil {
			t.Fatal(err)
		}
	}
	o := &ChatOrchestrator{chatStore: cs}
	key := pid + "\x00captain"
	sentSinceStart.Delete(key)
	t.Cleanup(func() { sentSinceStart.Delete(key) })
	agent := &ctxAgent{}
	pair := o.unseenFor(pid, "captain", "", nil, agent)
	if !reflect.DeepEqual(pair.Delta, []string{"[user]: new delta"}) || len(pair.Full) != 3 {
		t.Fatalf("first send after restart lost the actual delta: %+v", pair)
	}
	proj := &project.Project{ID: pid, Name: "Fixture project", Goal: "Fixture goal"}
	for _, role := range []string{"commander", "captain", "talon"} {
		m := freshSessionBrief(agent, pair.wrap(joinLines), proj, projectParticipant{name: "captain", role: role}, nil, "captain", false)
		if m.Delta != "[user]: new delta" || !strings.Contains(m.Full, "Fixture project") || !strings.Contains(m.Full, "Fixture goal") || !strings.Contains(m.Full, "old question") {
			t.Fatalf("%s brief: %+v", role, m)
		}
		if _, err := sendWithContext(context.Background(), agent, m, pid); err != nil {
			t.Fatal(err)
		}
		if agent.ctxs[len(agent.ctxs)-1] != m {
			t.Fatal("shared dispatch contract changed the context pair")
		}
	}
	plain := &recAgent{}
	m := adapter.ContextMessage{Delta: "delta", Full: "full"}
	if got := freshSessionBrief(plain, m, proj, projectParticipant{name: "captain", role: "captain"}, nil, "captain", false); got != m {
		t.Fatal("legacy briefing changed")
	}
}

func TestFreshSessionBriefIncludesParticipantContextInEveryPrompt(t *testing.T) {
	proj := &project.Project{ID: "brief-fixture", Name: "Fixture project", Goal: "Fixture goal"}
	for _, role := range []string{"commander", "captain", "talon"} {
		for _, fallback := range []string{"", "transport fallback"} {
			t.Run(role+"/"+fallback, func(t *testing.T) {
				ps := nameParticipants()
				ps[0].role = role
				agent := &ctxAgent{}
				m := freshSessionBrief(agent, adapter.ContextMessage{Delta: "delta", Full: "history", Fallback: fallback}, proj, ps[0], ps, ps[0].handle(), true)
				if _, err := sendWithContext(context.Background(), agent, m, proj.ID); err != nil {
					t.Fatal(err)
				}
				sent := agent.ctxs[0]
				for form, prompt := range map[string]string{"Delta": sent.Delta, "Full": sent.Full, "Fallback": sent.Fallback} {
					for _, want := range []string{"Fixture project", "Fixture goal", "Your visible chat name is @captain-a", "Project participants: @captain-a @riley"} {
						if !strings.Contains(prompt, want) {
							t.Errorf("%s omitted %q: %s", form, want, prompt)
						}
					}
					if strings.Count(prompt, "ROUTING RULES:") != 1 {
						t.Errorf("%s must contain exactly one routing brief: %s", form, prompt)
					}
				}
				wantFallback := fallback
				if wantFallback == "" {
					wantFallback = "delta"
				}
				if !strings.HasSuffix(sent.Delta, "\n\ndelta") || !strings.HasSuffix(sent.Full, "\n\nhistory") || !strings.HasSuffix(sent.Fallback, "\n\n"+wantFallback) {
					t.Fatalf("prompt content changed: %+v", sent)
				}
			})
		}
	}
}

// Records the ContextMessage handed to an adapter with an existing bound
// session, which consumes Delta rather than the fresh-session Full prompt.
type briefingContextAgent struct {
	targetAdapterSpy
	replies []string
	prompts []adapter.ContextMessage
}

func (a *briefingContextAgent) StreamMessageContext(_ context.Context, m adapter.ContextMessage, session string) (<-chan adapter.ChatEvent, error) {
	a.sentSession = session
	a.prompts = append(a.prompts, m)
	content := ""
	if len(a.prompts) <= len(a.replies) {
		content = a.replies[len(a.prompts)-1]
	}
	ch := make(chan adapter.ChatEvent, 1)
	ch <- adapter.ChatEvent{Type: "done", Content: content}
	close(ch)
	return ch, nil
}

func TestProjectChatBriefsBoundResumedAndForwardedParticipants(t *testing.T) {
	for _, route := range []string{"direct", "forward", "listener", "expected"} {
		t.Run(route, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			cs, err := project.NewChatStore()
			if err != nil {
				t.Fatal(err)
			}
			b := localCaptainBinding(t)
			b.DisplayName = "Captain A"
			ps := nameParticipants()
			ps[0].name = b.RuntimeAlias
			ps[0].agent = captainDiscovery(b).Agents[0].Agent
			ps[0].agent.DisplayName = b.DisplayName
			proj := &project.Project{ID: b.ProjectID, Name: "Fixture project", Goal: "Fixture goal", OrchestratorID: b.AgentID, TargetBindings: []project.TargetBinding{b}, RoleAgentIDs: []string{ps[1].agent.InstanceID}}
			captain := &briefingContextAgent{targetAdapterSpy: captainSpy(b).targetAdapterSpy, replies: []string{"captain reply"}}
			worker := &briefingContextAgent{replies: []string{"worker reply"}}
			if route == "forward" || route == "listener" {
				captain.replies = []string{"@riley please reply", "finished"}
			}
			if route == "listener" {
				captain.replies[0] += " [LISTENING]"
			}
			disc := discovery.Result{}
			for _, p := range ps {
				disc.Agents = append(disc.Agents, discovery.AgentResult{Agent: p.agent, Alive: true})
				key := proj.ID + "\x00" + p.name
				sentSinceStart.Delete(key)
				t.Cleanup(func() { sentSinceStart.Delete(key) })
			}
			o := &ChatOrchestrator{chatStore: cs, cfg: func(context.Context) discovery.Result { return disc }, newAgent: func(a adapter.DiscoveredAgent) adapter.Agent {
				if a.Name == ps[0].name {
					return captain
				}
				return worker
			}}
			if route == "expected" {
				o.expect = []string{ps[0].agent.InstanceID, ps[1].agent.InstanceID}
			}
			if err := o.RunProjectChat(context.Background(), proj, "start", NewDiscardSSEWriter()); err != nil {
				t.Fatal(err)
			}
			if len(captain.prompts) == 0 || captain.sentSession != b.NativeSessionID {
				t.Fatalf("bound captain missed its existing session: %+v", captain)
			}
			if route != "direct" && len(worker.prompts) != 1 {
				t.Fatalf("worker got %d prompts", len(worker.prompts))
			}
			for i, agent := range []*briefingContextAgent{captain, worker} {
				for j, prompt := range agent.prompts {
					forms := map[string]string{"Full": prompt.Full}
					if j == 0 {
						forms["Delta"], forms["Fallback"] = prompt.Delta, prompt.Fallback
					} else if strings.Contains(prompt.Delta, "ROUTING RULES") {
						t.Fatal("resumed follow-up repeated first-project instructions")
					}
					for form, text := range forms {
						for _, want := range []string{"Your visible chat name is @" + ps[i].handle(), "Project participants: @captain-a @riley", "Fixture goal"} {
							if !strings.Contains(text, want) {
								t.Errorf("%s %s omitted %q", ps[i].name, form, want)
							}
						}
					}
				}
			}
			if !strings.Contains(captain.prompts[0].Delta, "Follow these steps IN ORDER") {
				t.Fatal("resumed bound captain missed its first-project workflow")
			}
			if route == "listener" && len(captain.prompts) != 2 {
				t.Fatalf("listener got %d turns, want 2", len(captain.prompts))
			}
			messages, err := cs.Messages(proj.ID, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, note := range messages {
				if strings.HasPrefix(note.Content, "briefing sent to ") && !strings.Contains(captain.prompts[0].Full, note.Detail) && (len(worker.prompts) == 0 || !strings.Contains(worker.prompts[0].Full, note.Detail)) {
					t.Fatal("briefing detail did not match any dispatched prompt")
				}
			}
		})
	}
}
