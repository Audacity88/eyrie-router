// Package server — orchestrate.go
//
// WHY: Multi-agent project chat orchestration
//
// This file implements the routing and handoff protocol for project chat.
// The design evolved through several iterations:
//
//  1. ORIGINAL: Fan-out to ALL agents on every user message, with cross-agent
//     sync (N-1 hidden LLM calls per message). This was slow, expensive, and
//     produced chaotic multi-agent responses.
//
//  2. MIDDLE: Single-respondent with [LISTENING]/[PASS] directives. [PASS]
//     chained to the next agent in a priority list. Removed because @mention
//     forwarding made it redundant and the priority-chain semantics were
//     confusing for agents.
//
//  3. CURRENT: Single-respondent routing with [LISTENING] + @mention handoff.
//     Only ONE agent responds per user message. If it @mentions another agent,
//     that agent gets forwarded the message automatically (same SSE turn).
//     [LISTENING] claims the user's next message. No [PASS].
//
// WHY this priority ordering:
//
//	@mention > [LISTENING] agent > commander (first msg) > captain (default)
//
//	- @mention: Explicit user intent always wins.
//	- [LISTENING]: Agent asked a question and is awaiting the answer. Routing
//	  elsewhere would break conversational flow.
//	- Commander first on first message: The commander introduces the project
//	  and hands off to the captain via @mention.
//	- Captain as default: After handoff, the captain owns execution. All
//	  non-directed messages go to the captain.
//
// WHY inline role instructions:
//
//	Previously, agents were briefed in separate sessions during provisioning.
//	The problem: briefing instructions didn't carry over to the project chat
//	session. Inline injection on first message ensures agents always have their
//	instructions when the conversation starts. Templates live in briefings/.
//
// WHY context injection:
//
//	Instead of cross-agent sync (sending the full conversation to every agent
//	after each turn), we prepend the last 20 messages as labeled context when
//	addressing an agent. This is simpler, cheaper (no hidden LLM calls), and
//	more reliable (no fire-and-forget goroutines that silently fail).
//
// WHY detached context:
//
//	Agent LLM calls can take 30-60 seconds. If the user closes the browser
//	tab, the HTTP request context cancels, which would abort the agent call
//	mid-response. The detached context with an exchange ceiling ensures the agent
//	finishes and the response is persisted to chat storage even if the SSE
//	connection drops. The user sees the response on their next poll/refresh.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/project"
)

// ChatOrchestrator encapsulates the multi-agent orchestration logic for
// project chat and intake conversations, decoupled from HTTP concerns.
type ChatOrchestrator struct {
	approvals     *approvalRelay
	cfg           func(ctx context.Context) discovery.Result // runs discovery
	chatStore     *project.ChatStore
	instanceStore *instance.Store
	activeChats   *sync.Map // map[projectID]context.CancelFunc — for stop endpoint
	// Pins an explicit continuation to the cut-off reply's participant and
	// suppresses automatic handoffs. Validated after reserving the chat slot.
	continueSender    string // Legacy callers must still provide the reply ID.
	continueSession   *adapter.ChatSessionIdentity
	continueMessageID string
	// triggerSender/triggerRole override the default "user"/"user" attribution
	// of the trigger message. Set by callers that inject messages from a
	// non-user source (e.g. the commander's send_to_project tool). Empty
	// string falls back to "user".
	triggerSender string
	triggerRole   string

	// expect lists resolved runtime identities that must each get a turn in this
	// exchange (commander send_to_project `to`). The first is the
	// respondent when the message has no @mention; any that has not
	// replied once the normal chain ends is sent its unseen delta, bounded
	// by expectTurnTimeout. Empty = normal routing only.
	expect []string

	// minCeiling raises the whole-exchange time limit (send_to_project sets
	// it above its wait budget, so the commander sees still_running before
	// the exchange can hit its own deadline and cut a reply).
	minCeiling time.Duration

	// Per-exchange visible names; storage and adapter routing retain their IDs.
	handles map[string]string
	// Unambiguous native senders from pre-runtime-ID chat logs.
	legacySenders map[string]string

	// nil uses discovery.NewAgent; tests inject adapters without live services.
	newAgent func(adapter.DiscoveredAgent) adapter.Agent
}

func (o *ChatOrchestrator) agentFor(p projectParticipant) adapter.Agent {
	if o.newAgent != nil {
		return o.newAgent(p.agent)
	}
	return discovery.NewAgent(p.agent)
}

// An unclassified synchronous error may follow prompt delivery. Only explicit
// non-acceptance or our binding checks prove that dispatch did not happen.
func confirmedChatNonDelivery(err error) bool {
	return errors.Is(err, adapter.ErrChatNotDispatched) || errors.Is(err, adapter.ErrMailboxNotAccepted) || errors.Is(err, adapter.ErrMailboxBusy) || errors.Is(err, adapter.ErrMailboxStopped) ||
		errors.Is(err, project.ErrTargetBlocked) || errors.Is(err, project.ErrTargetMissing) || errors.Is(err, project.ErrTargetAmbiguous)
}

