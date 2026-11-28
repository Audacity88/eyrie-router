package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/Audacity88/eyrie-router/internal/approvals"
)

const pickerDecisionHeader = "X-Eyrie-Picker-Decision"

type pickerDecisionSession struct {
	mu               sync.Mutex
	digest           [sha256.Size]byte
	expiresAt        time.Time
	origin           string
	bootstrapDigest  [sha256.Size]byte
	bootstrapExpiry  time.Time
	bootstrapOrigin  string
	bootstrapPending *pickerWorkerApproval
	pendingApprovals map[string]*pickerWorkerApproval
}

// Use S2-07's server-held decision credential semantics. The production
// bootstrap exchanges a capability delivered by the local browser launcher.
func newPickerDecisionSession() (*pickerDecisionSession, string, error) {
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, "", err
	}
	expires := time.Now().Add(10 * time.Minute)
	return &pickerDecisionSession{digest: sha256.Sum256(token[:]), expiresAt: expires}, base64.RawURLEncoding.EncodeToString(token[:]), nil
}

func (s *pickerDecisionSession) permits(r *http.Request) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.permitsLocked(r)
}

func (s *pickerDecisionSession) permitsLocked(r *http.Request) bool {
	if s.digest == ([sha256.Size]byte{}) || !time.Now().Before(s.expiresAt) || s.origin != requestOrigin(r) {
		return false
	}
	// Cookies are host-scoped, so a different loopback port can steal them.
	// Only an explicit credential from the launch origin's browser storage
	// grants authority. Browser metadata and legacy cookies grant none.
	return pickerTokenMatches(r.Header.Get(pickerDecisionHeader), s.digest)
}

func pickerTokenMatches(value string, want [sha256.Size]byte) bool {
	token, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(token) != 32 {
		return false
	}
	digest := sha256.Sum256(token)
	return subtle.ConstantTimeCompare(digest[:], want[:]) == 1
}

// pickerApprovalURL is called only by the OS browser launcher.
// The capability stays in a fragment, never in printed URLs or HTTP paths.
// HTTP callers receive no bootstrap capability; only the OS browser does.
func (s *Server) pickerApprovalURL(base string, pending *pickerWorkerApproval) (string, error) {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "http" || !loopbackHost(u.Host) || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" && u.Path != "/picker" && u.Path != "/picker/approval" || s.pickerDecisionSession == nil {
		return "", errors.New("picker approval browser launch requires a local dashboard URL")
	}
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", errors.New("picker browser capability unavailable")
	}
	state := s.pickerDecisionSession
	state.mu.Lock()
	state.bootstrapDigest = sha256.Sum256(token[:])
	state.bootstrapExpiry = time.Now().Add(10 * time.Minute)
	state.bootstrapOrigin = u.Scheme + "://" + u.Host
	state.bootstrapPending = pending
	state.mu.Unlock()
	if pending != nil {
		// This stable identifier is not a credential. Only the exchanged
		// decision credential can retrieve its frozen request.
		query := url.Values{"approval_id": {pending.ApprovalID}}
		u.RawQuery = query.Encode()
	}
	u.Fragment = "picker_session=" + base64.RawURLEncoding.EncodeToString(token[:])
	return u.String(), nil
}

func openPickerBrowser(ctx context.Context, launchURL string) error {
	var name string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		name, args = "open", []string{launchURL}
	case "linux":
		name, args = "xdg-open", []string{launchURL}
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", launchURL}
	default:
		return errors.New("browser launch unavailable")
	}
	// Never log command arguments or include the capability in an error.
	return exec.CommandContext(ctx, name, args...).Run()
}

