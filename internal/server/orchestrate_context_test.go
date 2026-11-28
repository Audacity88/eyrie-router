package server

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/project"
)

func msg(id, sender, role, content string) project.ChatMessage {
	return project.ChatMessage{ID: id, Sender: sender, Role: role, Content: content}
}

func TestUnseenContextLines(t *testing.T) {
	log := []project.ChatMessage{
		msg("1", "eyrie", "system", "project created"),
		msg("2", "user", "user", "@zeroclaw propose an API"),
		msg("3", "zeroclaw", "captain", "here is a draft @coordinator"),
		msg("4", "coordinator", "talon", "two objections @zeroclaw"),
		msg("5", "zeroclaw", "captain", "revised"),
		msg("6", "user", "user", "@coordinator ok?"),
	}

	cases := []struct {
		name, agent, exclude string
		want                 []string
	}{
		{
			name:  "agent gets only messages after its own last reply",
			agent: "zeroclaw",
			want:  []string{"[user]: @coordinator ok?"},
		},
		{
			name:  "excluded trigger is dropped",
			agent: "coordinator", exclude: "6",
			want: []string{"[zeroclaw (captain)]: revised"},
		},
		{
			name:  "agent that never spoke gets the whole window",
			agent: "newcomer",
			want: []string{
				"[system]: project created",
				"[user]: @zeroclaw propose an API",
				"[zeroclaw (captain)]: here is a draft @coordinator",
				"[coordinator (talon)]: two objections @zeroclaw",
				"[zeroclaw (captain)]: revised",
				"[user]: @coordinator ok?",
			},
		},
		{
			name:  "system messages from a sender are not that sender's reply",
			agent: "eyrie",
			want: []string{
				"[system]: project created",
				"[user]: @zeroclaw propose an API",
				"[zeroclaw (captain)]: here is a draft @coordinator",
				"[coordinator (talon)]: two objections @zeroclaw",
				"[zeroclaw (captain)]: revised",
				"[user]: @coordinator ok?",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := unseenContextLines(log, tc.agent, tc.exclude)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestUnseenContextLinesCap(t *testing.T) {
	var log []project.ChatMessage
	for i := 0; i < 50; i++ {
		log = append(log, msg(fmt.Sprint(i), "user", "user", fmt.Sprint("m", i)))
	}
	got := unseenContextLines(log, "coordinator", "")
	if len(got) != maxContextLines {
		t.Fatalf("got %d lines, want %d", len(got), maxContextLines)
	}
	if got[len(got)-1] != "[user]: m49" || got[0] != "[user]: m30" {
		t.Fatalf("window is not the newest %d: first %q last %q", maxContextLines, got[0], got[len(got)-1])
	}
}

func TestValidateExternalSender(t *testing.T) {
	proj := &project.Project{OrchestratorID: "zeroclaw", RoleAgentIDs: []string{"coordinator"}}
	disc := discovery.Result{Agents: []discovery.AgentResult{
		{Agent: adapter.DiscoveredAgent{Name: "zeroclaw"}, Alive: true},
		// coordinator is down: its name must still be refused.
		{Agent: adapter.DiscoveredAgent{Name: "coordinator"}, Alive: false},
		{Agent: adapter.DiscoveredAgent{Name: "hermes"}, Alive: true},
	}}
	ok := []string{"coordinator-desktop", "fable-zerocode", "m2"}
	bad := []string{"", "user", "eyrie", "system", "zeroclaw", "Coordinator", "coordinator", "hermes", "captain", "talon", "Has Space", "-lead", "x/y"}
	for _, s := range ok {
		if err := validateExternalSender(s, proj, disc, nil); err != nil {
			t.Errorf("%q rejected: %v", s, err)
		}
	}
	for _, s := range bad {
		if err := validateExternalSender(s, proj, disc, nil); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestExternalMessageLabelAndCursor(t *testing.T) {
	ext := msg("9", "coordinator-desktop", externalRole, "@coordinator see PR 12")
	if got := labelChatMessage(ext); got != "[coordinator-desktop (external)]: @coordinator see PR 12" {
		t.Fatalf("label %q", got)
	}
	// An external post does not move the Eyrie participant's cursor.
	log := []project.ChatMessage{
		msg("1", "coordinator", "talon", "earlier reply"),
		msg("2", "user", "user", "between"),
		ext,
	}
	got := unseenContextLines(log, "coordinator", "9")
	if !reflect.DeepEqual(got, []string{"[user]: between"}) {
		t.Fatalf("got %q", got)
	}
}

func TestExchangeTimeout(t *testing.T) {
	// Retain the original budget cases when explicitly selecting 5 minutes.
	t.Setenv("EYRIE_EXCHANGE_TIMEOUT", "5m")
	for _, tc := range []struct {
		n    int
		want time.Duration
	}{{0, 5 * time.Minute}, {1, 5 * time.Minute}, {2, 11 * time.Minute}, {3, 17 * time.Minute}, {9, 25 * time.Minute}} {
		if got := exchangeTimeout(tc.n); got != tc.want {
			t.Errorf("exchangeTimeout(%d) = %s, want %s", tc.n, got, tc.want)
		}
	}
}

func TestWaitBudget(t *testing.T) {
	for _, tc := range []struct {
		waitS, n int
		want     time.Duration
	}{{0, 0, 30 * time.Second}, {30, 1, 30 * time.Second}, {30, 2, time.Minute}, {300, 2, 10 * time.Minute}, {1200, 4, 25 * time.Minute}} {
		if got := waitBudget(tc.waitS, tc.n); got != tc.want {
			t.Errorf("waitBudget(%d,%d) = %s, want %s", tc.waitS, tc.n, got, tc.want)
		}
	}
}
