package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/project"
)

func TestProbeEYNameF2b383LegacySenderKeepsContextCursor(t *testing.T) {
	s, saved := projectWriteFixture(t)
	proj, disc, captain, worker := sharedNativeNameProject(t)
	proj.ID = saved.ID
	worker.RuntimeAlias = "native-worker"
	proj.TargetBindings[1].RuntimeAlias = worker.RuntimeAlias
	disc.Agents[1].Agent.Name = worker.RuntimeAlias
	for i := range proj.TargetBindings {
		proj.TargetBindings[i].ProjectID = proj.ID
	}
	proj.DefaultRespondentID = captain.AgentID
	since := time.Now().Add(-time.Minute)
	for _, m := range []project.ChatMessage{
		{ID: "old-user", Sender: "user", Role: "user", Content: "already seen", Timestamp: since},
		{ID: "old-reply", Sender: captain.RuntimeAlias, Role: "captain", Content: "legacy reply", Timestamp: since.Add(time.Second)},
		{ID: "new-context", Sender: worker.RuntimeAlias, Role: "talon", Content: "unseen worker reply", Timestamp: since.Add(2 * time.Second)},
	} {
		if err := s.chatStore.Append(proj.ID, m); err != nil {
			t.Fatal(err)
		}
	}
	agent := &briefingContextAgent{targetAdapterSpy: captainSpy(captain).targetAdapterSpy}
	o := &ChatOrchestrator{chatStore: s.chatStore, cfg: func(context.Context) discovery.Result { return disc }, newAgent: func(a adapter.DiscoveredAgent) adapter.Agent {
		if a.InstanceID != captain.RuntimeInstanceID {
			t.Fatalf("unexpected dispatch to %q", a.InstanceID)
		}
		return agent
	}}
	key := proj.ID + "\x00" + captain.RuntimeInstanceID
	sentSinceStart.Delete(key)
	t.Cleanup(func() { sentSinceStart.Delete(key) })
	if err := o.RunProjectChat(context.Background(), proj, "continue", NewDiscardSSEWriter()); err != nil {
		t.Fatal(err)
	}
	if len(agent.prompts) != 1 || agent.sentSession != captain.NativeSessionID {
		t.Fatalf("resumed session dispatch: %+v", agent)
	}
	prompt := agent.prompts[0]
	if strings.Contains(prompt.Delta, "already seen") || strings.Contains(prompt.Delta, "legacy reply") || !strings.Contains(prompt.Delta, "[riley-jr (talon)]: unseen worker reply") {
		t.Errorf("legacy reply did not retain its cursor: %q", prompt.Delta)
	}
	if !strings.Contains(prompt.Full, "already seen") || !strings.Contains(prompt.Full, "legacy reply") {
		t.Errorf("fresh-session history lost legacy messages: %q", prompt.Full)
	}
	if !o.repliedSince(proj.ID, captain.RuntimeInstanceID, since) || o.repliedSince(proj.ID, captain.RuntimeInstanceID, since.Add(2*time.Second)) {
		t.Error("legacy sender did not retain its expected-reply timestamp")
	}
	o.expect = []string{captain.RuntimeInstanceID}
	o.runExpectedFollowUps(context.Background(), proj, resolveProjectParticipants(proj, disc, nil), since, false, "captain-a", nil, NewDiscardSSEWriter())
	if len(agent.prompts) != 1 {
		t.Error("expected follow-up repeated an already recorded legacy reply")
	}
	stored, err := s.chatStore.Messages(proj.ID, 0)
	if err != nil || stored[1].Sender != captain.RuntimeAlias {
		t.Fatalf("legacy log was rewritten: %v %v", stored, err)
	}
}

