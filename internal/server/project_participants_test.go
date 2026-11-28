package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/project"
)

// Two legacy ZeroClaw configs both scan as "zeroclaw". A dead record
// appearing first must not demote the live captain to a talon.
func TestResolveProjectParticipantsPrefersAliveCaptain(t *testing.T) {
	disc := discovery.Result{Agents: []discovery.AgentResult{
		{Agent: adapter.DiscoveredAgent{Name: "zeroclaw", Framework: "zeroclaw", Port: 42619}, Alive: false},
		{Agent: adapter.DiscoveredAgent{Name: "zeroclaw", DisplayName: "fable", Framework: "zeroclaw", Port: 42617}, Alive: true},
		{Agent: adapter.DiscoveredAgent{Name: "coordinator", DisplayName: "Coordinator", Framework: "codex"}, Alive: true},
	}}
	proj := &project.Project{OrchestratorID: "zeroclaw", RoleAgentIDs: []string{"zeroclaw", "coordinator"}}
	got := resolveProjectParticipants(proj, disc, nil)
	if len(got) != 2 {
		t.Fatalf("want 2 participants, got %d: %+v", len(got), got)
	}
	if got[0].role != "captain" || got[0].agent.Port != 42617 || got[0].agent.DisplayName != "fable" {
		t.Fatalf("captain resolved to %+v, want the live fable on 42617", got[0])
	}
	if got[1].name != "coordinator" || got[1].role != "talon" {
		t.Fatalf("second participant %+v, want coordinator talon", got[1])
	}
}

func TestResolveCaptainAgentKeepsExactInstance(t *testing.T) {
	disc := discovery.Result{Agents: []discovery.AgentResult{
		{Agent: adapter.DiscoveredAgent{Name: "zeroclaw", InstanceID: "other", Framework: "zeroclaw"}, Alive: true},
		{Agent: adapter.DiscoveredAgent{Name: "zeroclaw", InstanceID: "selected", Framework: "zeroclaw"}, Alive: false},
	}}
	proj := &project.Project{OrchestratorID: "selected"}
	got, err := resolveCaptainAgent(proj, disc, nil)
	if err != nil || got == nil || got.Agent.InstanceID != "selected" || got.Alive {
		t.Fatalf("exact stopped captain must stay selected: got %+v, err %v", got, err)
	}
}

func TestResolveCaptainAgentKeepsStoppedFallback(t *testing.T) {
	disc := discovery.Result{Agents: []discovery.AgentResult{
		{Agent: adapter.DiscoveredAgent{Name: "zeroclaw", Framework: "zeroclaw"}, Alive: false},
	}}
	proj := &project.Project{OrchestratorID: "zeroclaw"}
	got, err := resolveCaptainAgent(proj, disc, nil)
	if err != nil || got == nil || got.Alive {
		t.Fatalf("stopped captain must remain available to launch: got %+v, err %v", got, err)
	}
}

func TestProjectParticipantMatchesDisplayName(t *testing.T) {
	p := projectParticipant{
		name:  "zeroclaw",
		role:  "captain",
		agent: adapter.DiscoveredAgent{Name: "zeroclaw", DisplayName: "fable"},
	}
	for _, m := range []string{"zeroclaw", "Captain", "fable", "FABLE"} {
		if !p.matches(m) {
			t.Errorf("matches(%q) = false, want true", m)
		}
	}
	for _, m := range []string{"coordinator", "talon", ""} {
		if p.matches(m) {
			t.Errorf("matches(%q) = true, want false", m)
		}
	}
	noDisplay := projectParticipant{name: "coordinator", role: "talon"}
	if noDisplay.matches("") {
		t.Error("empty mention must not match an empty display name")
	}
}

