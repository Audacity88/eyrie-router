package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/approvals"
	"github.com/Audacity88/eyrie-router/internal/project"
)

const captainMessageAction = "project.captain.message"

// Only fixture tests attach this service in S2-07. New deliberately leaves
// it nil until Operator selects a live captain and authorizes that integration.
type captainActions struct {
	store           *approvals.Store
	resolve         func(context.Context, string) (adapter.Agent, error)
	decisionSession *captainDecisionSession
	mu              sync.Mutex
}

const captainDecisionCookie = "eyrie-captain-decision"

type captainDecisionSession struct {
	digest    [sha256.Size]byte
	expiresAt time.Time
}

// Provision only through a trusted channel after authenticating Operator. There is
// deliberately no HTTP route to create or retrieve this credential. S2-07's
// fixture supplies it in memory; live wiring awaits authenticated UI sessions.
func newCaptainDecisionSession() (*captainDecisionSession, *http.Cookie, error) {
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, nil, err
	}
	expires := time.Now().Add(10 * time.Minute)
	return &captainDecisionSession{digest: sha256.Sum256(token[:]), expiresAt: expires}, &http.Cookie{
		Name: captainDecisionCookie, Value: base64.RawURLEncoding.EncodeToString(token[:]),
		Path: "/api/projects/", HttpOnly: true, SameSite: http.SameSiteStrictMode, Expires: expires,
	}, nil
}

func (s *captainDecisionSession) permits(r *http.Request) bool {
	if s == nil || s.digest == ([sha256.Size]byte{}) || !time.Now().Before(s.expiresAt) {
		return false
	}
	cookie, err := r.Cookie(captainDecisionCookie)
	if err != nil {
		return false
	}
	token, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	if err != nil || len(token) != 32 {
		return false
	}
	digest := sha256.Sum256(token)
	return subtle.ConstantTimeCompare(digest[:], s.digest[:]) == 1
}

type captainActionView struct {
	RequestID     string          `json:"request_id"`
	ApprovalID    string          `json:"approval_id"`
	Actor         string          `json:"actor"`
	Project       string          `json:"project"`
	Target        string          `json:"target"`
	Action        string          `json:"action"`
	PayloadHash   string          `json:"payload_hash"`
	Message       string          `json:"message"`
	ApprovalState approvals.State `json:"approval_state"`
	ExpiresAt     time.Time       `json:"expires_at"`
	DecidedBy     string          `json:"decided_by,omitempty"`
	Outcome       string          `json:"outcome"`
	ReceiptID     string          `json:"receipt_id,omitempty"`
}

func captainView(a approvals.ActionRecord) captainActionView {
	r := a.Request
	v := captainActionView{RequestID: a.Key, ApprovalID: r.ID, Actor: r.Actor, Project: r.Project,
		Target: r.Target, Action: r.Action, PayloadHash: r.PayloadHash, Message: a.Payload,
		ApprovalState: r.State, ExpiresAt: r.ExpiresAt, DecidedBy: r.DecidedBy, Outcome: a.Outcome}
	if r.State == approvals.Consumed {
		v.ReceiptID = r.ID
	}
	return v
}

func (s *Server) registerCaptainActions() {
	// Host, peer and browser origin guard against cross-site requests, not
	// impersonation by local scripts. Decisions also require the session below.
	guard := func(h http.HandlerFunc) http.HandlerFunc {
		return loopbackOnly(func(w http.ResponseWriter, r *http.Request) {
			host, _, err := net.SplitHostPort(r.RemoteAddr)
			ip := net.ParseIP(host)
			if err != nil || ip == nil || !ip.IsLoopback() {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "loopback peer required"})
				return
			}
			// Browser metadata is only CSRF protection; it proves no identity.
			if strings.HasSuffix(r.URL.Path, "/decision") &&
				(r.Header.Get("Origin") != requestOrigin(r) || r.Header.Get("Sec-Fetch-Site") != "same-origin") {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "same-origin UI decision required"})
				return
			}
			if r.Method != http.MethodGet {
				sameOriginJSON(h)(w, r)
				return
			}
			h(w, r)
		})
	}
	s.mux.HandleFunc("GET /api/projects/{id}/captain-actions", guard(s.handleCaptainActions))
	s.mux.HandleFunc("POST /api/projects/{id}/captain-actions", guard(s.handleCaptainActions))
	s.mux.HandleFunc("POST /api/projects/{id}/captain-actions/{approval}/decision", guard(s.handleCaptainActions))
	s.mux.HandleFunc("POST /api/projects/{id}/captain-actions/{approval}/dispatch", guard(s.handleCaptainActions))
}

