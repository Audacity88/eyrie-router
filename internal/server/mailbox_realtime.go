package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Audacity88/eyrie-router/internal/mailbox"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

func (s *Server) registerRealtimeMailboxRoutes() {
	s.mux.HandleFunc("GET /api/mailbox/agents/{agent}/events", s.handleMailboxEvents)
	s.mux.HandleFunc("POST /api/mailbox/agents/{agent}/messages", s.handleMailboxSend)
}

// MailboxStore shares the dashboard's store with the optional bridge ingress.
func (s *Server) MailboxStore() *mailbox.Store { return s.mailboxStore }

func (s *Server) mailboxIdentity(w http.ResponseWriter, r *http.Request) (string, bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		http.Error(w, "loopback required", http.StatusForbidden)
		return "", false
	}
	if s.mailboxStore == nil {
		http.Error(w, "mailbox unavailable", http.StatusServiceUnavailable)
		return "", false
	}
	agent := r.PathValue("agent")
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || !s.mailboxStore.AuthenticateAgent(r.Context(), agent, key) {
		http.Error(w, "agent credential required", http.StatusUnauthorized)
		return "", false
	}
	return agent, true
}

func (s *Server) handleMailboxSend(w http.ResponseWriter, r *http.Request) {
	sender, ok := s.mailboxIdentity(w, r)
	if !ok {
		return
	}
	var request mailbox.SendRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, mailbox.MaxFrameBytes))
	dec.DisallowUnknownFields()
	if dec.Decode(&request) != nil || dec.Decode(&struct{}{}) != io.EOF || !mailbox.ValidMessageID(request.ID) ||
		strings.TrimSpace(request.Text) == "" || !utf8.ValidString(request.Text) {
		http.Error(w, "invalid message", http.StatusBadRequest)
		return
	}
	if len(request.Text) > mailbox.MaxTextBytes {
		http.Error(w, "message too large", http.StatusRequestEntityTooLarge)
		return
	}
	present, err := s.mailboxStore.ConnectedAgent(r.Context(), request.To)
	if err != nil {
		http.Error(w, "mailbox unavailable", http.StatusServiceUnavailable)
		return
	}
	if !present {
		http.Error(w, "unknown recipient", http.StatusNotFound)
		return
	}
	_, duplicate, err := s.mailboxStore.Enqueue(r.Context(), request.ID, request.To, sender, request.Text)
	if errors.Is(err, mailbox.ErrConflict) {
		http.Error(w, "message ID conflict", http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, "mailbox unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"id": request.ID, "duplicate": duplicate})
}

func (s *Server) handleMailboxEvents(w http.ResponseWriter, r *http.Request) {
	agent, ok := s.mailboxIdentity(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	// Reservation and shutdown eligibility share one lock. A shutdown cannot
	// miss a stream that registered after its final eligibility check.
	s.mailboxMu.Lock()
	if s.mailboxClosing || s.mailboxConnections[agent] != nil {
		s.mailboxMu.Unlock()
		cancel()
		http.Error(w, "agent already connected or server stopping", http.StatusConflict)
		return
	}
	if s.mailboxConnections == nil {
		s.mailboxConnections = make(map[string]context.CancelFunc)
	}
	s.mailboxConnections[agent] = cancel
	s.mailboxWG.Add(1)
	s.mailboxMu.Unlock()
	defer func() {
		cancel()
		s.mailboxMu.Lock()
		delete(s.mailboxConnections, agent)
		s.mailboxMu.Unlock()
		s.mailboxWG.Done()
	}()
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(1024)
	acks := make(chan mailbox.Frame, 1)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		defer cancel()
		for {
			var ack mailbox.Frame
			if wsjson.Read(ctx, conn, &ack) != nil {
				return
			}
			if ack.Type != "ack" {
				return
			}
			select {
			case acks <- ack:
			case <-ctx.Done():
				return
			}
		}
	}()
	defer func() { cancel(); _ = conn.CloseNow(); <-readDone }()
	wake, unsubscribe := s.mailboxStore.Subscribe(agent)
	defer unsubscribe()
	if writeMailboxFrame(ctx, conn, mailbox.Frame{Type: "connected", Agent: agent}) != nil {
		return
	}
	for {
		if ctx.Err() != nil {
			return
		}
		msg, err := s.mailboxStore.Claim(ctx, agent, "realtime", time.Minute)
		if errors.Is(err, mailbox.ErrNotFound) {
			at, err := s.mailboxStore.NextReadyAt(ctx, agent)
			if err != nil {
				return
			}
			var recovery <-chan time.Time
			var timer *time.Timer
			if !at.IsZero() {
				timer = time.NewTimer(time.Until(at))
				recovery = timer.C
			}
			select {
			case <-ctx.Done():
				if timer != nil {
					timer.Stop()
				}
				return
			case <-wake:
			case <-recovery:
			}
			if timer != nil {
				timer.Stop()
			}
			continue
		}
		if err != nil {
			return
		}
		if !s.deliverMailboxFrame(ctx, conn, acks, msg) {
			return
		}
	}
}

func writeMailboxFrame(ctx context.Context, conn *websocket.Conn, frame mailbox.Frame) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return wsjson.Write(ctx, conn, frame)
}

func (s *Server) deliverMailboxFrame(ctx context.Context, conn *websocket.Conn, acks <-chan mailbox.Frame, msg mailbox.Message) bool {
	// A failed write or invalid/missing acknowledgement leaves the message
	// unread. Cleanup runs before the connection slot is freed.
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.mailboxStore.Defer(cleanup, msg.ID, msg.LeaseToken)
	}()
	if writeMailboxFrame(ctx, conn, mailbox.Frame{Type: "message", ID: msg.ID, Sender: msg.Sender, Text: msg.Body, Receipt: msg.LeaseToken}) != nil {
		return false
	}
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return false
	case ack := <-acks:
		if ack.ID != msg.ID || ack.Receipt != msg.LeaseToken {
			return false
		}
		if _, err := s.mailboxStore.Ack(ctx, msg.ID, msg.LeaseToken); err != nil {
			return false
		}
		return writeMailboxFrame(ctx, conn, mailbox.Frame{Type: "delivered", ID: msg.ID}) == nil
	}
}

func (s *Server) stopMailboxStreams(ctx context.Context) error {
	s.mailboxMu.Lock()
	s.mailboxClosing = true
	for _, cancel := range s.mailboxConnections {
		cancel()
	}
	s.mailboxMu.Unlock()
	done := make(chan struct{})
	go func() { s.mailboxWG.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