// RunProjectChat executes the core project-chat loop: stores the user
// message, resolves participants, fans out to each agent sequentially,
// streams events via SSE, and syncs turn history across agents.
func (o *ChatOrchestrator) RunProjectChat(ctx context.Context, proj *project.Project, message string, sse *SSEWriter) error {
	projectID := proj.ID
	if o.continueSender != "" && o.continueMessageID == "" {
		return fmt.Errorf("%w: a continuation requires the cut-off reply ID", project.ErrInvalidContinuation)
	}

	// Use a detached context for agent interactions so they complete even
	// if the HTTP client disconnects. SSE writes may fail (broken pipe)
	// but the response will still be persisted to chat storage.
	// The cancel is also stored in activeChats so the stop endpoint can
	// interrupt the orchestration on user request.
	ceiling := exchangeTimeout(len(o.expect))
	if o.minCeiling > ceiling {
		ceiling = o.minCeiling
	}
	agentCtx, agentCancel := adapter.WithProjectChatTimeout(context.Background(), ceiling)
	defer agentCancel()
	if o.activeChats != nil {
		// WHY LoadOrStore: Store+defer Delete races when two concurrent
		// RunProjectChat calls overlap — the second overwrites the first's
		// cancel func, then the first's defer deletes the second's entry.
		// LoadOrStore detects the existing entry and rejects the duplicate.
		if _, loaded := o.activeChats.LoadOrStore(projectID, agentCancel); loaded {
			agentCancel()
			return errProjectBusy
		}
		defer o.activeChats.Delete(projectID)
	}
	if o.continueMessageID != "" && o.activeChats == nil {
		return fmt.Errorf("continuation dispatch guard unavailable")
	}
	// Reconcile under the exchange reservation, before checking eligibility or
	// sending any new work. The retained trigger consumes the original reply
	// even if interruption failed or merely closed a local stream.
	if err := o.chatStore.ReconcileContinuation(projectID); err != nil {
		return fmt.Errorf("failed to reconcile dispatched continuation: %w", err)
	}

	existing, err := o.chatStore.Messages(projectID, 0)
	if err != nil {
		return fmt.Errorf("failed to check existing messages for project %s: %w", projectID, err)
	}
	var continued *project.ChatMessage
	continueSender := ""
	if o.continueMessageID != "" {
		// Validate after reserving the exchange slot, preserving the cutoff's
		// dispatched identity and durable one-shot consumption.
		for i := range existing {
			if existing[i].ID == o.continueMessageID {
				continued = &existing[i]
				if continued.ContinuationUsed {
					return errContinuationUsed
				}
				o.continueSession = continued.ContinuationSession
				break
			}
		}
		continueSender, err = project.ContinuationSender(existing, o.continueMessageID)
		if err != nil {
			return err
		}
		message = project.ContinuationPrompt
	}

	// Resolve participants
	disc := o.cfg(agentCtx)
	if continueSender != "" {
		// Discovery may take time; reject a newly superseded reply before
		// constructing the adapter or emitting any SSE events.
		messages, err := o.chatStore.Messages(projectID, 0)
		if err != nil {
			return fmt.Errorf("failed to recheck continuation: %w", err)
		}
		if _, err := project.ContinuationSender(messages, o.continueMessageID); err != nil {
			return err
		}
	}
	participants := resolveProjectParticipants(proj, disc, o.instanceStore)
	o.legacySenders = legacyChatSenders(proj, disc, o.instanceStore)
	// Keep the log sender for the atomic reservation while routing by runtime ID.
	continuationLogSender := continueSender
	if id := o.legacySenders[continueSender]; id != "" {
		continueSender = id
	}
	o.handles = agentHandles(disc)
	for _, p := range participants {
		o.handles[p.name] = p.handle()
	}
	if len(participants) == 0 {
		if mention := parseMention(message); mention != "" {
			return fmt.Errorf("no live participant matches @%s; valid: %s", mention, participantLabels(participants))
		}
		return fmt.Errorf("no agents available — make sure the captain is running")
	}
	if continueSender != "" {
		if o.continueSender != "" && o.continueSender != continueSender {
			return project.ErrInvalidContinuation
		}
		found := false
		for _, p := range participants {
			if p.name != continueSender {
				continue
			}
			found = true
			current := participantSessionIdentity(proj, p)
			if o.continueSession == nil || current == nil || *current != *o.continueSession {
				return errStaleContinuation
			}
		}
		if !found {
			return fmt.Errorf("cut-off participant is no longer available")
		}
	}
	allParticipants := resolveProjectParticipants(proj, disc, o.instanceStore, true)

	// WHY: Check for first USER message specifically — system messages from
	// provisioning ("project created", "captain assigned") don't count.
	// First-message triggers inline role instructions for the captain.
	existing, err = o.chatMessages(projectID, 0)
	if err != nil {
		return fmt.Errorf("failed to check existing messages for project %s: %w", projectID, err)
	}
	firstMessage := true
	for _, m := range existing {
		if m.Role == "user" || m.Role == "commander" || m.Role == "captain" || m.Role == "talon" {
			firstMessage = false
			break
		}
	}

	// Parse @mentions
	mention := parseMention(message)
	if mention != "" {
		if _, err := mentionedParticipant(allParticipants, mention); err != nil {
			return fmt.Errorf("%w; valid: %s", err, participantLabels(participants))
		}
		idx, err := mentionedParticipant(participants, mention)
		if err != nil {
			return fmt.Errorf("%w; valid: %s", err, participantLabels(participants))
		}
		if idx < 0 {
			return fmt.Errorf("no live participant matches @%s; valid: %s", mention, participantLabels(participants))
		}
	}

	// On first message, emit the system context message BEFORE the user message
	// so it appears above the user's message in the chat timeline.
	var initContent string
	if firstMessage {
		initContent = fmt.Sprintf("project \"%s\" chat started. (project_id: %s)", proj.Name, proj.ID)
		if proj.Goal != "" {
			initContent += fmt.Sprintf("\ngoal: %s", proj.Goal)
		}
		if proj.Description != "" {
			initContent += fmt.Sprintf("\n%s", proj.Description)
		}
		initMsg := project.ChatMessage{
			ID:        uuid.New().String(),
			Sender:    "eyrie",
			Role:      "system",
			Content:   initContent,
			Timestamp: time.Now(),
		}
		if err := o.chatStore.Append(projectID, initMsg); err != nil {
			return fmt.Errorf("failed to save init message: %w", err)
		}
		sse.WriteEvent(map[string]any{"type": "message", "message": initMsg})
	}

	// Store and emit the trigger message. Sender/role default to "user"
	// but can be overridden (e.g. by the commander's send_to_project tool
	// to attribute the message to "eyrie" with role "commander").
	triggerSender := o.triggerSender
	if triggerSender == "" {
		triggerSender = "user"
	}
	triggerRole := o.triggerRole
	if triggerRole == "" {
		triggerRole = "user"
	}
	userMsg := project.ChatMessage{
		ID:                 uuid.New().String(),
		Sender:             triggerSender,
		Role:               triggerRole,
		Content:            message,
		Timestamp:          time.Now(),
		Mention:            mention,
		ContinuesMessageID: o.continueMessageID,
	}
	if continueSender != "" {
		userMsg.ContinueMessageID = o.continueMessageID
	}
	triggerStored := false
	storeTrigger := func() error {
		var err error
		if continueSender != "" {
			err = o.chatStore.ReconcileContinuation(projectID)
		} else {
			err = o.chatStore.Append(projectID, userMsg)
		}
		if err != nil {
			return fmt.Errorf("failed to save message: %w", err)
		}
		triggerStored = true
		if continued != nil {
			continued.ContinuationUsed = true
			sse.WriteEvent(map[string]any{"type": "message", "message": continued})
		}
		sse.WriteEvent(map[string]any{"type": "message", "message": userMsg})
		return nil
	}
	releaseTrigger := func() error {
		// Replace the reserved request with a system notice under the same ID.
		// ChatStore snapshots preserve the original cutoff and make it eligible
		// again only after this confirmed non-delivery is successfully saved.
		notice := userMsg
		notice.Sender, notice.Role = "eyrie", "system"
		notice.ContinueMessageID = ""
		notice.ContinuesMessageID = ""
		notice.Content = "Continue was not delivered. You can try again."
		if err := o.chatStore.Append(projectID, notice); err != nil {
			return fmt.Errorf("failed to save continuation non-delivery: %w", err)
		}
		if err := o.chatStore.ReleaseContinuation(projectID); err != nil {
			return fmt.Errorf("failed to release undelivered continuation: %w", err)
		}
		sse.WriteEvent(map[string]any{"type": "message", "message": notice})
		if continued != nil {
			continued.ContinuationUsed = false
			sse.WriteEvent(map[string]any{"type": "message", "message": continued})
		}
		return nil
	}
	// Normal messages are saved immediately. Continue reserves its durable
	// request just before dispatch, after participant and context resolution.
	if continueSender == "" {
		if err := storeTrigger(); err != nil {
			return err
		}
	}

	// Legacy participants use the project ID as their session key. Bound
	// captains use their pinned native session on every dispatch path.

	// Build the single respondent for this message.
	// Priority: @mention > [LISTENING] agent > project default (captain when unset)
	// Only ONE agent responds per user message. Agent-to-agent handoff happens
	// via @mentions in the response (see forwarding logic after the main call).
	// WHY no commander in project chat: The commander is a system-level agent
	// for cross-project oversight, not a project chat participant. Adding it
	// to the critical path doubled the round trips before any work happened.
	var respondent *projectParticipant
	if continueSender != "" {
		for i := range participants {
			if participants[i].name == continueSender {
				respondent = &participants[i]
				break
			}
		}
	} else if mention == "" && len(o.expect) > 0 {
		// Explicit targets beat a stale [LISTENING] flag or the captain default.
		for i, p := range participants {
			if p.name == o.expect[0] {
				respondent = &participants[i]
				break
			}
		}
		if respondent != nil {
			o.chatStore.ClearListening(projectID)
		} else {
			return fmt.Errorf("expected participant is not available")
		}
	}
	if respondent != nil {
		// set above from o.expect
	} else if mention != "" {
		if _, err := mentionedParticipant(resolveProjectParticipants(proj, disc, o.instanceStore, true), mention); err != nil {
			return err
		}
		index, err := mentionedParticipant(participants, mention)
		if err != nil {
			return err
		}
		if index >= 0 {
			respondent = &participants[index]
		}
	} else if listener := o.chatStore.Listener(projectID); listener != "" {
		index, err := chatReferenceParticipant(allParticipants, listener)
		if err != nil {
			return err
		}
		if index >= 0 {
			for i, p := range participants {
				if p.name == allParticipants[index].name {
					respondent = &participants[i]
					break
				}
			}
		}
		o.chatStore.ClearListening(projectID)
		if index < 0 {
			return fmt.Errorf("listener identity is not available; select a participant explicitly")
		}
		if respondent == nil {
			respondent = defaultRespondent(proj, participants, disc, o.instanceStore)
		}
	} else {
		respondent = defaultRespondent(proj, participants, disc, o.instanceStore)
	}

	if respondent == nil {
		sse.WriteDone()
		return fmt.Errorf("no agent available to respond")
	}
	p := *respondent

	// WHY context injection: Instead of syncing the full conversation to every
	// agent after each turn (N-1 hidden LLM calls, fire-and-forget goroutines
	// that silently failed), we prepend the last 20 messages as labeled context.
	// Simpler, cheaper, and the agent sees the same conversation the user sees.
	// contextLines drives @mention detection below; sender identity is tracked
	// separately from the displayed handles. What is SENT
	// to each agent is only its unseen delta (unseenFor).
	recentMsgs, msgErr := o.chatMessages(projectID, 20)
	if msgErr != nil {
		slog.Warn("failed to load recent messages for context injection", "project", projectID, "error", msgErr)
	}
	var contextLines []string
	lastContextSender := ""
	for _, m := range recentMsgs {
		if m.ID == userMsg.ID {
			continue
		}
		lastContextSender = m.Sender
		contextLines = append(contextLines, labelChatMessage(m, o.handles))
	}

	if continueSender != "" {
		current, err := o.chatStore.Messages(projectID, 0)
		if err != nil {
			return fmt.Errorf("failed to recheck continuation before dispatch: %w", err)
		}
		if _, err := project.ContinuationSender(current, o.continueMessageID); err != nil {
			return err
		}
	}

	// Send to the single respondent. Agent-to-agent handoff happens via
	// @mentions in the response (forwarding logic below), not via [PASS].
	agent := o.agentFor(p)

	// Build the message with context
	// External posts (role "external") are labelled with their sender so the
	// agent does not mistake them for Operator. Everything else keeps the old
	// "[user]:" label, including commander-triggered messages.
	triggerLabel := "[user]: " + message
	if userMsg.Role == externalRole || userMsg.Role == "commander" {
		triggerLabel = labelChatMessage(userMsg, o.handles)
	}
	var labeled adapter.ContextMessage
	if firstMessage && initContent != "" {
		m := fmt.Sprintf("[system]: %s\n\n%s", initContent, triggerLabel)
		labeled = adapter.ContextMessage{Delta: m, Full: m}
	} else {
		labeled = o.contextFor(projectID, p.name, userMsg.ID, contextLines, agent, continueSender == "").wrap(func(lines []string) string {
			if len(lines) == 0 {
				return triggerLabel
			}
			return strings.Join(lines, "\n") + "\n\n" + triggerLabel
		})
	}

	// WHY inline role instructions: Previously, agents were briefed in separate
	// sessions during provisioning. But briefing instructions didn't carry to
	// the project chat session — agents entered without knowing the protocol.
	// Inline injection on first message ensures agents always have their
	// instructions when the conversation starts, regardless of session state.
	// Find the captain's name — used in both direct briefing and forwarding briefing
	captainName := ""
	for _, pp := range participants {
		if pp.role == "captain" {
			captainName = pp.handle()
			break
		}
	}

	if firstMessage {

		ctx := BriefingContext{
			ProjectName:  proj.Name,
			ProjectID:    proj.ID,
			Goal:         proj.Goal,
			Description:  proj.Description,
			CaptainName:  captainName,
			AgentName:    p.name,
			AgentHandle:  p.handle(),
			Participants: participants,
		}

		// Select the template based on role
		var templateFile string
		switch p.role {
		case "commander":
			templateFile = "commander-project-chat.md"
		case "captain":
			templateFile = "captain-project-chat.md"
		default:
			templateFile = "talon-project-chat.md"
		}

		roleInstructions, err := renderBriefing(templateFile, ctx)
		if err != nil {
			slog.Warn("failed to render role instructions", "role", p.role, "error", err)
			roleInstructions = fmt.Sprintf("[system]: You are a %s in this project chat.", p.role)
		}

		routingRules, rrErr := renderBriefing("routing-rules.md", ctx)
		if rrErr != nil {
			slog.Warn("failed to render routing rules template", "error", rrErr)
			routingRules = ""
		}

		if !contextAware(agent) {
			labeled.Delta = roleInstructions + routingRules + "\n\n" + labeled.Delta
			labeled.Full = roleInstructions + routingRules + "\n\n" + labeled.Full
		}

		// Store a system message so the user can see that a briefing was sent.
		// The full briefing text is in Detail — the frontend renders it as
		// an expandable section so the user can inspect what agents received.
		briefingNote := project.ChatMessage{
			ID:        uuid.New().String(),
			Sender:    "eyrie",
			Role:      "system",
			Content:   fmt.Sprintf("briefing sent to %s (%s)", p.handle(), p.role),
			Timestamp: time.Now(),
			Detail:    roleInstructions + routingRules,
		}
		if appendErr := o.chatStore.Append(projectID, briefingNote); appendErr != nil {
			slog.Warn("failed to save briefing note", "error", appendErr)
		}
		sse.WriteEvent(map[string]any{"type": "message", "message": briefingNote})
	}

	sse.WriteEvent(map[string]any{
		"type": "debug",
		"msg":  fmt.Sprintf("routing to %s (%s)", p.handle(), p.role),
		"detail": map[string]any{
			"firstMessage": firstMessage,
			"mention":      mention,
			"listener":     o.chatStore.Listener(projectID),
			"msgPreview":   labeled.Delta[:min(len(labeled.Delta), 200)],
		},
	})

	labeled = freshSessionBrief(agent, labeled, proj, p, participants, captainName, firstMessage)
	dispatchCtx := agentCtx
	_, deferredDispatch := agent.(adapter.DeferredChatDispatcher)
	if continueSender != "" && deferredDispatch {
		dispatchCtx = adapter.WithChatDispatchReceipt(agentCtx)
	}
	if continueSender != "" {
		// Reserve before any adapter call: an unknown return, crash, or failed
		// post-delivery write must not make the same cutoff usable again.
		if err := o.chatStore.ReserveContinuationForReply(projectID, continuationLogSender, userMsg); err != nil {
			return fmt.Errorf("failed to reserve continuation before dispatch: %w", err)
		}
		if err := o.chatStore.AppendContinuation(projectID, o.continueMessageID, continuationLogSender, userMsg); err != nil {
			return errors.Join(fmt.Errorf("failed to reserve continuation: %w", err), o.chatStore.ReleaseContinuation(projectID))
		}
	}
	ch, err := sendParticipantWithContext(o.withApprovals(dispatchCtx, projectID, sse), proj, p, agent, labeled)
	if err != nil {
		if continueSender != "" && confirmedChatNonDelivery(err) {
			err = errors.Join(err, releaseTrigger())
		}
		slog.Warn("failed to send to participant", "agent", p.name, "error", err)
		sse.WriteEvent(map[string]any{
			"type":               "agent_event",
			"sender":             p.name,
			"sender_instance_id": discovery.AgentID(p.agent),
			"role":               p.role,
			"event":              map[string]string{"type": "error", "content": err.Error()},
		})
		sse.WriteDone()
		return fmt.Errorf("failed to stream to %s: %w", p.handle(), err)
	}
	persistDispatch := func() error {
		sentSinceStart.Store(projectID+"\x00"+p.name, true)
		if err := storeTrigger(); err != nil {
			agentCancel()
			intCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			sessionKey := proj.ID
			if b, _ := participantTarget(proj, p); b != nil {
				sessionKey = b.NativeSessionID
			}
			if interruptErr := agent.Interrupt(intCtx, sessionKey); interruptErr != nil {
				slog.Warn("interrupt after trigger persistence failure", "agent", p.name, "error", interruptErr)
			}
			cancel()
			for range ch {
			}
			return err
		}
		return nil
	}
	if !triggerStored && !deferredDispatch {
		if err := persistDispatch(); err != nil {
			return err
		}
	}

	// Collect the response and tool calls, streaming intermediate events.
	// WHY incremental persistence: If the server crashes during streaming,
	// everything between the user message and the final Append is lost.
	// We assign the response message an ID upfront and periodically
	// append partial snapshots. ChatStore.Messages() deduplicates by ID,
	// keeping only the last occurrence.
	responseMsgID := uuid.New().String()
	var responseContent string
	var streamedBuilder strings.Builder
	var toolCalls []project.ChatPart
	// 500ms throttle — don't write on every chunk
	lastPartialSave := time.Now()
	const partialSaveInterval = 500 * time.Millisecond

	deliveryObserved := false
	var streamErr error
	for ev := range ch {
		if !triggerStored && ev.Type != "info" {
			if ev.Type == "error" && (ev.NotDispatched || ev.NotDelivered) {
				// Keep the exchange slot until the adapter has finished cleanup.
				for range ch {
				}
				releaseErr := releaseTrigger()
				sse.WriteEvent(map[string]any{"type": "agent_event", "sender": p.name, "sender_instance_id": discovery.AgentID(p.agent), "role": p.role, "event": ev})
				sse.WriteDone()
				return errors.Join(fmt.Errorf("failed to dispatch to %s: %s", p.name, ev.Error), releaseErr)
			}
			if err := persistDispatch(); err != nil {
				return err
			}
		}
		if ev.Type == "dispatched" {
			deliveryObserved = true
			continue // Internal delivery receipt, not a response or UI event.
		}
		switch ev.Type {
		case "error":
			if ev.NotDelivered && !deliveryObserved {
				streamErr = errors.New(ev.Error)
			}
		case "done", "delta", "tool_start", "tool_result":
			deliveryObserved = true
		}
		switch ev.Type {
		case "done":
			responseContent = ev.Content
			if firstMessage {
				// The initial prompt bypasses unseenFor. Record its completed
				// delivery so the next WebSocket turn does not replay history.
				sentSinceStart.Store(projectID+"\x00"+p.name, true)
			}
		case "delta":
			streamedBuilder.WriteString(ev.Content)
		case "tool_start":
			toolCalls = append(toolCalls, project.ChatPart{
				Type: "tool_call",
				ID:   ev.ToolID,
				Name: ev.Tool,
				Args: ev.Args,
			})
		case "tool_result":
			for i := len(toolCalls) - 1; i >= 0; i-- {
				if (ev.ToolID != "" && toolCalls[i].ID == ev.ToolID) ||
					(ev.ToolID == "" && toolCalls[i].Name == ev.Tool && toolCalls[i].Output == "") {
					toolCalls[i].Output = ev.Output
					if ev.Success != nil && !*ev.Success {
						toolCalls[i].Error = true
					}
					break
				}
			}
		}
		sse.WriteEvent(map[string]any{
			"type":               "agent_event",
			"sender":             p.name,
			"sender_instance_id": discovery.AgentID(p.agent),
			"role":               p.role,
			"event":              ev,
		})

		// Periodically persist a partial snapshot so content survives a crash.
		if time.Since(lastPartialSave) > partialSaveInterval && streamedBuilder.Len() > 0 {
			partialMsg := project.ChatMessage{
				ID:        responseMsgID,
				Sender:    p.name,
				Role:      p.role,
				Content:   streamedBuilder.String(),
				Timestamp: time.Now(),
			}
			if err := o.chatStore.Append(projectID, partialMsg); err != nil {
				slog.Warn("failed to save partial response", "agent", p.name, "error", err)
			}
			lastPartialSave = time.Now()
		}
	}
	// A stream closing without a delivery receipt is ambiguous. Consume the
	// trigger conservatively rather than allow duplicate work on a retry.
	if !triggerStored {
		if err := persistDispatch(); err != nil {
			return err
		}
	}

	if streamErr != nil && !deliveryObserved {
		if continued != nil {
			streamErr = errors.Join(streamErr, releaseTrigger())
		}
		sse.WriteDone()
		return fmt.Errorf("failed to stream to %s: %w", p.name, streamErr)
	}

	// If the user hit stop, persist whatever was streamed so far and
	// emit a system message. The partial content is valuable — the user
	// may want to see what the agent was saying before they stopped it.
	if agentCtx.Err() != nil {
		timedOut := errors.Is(agentCtx.Err(), context.DeadlineExceeded)
		stopNote, stopLabel := "[stopped by user]", fmt.Sprintf("%s was stopped", p.handle())
		if timedOut {
			stopNote, stopLabel = cutOffMarker, fmt.Sprintf("%s was cut off: exchange time limit reached", p.handle())
		}
		slog.Info("project chat stopped", "project", projectID, "agent", p.name, "deadline", timedOut)

		// Best-effort: ask the framework to discard the in-flight response.
		intCtx, intCancel := context.WithTimeout(context.Background(), 5*time.Second)
		sessionKey := proj.ID
		if p.binding != nil {
			sessionKey = p.binding.NativeSessionID
		}
		if err := agent.Interrupt(intCtx, sessionKey); err != nil {
			slog.Warn("interrupt failed", "agent", p.name, "error", err)
		}
		intCancel()

		// A deadline also gets a resumable reply when the agent was doing
		// tool work and had not streamed text yet.
		if streamedBuilder.Len() > 0 || timedOut {
			partialMsg := project.ChatMessage{
				ID:        responseMsgID,
				Sender:    p.name,
				Role:      p.role,
				Content:   streamedBuilder.String() + "\n\n" + stopNote,
				Timestamp: time.Now(),
			}
			if timedOut {
				partialMsg.ExchangeTimedOut = true
				partialMsg.ContinuationSession = participantSessionIdentity(proj, p)
			}
			if err := o.chatStore.Append(projectID, partialMsg); err != nil {
				slog.Warn("failed to save partial response on stop", "agent", p.name, "error", err)
			}
			sse.WriteEvent(map[string]any{"type": "message", "message": partialMsg})
		}

		stopMsg := project.ChatMessage{
			ID:        uuid.New().String(),
			Sender:    "eyrie",
			Role:      "system",
			Content:   stopLabel,
			Timestamp: time.Now(),
		}
		if err := o.chatStore.Append(projectID, stopMsg); err != nil {
			slog.Warn("failed to save stop message", "project", projectID, "error", err)
		}
		sse.WriteEvent(map[string]any{"type": "message", "message": stopMsg})
		sse.WriteDone()
		if timedOut {
			return errExchangeTimeout
		}
		return nil
	}

	// If the stream ended without a "done" event (connection drop, agent
	// crash), use whatever was accumulated via deltas so later code has
	// content to persist and parse for [LISTENING].
	if responseContent == "" && streamedBuilder.Len() > 0 {
		responseContent = streamedBuilder.String()
	}

	// WHY directive parsing: [LISTENING] is parsed from the END of the response.
	// Agents include it as the last token so it's easy to strip from display
	// content. [LISTENING] means "I want the next message" — whether from a
	// user or from agents responding to my @mentions. Without it, the agent
	// goes idle (only responds when @mentioned). This unifies user→agent and
	// agent→agent routing under one mechanism.
	trimmed := strings.TrimSpace(responseContent)
	isListening := strings.HasSuffix(trimmed, "[LISTENING]")

	sse.WriteEvent(map[string]any{
		"type": "debug",
		"msg":  fmt.Sprintf("%s responded", p.handle()),
		"detail": map[string]any{
			"isListening": isListening,
			"responseEnd": trimmed[max(0, len(trimmed)-50):],
		},
	})

	// Strip [LISTENING] from the display content
	displayContent := trimmed
	if isListening {
		displayContent = strings.TrimSpace(strings.TrimSuffix(displayContent, "[LISTENING]"))
	}

	// Store and display the response
	if displayContent != "" {
		var parts []project.ChatPart
		if len(toolCalls) > 0 {
			parts = append(parts, toolCalls...)
			parts = append(parts, project.ChatPart{Type: "text", Text: displayContent})
		}

		agentMsg := project.ChatMessage{
			ID:        responseMsgID,
			Sender:    p.name,
			Role:      p.role,
			Content:   displayContent,
			Timestamp: time.Now(),
			Parts:     parts,
		}
		if err := o.chatStore.Append(projectID, agentMsg); err != nil {
			slog.Warn("failed to save agent response", "agent", p.name, "error", err)
		}
		sse.WriteEvent(map[string]any{"type": "message", "message": agentMsg})

		// Add to context so the next agent in the chain sees this response
		contextLines = append(contextLines, fmt.Sprintf("[%s (%s)]: %s", p.handle(), p.role, displayContent))
		lastContextSender = p.name
	}

	// Handle [LISTENING] directive
	if isListening {
		o.chatStore.SetListening(projectID, p.name)
		slog.Info("agent set listening", "agent", p.name, "project", projectID)
	}

	// WHY auto-listen on @mention: LLMs don't reliably include [LISTENING]
	// in every response, even when briefed to do so. The instruction works
	// on the first response (briefing is fresh) but fades over long
	// conversations. If the respondent @mentioned other agents, they're
	// delegating work and should always hear back — set listening implicitly.
	responseMentions := parseMentions(displayContent)
	if !isListening && len(responseMentions) > 0 {
		o.chatStore.SetListening(projectID, p.name)
		slog.Info("auto-listen: agent @mentioned others", "agent", p.name, "project", projectID)
	}

	// Keep Continue's final persistence inside its exchange slot. Other
	// exchanges compact in the background to avoid blocking their SSE chain.
	compact := func() {
		if err := o.chatStore.Compact(projectID); err != nil {
			slog.Warn("chat compaction failed", "project", projectID, "error", err)
		}
	}
	if continueSender != "" {
		compact()
		sse.WriteDone()
		return nil
	}
	go compact()

	// WHY agent-to-agent @mention forwarding with chaining:
	// When an agent's response contains @another-agent, automatically forward
	// the message to the mentioned agent. This enables chains like:
	//   captain → @talon (do work) → talon responds → captain gets follow-up
	//
	// WHY [LISTENING] follow-up: After forwarding completes, if the agent that
	// triggered the @mentions set [LISTENING], route the accumulated context
	// back to them. This unifies the routing model — [LISTENING] means "I want
	// the next message" regardless of whether it comes from a user or an agent.
	// Example: captain says "@talon do X [LISTENING]" → talon responds → captain
	// gets a follow-up turn with the talon's response in context.
	//
	// WHY max 5 hops / 3 rounds: Hops limit @mention chains within one round.
	// Rounds limit [LISTENING] follow-ups (agent→forward→listener→forward→...).
	// Together they cap the total agent calls per user message.
	const maxForwardHops = 5
	const maxRounds = 3
	var cachedFreshDisc *discovery.Result // lazily populated on first fallback lookup
	for round := 0; round < maxRounds; round++ {
		forwarded := false
		for hop := 0; hop < maxForwardHops; hop++ {
			lastAgentContent := lastStoredAgentMsg(contextLines)
			if lastAgentContent == "" {
				break
			}
			agentMentions := parseMentions(lastAgentContent)
			if len(agentMentions) == 0 {
				break
			}

			// Keep the sender of this response fixed while processing its mentions.
			// Shared display handles cannot identify the agent that just spoke.
			lastSpeaker := lastContextSender

			// Process each @mention from the agent's response sequentially.
			// WHY sequential not parallel: SSE is a single stream — interleaving
			// responses from concurrent agents would produce garbled output.
			for _, agentMention := range agentMentions {
				_, mentionErr := mentionedParticipant(resolveProjectParticipants(proj, disc, o.instanceStore, true), agentMention)
				if mentionErr != nil {
					o.noteNoReply(projectID, agentMention, mentionErr.Error(), sse)
					continue
				}
				mentionedIdx, mentionErr := mentionedParticipant(participants, agentMention)
				if mentionErr != nil {
					o.noteNoReply(projectID, agentMention, mentionErr.Error(), sse)
					continue
				}
				if mentionedIdx >= 0 && participants[mentionedIdx].name == lastSpeaker {
					continue
				}

				// WHY fallback lookup: Agents created mid-conversation (e.g., captain
				// provisioning talons during its response) aren't in the participants
				// list, which was resolved before the conversation started. Fall back
				// to the instance store + fresh discovery to find newly created agents.
				if mentionedIdx < 0 && o.instanceStore != nil {
					if cachedFreshDisc == nil {
						d := o.cfg(agentCtx)
						cachedFreshDisc = &d
						o.legacySenders = legacyChatSenders(proj, d, o.instanceStore)
					}
					instances, err := o.instanceStore.List()
					freshProject := *proj
					freshProject.RoleAgentIDs = append([]string(nil), proj.RoleAgentIDs...)
					for _, inst := range instances {
						if inst.ProjectID == projectID {
							freshProject.RoleAgentIDs = append(freshProject.RoleAgentIDs, inst.ID)
						}
					}
					if err == nil {
						if _, err := mentionedParticipant(resolveProjectParticipants(&freshProject, *cachedFreshDisc, o.instanceStore, true), agentMention); err != nil {
							o.noteNoReply(projectID, agentMention, err.Error(), sse)
							continue
						}
						fresh := resolveProjectParticipants(&freshProject, *cachedFreshDisc, o.instanceStore)
						for _, candidate := range fresh {
							known := false
							for _, pp := range participants {
								known = known || discovery.AgentID(pp.agent) == discovery.AgentID(candidate.agent)
							}
							if !known {
								participants = append(participants, candidate)
								o.handles[candidate.name] = candidate.handle()
							}
						}
					}
					mentionedIdx, mentionErr = mentionedParticipant(participants, agentMention)
					if mentionErr != nil {
						o.noteNoReply(projectID, agentMention, mentionErr.Error(), sse)
						continue
					}
					if mentionedIdx >= 0 && participants[mentionedIdx].name == lastSpeaker {
						continue
					}
				}
				if mentionedIdx < 0 {
					slog.Debug("mentioned agent not found or not alive", "mention", agentMention, "project", projectID)
					continue // Try next mention
				}

				// Use a local copy to avoid holding a pointer into the
				// participants slice, which may be reallocated by append.
				mentioned := participants[mentionedIdx]

				slog.Info("agent-to-agent mention detected", "from", lastSpeaker, "to", mentioned.name, "project", projectID, "hop", hop+1)
				sse.WriteEvent(map[string]any{
					"type": "debug",
					"msg":  fmt.Sprintf("agent @mention: %s → %s (hop %d)", handleOr(o.handles, lastSpeaker), mentioned.handle(), hop+1),
				})

				// Build context for the mentioned agent
				fwdAgent := o.agentFor(mentioned)
				// Only what this agent has not been sent yet (see unseenContextLines).
				forward := o.unseenFor(projectID, mentioned.name, "", contextLines, fwdAgent).wrap(func(l []string) string { return strings.Join(l, "\n") })
				if forward.Delta == "" && !firstMessage {
					// Already sent everything (e.g. mentioned twice): an empty
					// prompt is an error on ZeroClaw and undefined on Codex.
					continue
				}

				// Inject role instructions on first message for agents that haven't
				// been briefed yet (the main respondent was briefed above).
				if firstMessage {
					fwdCtx := BriefingContext{
						ProjectName:  proj.Name,
						ProjectID:    proj.ID,
						Goal:         proj.Goal,
						Description:  proj.Description,
						CaptainName:  captainName,
						AgentName:    mentioned.name,
						AgentHandle:  mentioned.handle(),
						Participants: participants,
					}
					var fwdTemplate string
					switch mentioned.role {
					case "commander":
						fwdTemplate = "commander-project-chat.md"
					case "captain":
						fwdTemplate = "captain-project-chat.md"
					default:
						fwdTemplate = "talon-project-chat.md"
					}
					if fwdInstructions, fwdErr := renderBriefing(fwdTemplate, fwdCtx); fwdErr == nil {
						fwdRouting, _ := renderBriefing("routing-rules.md", fwdCtx)
						if !contextAware(fwdAgent) {
							forward.Delta = fwdInstructions + fwdRouting + "\n\n" + forward.Delta
							forward.Full = fwdInstructions + fwdRouting + "\n\n" + forward.Full
						}

						briefingNote := project.ChatMessage{
							ID:        uuid.New().String(),
							Sender:    "eyrie",
							Role:      "system",
							Content:   fmt.Sprintf("briefing sent to %s (%s)", mentioned.handle(), mentioned.role),
							Timestamp: time.Now(),
							Detail:    fwdInstructions + fwdRouting,
						}
						if appendErr := o.chatStore.Append(projectID, briefingNote); appendErr != nil {
							slog.Warn("failed to save forwarding briefing note", "error", appendErr)
						}
						sse.WriteEvent(map[string]any{"type": "message", "message": briefingNote})
					}
				}

				forward = freshSessionBrief(fwdAgent, forward, proj, mentioned, participants, captainName, firstMessage)
				ch, fwdErr := sendParticipantWithContext(o.withApprovals(agentCtx, projectID, sse), proj, mentioned, fwdAgent, forward)
				if fwdErr != nil {
					slog.Warn("failed to forward to mentioned agent", "agent", mentioned.name, "error", fwdErr)
					errMsg := project.ChatMessage{
						ID:        uuid.New().String(),
						Sender:    "eyrie",
						Role:      "system",
						Content:   fmt.Sprintf("failed to reach %s: %v", mentioned.handle(), fwdErr),
						Timestamp: time.Now(),
					}
					if appendErr := o.chatStore.Append(projectID, errMsg); appendErr != nil {
						slog.Warn("failed to save error message", "project", projectID, "error", appendErr)
					}
					sse.WriteEvent(map[string]any{"type": "message", "message": errMsg})
					continue // Try next mention
				}

				res := markIfCut(o.consumeAgentStream(ch, sse, mentioned, projectID), agentCtx)
				if display := o.storeAgentResponse(res, sse, mentioned.name, mentioned.role, projectID, participantSessionIdentity(proj, mentioned)); display != "" {
					contextLines = append(contextLines, fmt.Sprintf("[%s (%s)]: %s", mentioned.handle(), mentioned.role, display))
					lastContextSender = mentioned.name
					forwarded = true
				}
			} // end inner mention loop

			if !forwarded {
				break // No mentions could be resolved or produced content
			}
		} // end forwarding hop loop

		// [LISTENING] follow-up: if an agent set [LISTENING] and forwarding
		// happened, route the accumulated context back to the listener.
		listener := o.chatStore.Listener(projectID)
		if listener == "" || !forwarded {
			break // No listener or nothing to follow up on
		}

		// Find the listener in participants
		var listenerAgent *projectParticipant
		for i, pp := range participants {
			if pp.name == listener {
				listenerAgent = &participants[i]
				break
			}
		}
		if listenerAgent == nil {
			break
		}

		o.chatStore.ClearListening(projectID)

		slog.Info("[LISTENING] follow-up: routing back to listener", "agent", listener, "project", projectID, "round", round+1)
		sse.WriteEvent(map[string]any{
			"type": "debug",
			"msg":  fmt.Sprintf("[LISTENING] follow-up → %s (round %d)", handleOr(o.handles, listener), round+1),
		})

		// Build context and send to listener
		fupAgent := o.agentFor(*listenerAgent)
		fup := o.unseenFor(projectID, listenerAgent.name, "", contextLines, fupAgent).wrap(func(l []string) string { return strings.Join(l, "\n") })
		if fup.Delta == "" {
			break // the listener spoke last; nothing new to send it
		}

		fup = freshSessionBrief(fupAgent, fup, proj, *listenerAgent, participants, captainName, false)
		fupCh, fupErr := sendParticipantWithContext(o.withApprovals(agentCtx, projectID, sse), proj, *listenerAgent, fupAgent, fup)
		if fupErr != nil {
			slog.Warn("failed to reach listener for follow-up", "agent", listener, "error", fupErr)
			errMsg := project.ChatMessage{
				ID:        uuid.New().String(),
				Sender:    "eyrie",
				Role:      "system",
				Content:   fmt.Sprintf("failed to reach %s for follow-up: %v", handleOr(o.handles, listener), fupErr),
				Timestamp: time.Now(),
			}
			if appendErr := o.chatStore.Append(projectID, errMsg); appendErr != nil {
				slog.Warn("failed to save follow-up error", "project", projectID, "error", appendErr)
			}
			sse.WriteEvent(map[string]any{"type": "message", "message": errMsg})
			break
		}

		// Stream the listener's follow-up response
		fupRes := markIfCut(o.consumeAgentStream(fupCh, sse, *listenerAgent, projectID), agentCtx)
		if display := o.storeAgentResponse(fupRes, sse, listenerAgent.name, listenerAgent.role, projectID, participantSessionIdentity(proj, *listenerAgent)); display != "" {
			contextLines = append(contextLines, fmt.Sprintf("[%s (%s)]: %s", listenerAgent.handle(), listenerAgent.role, display))
			lastContextSender = listenerAgent.name
		}
		// Continue outer loop → forwarding chain runs on listener's new response.
		// forwarded is redeclared at the top of each round, so no explicit reset needed.
	} // end round loop

	o.runExpectedFollowUps(agentCtx, proj, participants, userMsg.Timestamp, firstMessage, captainName, contextLines, sse)

	// Signal completion
	sse.WriteDone()
	return nil
}

