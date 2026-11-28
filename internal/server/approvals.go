package server

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/approvals"
	"github.com/Audacity88/eyrie-router/internal/projectstate"
)

const approvalRuntimeMargin = 2 * time.Second

func approvalExpiry(ctx context.Context, req adapter.ApprovalRequest, ttl time.Duration, now time.Time) (time.Time, error) {
	if ttl <= 0 || (req.Deadline.IsZero() && !req.WaitsForDecision) {
		return time.Time{}, errors.New("approval deadline unavailable")
	}
	expires := now.Add(ttl)
	for _, deadline := range []time.Time{req.Deadline, contextDeadline(ctx)} {
		if !deadline.IsZero() && deadline.Add(-approvalRuntimeMargin).Before(expires) {
			expires = deadline.Add(-approvalRuntimeMargin)
		}
	}
	if !expires.After(now) {
		return time.Time{}, errors.New("approval deadline unavailable")
	}
	return expires, nil
}

func contextDeadline(ctx context.Context) time.Time {
	deadline, _ := ctx.Deadline()
	return deadline
}

// Only live payloads are transient. The durable store owns every
// decision, deadline and one-time consumption. A restart never replays a grant.
type approvalRelay struct {
	mu         sync.Mutex
	store      *approvals.Store
	live       map[string]approvalPrompt
	ttl        time.Duration
	confirm    func(context.Context, string) error
	confirming chan struct{}
}

type approvalPrompt struct {
	Request adapter.ApprovalRequest `json:"request"`
	Record  approvals.Request       `json:"record"`
	binding approvals.Binding
}

func newApprovalRelay(store *approvals.Store) *approvalRelay {
	return &approvalRelay{store: store, live: make(map[string]approvalPrompt), ttl: 15 * time.Minute, confirm: confirmNativeApproval, confirming: make(chan struct{}, 1)}
}

func (s *approvalRelay) approver(projectID string, sse *SSEWriter) adapter.Approver {
	return func(ctx context.Context, req adapter.ApprovalRequest) (adapter.ApprovalDecision, error) {
		deny := adapter.ApprovalDecision{Decision: adapter.ApprovalDeny}
		if ctx.Err() != nil {
			return deny, ctx.Err()
		}
		if len(req.Payload) == 0 {
			return deny, errors.New("approval payload unavailable")
		}
		req.Project = projectID
		expires, err := approvalExpiry(ctx, req, s.ttl, time.Now())
		if err != nil {
			return deny, err
		}
		b := approvals.Binding{Actor: req.Agent, Project: projectID, Target: req.Target, Action: req.Method, PayloadHash: approvals.HashPayload(req.Payload)}
		r, err := s.store.CreateNativeUntil(ctx, b, "Native runtime approval", s.ttl, expires, req.Options)
		if err != nil {
			return deny, errors.New("approval unavailable")
		}
		id := r.ID
		prompt := approvalPrompt{Request: req, Record: r, binding: b}
		s.mu.Lock()
		s.live[id] = prompt
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			delete(s.live, id)
			s.mu.Unlock()
			// A detached cleanup context is required after a cancelled turn.
			cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = s.store.Cancel(cleanup, id, b)
		}()
		if sse != nil {
			_ = sse.WriteEvent(map[string]any{"type": "approval", "approval": prompt})
		}
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			if ctx.Err() != nil {
				return deny, ctx.Err()
			}
			r, err = s.store.Get(ctx, id)
			if err != nil {
				return deny, errors.New("approval unavailable")
			}
			switch r.State {
			case approvals.Approved:
				consumed, err := s.store.Consume(ctx, id, b)
				if err != nil || !approvalOption(req.Options, consumed.NativeDecision) || ctx.Err() != nil {
					return deny, errors.New("approval not consumed")
				}
				return adapter.ApprovalDecision{Decision: consumed.NativeDecision, ExpiresAt: consumed.ExpiresAt}, nil
			case approvals.Requested:
			default:
				return deny, nil
			}
			select {
			case <-ctx.Done():
				return deny, ctx.Err()
			case <-ticker.C:
			}
		}
	}
}