func (s *Server) handlePickerOpenSession(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var input struct {
		Selection   pickerWorkerSelection `json:"selection"`
		ApprovalID  string                `json:"approval_id"`
		PayloadHash string                `json:"payload_hash"`
	}
	if !decodePickerWorker(w, r, &input) {
		return
	}
	if s.pickerBrowserLaunch == nil || !loopbackHost(s.cfg.Dashboard.Host) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "local picker browser launch unavailable"})
		return
	}
	var pending *pickerWorkerApproval
	path := "/picker"
	if input.ApprovalID != "" {
		if s.pickerApprovals == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "approval store unavailable"})
			return
		}
		approval, err := s.pickerApprovals.Get(r.Context(), input.ApprovalID)
		scope, scopeErr := s.pickerWorkerScope(input.Selection)
		if err != nil || scopeErr != nil || approval.State != approvals.Requested ||
			approval.Binding != scope.binding() || approval.PayloadHash != input.PayloadHash {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "pending approval is unavailable, expired or changed"})
			return
		}
		pending = &pickerWorkerApproval{approval.ID, approval.PayloadHash, approval.State, approval.ExpiresAt, scope}
		path = "/picker/approval"
	}
	// Use only the configured destination. Other loopback IPs can serve a
	// different application even on the same port; Host is client-controlled.
	port := strconv.Itoa(s.cfg.Dashboard.Port)
	base := "http://" + net.JoinHostPort(s.cfg.Dashboard.Host, port)
	launchURL, err := s.pickerApprovalURL(base+path, pending)
	if err == nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		err = s.pickerBrowserLaunch(ctx, launchURL)
	}
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "could not open the local approval browser"})
		return
	}
	// HTTP callers receive no capability or credential. Only the OS browser does.
	writeJSON(w, http.StatusAccepted, map[string]string{"state": "browser_opened"})
}

func (s *Server) handlePickerSession(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	state := s.pickerDecisionSession
	if state == nil || r.Header.Get("Origin") != requestOrigin(r) || r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "trusted picker browser launch required"})
		return
	}
	var input struct {
		Bootstrap string `json:"bootstrap"`
	}
	if !decodePickerWorker(w, r, &input) {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.bootstrapDigest == ([sha256.Size]byte{}) || !time.Now().Before(state.bootstrapExpiry) ||
		state.bootstrapOrigin != requestOrigin(r) || !pickerTokenMatches(input.Bootstrap, state.bootstrapDigest) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "picker browser capability is unavailable or expired"})
		return
	}
	session, credential, err := newPickerDecisionSession()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "picker session unavailable"})
		return
	}
	state.digest, state.expiresAt = session.digest, session.expiresAt
	state.origin = state.bootstrapOrigin
	if state.pendingApprovals == nil {
		state.pendingApprovals = make(map[string]*pickerWorkerApproval)
	}
	for id, pending := range state.pendingApprovals {
		if !time.Now().Before(pending.ExpiresAt) {
			delete(state.pendingApprovals, id)
		}
	}
	if pending := state.bootstrapPending; pending != nil {
		state.pendingApprovals[pending.ApprovalID] = pending
	}
	state.bootstrapPending = nil
	state.bootstrapDigest = [sha256.Size]byte{}
	state.bootstrapExpiry = time.Time{}
	state.bootstrapOrigin = ""
	writeJSON(w, http.StatusOK, struct {
		Credential string    `json:"credential"`
		ExpiresAt  time.Time `json:"expires_at"`
	}{credential, state.expiresAt})
}

// The authenticated browser retrieves the frozen request here, including after
// a refresh. Nothing needs to return to the requesting host or browser profile.
func (s *Server) handlePickerPendingApproval(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	state := s.pickerDecisionSession
	if state == nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "authenticated local approval UI required"})
		return
	}
	state.mu.Lock()
	if !state.permitsLocked(r) {
		state.mu.Unlock()
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "authenticated local approval UI required"})
		return
	}
	pending := state.pendingApprovals[r.URL.Query().Get("approval_id")]
	state.mu.Unlock()
	if pending == nil || s.pickerApprovals == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "no matching pending approval in this session"})
		return
	}
	approval, err := s.pickerApprovals.Get(r.Context(), pending.ApprovalID)
	if err != nil || approval.State != approvals.Requested || approval.Binding != pending.Scope.binding() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "pending approval is unavailable, expired or already decided"})
		return
	}
	writeJSON(w, http.StatusOK, pending)
}