// agentStreamResult holds the output of consuming an agent's response stream.
type agentStreamResult struct {
	display     string // content with [LISTENING] stripped
	isListening bool
	toolCalls   []project.ChatPart
	timedOut    bool // server-observed deadline, independent of display text
}

// consumeAgentStream reads events from a streaming agent response, emits SSE
// events, strips [LISTENING], stores the message, and returns the result.
// Used by both @mention forwarding and [LISTENING] follow-up to avoid duplicating
// the stream-collect-store pattern (~60 lines each).
func (o *ChatOrchestrator) consumeAgentStream(
	ch <-chan adapter.ChatEvent,
	sse *SSEWriter,
	participant projectParticipant,
	projectID string,
) agentStreamResult {
	agentName, agentRole := participant.name, participant.role
	senderInstanceID := discovery.AgentID(participant.agent)
	var content string
	var deltaBuilder strings.Builder
	var toolCalls []project.ChatPart
	for ev := range ch {
		switch ev.Type {
		case "done":
			content = ev.Content
		case "delta":
			deltaBuilder.WriteString(ev.Content)
		case "tool_start":
			toolCalls = append(toolCalls, project.ChatPart{
				Type: "tool_call", ID: ev.ToolID, Name: ev.Tool, Args: ev.Args,
			})
		case "tool_result":
			for i := len(toolCalls) - 1; i >= 0; i-- {
				if (ev.ToolID != "" && toolCalls[i].ID == ev.ToolID) ||
					(ev.ToolID == "" && toolCalls[i].Name == ev.Tool && toolCalls[i].Output == "") {
					toolCalls[i].Output = ev.Output
					if ev.Success != nil && !*ev.Success {
						toolCalls[i].Error = true
					}
					break
				}
			}
		}
		sse.WriteEvent(map[string]any{
			"type":               "agent_event",
			"sender":             agentName,
			"sender_instance_id": senderInstanceID,
			"role":               agentRole,
			"event":              ev,
		})
	}

	// If the stream ended without a "done" event (connection drop, agent
	// crash), use deltas accumulated from individual chunks.
	if content == "" && deltaBuilder.Len() > 0 {
		content = deltaBuilder.String()
	}

	trimmed := strings.TrimSpace(content)
	display := trimmed
	isListening := strings.HasSuffix(display, "[LISTENING]")
	if isListening {
		display = strings.TrimSpace(strings.TrimSuffix(display, "[LISTENING]"))
		o.chatStore.SetListening(projectID, agentName)
	}

	return agentStreamResult{
		display:     display,
		isListening: isListening,
		toolCalls:   toolCalls,
	}
}