func TestParticipantLabels(t *testing.T) {
	parts := []projectParticipant{
		{name: "zeroclaw", role: "captain", agent: adapter.DiscoveredAgent{DisplayName: "fable"}},
		{name: "coordinator", role: "talon", agent: adapter.DiscoveredAgent{DisplayName: "Coordinator"}},
	}
	got := participantLabels(parts)
	want := "zeroclaw (fable, captain), coordinator (talon)"
	if got != want {
		t.Fatalf("participantLabels = %q, want %q", got, want)
	}
	if got := participantLabels(nil); !strings.Contains(got, "none") {
		t.Fatalf("empty labels = %q", got)
	}
}

// A top-level IDENTITY.md can set a display name that differs from the
// ZeroClaw agent alias; @alias must still reach the agent.
func TestProjectParticipantMatchesZeroClawAliasBesideIdentityName(t *testing.T) {
	t.Setenv("EYRIE_ZEROCLAW_AGENT", "")
	cfg := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfg, []byte("[acp]\ndefault_agent = \"fable\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := projectParticipant{
		name: "zeroclaw",
		role: "captain",
		agent: adapter.DiscoveredAgent{
			Name: "zeroclaw", DisplayName: "Nova", Framework: adapter.FrameworkZeroClaw, ConfigPath: cfg,
		},
	}
	for _, m := range []string{"fable", "Nova", "zeroclaw", "captain"} {
		if !p.matches(m) {
			t.Errorf("matches(%q) = false, want true", m)
		}
	}
	if got, want := participantLabels([]projectParticipant{p}), "zeroclaw (Nova, fable, captain)"; got != want {
		t.Errorf("participantLabels = %q, want %q", got, want)
	}
}

func TestCaptainPickerSaveRoutesNextMessage(t *testing.T) {
	for _, message := range []string{"hello", "@fable hello", "@FABLE hello"} {
		t.Run(message, func(t *testing.T) {
			t.Setenv("EYRIE_ZEROCLAW_AGENT", "")
			s, proj := projectWriteFixture(t)
			cfg := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(cfg, []byte("[acp]\ndefault_agent = \"fable\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			const pickedID = "discovered-fixture-live"
			r := httptest.NewRequest(http.MethodPut, "/api/projects/"+proj.ID, strings.NewReader(`{"orchestrator_id":"`+pickedID+`"}`))
			r.SetPathValue("id", proj.ID)
			w := httptest.NewRecorder()
			s.updateProject(w, r, func(*project.Project) {})
			if w.Code != http.StatusOK {
				t.Fatalf("save captain: %d %s", w.Code, w.Body.String())
			}
			proj, err := s.projectStore.Get(proj.ID)
			if err != nil || proj.OrchestratorID != pickedID {
				t.Fatalf("stable captain ID not saved: %+v, %v", proj, err)
			}
			disc := discovery.Result{Agents: []discovery.AgentResult{
				{Agent: adapter.DiscoveredAgent{Name: "zeroclaw", InstanceID: "discovered-fixture-dead", Framework: "zeroclaw"}},
				{Agent: adapter.DiscoveredAgent{Name: "zeroclaw", InstanceID: pickedID, DisplayName: "fable", Framework: "zeroclaw", ConfigPath: cfg, Port: 42617}, Alive: true},
			}}
			fake := &recAgent{}
			constructed := 0
			o := &ChatOrchestrator{chatStore: s.chatStore, cfg: func(context.Context) discovery.Result { return disc },
				newAgent: func(d adapter.DiscoveredAgent) adapter.Agent {
					constructed++
					if d.InstanceID != pickedID || d.Port != 42617 {
						t.Fatalf("sent to wrong runtime: %+v", d)
					}
					return fake
				}}
			if err := o.RunProjectChat(context.Background(), proj, message, NewDiscardSSEWriter()); err != nil {
				t.Fatal(err)
			}
			if constructed != 1 || len(fake.plain) != 1 || !strings.Contains(fake.plain[0], message) {
				t.Fatalf("dispatches %d, messages %q", constructed, fake.plain)
			}
		})
	}
}

func TestUnmatchedMentionListsParticipantsAndSendsNothing(t *testing.T) {
	s, proj := projectWriteFixture(t)
	proj.OrchestratorID = "zeroclaw"
	disc := discovery.Result{Agents: []discovery.AgentResult{
		{Agent: adapter.DiscoveredAgent{Name: "zeroclaw", DisplayName: "old", Framework: "zeroclaw"}},
		{Agent: adapter.DiscoveredAgent{Name: "zeroclaw", DisplayName: "fable", Framework: "zeroclaw"}, Alive: true},
	}}
	var active sync.Map
	o := &ChatOrchestrator{chatStore: s.chatStore, activeChats: &active,
		cfg: func(context.Context) discovery.Result { return disc },
		newAgent: func(adapter.DiscoveredAgent) adapter.Agent {
			t.Fatal("unmatched mention constructed an adapter")
			return nil
		}}
	for _, mention := range []string{"@missing", "@old"} {
		err := o.RunProjectChat(context.Background(), proj, mention+" hello", NewDiscardSSEWriter())
		if err == nil || !strings.Contains(err.Error(), "no live participant matches "+mention) ||
			!strings.Contains(err.Error(), "zeroclaw (fable, captain)") {
			t.Fatalf("error: %v", err)
		}
		if _, busy := active.Load(proj.ID); busy {
			t.Fatal("refused mention retained the project chat slot")
		}
	}
	msgs, err := s.chatStore.Messages(proj.ID, 0)
	if err != nil || len(msgs) != 0 {
		t.Fatalf("refused mention persisted messages: %+v, %v", msgs, err)
	}
}

func TestExternalSenderCannotClaimDisplayNameOrAlias(t *testing.T) {
	t.Setenv("EYRIE_ZEROCLAW_AGENT", "")
	cfg := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfg, []byte("[acp]\ndefault_agent = \"fable\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	disc := discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{
		Name: "zeroclaw", DisplayName: "nova", Framework: "zeroclaw", ConfigPath: cfg,
	}}}}
	for _, name := range []string{"nova", "fable"} {
		if err := validateExternalSender(name, &project.Project{}, disc, nil); err == nil {
			t.Fatalf("external sender claimed %q", name)
		}
	}
}

