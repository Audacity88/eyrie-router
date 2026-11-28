// Server-side callbacks the commander invokes for write-tool execution.
// These functions are passed to commander.DefaultConfig as method values
// so the commander package doesn't need to import server internals.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/manager"
	"github.com/Audacity88/eyrie-router/internal/project"
)

// sendCommanderMessageToProject injects a message from the commander
// into a project's chat and kicks off the captain's response in the
// background. Fire-and-forget from the caller's perspective — the
// commander's tool returns immediately with a "sent" receipt and the
// user reads the captain's reply later via read_project_chat.
//
// WHY fire-and-forget: a blocking wait for the captain's full response
// would stall the commander's turn for many seconds. Asynchronous
// delivery lets the commander stay responsive and the user can decide
// when to check the project chat.
//
// wait=true (v0 dot step): run the exchange synchronously and return the
// messages it produced, so the commander can reconcile in the same turn
// instead of Operator coming back to ask what the agents said.
func (s *Server) sendCommanderMessageToProject(ctx context.Context, projectID, message string, wait bool, to []string, waitS int) (string, error) {
	proj, err := s.projectStore.Get(projectID)
	if err != nil {
		if errors.Is(err, project.ErrNotFound) {
			return "", fmt.Errorf("project %q not found", projectID)
		}
		return "", fmt.Errorf("loading project: %w", err)
	}

	// Resolve `to` against the live participant list up front, so a typo
	// or a down agent comes back to the commander as an error at once
	// instead of a silent wait.
	if len(to) > 0 {
		disc := s.runDiscovery(ctx)
		parts := resolveProjectParticipants(proj, disc, s.instanceStore)
		allParts := resolveProjectParticipants(proj, disc, s.instanceStore, true)
		for i, want := range to {
			if _, err := mentionedParticipant(allParts, want); err != nil {
				return "", fmt.Errorf("to: %w (live: %s)", err, participantLabels(parts))
			}
			index, err := mentionedParticipant(parts, want)
			if err != nil {
				return "", fmt.Errorf("to: %w (live: %s)", err, participantLabels(parts))
			}
			found := ""
			if index >= 0 {
				found = parts[index].name
			}
			if found == "" {
				return "", fmt.Errorf("to: %q is not a live participant of this project (live: %s)", want, participantLabels(parts))
			}
			to[i] = found
		}
	}

	newOrch := func() *ChatOrchestrator {
		return &ChatOrchestrator{
			cfg:           s.runDiscovery,
			approvals:     s.approvals,
			chatStore:     s.chatStore,
			instanceStore: s.instanceStore,
			activeChats:   &s.activeChats,
			triggerSender: "eyrie",
			triggerRole:   "commander",
			expect:        to,
		}
	}
	if wait {
		return s.runCommanderExchange(ctx, proj, message, newOrch(), waitS), nil
	}

	// Launch the orchestrator in a background goroutine. Control returns
	// to the caller immediately — message persistence and the captain's
	// streaming response both happen asynchronously inside the goroutine.
	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("commander: send_to_project goroutine panicked",
					"project", projectID, "panic", r, "stack", string(debug.Stack()))
			}
		}()
		bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		orch := &ChatOrchestrator{
			cfg:           s.runDiscovery,
			approvals:     s.approvals,
			chatStore:     s.chatStore,
			instanceStore: s.instanceStore,
			activeChats:   &s.activeChats,
			// Attribute the trigger message to the commander so the
			// captain and user can see who initiated the exchange.
			triggerSender: "eyrie",
			triggerRole:   "commander",
			expect:        to,
		}
		// Discard SSE output — there's no client listening. The captain's
		// response is still persisted to chat storage via the orchestrator's
		// normal append logic.
		if err := orch.RunProjectChat(bgCtx, proj, message, NewDiscardSSEWriter()); err != nil {
			slog.Warn("commander: send_to_project orchestrator failed", "project", projectID, "error", err)
		}
	}()

	return "", nil
}

