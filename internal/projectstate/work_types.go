package projectstate

import (
	"context"
	"errors"
)

var (
	ErrAlreadyClaimed   = errors.New("projectstate: already claimed")
	ErrLeaseLost        = errors.New("projectstate: lease lost")
	ErrStaleHead        = errors.New("projectstate: stale head or submission")
	ErrWorkStaleVersion = errors.New("projectstate: stale work version")
	ErrRequestIDReused  = errors.New("projectstate: request ID reused")
)

// WorkRequest contains operation inputs. Version is supplied by the transport's
// If-Match header. The credential is hashed before any persistence.
type WorkRequest struct {
	RequestID     string   `json:"request_id"`
	ID            string   `json:"id,omitempty"`
	ItemID        string   `json:"item_id,omitempty"`
	Kind          string   `json:"kind,omitempty"`
	Title         string   `json:"title,omitempty"`
	Spec          *string  `json:"spec,omitempty"`
	Acceptance    *string  `json:"acceptance,omitempty"`
	SkillTags     []string `json:"skill_tags,omitempty"`
	DependsOn     []string `json:"depends_on,omitempty"`
	GatesRequired []string `json:"gates_required,omitempty"`
	Risky         *bool    `json:"risky,omitempty"`
	Owner         string   `json:"owner,omitempty"`
	MaxAttempts   int      `json:"max_attempts,omitempty"`
	LeaseToken    string   `json:"lease_token,omitempty"`
	LeaseS        int64    `json:"lease_s,omitempty"`
	Epoch         int64    `json:"epoch,omitempty"`
	Head          string   `json:"head,omitempty"`
	Branch        string   `json:"branch,omitempty"`
	TargetBranch  string   `json:"target_branch,omitempty"`
	Submission    int64    `json:"submission,omitempty"`
	Result        string   `json:"result,omitempty"`
	Detail        string   `json:"detail,omitempty"`
	Reason        string   `json:"reason,omitempty"`
	TargetTip     string   `json:"target_tip,omitempty"`
	DispatchID    string   `json:"dispatch_id,omitempty"`
	MergeCommit   string   `json:"merge_commit,omitempty"`
	ApprovalID    string   `json:"approval_id,omitempty"`
	Version       int64    `json:"-"`
	BodySHA256    string   `json:"-"`
}

type WorkItem struct {
	ID                string   `json:"id"`
	ProjectID         string   `json:"project_id"`
	Kind              string   `json:"kind"`
	Title             string   `json:"title"`
	Spec              string   `json:"spec"`
	Acceptance        string   `json:"acceptance"`
	SkillTags         []string `json:"skill_tags"`
	Risky             bool     `json:"risky"`
	GatesRequired     []string `json:"gates_required"`
	DependsOn         []string `json:"depends_on"`
	Owner             string   `json:"owner"`
	CreatedBy         string   `json:"created_by"`
	Status            string   `json:"status"`
	BlockedFrom       string   `json:"blocked_from"`
	BlockedReason     string   `json:"blocked_reason"`
	Claimant          string   `json:"claimant"`
	Epoch             int64    `json:"epoch"`
	LeaseTokenSHA256  string   `json:"-"`
	LeaseExpiresAt    int64    `json:"lease_expires_at"`
	ClaimedAt         int64    `json:"claimed_at"`
	Attempts          int      `json:"attempts"`
	MaxAttempts       int      `json:"max_attempts"`
	Head              string   `json:"head"`
	Branch            string   `json:"branch"`
	TargetBranch      string   `json:"target_branch"`
	Submission        int64    `json:"submission"`
	MergeCommit       string   `json:"merge_commit"`
	DispatchBy        string   `json:"dispatch_by"`
	DispatchID        string   `json:"dispatch_id"`
	DispatchTargetTip string   `json:"dispatch_target_tip"`
	DispatchExpiresAt int64    `json:"dispatch_expires_at"`
	Version           int64    `json:"version"`
	CreatedAt         int64    `json:"created_at"`
	UpdatedAt         int64    `json:"updated_at"`
}

type WorkGate struct {
	ItemID     string `json:"item_id"`
	Submission int64  `json:"submission"`
	Gate       string `json:"gate"`
	Head       string `json:"head"`
	Result     string `json:"result"`
	ByAgent    string `json:"by_agent"`
	Detail     string `json:"detail"`
	ApprovalID string `json:"approval_id"`
	TS         int64  `json:"ts"`
}
type WorkEvent struct {
	Seq           int64  `json:"seq"`
	ItemID        string `json:"item_id"`
	ProjectID     string `json:"project_id"`
	Action        string `json:"action"`
	FromStatus    string `json:"from_status"`
	ToStatus      string `json:"to_status"`
	Actor         string `json:"actor"`
	Epoch         int64  `json:"epoch"`
	Submission    int64  `json:"submission"`
	Head          string `json:"head"`
	ItemVersion   int64  `json:"item_version"`
	RequestID     string `json:"request_id"`
	RequestSHA256 string `json:"request_sha256"`
	// Snapshot is deliberately omitted from public responses; internal replay
	// includes the token hash, never the token itself.
	Snapshot      string `json:"-"`
	Gate          string `json:"gate"`
	Result        string `json:"result"`
	Detail        string `json:"detail"`
	ApprovalID    string `json:"approval_id"`
	BindingSHA256 string `json:"binding_sha256"`
	Summary       string `json:"summary"`
	TS            int64  `json:"ts"`
}
type WorkFilter struct{ Status, Tag, Claimant string }
type WorkRecord struct {
	Item   WorkItem    `json:"item"`
	Gates  []WorkGate  `json:"gates"`
	Events []WorkEvent `json:"events"`
}

// WorkMergeVerifier must inspect trusted local Git objects, including exactly
// two parents in this order. A missing verifier refuses recording a merge.
type WorkMergeVerifier func(context.Context, string, string, string, string) error

func (g *Guard) SetWorkMergeVerifier(verify WorkMergeVerifier) { g.workMergeVerifier = verify }
