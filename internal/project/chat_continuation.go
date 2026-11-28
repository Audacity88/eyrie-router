package project

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/Audacity88/eyrie-router/internal/fileutil"
)

const continuationMaxBytes = 64 << 10

func validContinuationTrigger(trigger ChatMessage) bool {
	return trigger.ID != "" && (trigger.Role == "user" || trigger.Role == "commander" || trigger.Role == "external")
}

func (cs *ChatStore) continuationPath(projectID string) string {
	return filepath.Join(cs.dir, projectID, "continuation.json")
}

// ReserveContinuation journals the trigger before attempting delivery. The
// orchestrator holds its project exchange slot until delivery is resolved.
// Known non-delivery releases the reservation; a crash leaves delivery unknown.
func (cs *ChatStore) ReserveContinuation(projectID string, trigger ChatMessage) error {
	return cs.reserveContinuation(projectID, trigger, "")
}

// ReserveContinuationForReply rechecks the selected reply and sender under
// the same lock as journal registration, before any delivery is attempted.
func (cs *ChatStore) ReserveContinuationForReply(projectID, sender string, trigger ChatMessage) error {
	if sender == "" || trigger.ContinueMessageID == "" {
		return fmt.Errorf("%w: reply and sender required", ErrInvalidContinuation)
	}
	return cs.reserveContinuation(projectID, trigger, sender)
}

func (cs *ChatStore) reserveContinuation(projectID string, trigger ChatMessage, sender string) error {
	if err := validateProjectID(projectID); err != nil {
		return err
	}
	if !validContinuationTrigger(trigger) {
		return fmt.Errorf("invalid continuation trigger")
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if sender != "" {
		messages, err := cs.messagesLocked(projectID, 0)
		if err != nil {
			return err
		}
		current, err := ContinuationSender(messages, trigger.ContinueMessageID)
		if err != nil {
			return err
		}
		if current != sender {
			return fmt.Errorf("%w: cut-off reply sender changed", ErrInvalidContinuation)
		}
		for i := len(messages) - 1; i >= 0; i-- {
			if messages[i].Role == "system" {
				continue
			}
			if messages[i].ID != trigger.ContinueMessageID {
				return fmt.Errorf("%w: cut-off reply is no longer the latest turn", ErrInvalidContinuation)
			}
			break
		}
	}
	path := cs.continuationPath(projectID)
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		return fmt.Errorf("continuation already reserved")
	}
	data, err := json.Marshal(trigger)
	if err != nil {
		return err
	}
	if len(data) > continuationMaxBytes {
		return fmt.Errorf("encoded continuation trigger exceeds limit")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return fileutil.AtomicWrite(path, data, 0o600)
}

// ReleaseContinuation is used only after confirmed non-delivery or successful
// trigger persistence. A failed release stays reserved and fails closed.
func (cs *ChatStore) ReleaseContinuation(projectID string) error {
	if err := validateProjectID(projectID); err != nil {
		return err
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.releaseContinuationLocked(projectID)
}

func (cs *ChatStore) releaseContinuationLocked(projectID string) error {
	err := os.Remove(cs.continuationPath(projectID))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// ReconcileContinuation consumes an accepted or unknown delivery by persisting
// its retained trigger. This also works with a fresh store after a restart.
// Reusing the trigger ID makes an interrupted reconciliation idempotent.
func (cs *ChatStore) ReconcileContinuation(projectID string) error {
	if err := validateProjectID(projectID); err != nil {
		return err
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	f, err := os.Open(cs.continuationPath(projectID))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, continuationMaxBytes+1))
	if err != nil {
		return err
	}
	if len(data) > continuationMaxBytes {
		return fmt.Errorf("encoded continuation trigger exceeds limit")
	}
	var trigger ChatMessage
	if err := json.Unmarshal(data, &trigger); err != nil {
		return err
	}
	if !validContinuationTrigger(trigger) {
		return fmt.Errorf("invalid continuation trigger")
	}
	if err := cs.appendLocked(projectID, trigger, true); err != nil {
		return err
	}
	// A successful write and sync are insufficient if the normal reader
	// cannot recover the trigger. Keep the guard on any parsing/read failure.
	messages, err := cs.messagesLocked(projectID, 0)
	if err != nil {
		return err
	}
	for _, msg := range messages {
		if msg.ID == trigger.ID && msg.Role == trigger.Role && msg.Sender == trigger.Sender && msg.Content == trigger.Content && msg.Mention == trigger.Mention && msg.ContinueMessageID == trigger.ContinueMessageID {
			return cs.releaseContinuationLocked(projectID)
		}
	}
	return fmt.Errorf("continuation trigger is not readable in chat history")
}