func approvalOption(options []string, choice string) bool {
	for _, option := range options {
		if option == choice {
			return true
		}
	}
	return false
}

func loopbackApprovalPeer(next http.HandlerFunc) http.HandlerFunc {
	return loopbackOnly(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		ip := net.ParseIP(host)
		if err != nil || ip == nil || !ip.IsLoopback() {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "local UI required"})
			return
		}
		next(w, r)
	})
}

// Require a browser's own origin and a loopback peer as well as a loopback
// Host. These checks are CSRF guards; native account confirmation below
// supplies decision authority independently of caller-controlled headers.
func localApprovalUI(next http.HandlerFunc) http.HandlerFunc {
	return loopbackApprovalPeer(sameOriginJSON(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != requestOrigin(r) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "local UI decision required"})
			return
		}
		next(w, r)
	}))
}

func (s *Server) handleListApprovals(w http.ResponseWriter, r *http.Request) {
	if s.approvals == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "approvals unavailable"})
		return
	}
	s.approvals.mu.Lock()
	snapshot := make([]approvalPrompt, 0, len(s.approvals.live))
	for _, prompt := range s.approvals.live {
		if prompt.Record.Project == r.PathValue("id") {
			snapshot = append(snapshot, prompt)
		}
	}
	s.approvals.mu.Unlock()
	// Keep the runtime wire shape intact; state records deliberately omit
	// payload hashes, consumer references and transient runtime payloads.
	out := []any{}
	for _, prompt := range snapshot {
		record, err := s.approvals.store.Get(r.Context(), prompt.Record.ID)
		if err != nil {
			continue
		}
		prompt.Record = record
		out = append(out, prompt)
	}
	pending, err := s.approvals.store.Pending(r.Context())
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "approval unavailable"})
		return
	}
	count := 0
	truncated := false
	for _, record := range pending {
		if record.Project != r.PathValue("id") {
			continue
		}
		state, err := projectstate.IsPendingStateApproval(r.Context(), s.approvals.store, record)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": "approval unavailable"})
			return
		}
		if !state {
			continue
		}
		if count == 50 {
			truncated = true
			break
		}
		out = append(out, stateApprovalItem(record))
		count++
	}
	w.Header().Set("X-State-Approvals-Truncated", strconv.FormatBool(truncated))
	writeJSON(w, http.StatusOK, out)
}

type stateApprovalRecord struct {
	ID        string          `json:"id"`
	Project   string          `json:"project"`
	Target    string          `json:"target"`
	Action    string          `json:"action"`
	Actor     string          `json:"actor"`
	Summary   string          `json:"summary"`
	CreatedAt time.Time       `json:"created_at"`
	ExpiresAt time.Time       `json:"expires_at"`
	State     approvals.State `json:"state"`
}

func stateApprovalItem(r approvals.Request) any {
	return struct {
		Kind   string              `json:"kind"`
		Record stateApprovalRecord `json:"record"`
	}{"state", stateApprovalRecord{r.ID, r.Project, r.Target, r.Action, r.Actor, r.Summary, r.CreatedAt, r.ExpiresAt, r.State}}
}