func TestProbeEYName8cf993CommanderTriggerNotAdoptedByNativeNameEyrie(t *testing.T) {
	s, saved := projectWriteFixture(t)
	proj, disc, captain, _ := sharedNativeNameProject(t)
	proj.ID = saved.ID
	captain.RuntimeAlias = "eyrie"
	proj.TargetBindings[0].RuntimeAlias = captain.RuntimeAlias
	disc.Agents[0].Agent.Name = captain.RuntimeAlias
	for i := range proj.TargetBindings {
		proj.TargetBindings[i].ProjectID = proj.ID
	}
	since := time.Now().Add(-time.Minute)
	trigger := project.ChatMessage{ID: "commander-trigger", Sender: "eyrie", Role: "commander", Content: "please follow up", Timestamp: since}
	if err := s.chatStore.Append(proj.ID, trigger); err != nil {
		t.Fatal(err)
	}
	agent := &briefingContextAgent{targetAdapterSpy: captainSpy(captain).targetAdapterSpy, replies: []string{"actual reply"}}
	o := &ChatOrchestrator{
		chatStore: s.chatStore, legacySenders: legacyChatSenders(proj, disc, s.instanceStore), handles: agentHandles(disc),
		expect:   []string{captain.RuntimeInstanceID},
		newAgent: func(adapter.DiscoveredAgent) adapter.Agent { return agent },
	}
	if o.repliedSince(proj.ID, captain.RuntimeInstanceID, since) {
		t.Error("commander trigger counted as the participant's reply")
	}
	key := proj.ID + "\x00" + captain.RuntimeInstanceID
	sentSinceStart.Delete(key)
	t.Cleanup(func() { sentSinceStart.Delete(key) })
	pair := o.unseenFor(proj.ID, captain.RuntimeInstanceID, "", nil, agent)
	if got := strings.Join(pair.Delta, "\n"); got != "[eyrie (commander)]: please follow up" {
		t.Errorf("commander trigger lost or misattributed in delta: %q", got)
	}
	o.runExpectedFollowUps(context.Background(), proj, resolveProjectParticipants(proj, disc, s.instanceStore), since, false, captain.RuntimeInstanceID, nil, NewDiscardSSEWriter())
	if len(agent.prompts) != 1 || !strings.Contains(agent.prompts[0].Delta, "[eyrie (commander)]: please follow up") {
		t.Fatalf("expected participant did not receive commander trigger: %+v", agent.prompts)
	}
	if !o.repliedSince(proj.ID, captain.RuntimeInstanceID, since) {
		t.Error("actual participant response did not count as a reply")
	}
	stored, err := s.chatStore.Messages(proj.ID, 0)
	if err != nil || len(stored) == 0 || stored[0].ID != trigger.ID || stored[0].Sender != trigger.Sender || stored[0].Role != trigger.Role || stored[0].Content != trigger.Content || !stored[0].Timestamp.Equal(trigger.Timestamp) {
		t.Fatalf("commander trigger was rewritten: %v %v", stored, err)
	}
}

func TestCommanderExchangeReceiptDistinguishesTriggersFromAgentReplies(t *testing.T) {
	for _, role := range []string{"commander-reply", "commander-trigger", "external"} {
		t.Run(role, func(t *testing.T) {
			s, saved := projectWriteFixture(t)
			proj, disc, captain, _ := sharedNativeNameProject(t)
			proj.ID = saved.ID
			message := "please reply"
			reply := msg("injected", captain.RuntimeInstanceID, "commander", message)
			wantReply := role == "commander-reply"
			if !wantReply {
				captain.RuntimeInstanceID = "eyrie"
				disc.Agents[0].Agent.InstanceID = captain.RuntimeInstanceID
				proj.TargetBindings[0] = captain
				reply.Sender = captain.RuntimeInstanceID
				reply.Content = "not a participant reply"
				if role == "external" {
					reply.Role = externalRole
				}
			}
			for i := range proj.TargetBindings {
				proj.TargetBindings[i].ProjectID = proj.ID
			}
			proj.DefaultRespondentID = captain.AgentID
			agent := &briefingContextAgent{targetAdapterSpy: captainSpy(captain).targetAdapterSpy}
			injected := false
			o := &ChatOrchestrator{
				chatStore: s.chatStore, instanceStore: s.instanceStore,
				cfg:           func(context.Context) discovery.Result { return disc },
				triggerSender: "eyrie", triggerRole: "commander", expect: []string{captain.RuntimeInstanceID},
				newAgent: func(adapter.DiscoveredAgent) adapter.Agent {
					if !injected {
						injected = true
						reply.Timestamp = time.Now()
						if err := s.chatStore.Append(proj.ID, reply); err != nil {
							t.Error(err)
						}
					}
					return agent
				},
			}
			key := proj.ID + "\x00" + captain.RuntimeInstanceID
			t.Cleanup(func() { sentSinceStart.Delete(key) })
			var receipt struct {
				Status   string            `json:"status"`
				Messages []exchangeMessage `json:"messages"`
				Replied  []string          `json:"replied"`
				NoReply  []string          `json:"no_reply"`
			}
			result := s.runCommanderExchange(context.Background(), proj, message, o, 1)
			if err := json.Unmarshal([]byte(result), &receipt); err != nil || receipt.Status != "completed" {
				t.Fatalf("exchange receipt: %s, %v", result, err)
			}
			if (len(receipt.Replied) == 1) != wantReply || (len(receipt.NoReply) == 1) == wantReply {
				t.Fatalf("wrong reply attribution: %s", result)
			}
			if wantReply {
				found := false
				for _, m := range receipt.Messages {
					found = found || (m.Sender == reply.Sender && m.Role == reply.Role && m.Content == reply.Content)
				}
				if !found {
					t.Fatalf("real commander-agent reply matching trigger text was omitted: %s", result)
				}
			}
		})
	}
}