// storeAgentResponse creates a ChatMessage from stream results, stores it, and emits via SSE.
// Returns the stored message content (empty if nothing to store).
func (o *ChatOrchestrator) storeAgentResponse(
	res agentStreamResult,
	sse *SSEWriter,
	agentName, agentRole, projectID string,
	session *adapter.ChatSessionIdentity,
) string {
	if res.display == "" {
		return ""
	}
	var parts []project.ChatPart
	if len(res.toolCalls) > 0 {
		parts = append(parts, res.toolCalls...)
		parts = append(parts, project.ChatPart{Type: "text", Text: res.display})
	}
	msg := project.ChatMessage{
		ID:        uuid.New().String(),
		Sender:    agentName,
		Role:      agentRole,
		Content:   res.display,
		Timestamp: time.Now(),
		Parts:     parts,
	}
	if res.timedOut {
		msg.ExchangeTimedOut = true
		msg.ContinuationSession = session
	}
	if err := o.chatStore.Append(projectID, msg); err != nil {
		slog.Warn("failed to save agent response", "agent", agentName, "error", err)
	}
	sse.WriteEvent(map[string]any{"type": "message", "message": msg})
	return res.display
}

// lastStoredAgentMsg returns the content portion of the last agent message in
// contextLines (format: "[name (role)]: content"). Returns "" if the last line
// is a user or system message, since we only want to detect @mentions in agent
// responses.
func lastStoredAgentMsg(contextLines []string) string {
	if len(contextLines) == 0 {
		return ""
	}
	last := contextLines[len(contextLines)-1]
	// Skip user and system messages
	if strings.HasPrefix(last, "[user]:") || strings.HasPrefix(last, "[system]:") {
		return ""
	}
	// Extract content after "]: "
	if idx := strings.Index(last, "]: "); idx != -1 {
		return last[idx+3:]
	}
	return ""
}