func (s *Server) handleCaptainActions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	a := s.captainActions
	if a == nil {
		if r.Method == http.MethodGet {
			writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "actions": []captainActionView{}})
		} else {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "live captain actions are disabled"})
		}
		return
	}
	ctx := r.Context()
	pid := r.PathValue("id")
	if r.Method == http.MethodGet {
		rows, err := a.store.ProjectActions(ctx, pid)
		if err != nil {
			captainActionError(w, err)
			return
		}
		views := make([]captainActionView, 0, len(rows))
		for _, row := range rows {
			views = append(views, captainView(row))
		}
		writeJSON(w, http.StatusOK, map[string]any{"enabled": true, "actions": views})
		return
	}
	var body struct {
		RequestID string        `json:"request_id"`
		Target    string        `json:"target"`
		Message   string        `json:"message"`
		Decision  string        `json:"decision"`
		Via       approvals.Via `json:"via"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid captain action request"})
		return
	}
	// Serialize the local dispatch and its receipt so a concurrent duplicate
	// waits for the same outcome. Store.Consume also guards other processes.
	a.mu.Lock()
	defer a.mu.Unlock()
	if strings.HasSuffix(r.URL.Path, "/decision") && !a.decisionSession.permits(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "authenticated UI decision required"})
		return
	}
	id := r.PathValue("approval")
	if id == "" {
		if strings.TrimSpace(body.Message) == "" || len(body.Message) > 16000 || body.RequestID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "request_id and a message of at most 16000 bytes are required"})
			return
		}
		if _, err := s.captainForAction(ctx, body.Target, pid); err != nil {
			captainActionError(w, err)
			return
		}
		b := captainBinding(pid, body.Target, body.Message)
		row, err := a.store.CreateAction(ctx, body.RequestID, b, body.Message, "Send one project message to the captain", 10*time.Minute)
		if err != nil {
			captainActionError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, captainView(row))
		return
	}
	row, err := a.store.Action(ctx, id)
	if err != nil {
		captainActionError(w, err)
		return
	}
	if row.Request.Project != pid || row.Request.Actor != "eyrie" || row.Request.Action != captainMessageAction {
		captainActionError(w, approvals.ErrMismatch)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/decision") {
		if body.Via != approvals.ViaLocalUI {
			captainActionError(w, approvals.ErrUntrustedVia)
			return
		}
		if body.Decision != "approve" && body.Decision != "deny" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "decision must be approve or deny"})
			return
		}
		if _, err := a.store.Decide(ctx, id, body.Decision == "approve", "Operator", approvals.ViaLocalUI); err != nil {
			captainActionError(w, err)
			return
		}
	} else {
		// Recompute the binding from the attempted dispatch, including the
		// exact untrimmed message. Even a consumed duplicate must match.
		b := captainBinding(pid, body.Target, body.Message)
		if row.Request.Binding != b || row.Payload != body.Message {
			captainActionError(w, approvals.ErrMismatch)
			return
		}
		if row.Request.State != approvals.Consumed {
			captain, err := s.captainForAction(ctx, body.Target, pid)
			if err != nil {
				captainActionError(w, err)
				return
			}
			if _, err := a.store.Consume(ctx, id, b); err != nil {
				if !errors.Is(err, approvals.ErrAlreadyConsumed) {
					captainActionError(w, err)
					return
				}
			} else {
				outcome := "failed_before_dispatch"
				if err := s.chatStore.Append(pid, project.ChatMessage{ID: id, Sender: "eyrie", Role: "commander", Content: body.Message}); err == nil {
					// Use the existing captain SendMessage/project-session path.
					// Store the reply as data; never orchestrate mentions or tools.
					callCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
					reply, err := captain.SendMessage(callCtx, body.Message, pid)
					cancel()
					outcome = "unknown"
					if err == nil && reply != nil {
						msg := project.ChatMessage{ID: id + ":reply", Sender: captain.Name(), Role: "captain", Content: reply.Content}
						if s.chatStore.Append(pid, msg) == nil {
							outcome = "delivered"
						}
					}
				}
				// A disconnected UI must not discard the durable outcome.
				finishCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				err := a.store.FinishAction(finishCtx, id, outcome)
				cancel()
				if err != nil {
					captainActionError(w, err)
					return
				}
			}
		}
	}
	row, err = a.store.Action(ctx, id)
	if err != nil {
		captainActionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, captainView(row))
}

func captainBinding(pid, target, message string) approvals.Binding {
	return approvals.Binding{Actor: "eyrie", Project: pid, Target: target, Action: captainMessageAction, PayloadHash: approvals.HashPayload([]byte(message))}
}

func (s *Server) captainForAction(ctx context.Context, target, pid string) (adapter.Agent, error) {
	if s.projectStore == nil || s.chatStore == nil || s.captainActions.resolve == nil {
		return nil, approvals.ErrMismatch
	}
	p, err := s.projectStore.Get(pid)
	if err != nil || target == "" || p.OrchestratorID != target {
		return nil, approvals.ErrMismatch
	}
	captain, err := s.captainActions.resolve(ctx, target)
	if err != nil || captain == nil {
		return nil, approvals.ErrMismatch
	}
	return captain, nil
}

func captainActionError(w http.ResponseWriter, err error) {
	code := http.StatusServiceUnavailable
	if errors.Is(err, approvals.ErrUntrustedVia) {
		code = http.StatusForbidden
	} else if errors.Is(err, approvals.ErrNotFound) {
		code = http.StatusNotFound
	} else if errors.Is(err, approvals.ErrMismatch) || errors.Is(err, approvals.ErrNotPending) || errors.Is(err, approvals.ErrNotApproved) || errors.Is(err, approvals.ErrAlreadyConsumed) || errors.Is(err, approvals.ErrExpired) {
		code = http.StatusConflict
	}
	// Never expose adapter failures, reply content or storage paths as errors.
	writeJSON(w, code, map[string]string{"error": "captain action refused or unavailable"})
}