func TestLegacySenderSnapshotsRefuseCollisionsAndPreserveStableIDs(t *testing.T) {
	for _, mode := range []string{"unique", "config-identity", "inactive-peer", "absent-binding-peer", "absent-store-peer", "unreadable-store", "stable-shadow", "absent-stable-owner", "external", "system", "user", "commander-trigger", "stable-commander-trigger", "stable-external", "stable-unknown", "legacy-commander", "stable-commander", "cut-reply", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			s, proj := projectWriteFixture(t)
			a := adapter.DiscoveredAgent{Name: "native", InstanceID: "runtime-a", DisplayName: "Visible A"}
			disc := discovery.Result{Agents: []discovery.AgentResult{{Agent: a, Alive: true}}}
			m := msg("legacy", a.Name, "talon", "old reply")
			wantReply := true
			switch mode {
			case "config-identity":
				a.InstanceID, a.ConfigPath = "", "/tmp/legacy-sender/config.json"
				disc.Agents[0].Agent = a
			case "inactive-peer":
				disc.Agents = append(disc.Agents, discovery.AgentResult{Agent: adapter.DiscoveredAgent{Name: a.Name, InstanceID: "runtime-b"}})
				wantReply = false
			case "absent-binding-peer":
				proj.TargetBindings = []project.TargetBinding{{RuntimeInstanceID: "runtime-b", RuntimeAlias: a.Name}}
				wantReply = false
			case "absent-store-peer":
				if err := s.instanceStore.Save(instance.Instance{ID: "runtime-b", Name: a.Name, Framework: adapter.FrameworkCodex}); err != nil {
					t.Fatal(err)
				}
				wantReply = false
			case "unreadable-store":
				dir := filepath.Join(os.Getenv("HOME"), ".eyrie", "instances")
				if err := os.Remove(dir); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dir, []byte("not a directory"), 0600); err != nil {
					t.Fatal(err)
				}
				wantReply = false
			case "stable-shadow", "absent-stable-owner":
				m.Sender = a.InstanceID
				disc.Agents = append(disc.Agents, discovery.AgentResult{Agent: adapter.DiscoveredAgent{Name: a.InstanceID, InstanceID: "runtime-b"}, Alive: true})
				if mode == "absent-stable-owner" {
					disc.Agents = disc.Agents[1:]
					proj.TargetBindings = []project.TargetBinding{{RuntimeInstanceID: a.InstanceID, RuntimeAlias: a.Name}}
				}
			case "external", "system", "user":
				m.Role = mode
				wantReply = false
			case "commander-trigger", "stable-commander-trigger":
				a.Name, m.Sender, m.Role = "eyrie", "eyrie", "commander"
				if mode == "stable-commander-trigger" {
					a.InstanceID = "eyrie"
				}
				disc.Agents[0].Agent = a
				wantReply = false
			case "stable-external", "stable-unknown":
				m.Sender = a.InstanceID
				m.Role = strings.TrimPrefix(mode, "stable-")
				wantReply = false
			case "legacy-commander", "stable-commander":
				m.Role = "commander"
				if mode == "stable-commander" {
					m.Sender = a.InstanceID
				}
			case "cut-reply":
				m.Content += cutOffMarker
				m.ExchangeTimedOut = true
				wantReply = false
			}
			runtimeID := discovery.AgentID(a)
			if err := s.chatStore.Append(proj.ID, m); err != nil {
				t.Fatal(err)
			}
			if mode == "mixed" {
				for _, next := range []project.ChatMessage{msg("between", "user", "user", "seen by stable reply"), msg("stable", a.InstanceID, "talon", "stable reply")} {
					if err := s.chatStore.Append(proj.ID, next); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := s.chatStore.Append(proj.ID, msg("new", "user", "user", "unseen")); err != nil {
				t.Fatal(err)
			}
			o := &ChatOrchestrator{chatStore: s.chatStore, legacySenders: legacyChatSenders(proj, disc, s.instanceStore)}
			if got := o.repliedSince(proj.ID, runtimeID, time.Time{}); got != wantReply {
				t.Fatalf("reply attribution: got %t want %t", got, wantReply)
			}
			if o.repliedSince(proj.ID, "runtime-b", time.Time{}) {
				t.Fatal("a same-name peer adopted the historical reply")
			}
			pair := o.unseenFor(proj.ID, runtimeID, "", nil, &ctxAgent{})
			key := proj.ID + "\x00" + runtimeID
			t.Cleanup(func() { sentSinceStart.Delete(key) })
			// Interrupted replies still advance context, but do not satisfy expect.
			wantCursor := wantReply || mode == "cut-reply"
			if strings.Contains(strings.Join(pair.Delta, "\n"), "old reply") == wantCursor || strings.Contains(strings.Join(pair.Delta, "\n"), "seen by stable reply") {
				t.Fatalf("context cursor adopted the wrong identity: %q", pair.Delta)
			}
			stored, err := s.chatStore.Messages(proj.ID, 0)
			if err != nil || stored[0].Sender != m.Sender {
				t.Fatalf("stored identity changed: %v %v", stored, err)
			}
		})
	}
}