// streamBriefing sends a briefing message to an agent in a named session,
// streaming events via SSE. If resetExisting is true, any existing session
// with the given name is reset before re-briefing. If resetExisting is
// false and the session already exists, the session key is sent and the
// function returns immediately (idempotent briefing).
func streamBriefing(ctx context.Context, agent adapter.Agent, agentName string, sessionName string, briefingText string, sse *SSEWriter, resetExisting bool) error {
	var sessionKey string

	if sessions, sErr := agent.Sessions(ctx); sErr == nil {
		for _, sess := range sessions {
			if sess.Title == sessionName {
				if resetExisting {
					if err := agent.ResetSession(ctx, sess.Key); err != nil {
						slog.Warn("failed to reset briefing session", "agent", agentName, "session", sess.Key, "error", err)
						return fmt.Errorf("failed to reset briefing session %q: %w", sess.Key, err)
					}
				} else {
					// Already briefed — just return the session key
					sse.WriteEvent(map[string]string{"type": "session", "session_key": sess.Key})
					sse.WriteEvent(map[string]string{"type": "done", "content": ""})
					return nil
				}
				break
			}
		}
	}

	// Create new briefing session
	sess, err := agent.CreateSession(ctx, sessionName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "eyrie: failed to create briefing session on %s: %v\n", agentName, err)
		// Fall back to default session
	} else {
		sessionKey = sess.Key
		// For frameworks that support it, activate the session
		type sessionActivator interface {
			ActivateSession(ctx context.Context, key string) error
		}
		if activator, ok := agent.(sessionActivator); ok {
			if aErr := activator.ActivateSession(ctx, sessionKey); aErr != nil {
				fmt.Fprintf(os.Stderr, "eyrie: failed to activate briefing session: %v\n", aErr)
			}
		}
	}

	// Stream the briefing
	eventCh, err := agent.StreamMessage(ctx, briefingText, sessionKey)
	if err != nil {
		sse.WriteError(err.Error())
		return fmt.Errorf("failed to stream briefing: %w", err)
	}

	// Send session key first so frontend knows where to navigate
	if sessionKey != "" {
		sse.WriteEvent(map[string]string{"type": "session", "session_key": sessionKey})
	}

	// Stream the agent's response
	for ev := range eventCh {
		sse.WriteEvent(ev)
	}

	sse.WriteDone()
	return nil
}