// restartAgentByName looks up an agent by its discovery name and
// performs a restart. Handles both framework-level agents (via manager)
// and embedded agents (via the adapter's own Restart).
//
// Returns an error if the agent is not found or the restart fails.
// Runs synchronously — completes before the commander records the
// audit entry and tells the user the action succeeded.
func (s *Server) restartAgentByName(ctx context.Context, name string) error {
	// Cap the restart wait. If the underlying manager takes longer
	// than this, the tool returns an error — the actual process may
	// still restart, but from the user's perspective the action is
	// "timed out" rather than "hanging forever".
	restartCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	disc := s.runDiscovery(restartCtx)
	ar, err := disc.Find(name)
	if err != nil {
		return err
	}
	target := &ar.Agent
	if err := s.checkGenericLifecycle(*target, manager.ActionRestart); err != nil {
		return err
	}
	unlock, err := s.lockCodexLifecycle(target.Framework, target.InstanceID)
	if err != nil {
		return err
	}
	defer unlock()

	// Embedded and Codex agents don't have a separate process — their
	// "restart" goes through the adapter directly.
	if target.Framework == adapter.FrameworkEmbedded || target.Framework == adapter.FrameworkCodex {
		var agent adapter.Agent
		if target.Framework == adapter.FrameworkCodex {
			// Keep the ID whose lifecycle lock we hold; names can be reused.
			agent = discovery.NewAgent(*target)
		} else {
			agent, err = s.findAgentAnyState(restartCtx, name)
			if err != nil {
				return fmt.Errorf("resolving %s agent: %w", target.Framework, err)
			}
		}
		if restartErr := agent.Restart(restartCtx); restartErr != nil {
			// Mirror the framework-level error-status persistence so both
			// paths behave consistently.
			if discovery.ManagedInstance(*target) {
				if updateErr := s.instanceStore.UpdateStatus(target.InstanceID, instance.StatusError); updateErr != nil {
					slog.Warn("failed to persist embedded restart error status", "instance", target.InstanceID, "error", updateErr)
				}
			}
			return fmt.Errorf("restarting %s agent: %w", target.Framework, restartErr)
		}
		// Persist running status on success (Restart is synchronous here).
		if discovery.ManagedInstance(*target) {
			if updateErr := s.instanceStore.UpdateStatus(target.InstanceID, instance.StatusRunning); updateErr != nil {
				return errors.New("failed to persist instance lifecycle")
			}
		}
		return nil
	}

	// Framework-level and provisioned instances go through the manager.
	var env []string
	if s.vault != nil {
		env = s.vault.EnvSlice()
	}
	if err := discoveredLifecycle(restartCtx, *ar, manager.ActionRestart, env); err != nil {
		// Persist error status if this is a tracked instance, matching
		// handleInstanceAction's behavior.
		if discovery.ManagedInstance(*target) {
			if updateErr := s.instanceStore.UpdateStatus(target.InstanceID, instance.StatusError); updateErr != nil {
				slog.Warn("failed to persist restart error status", "instance", target.InstanceID, "error", updateErr)
			}
		}
		return fmt.Errorf("restarting agent: %w", err)
	}
	return nil
}

// exchangeMessage is one project chat message returned to the commander.
type exchangeMessage struct {
	Sender           string `json:"sender"`
	Role             string `json:"role"`
	Content          string `json:"content"`
	ExchangeTimedOut bool   `json:"exchange_timed_out,omitempty"`
}