func TestCaptainPickerMissingSelectedInstanceDoesNotRetargetByName(t *testing.T) {
	s, proj := projectWriteFixture(t)
	inst := instance.Instance{ID: "selected-instance", Name: "same-name", Framework: "codex"}
	if err := s.instanceStore.Save(inst); err != nil {
		t.Fatal(err)
	}
	proj.OrchestratorID = inst.ID
	disc := discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{
		Name: inst.Name, InstanceID: "another-runtime", Framework: "codex",
	}, Alive: true}}}
	if got, err := resolveCaptainAgent(proj, disc, s.instanceStore); got != nil || !errors.Is(err, project.ErrTargetMissing) {
		t.Fatalf("missing selected captain retargeted: %+v, %v", got, err)
	}
}

func TestProjectParticipantMatchesStableIdentityAndNativeName(t *testing.T) {
	p := projectParticipant{name: "discovered-fixture", role: "captain", agent: adapter.DiscoveredAgent{
		Name: "zeroclaw", InstanceID: "discovered-fixture", DisplayName: "fable",
	}}
	for _, name := range []string{"discovered-fixture", "zeroclaw", "fable", "Captain"} {
		if !p.matches(name) {
			t.Errorf("stable participant did not match %q", name)
		}
	}
}

func TestCaptainPickerExactIDsKeepSameNameLiveParticipantsDistinct(t *testing.T) {
	s, proj := projectWriteFixture(t)
	disc := discovery.Result{Agents: []discovery.AgentResult{
		{Agent: adapter.DiscoveredAgent{Name: "zeroclaw", InstanceID: "discovered-one", DisplayName: "fable", Framework: "zeroclaw"}, Alive: true},
		{Agent: adapter.DiscoveredAgent{Name: "zeroclaw", InstanceID: "discovered-two", DisplayName: "other", Framework: "zeroclaw"}, Alive: true},
	}}
	proj.OrchestratorID = "discovered-one"
	proj.RoleAgentIDs = []string{"discovered-one", "discovered-two"}
	parts := resolveProjectParticipants(proj, disc, nil)
	if len(parts) != 2 || parts[0].name != "discovered-one" || parts[0].role != "captain" || parts[1].name != "discovered-two" {
		t.Fatalf("stable participants collapsed: %+v", parts)
	}
	for _, message := range []string{"hello", "@fable hello", "@discovered-one hello"} {
		fake := &recAgent{}
		o := &ChatOrchestrator{chatStore: s.chatStore, cfg: func(context.Context) discovery.Result { return disc },
			newAgent: func(d adapter.DiscoveredAgent) adapter.Agent {
				if d.InstanceID != proj.OrchestratorID {
					t.Fatalf("wrong stable runtime: %+v", d)
				}
				return fake
			}}
		if err := o.RunProjectChat(context.Background(), proj, message, NewDiscardSSEWriter()); err != nil {
			t.Fatal(err)
		}
	}
	var active sync.Map
	o := &ChatOrchestrator{chatStore: s.chatStore, activeChats: &active, cfg: func(context.Context) discovery.Result { return disc },
		newAgent: func(adapter.DiscoveredAgent) adapter.Agent { t.Fatal("ambiguous mention dispatched"); return nil }}
	if err := o.RunProjectChat(context.Background(), proj, "@zeroclaw hello", NewDiscardSSEWriter()); err == nil || !strings.Contains(err.Error(), "ambiguous @") {
		t.Fatalf("ambiguous native mention accepted: %v", err)
	}
	if _, busy := active.Load(proj.ID); busy {
		t.Fatal("ambiguous mention retained its slot")
	}
}