// unseenFor loads the project chat and returns what to send agentName:
// Delta, the lines it has not been sent yet, and Full, the bounded recent
// window. On a read error both are the caller's full recent-context window.
//
// Which one reaches the agent is decided when its turn opens a session
// (sendWithContext): an adapter that can tell the session is fresh sends
// Full (Codex #552 item 4, #595).
func (o *ChatOrchestrator) unseenFor(projectID, agentName, excludeID string, fallback []string, agent adapter.Agent) contextPair {
	return o.contextFor(projectID, agentName, excludeID, fallback, agent, true)
}

func (o *ChatOrchestrator) contextFor(projectID, agentName, excludeID string, fallback []string, agent adapter.Agent, recordSend bool) contextPair {
	msgs, err := o.chatMessages(projectID, 0)
	if err != nil {
		slog.Warn("failed to load chat for context delta", "project", projectID, "agent", agentName, "error", err)
		return contextPair{Delta: fallback, Full: fallback}
	}
	full := unseenContextLines(msgs, "", excludeID, o.handles)
	delta := unseenContextLines(msgs, agentName, excludeID, o.handles)
	// Keep the legacy first-send fallback separate. ContextStreamer may choose
	// a transport without freshness detection, such as ZeroClaw WebSocket.
	legacy := delta
	key := projectID + "\x00" + agentName
	_, seen := sentSinceStart.Load(key)
	if recordSend {
		_, seen = sentSinceStart.LoadOrStore(key, true)
	}
	if !seen {
		legacy = full
	}
	if !contextAware(agent) {
		delta = legacy
	}
	return contextPair{Delta: delta, Full: full, Fallback: legacy}
}

