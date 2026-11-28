package commander

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
)

// defaultPendingTTL is how long a pending action remains approvable.
// Long enough for a user to come back from a short break, short enough
// that stale actions don't stack up if the user walks away.
//
// WHY 15 minutes: typical user interrupt rhythms (meetings, context
// switches) are under 15 min. Longer than that, the user has likely
// forgotten what they were doing and should start over.
const defaultPendingTTL = 15 * time.Minute

// PendingStatus tracks the lifecycle of a pending action.
type PendingStatus string

const (
	PendingOpen     PendingStatus = "open"     // awaiting user decision
	PendingApproved PendingStatus = "approved" // user approved (tool has run or is running)
	PendingDenied   PendingStatus = "denied"   // user denied
	PendingExpired  PendingStatus = "expired"  // TTL exceeded before decision
)

// PendingAction is a record of a tool call that requires user approval
// before executing. Stored in memory with a TTL.
//
// WHY in-memory only (no persistence): pending actions are short-lived
// and tied to the current commander turn. If the server restarts, the
// user's chat context resets anyway — losing pending actions on restart
// is the expected behavior (equivalent to cancelling all in-flight
// approvals).
type PendingAction struct {
	ID        string         `json:"id"`
	Tool      string         `json:"tool"`
	Args      map[string]any `json:"args"`
	Summary   string         `json:"summary"` // human-readable description
	CreatedAt time.Time      `json:"created_at"`
	ExpiresAt time.Time      `json:"expires_at"`
	Status    PendingStatus  `json:"status"`

	// ToolCallID is the LLM-assigned id for the unresolved tool_call in
	// the assistant message. We use this when resuming to emit a tool
	// result message with the matching tool_call_id.
	ToolCallID string `json:"tool_call_id,omitempty"`

	// Denial reason (set only when Status == PendingDenied)
	DenialReason string `json:"denial_reason,omitempty"`
}

// PendingStore is an in-memory, goroutine-safe map of pending actions.
// Expired entries are swept lazily on Get/Add (no background goroutine,
// to keep shutdown simple).
type PendingStore struct {
	mu      sync.Mutex
	actions map[string]*PendingAction
	ttl     time.Duration
	// always holds tool names Operator chose "always approve" for. Memory only:
	// an Eyrie restart clears it, the same lifetime as pending actions.
	always map[string]bool
}

// NewPendingStore creates an empty pending store with the default TTL.
func NewPendingStore() *PendingStore {
	return &PendingStore{
		actions: make(map[string]*PendingAction),
		ttl:     defaultPendingTTL,
	}
}

// Add stores a new pending action and returns it. The caller is
// responsible for setting Tool, Args, Summary, and ToolCallID; Add
// fills in ID, timestamps, and Status.
func (s *PendingStore) Add(tool string, args map[string]any, summary, toolCallID string) *PendingAction {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()

	id := "pa_" + uuid.New().String()[:8]
	now := time.Now()
	// Copy args so the stored action and the returned copy have independent
	// maps — callers can't mutate what's stored internally.
	argsCopy := make(map[string]any, len(args))
	for k, v := range args {
		argsCopy[k] = v
	}
	pa := &PendingAction{
		ID:         id,
		Tool:       tool,
		Args:       argsCopy,
		Summary:    summary,
		CreatedAt:  now,
		ExpiresAt:  now.Add(s.ttl),
		Status:     PendingOpen,
		ToolCallID: toolCallID,
	}
	s.actions[id] = pa
	copy := *pa
	// Give the returned copy its own Args map too.
	retArgs := make(map[string]any, len(argsCopy))
	for k, v := range argsCopy {
		retArgs[k] = v
	}
	copy.Args = retArgs
	return &copy
}

// Get returns the pending action with the given id, or an error if
// missing. Expired actions are swept first.
func (s *PendingStore) Get(id string) (*PendingAction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()

	pa, ok := s.actions[id]
	if !ok {
		return nil, fmt.Errorf("pending action %q not found or expired", id)
	}
	copy := *pa
	copy.Args = copyArgs(pa.Args)
	return &copy, nil
}

// Approve marks a pending action as approved and returns a copy for the
// caller to execute. Returns an error if the action is not in open state.
func (s *PendingStore) Approve(id string) (*PendingAction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()

	pa, ok := s.actions[id]
	if !ok {
		return nil, fmt.Errorf("pending action %q not found or expired", id)
	}
	if pa.Status != PendingOpen {
		return nil, fmt.Errorf("pending action %q is already %s", id, pa.Status)
	}
	pa.Status = PendingApproved
	copy := *pa
	copy.Args = copyArgs(pa.Args)
	return &copy, nil
}

// Deny marks a pending action as denied with an optional reason.
func (s *PendingStore) Deny(id, reason string) (*PendingAction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()

	pa, ok := s.actions[id]
	if !ok {
		return nil, fmt.Errorf("pending action %q not found or expired", id)
	}
	if pa.Status != PendingOpen {
		return nil, fmt.Errorf("pending action %q is already %s", id, pa.Status)
	}
	pa.Status = PendingDenied
	pa.DenialReason = reason
	copy := *pa
	copy.Args = copyArgs(pa.Args)
	return &copy, nil
}

// copyArgs returns a shallow copy of a map so returned PendingAction copies
// have independent Args that can't mutate the stored version.
func copyArgs(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// sweepLocked removes expired entries. Caller must hold s.mu.
// Cheap enough to run on every access (actions live briefly).
func (s *PendingStore) sweepLocked() {
	now := time.Now()
	for id, pa := range s.actions {
		if pa.Status == PendingOpen && now.After(pa.ExpiresAt) {
			pa.Status = PendingExpired
		}
		// Remove entries after a grace period. Applies to all terminal
		// states (expired, approved, denied) so resolved entries don't
		// accumulate indefinitely in memory.
		if pa.Status != PendingOpen && now.After(pa.ExpiresAt.Add(time.Minute)) {
			delete(s.actions, id)
		}
	}
}

// AlwaysKey is the scope of an "always approve": the tool plus, when the
// call names one, its project. Approving send_to_project for one project
// does not approve it for every project.
func AlwaysKey(tool string, args map[string]any) string {
	if pid, _ := args["project_id"].(string); pid != "" {
		return tool + ":" + pid
	}
	return tool
}

// AllowAlways makes later calls with this AlwaysKey skip the approval step.
func (s *PendingStore) AllowAlways(tool string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.always == nil {
		s.always = make(map[string]bool)
	}
	s.always[tool] = true
}

// RevokeAlways undoes AllowAlways for one tool.
func (s *PendingStore) RevokeAlways(tool string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.always, tool)
}

// IsAlwaysAllowed reports whether tool is set to always-approve.
func (s *PendingStore) IsAlwaysAllowed(tool string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.always[tool]
}

// AlwaysAllowed lists the always-approved tools, sorted.
func (s *PendingStore) AlwaysAllowed() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.always))
	for t := range s.always {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// ListOpen returns copies of the actions still awaiting a decision, oldest
// first. Used to restore approval cards after a page reload.
func (s *PendingStore) ListOpen() []PendingAction {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
	out := make([]PendingAction, 0)
	for _, pa := range s.actions {
		if pa.Status == PendingOpen {
			c := *pa
			c.Args = copyArgs(pa.Args)
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}