func TestCaptainPickerReferenceCollisionsRefuse(t *testing.T) {
	disc := discovery.Result{Agents: []discovery.AgentResult{
		{Agent: adapter.DiscoveredAgent{Name: "native", InstanceID: "selected"}, Alive: true},
		{Agent: adapter.DiscoveredAgent{Name: "selected", InstanceID: "other"}, Alive: true},
	}}
	if _, err := findProjectRuntime(disc, "selected"); !errors.Is(err, discovery.ErrAgentAmbiguous) {
		t.Fatalf("ID/name collision routed: %v", err)
	}
	parts := []projectParticipant{
		{name: "one", role: "captain", agent: adapter.DiscoveredAgent{InstanceID: "one", DisplayName: "fable"}},
		{name: "two", role: "talon", agent: adapter.DiscoveredAgent{InstanceID: "two", DisplayName: "Fable"}},
	}
	if _, err := findProjectParticipant(parts, "fable"); err == nil {
		t.Fatal("case-folded display collision routed")
	}
	for i, ref := range []string{"one", "two"} {
		if idx, err := findProjectParticipant(parts, ref); err != nil || idx != i {
			t.Fatalf("stable reference %q lost: %d, %v", ref, idx, err)
		}
	}
}

func TestProjectMentionStableIDSelectsOneOfTwoTalons(t *testing.T) {
	s, proj := projectWriteFixture(t)
	proj.OrchestratorID = "captain-id"
	proj.RoleAgentIDs = []string{"talon-one", "talon-two"}
	disc := discovery.Result{Agents: []discovery.AgentResult{
		{Agent: adapter.DiscoveredAgent{Name: "lead", InstanceID: proj.OrchestratorID, Framework: "zeroclaw"}, Alive: true},
		{Agent: adapter.DiscoveredAgent{Name: "one", InstanceID: "talon-one", DisplayName: "First worker", Framework: "zeroclaw"}, Alive: true},
		{Agent: adapter.DiscoveredAgent{Name: "two", InstanceID: "talon-two", DisplayName: "Second worker", Framework: "zeroclaw"}, Alive: true},
	}}
	var active sync.Map
	fake := &recAgent{}
	constructed := 0
	o := &ChatOrchestrator{chatStore: s.chatStore, activeChats: &active,
		cfg: func(context.Context) discovery.Result { return disc },
		newAgent: func(d adapter.DiscoveredAgent) adapter.Agent {
			constructed++
			if d.InstanceID != "talon-two" {
				t.Fatalf("selected talon retargeted: %+v", d)
			}
			return fake
		}}
	if err := o.RunProjectChat(context.Background(), proj, "@talon hello", NewDiscardSSEWriter()); err == nil || !strings.Contains(err.Error(), "ambiguous @") {
		t.Fatalf("ambiguous role mention accepted: %v", err)
	}
	msgs, err := s.chatStore.Messages(proj.ID, 0)
	if err != nil || len(msgs) != 0 || constructed != 0 {
		t.Fatalf("ambiguous role persisted or dispatched: %+v, %v, %d", msgs, err, constructed)
	}
	if _, busy := active.Load(proj.ID); busy {
		t.Fatal("ambiguous role retained the chat slot")
	}
	const message = "hello @talon-two"
	if err := o.RunProjectChat(context.Background(), proj, message, NewDiscardSSEWriter()); err != nil {
		t.Fatal(err)
	}
	if constructed != 1 || len(fake.plain) != 1 || !strings.Contains(fake.plain[0], message) {
		t.Fatalf("selected talon dispatches %d, messages %q", constructed, fake.plain)
	}
}