// contextPair holds the fresh, resumed and legacy transport context.
type contextPair struct{ Delta, Full, Fallback []string }

// wrap applies the same joining to each context form.
func (c contextPair) wrap(join func(lines []string) string) adapter.ContextMessage {
	fallback := c.Fallback
	if fallback == nil {
		fallback = c.Delta
	}
	return adapter.ContextMessage{Delta: join(c.Delta), Full: join(c.Full), Fallback: join(fallback)}
}

// sendWithContext streams m to agent. An adapter that implements
// ContextStreamer chooses Full or Delta on the session it opens; others
// get Delta, as before.
func sendWithContext(ctx context.Context, agent adapter.Agent, m adapter.ContextMessage, sessionKey string) (<-chan adapter.ChatEvent, error) {
	if cs, ok := agent.(adapter.ContextStreamer); ok {
		return cs.StreamMessageContext(ctx, m, sessionKey)
	}
	return agent.StreamMessage(ctx, m.Delta, sessionKey)
}

func contextAware(agent adapter.Agent) bool {
	_, ok := agent.(adapter.ContextStreamer)
	return ok
}

// Keep the role, goal and routing brief available after a runtime reset,
// without repeating it in later resumed turns. First project participation
// needs the brief even when the runtime session already exists.
func freshSessionBrief(agent adapter.Agent, m adapter.ContextMessage, proj *project.Project, p projectParticipant, participants []projectParticipant, captainName string, firstMessage bool) adapter.ContextMessage {
	if !contextAware(agent) {
		return m
	}
	bctx := BriefingContext{
		ProjectName: proj.Name, ProjectID: proj.ID, Goal: proj.Goal,
		Description: proj.Description, CaptainName: captainName, AgentName: p.name,
		AgentHandle: p.handle(), Participants: participants,
	}
	tmpl := "talon-project-chat.md"
	switch p.role {
	case "commander":
		tmpl = "commander-project-chat.md"
	case "captain":
		tmpl = "captain-project-chat.md"
	}
	instr, err := renderBriefing(tmpl, bctx)
	if err != nil {
		instr = fmt.Sprintf("[system]: You are a %s in project %s. Goal: %s", p.role, proj.Name, proj.Goal)
	}
	routing, _ := renderBriefing("routing-rules.md", bctx)
	scope := fmt.Sprintf("[system]: Project %q. Goal: %s\n\n", proj.Name, proj.Goal)
	m.Full = scope + instr + routing + "\n\n" + m.Full
	if firstMessage {
		if m.Fallback == "" {
			m.Fallback = m.Delta
		}
		m.Fallback = scope + instr + routing + "\n\n" + m.Fallback
		m.Delta = scope + instr + routing + "\n\n" + m.Delta
	}
	return m
}

