package server

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/project"
)

// maxContextLines caps how much project history is injected into one agent
// message. It matches the old fixed window of 20 recent messages.
const maxContextLines = 20

// Old chat logs stored native names. Resolve them only when the inventory
// identifies one runtime, including inactive/absent peers. Stable IDs always
// keep their owner even when another runtime uses that ID as its native name.
func legacyChatSenders(proj *project.Project, disc discovery.Result, store *instance.Store) map[string]string {
	identities := make(map[string]bool)
	aliases := make(map[string]string)
	ambiguous := make(map[string]bool)
	add := func(id, name string) {
		if id == "" {
			return
		}
		identities[id] = true
		if name == "" {
			return
		}
		if previous := aliases[name]; previous != "" && previous != id {
			ambiguous[name] = true
		}
		aliases[name] = id
	}
	for _, ar := range disc.Agents {
		add(discovery.AgentID(ar.Agent), ar.Agent.Name)
	}
	for _, b := range proj.TargetBindings {
		add(b.RuntimeInstanceID, b.RuntimeAlias)
	}
	if store != nil {
		instances, err := store.List()
		if err != nil {
			// Without the inventory, an absent same-name peer cannot be ruled out.
			return nil
		}
		for _, inst := range instances {
			add(inst.ID, inst.Name)
		}
	}
	senders := make(map[string]string)
	for name, id := range aliases {
		if !ambiguous[name] && !identities[name] {
			senders[name] = id
		}
	}
	return senders
}

// Normalize a read snapshot, never the append-only log. Context cursors,
// speaker comparisons and expected-reply checks must see the same identity.
func (o *ChatOrchestrator) chatMessages(projectID string, limit int) ([]project.ChatMessage, error) {
	msgs, err := o.chatStore.Messages(projectID, limit)
	for i := range msgs {
		if isAgentChatMessage(msgs[i].Sender, msgs[i].Role) {
			if id := o.legacySenders[msgs[i].Sender]; id != "" {
				msgs[i].Sender = id
			}
		}
	}
	return msgs, err
}

func isCommanderChatTrigger(sender, role string) bool {
	return sender == "eyrie" && role == "commander"
}

// Only participant replies own context cursors and satisfy expected replies.
// Commander tool triggers share the commander role, but their reserved sender
// is not a runtime identity, even when an agent's native name or ID is eyrie.
func isAgentChatMessage(sender, role string) bool {
	switch role {
	case "captain", "talon":
		return true
	case "commander":
		return !isCommanderChatTrigger(sender, role)
	default:
		return false
	}
}

// labelChatMessage renders a stored chat message in the "[sender (role)]: text"
// form agents see in project chat.
func labelChatMessage(m project.ChatMessage, names ...map[string]string) string {
	if isCommanderChatTrigger(m.Sender, m.Role) {
		return fmt.Sprintf("[eyrie (commander)]: %s", m.Content)
	}
	var handles map[string]string
	if len(names) > 0 {
		handles = names[0]
	}
	switch m.Role {
	case "system":
		return fmt.Sprintf("[system]: %s", m.Content)
	case "user":
		return fmt.Sprintf("[user]: %s", m.Content)
	default:
		return fmt.Sprintf("[%s (%s)]: %s", handleOr(handles, m.Sender), m.Role, m.Content)
	}
}

// unseenContextLines returns the labeled project messages that agentName has
// not been sent yet, oldest first, capped at maxContextLines.
//
// WHY a delta, not the last N messages: every agent in project chat keeps its
// own session per project (ZeroClaw session, Codex thread), so it already
// holds everything it was sent before. Re-sending the last 20 messages on
// every hop made each agent read the conversation twice, growing per hop.
//
// The cursor is derived from the chat log itself: an agent has seen
// everything up to and including its own most recent message, because it was
// sent all of it before replying. An agent that has never spoken in this
// project (new participant, fresh thread) gets the full capped window, which
// is the old behaviour. excludeID drops one message (the trigger, which the
// caller appends in its own format).
func unseenContextLines(msgs []project.ChatMessage, agentName, excludeID string, names ...map[string]string) []string {
	start := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Sender == agentName && isAgentChatMessage(msgs[i].Sender, msgs[i].Role) {
			start = i + 1
			break
		}
	}
	var lines []string
	for _, m := range msgs[start:] {
		if excludeID != "" && m.ID == excludeID {
			continue
		}
		lines = append(lines, labelChatMessage(m, names...))
	}
	if len(lines) > maxContextLines {
		lines = lines[len(lines)-maxContextLines:]
	}
	return lines
}

// externalRole marks a project chat message posted through the API on behalf
// of someone other than Operator and other than a project participant.
const externalRole = "external"

var externalSenderRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)

// validateExternalSender rejects sender names that would be confused with
// Operator, Eyrie itself, or a project participant.
//
// WHY not allow a participant's name: the participant's Eyrie session is a
// different conversation from the outside session posting (Operator's Codex
// Coordinator thread is not Eyrie's "coordinator" thread). unseenContextLines treats a
// message from a participant's name as that participant's own reply, so a
// collision would make Eyrie skip sending it the messages before the post.
func validateExternalSender(sender string, proj *project.Project, disc discovery.Result, instStore *instance.Store) error {
	if !externalSenderRe.MatchString(sender) {
		return fmt.Errorf("sender must match %s", externalSenderRe.String())
	}
	switch sender {
	case "user", "eyrie", "system":
		return fmt.Errorf("sender %q is reserved", sender)
	}
	// Participant names whether or not the agent is alive right now, plus
	// every discovered agent name and the participant role names.
	taken := []string{"captain", "talon", "commander"}
	ids := append([]string{proj.OrchestratorID}, proj.RoleAgentIDs...)
	for _, id := range ids {
		if id != "" {
			taken = append(taken, id, resolveInstanceName(id, disc, instStore))
		}
	}
	for _, ar := range disc.Agents {
		taken = append(taken, ar.Agent.Name, discovery.AgentID(ar.Agent), agentHandle(ar.Agent))
		taken = append(taken, agentOwnNames(ar.Agent)...)
	}
	for _, name := range taken {
		if strings.EqualFold(sender, name) {
			return fmt.Errorf("sender %q is an Eyrie agent or role; use a distinct name for an outside session (e.g. %s-desktop)", sender, sender)
		}
	}
	return nil
}