// runCommanderExchange runs one project chat exchange synchronously and
// returns a JSON summary: status, error (if any), and the non-briefing
// messages appended during the exchange, excluding the commander's own
// trigger. Content is capped so one long reply cannot flood the
// commander's context.
func (s *Server) runCommanderExchange(ctx context.Context, proj *project.Project, message string, orch *ChatOrchestrator, waitS int) string {
	const maxPerMessage = 12000
	start := time.Now()

	// Run the exchange on its own goroutine and wait at most the budget.
	// Running out of budget stops the WAITING, not the agents: the
	// orchestrator keeps its own detached ceiling, and late replies still
	// land in the project chat. So a short default cannot lose an answer.
	done := make(chan error, 1)
	budget := waitBudget(waitS, len(orch.expect))
	// Exchange ceiling above the wait budget: the commander should always
	// see still_running before the exchange can cut a reply at its deadline.
	orch.minCeiling = budget + 2*time.Minute
	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("commander: exchange panicked", "project", proj.ID, "panic", r, "stack", string(debug.Stack()))
				done <- fmt.Errorf("exchange panicked: %v", r)
			}
		}()
		done <- orch.RunProjectChat(context.Background(), proj, message, NewDiscardSSEWriter())
	}()

	out := map[string]any{"status": "completed"}
	var runErr error
	stillRunning := false
	select {
	case runErr = <-done:
		switch {
		case errors.Is(runErr, errProjectBusy):
			// Nothing of ours ran; messages since start belong to the
			// other exchange and must not be read as answers.
			out["status"] = "busy"
			out["note"] = "Another exchange is still running in this project (possibly your own earlier still_running send). Nothing was sent. Read the chat with read_project_chat, or retry after it finishes."
			b, _ := json.Marshal(out)
			return string(b)
		case errors.Is(runErr, errExchangeTimeout):
			out["status"] = "timed_out"
			out["note"] = "The exchange hit its time limit. Replies with exchange_timed_out=true are incomplete; do not reconcile them as full answers."
		case runErr != nil:
			out["status"] = "error"
			out["error"] = runErr.Error()
		}
	case <-time.After(budget):
		stillRunning = true
	case <-ctx.Done():
		stillRunning = true
	}
	if stillRunning {
		out["status"] = "still_running"
		out["waited_s"] = int(budget.Seconds())
		out["note"] = "Stopped waiting; the exchange continues and its replies will appear in the project chat (read_project_chat). A new send to this project is refused until it finishes. For requests that need reading or thought, use a larger wait_s."
	}
	msgs, err := s.chatStore.Messages(proj.ID, 0)
	if err != nil {
		out["read_error"] = err.Error()
	}
	var got []exchangeMessage
	for _, m := range msgs {
		if m.Timestamp.Before(start) {
			continue
		}
		if isCommanderChatTrigger(m.Sender, m.Role) && m.Content == message {
			continue // the trigger itself
		}
		if m.Role == "system" && strings.HasPrefix(m.Content, "briefing sent") {
			continue
		}
		c := m.Content
		if r := []rune(c); len(r) > maxPerMessage {
			c = string(r[:maxPerMessage]) + "…[truncated; full text via read_project_chat]"
		}
		got = append(got, exchangeMessage{Sender: m.Sender, Role: m.Role, Content: c, ExchangeTimedOut: m.ExchangeTimedOut})
	}
	out["messages"] = got
	if len(orch.expect) > 0 {
		var replied, missing []string
		for _, name := range orch.expect {
			ok := false
			for _, m := range got {
				if m.Sender == name && isAgentChatMessage(m.Sender, m.Role) {
					ok = true
					break
				}
			}
			if ok {
				replied = append(replied, name)
			} else {
				missing = append(missing, name)
			}
		}
		out["expected"] = orch.expect
		out["replied"] = replied
		if stillRunning {
			out["waiting_on"] = missing
		} else {
			out["no_reply"] = missing
		}
	}
	if len(got) == 0 && runErr == nil && !stillRunning {
		out["note"] = "no agent produced a reply"
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// waitBudget is how long send_to_project wait=true blocks: waitS per
// expected agent (at least one), capped at 25 minutes so it stays under the
// commander's 30-minute turn ceiling.
func waitBudget(waitS, expected int) time.Duration {
	if waitS <= 0 {
		waitS = 30
	}
	n := expected
	if n < 1 {
		n = 1
	}
	d := time.Duration(waitS*n) * time.Second
	if d > 25*time.Minute {
		d = 25 * time.Minute
	}
	return d
}