// sentSinceStart records (project, agent) pairs this process has already
// sent project context to. See unseenFor.
var sentSinceStart sync.Map

// expectTurnTimeout is the hard stop for one expected participant's
// follow-up turn, so a hung agent ends as "no reply" instead of holding the
// project busy. It is NOT how long the commander waits: send_to_project
// wait_s (default 30 s) bounds that, and the exchange carries on past it.
const expectTurnTimeout = 6 * time.Minute

// exchangeTimeout bounds project-chat exchanges only. Single-agent turns
// default to 15 minutes; EYRIE_EXCHANGE_TIMEOUT accepts a positive Go duration
// (e.g. 20m), capped at 25 minutes, below the commander's 30-minute ceiling.
// Multi-participant exchanges retain their existing per-participant budget.
// Supervised workers use their own approved deadline, never this setting.
func exchangeTimeout(expected int) time.Duration {
	d := 5 * time.Minute
	if expected <= 1 {
		d = 15 * time.Minute
		if override, err := time.ParseDuration(os.Getenv("EYRIE_EXCHANGE_TIMEOUT")); err == nil && override > 0 {
			d = override
		}
	} else {
		d += time.Duration(expected-1) * expectTurnTimeout
	}
	if d > 25*time.Minute {
		d = 25 * time.Minute
	}
	return d
}

// runExpectedFollowUps gives each expected participant that has not replied
// since `since` one turn with what it has not seen yet (so a later agent sees
// the earlier answers). One that still produces nothing gets a visible
// system note, so the chat shows who did not answer.
func (o *ChatOrchestrator) runExpectedFollowUps(
	ctx context.Context,
	proj *project.Project,
	participants []projectParticipant,
	since time.Time,
	firstMessage bool,
	captainName string,
	contextLines []string,
	sse *SSEWriter,
) {
	for _, name := range o.expect {
		if ctx.Err() != nil {
			reason := "stopped by user"
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				reason = "exchange time limit reached"
			}
			o.noteNoReply(proj.ID, name, reason, sse)
			continue
		}
		if o.repliedSince(proj.ID, name, since) {
			continue
		}
		var pp *projectParticipant
		for i := range participants {
			if participants[i].name == name {
				pp = &participants[i]
				break
			}
		}
		if pp == nil {
			o.noteNoReply(proj.ID, name, "not a live participant", sse)
			continue
		}

		ppAgent := o.agentFor(*pp)
		msg := o.unseenFor(proj.ID, pp.name, "", contextLines, ppAgent).wrap(func(l []string) string { return strings.Join(l, "\n") })
		if msg.Delta == "" && !firstMessage {
			o.noteNoReply(proj.ID, name, "nothing new to send it", sse)
			continue
		}
		if firstMessage {
			bctx := BriefingContext{
				ProjectName: proj.Name, ProjectID: proj.ID, Goal: proj.Goal,
				Description: proj.Description, CaptainName: captainName, AgentName: pp.name, AgentHandle: pp.handle(), Participants: participants,
			}
			tmpl := "talon-project-chat.md"
			switch pp.role {
			case "commander":
				tmpl = "commander-project-chat.md"
			case "captain":
				tmpl = "captain-project-chat.md"
			}
			if instr, err := renderBriefing(tmpl, bctx); err == nil {
				rr, _ := renderBriefing("routing-rules.md", bctx)
				if !contextAware(ppAgent) {
					msg.Delta = instr + rr + "\n\n" + msg.Delta
					msg.Full = instr + rr + "\n\n" + msg.Full
				}
			}
		}

		sse.WriteEvent(map[string]any{"type": "debug", "msg": fmt.Sprintf("expected reply: sending to %s", pp.handle())})
		turnCtx, cancel := context.WithTimeout(ctx, expectTurnTimeout)
		msg = freshSessionBrief(ppAgent, msg, proj, *pp, participants, captainName, firstMessage)
		ch, err := sendParticipantWithContext(o.withApprovals(turnCtx, proj.ID, sse), proj, *pp, ppAgent, msg)
		if err != nil {
			cancel()
			o.noteNoReply(proj.ID, name, err.Error(), sse)
			continue
		}
		res := markIfCut(o.consumeAgentStream(ch, sse, *pp, proj.ID), turnCtx)
		stopErr := turnCtx.Err()
		cancel()
		if o.storeAgentResponse(res, sse, pp.name, pp.role, proj.ID, participantSessionIdentity(proj, *pp)) == "" {
			reason := "empty reply"
			if errors.Is(stopErr, context.DeadlineExceeded) {
				reason = fmt.Sprintf("no answer within %s", expectTurnTimeout)
			} else if stopErr != nil {
				reason = "stopped by user"
			}
			o.noteNoReply(proj.ID, name, reason, sse)
		}
	}
}

// repliedSince reports whether name posted a completed participant reply after since.
func (o *ChatOrchestrator) repliedSince(projectID, name string, since time.Time) bool {
	msgs, err := o.chatMessages(projectID, 0)
	if err != nil {
		return false
	}
	for _, m := range msgs {
		if m.Sender == name && isAgentChatMessage(m.Sender, m.Role) && !m.Timestamp.Before(since) &&
			!m.ExchangeTimedOut {
			return true
		}
	}
	return false
}

func (o *ChatOrchestrator) noteNoReply(projectID, name, reason string, sse *SSEWriter) {
	m := project.ChatMessage{
		ID:        uuid.New().String(),
		Sender:    "eyrie",
		Role:      "system",
		Content:   fmt.Sprintf("no reply from %s: %s", handleOr(o.handles, name), reason),
		Timestamp: time.Now(),
	}
	if err := o.chatStore.Append(projectID, m); err != nil {
		slog.Warn("failed to save no-reply note", "project", projectID, "error", err)
	}
	sse.WriteEvent(map[string]any{"type": "message", "message": m})
}

// errExchangeTimeout: the exchange hit its own time limit. A reply cut at
// the deadline is stored with cutOffMarker, never as a complete answer.
var errExchangeTimeout = errors.New("exchange time limit reached")

// errProjectBusy: another exchange is already running in this project.
var errProjectBusy = errors.New("another chat is already in progress for this project")

var errInvalidContinuation = errors.New("reply is not the latest cut-off agent reply in this project")

const cutOffMarker = project.CutOffMarker

var errStaleContinuation = errors.New("cut-off reply's runtime or session has changed; continuation refused")
var errContinuationUsed = errors.New("cut-off reply has already been continued")

// markIfCut distinguishes a deadline from an explicit stop while streaming.
// Only a deadline marks the reply as eligible for continuation.
func markIfCut(res agentStreamResult, ctx context.Context) agentStreamResult {
	stopErr := ctx.Err()
	res.timedOut = errors.Is(stopErr, context.DeadlineExceeded)
	if stopErr != nil && res.display != "" {
		marker := "[stopped by user]"
		if res.timedOut {
			marker = cutOffMarker
		}
		res.display += "\n\n" + marker
	}
	return res
}

func (o *ChatOrchestrator) withApprovals(ctx context.Context, projectID string, sse *SSEWriter) context.Context {
	if o.approvals == nil {
		return ctx
	}
	return adapter.WithApprover(ctx, o.approvals.approver(projectID, sse))
}