type captainForwardReply struct{ recAgent }

func (a *captainForwardReply) StreamMessage(_ context.Context, m, _ string) (<-chan adapter.ChatEvent, error) {
	a.plain = append(a.plain, m)
	ch := make(chan adapter.ChatEvent, 1)
	if len(a.plain) == 1 {
		ch <- adapter.ChatEvent{Type: "done", Content: "@worker please help"}
	}
	close(ch)
	return ch, nil
}

func TestProjectForwardingPinsNewWorkerInstance(t *testing.T) {
	live := discovery.AgentResult{Agent: adapter.DiscoveredAgent{Name: "worker", InstanceID: "worker-id"}, Alive: true}
	dead := live
	dead.Alive, dead.Agent.InstanceID = false, "old-worker"
	other := live
	other.Agent.InstanceID = "other-worker"
	for _, tc := range []struct {
		name   string
		agents []discovery.AgentResult
		want   int
	}{
		{"dead-first", []discovery.AgentResult{dead, live}, 1},
		{"live-first", []discovery.AgentResult{live, dead}, 1},
		{"two-live-exact-id", []discovery.AgentResult{other, live}, 1},
		{"missing-id", []discovery.AgentResult{other}, 0},
		{"duplicate-id", []discovery.AgentResult{live, live}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, proj := projectWriteFixture(t)
			proj.OrchestratorID = "captain-id"
			if err := s.instanceStore.Save(instance.Instance{ID: "worker-id", Name: "worker", ProjectID: proj.ID, HierarchyRole: instance.RoleTalon}); err != nil {
				t.Fatal(err)
			}
			captain := &captainForwardReply{}
			worker := &recAgent{}
			discoveries, forwards := 0, 0
			o := &ChatOrchestrator{chatStore: s.chatStore, instanceStore: s.instanceStore,
				cfg: func(context.Context) discovery.Result {
					discoveries++
					disc := discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "lead", InstanceID: proj.OrchestratorID}, Alive: true}}}
					if discoveries > 1 {
						disc.Agents = append(disc.Agents, tc.agents...)
					}
					return disc
				}, newAgent: func(d adapter.DiscoveredAgent) adapter.Agent {
					if d.InstanceID == proj.OrchestratorID {
						return captain
					}
					if d.InstanceID != "worker-id" {
						t.Fatalf("new worker retargeted to %+v", d)
					}
					forwards++
					return worker
				}}
			if err := o.RunProjectChat(context.Background(), proj, "hello", NewDiscardSSEWriter()); err != nil {
				t.Fatal(err)
			}
			if discoveries != 2 || forwards != tc.want || len(worker.plain) != tc.want {
				t.Fatalf("discoveries=%d adapters=%d sends=%d, want 2/%d/%d", discoveries, forwards, len(worker.plain), tc.want, tc.want)
			}
		})
	}
}