func (s *Server) handleDecideApproval(w http.ResponseWriter, r *http.Request) {
	if s.approvals == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "approvals unavailable"})
		return
	}
	var body struct {
		Decision string `json:"decision"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body) != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid decision"})
		return
	}
	id := r.PathValue("aid")
	s.approvals.mu.Lock()
	prompt, ok := s.approvals.live[id]
	s.approvals.mu.Unlock()
	if !ok {
		record, err := s.approvals.store.Get(r.Context(), id)
		switch {
		case errors.Is(err, approvals.ErrNotFound):
			writeJSON(w, 404, map[string]string{"error": "approval not found"})
		case err != nil:
			writeJSON(w, 500, map[string]string{"error": "approval unavailable"})
		case record.Project != r.PathValue("id"):
			writeJSON(w, 404, map[string]string{"error": "approval not found"})
		default:
			s.handleDecideDetachedApproval(w, r, record, body.Decision)
		}
		return
	}
	if prompt.Record.Project != r.PathValue("id") {
		writeJSON(w, 404, map[string]string{"error": "approval not found"})
		return
	}
	if !approvalOption(prompt.Request.Options, body.Decision) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "decision not offered"})
		return
	}
	current, err := s.approvals.store.Get(r.Context(), id)
	if err != nil || current.Binding != prompt.binding || current.State != approvals.Requested {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "approval already decided or expired"})
		return
	}
	if err := s.approvals.authorize(r.Context(), prompt, body.Decision); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "local account confirmation required"})
		return
	}
	// A turn can end while the OS prompt is open. Recheck live scope, then let
	// the durable transaction reject expiry, cancellation or another decision.
	s.approvals.mu.Lock()
	_, stillLive := s.approvals.live[id]
	s.approvals.mu.Unlock()
	if !stillLive || r.Context().Err() != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "approval no longer live"})
		return
	}
	record, err := s.approvals.store.DecideNative(r.Context(), id, body.Decision, "operator (eyrie web; account confirmed)", approvals.ViaLocalUI)
	switch {
	case errors.Is(err, approvals.ErrOptionNotOffered):
		writeJSON(w, 400, map[string]string{"error": "decision not offered"})
	case errors.Is(err, approvals.ErrNotPending), errors.Is(err, approvals.ErrExpired):
		writeJSON(w, 409, map[string]string{"error": "approval already decided or expired"})
	case err != nil:
		writeJSON(w, 500, map[string]string{"error": "approval unavailable"})
	default:
		writeJSON(w, 200, record)
	}
}

func (s *Server) handleDecideDetachedApproval(w http.ResponseWriter, r *http.Request, current approvals.Request, decision string) {
	if !strings.HasPrefix(current.Target, "projectstate:") ||
		(current.Action != "projectstate.set_owners" && current.Action != "projectstate.mark_decided") {
		writeJSON(w, 409, map[string]string{"error": "approval no longer live"})
		return
	}
	if current.State != approvals.Requested {
		writeJSON(w, 409, map[string]string{"error": "approval already decided or expired"})
		return
	}
	state, err := projectstate.IsPendingStateApproval(r.Context(), s.approvals.store, current)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "approval unavailable"})
		return
	}
	if !state {
		// Classification rechecks the durable record. It can end between our
		// initial Get and that check; distinguish this from a detached native
		// prompt without changing the runtime error response.
		latest, err := s.approvals.store.Get(r.Context(), current.ID)
		switch {
		case errors.Is(err, approvals.ErrNotFound):
			writeJSON(w, 404, map[string]string{"error": "approval not found"})
		case err != nil:
			writeJSON(w, 500, map[string]string{"error": "approval unavailable"})
		case latest.State != approvals.Requested:
			writeJSON(w, 409, map[string]string{"error": "approval already decided or expired"})
		default:
			writeJSON(w, 409, map[string]string{"error": "approval no longer live"})
		}
		return
	}
	if decision != "approve" && decision != "deny" {
		writeJSON(w, 400, map[string]string{"error": "decision not offered"})
		return
	}
	approve := decision == "approve"
	if err := s.approvals.authorizeReason(r.Context(), stateApprovalConfirmationReason(current, approve)); err != nil {
		writeJSON(w, 403, map[string]string{"error": "local account confirmation required"})
		return
	}
	// The store atomically rejects a competing decision or expiry while the
	// account prompt was open. Only the requesting bot can consume and apply.
	record, err := s.approvals.store.Decide(r.Context(), current.ID, approve, projectstate.OperatorDecider, approvals.ViaLocalUI)
	switch {
	case errors.Is(err, approvals.ErrNotFound):
		writeJSON(w, 404, map[string]string{"error": "approval not found"})
	case errors.Is(err, approvals.ErrNotPending), errors.Is(err, approvals.ErrExpired):
		writeJSON(w, 409, map[string]string{"error": "approval already decided or expired"})
	case err != nil:
		writeJSON(w, 500, map[string]string{"error": "approval unavailable"})
	default:
		writeJSON(w, 200, stateApprovalItem(record))
	}
}
