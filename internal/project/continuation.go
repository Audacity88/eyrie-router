package project

import (
	"errors"
	"fmt"
	"strings"
)

const CutOffMarker = "[cut off: exchange time limit]"
const ContinuationPrompt = "Your previous reply was cut off by the exchange time limit. Please resume the unfinished work in this same session from where you stopped."

var ErrInvalidContinuation = errors.New("invalid continuation")

// ContinuationSender accepts only the latest non-system conversation turn,
// when it is a cut-off agent reply that has not already been resumed.
// Log order, rather than client timestamps, determines the latest reply.
func ContinuationSender(messages []ChatMessage, replyID string) (string, error) {
	for i, reply := range messages {
		if reply.ID != replyID {
			continue
		}
		// The marker is display text. Only server-observed deadline metadata
		// establishes a cut-off reply, including under the append/reserve lock.
		if reply.Sender == "" || !agentReply(reply) || !reply.ExchangeTimedOut || !strings.HasSuffix(reply.Content, CutOffMarker) {
			break
		}
		for _, m := range messages[i+1:] {
			if m.Role == "system" {
				continue
			}
			if m.ContinueMessageID == replyID {
				return "", fmt.Errorf("%w: cut-off reply has already been resumed", ErrInvalidContinuation)
			}
			// Older logs have no reply ID on their continuation triggers.
			// Refuse an ambiguous legacy continuation rather than repeat it.
			if m.Role == "user" && m.ContinueMessageID == "" && m.Content == ContinuationPrompt {
				return "", fmt.Errorf("%w: cut-off reply may already have been resumed", ErrInvalidContinuation)
			}
			return "", fmt.Errorf("%w: cut-off reply is no longer the latest conversation turn", ErrInvalidContinuation)
		}
		return reply.Sender, nil
	}
	return "", fmt.Errorf("%w: reply is not a cut-off agent reply in this project", ErrInvalidContinuation)
}

func agentReply(m ChatMessage) bool {
	return m.Role == "captain" || m.Role == "talon" || m.Role == "commander"
}

// AppendContinuation checks eligibility and records the accepted trigger under
// the same lock as every chat append. Rejected requests never consume the reply.
func (cs *ChatStore) AppendContinuation(projectID, replyID, sender string, trigger ChatMessage) error {
	if err := validateProjectID(projectID); err != nil {
		return err
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	messages, err := cs.messagesLocked(projectID, 0)
	if err != nil {
		return err
	}
	currentSender, err := ContinuationSender(messages, replyID)
	if err != nil {
		return err
	}
	if currentSender != sender {
		return fmt.Errorf("%w: cut-off reply sender changed", ErrInvalidContinuation)
	}
	trigger.ContinueMessageID = replyID
	return cs.appendLocked(projectID, trigger, true)
}