func TestProjectChatLegacyWorkerCursorOnForwardingAndExpectedRoutes(t *testing.T) {
	for _, route := range []string{"mention", "listener", "expected", "forward", "dynamic"} {
		t.Run(route, func(t *testing.T) {
			s, saved := projectWriteFixture(t)
			proj, disc, captain, worker := sharedNativeNameProject(t)
			proj.ID = saved.ID
			worker.RuntimeAlias = "eyrie"
			proj.TargetBindings[1].RuntimeAlias = worker.RuntimeAlias
			disc.Agents[1].Agent.Name = worker.RuntimeAlias
			for i := range proj.TargetBindings {
				proj.TargetBindings[i].ProjectID = proj.ID
			}
			proj.DefaultRespondentID = ""
			for _, m := range []project.ChatMessage{
				msg("old-user", "user", "user", "already seen by worker"),
				msg("old-worker", worker.RuntimeAlias, "talon", "legacy worker reply"),
				msg("old-captain", captain.RuntimeAlias, "captain", "unseen captain reply"),
				msg("commander-trigger", "eyrie", "commander", "unseen commander trigger"),
			} {
				if err := s.chatStore.Append(proj.ID, m); err != nil {
					t.Fatal(err)
				}
			}
			capAgent := &briefingContextAgent{targetAdapterSpy: captainSpy(captain).targetAdapterSpy, replies: []string{"captain reply"}}
			workerAgent := &briefingContextAgent{targetAdapterSpy: captainSpy(worker).targetAdapterSpy, replies: []string{"worker reply"}}
			discoveries := 0
			o := &ChatOrchestrator{chatStore: s.chatStore, instanceStore: s.instanceStore, cfg: func(context.Context) discovery.Result {
				discoveries++
				if route == "dynamic" && discoveries == 1 {
					return discovery.Result{Agents: disc.Agents[:1]}
				}
				return disc
			}, newAgent: func(a adapter.DiscoveredAgent) adapter.Agent {
				if a.InstanceID == captain.RuntimeInstanceID {
					return capAgent
				}
				return workerAgent
			}}
			message := "continue"
			switch route {
			case "mention":
				message = "@riley-jr continue"
			case "listener":
				s.chatStore.SetListening(proj.ID, worker.RuntimeInstanceID)
			case "expected":
				o.expect = []string{captain.RuntimeInstanceID, worker.RuntimeInstanceID}
			case "forward", "dynamic":
				capAgent.replies = []string{"@riley-jr continue"}
			}
			if route == "dynamic" {
				proj.RoleAgentIDs = nil
				if err := s.instanceStore.Save(instance.Instance{ID: worker.RuntimeInstanceID, Name: worker.RuntimeAlias, Framework: worker.Runtime, ProjectID: proj.ID}); err != nil {
					t.Fatal(err)
				}
			}
			for _, b := range []project.TargetBinding{captain, worker} {
				key := proj.ID + "\x00" + b.RuntimeInstanceID
				sentSinceStart.Delete(key)
				t.Cleanup(func() { sentSinceStart.Delete(key) })
			}
			if err := o.RunProjectChat(context.Background(), proj, message, NewDiscardSSEWriter()); err != nil {
				t.Fatal(err)
			}
			if len(workerAgent.prompts) != 1 || workerAgent.sentSession != worker.NativeSessionID {
				t.Fatalf("worker did not resume once: %+v", workerAgent)
			}
			delta := workerAgent.prompts[0].Delta
			if strings.Contains(delta, "already seen by worker") || strings.Contains(delta, "legacy worker reply") || !strings.Contains(delta, "[captain-a (captain)]: unseen captain reply") || !strings.Contains(delta, "[eyrie (commander)]: unseen commander trigger") {
				t.Fatalf("worker lost its legacy cursor: %q", delta)
			}
		})
	}
}
