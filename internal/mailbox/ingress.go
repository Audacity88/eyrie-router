package mailbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/google/uuid"
)

// Agent is the one supported delivery path: an Eyrie Codex agent that
// atomically refuses a mailbox turn while any of its sessions are busy.
type Agent interface {
	Health(context.Context) (*adapter.HealthStatus, error)
	Status(context.Context) (*adapter.AgentStatus, error)
	StreamMailboxAttempt(context.Context, string, string, string) (<-chan adapter.ChatEvent, error)
	MailboxAttemptStatus(context.Context, string) (string, error)
}

type mailboxRequest struct {
	MessageID  string `json:"message_id"`
	Agent      string `json:"agent"`
	Sender     string `json:"sender"`
	SessionKey string `json:"session_key"`
	Text       string `json:"text"`
}

type mailboxBody struct {
	SessionKey string `json:"session_key"`
	Text       string `json:"text"`
	Hash       string `json:"content_sha256"`
}

func mailboxHash(agent, sender, session, text string) string {
	data, _ := json.Marshal([]string{agent, sender, session, text})
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// MailboxIngress persists before waking. Its worker polls pending recipients,
// so a restart or an idle transition does not need a fresh HTTP request.
type MailboxIngress struct {
	store   *Store
	resolve func(context.Context, string) (Agent, error)
	owner   string
	ctx     context.Context
	cancel  context.CancelFunc
	wake    chan struct{}
	wg      sync.WaitGroup
	mu      sync.Mutex
	active  map[string]bool
	started bool
}

func NewMailboxIngress(store *Store, resolve func(context.Context, string) (Agent, error)) *MailboxIngress {
	ctx, cancel := context.WithCancel(context.Background())
	return &MailboxIngress{store: store, resolve: resolve, owner: uuid.NewString(),
		ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), active: map[string]bool{}}
}

// Start is called only after the authenticated listener has bound.
func (m *MailboxIngress) Start() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.started || m.ctx.Err() != nil {
		return
	}
	m.started = true
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			m.scan()
			select {
			case <-m.ctx.Done():
				return
			case <-ticker.C:
			case <-m.wake:
			}
		}
	}()
}

func (m *MailboxIngress) notify() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *MailboxIngress) Close() {
	m.mu.Lock()
	m.cancel()
	m.mu.Unlock()
	m.wg.Wait()
}

// ReconcileTarget checks at most 16 attempts for one target within five seconds.
// Runtime absence or probe failure is uncertainty, never permission to resend.
func (m *MailboxIngress) ReconcileTarget(ctx context.Context, name string, a Agent) error {
	// WebSocket leases have receiver acknowledgements, not runtime outcomes.
	// This also protects direct reconciliation calls outside the scan worker.
	if IsRealtimeAgent(name) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	candidates, err := m.store.ReconciliationCandidates(ctx, name, 16)
	if err != nil {
		return err
	}
	for _, msg := range candidates {
		outcome := "unknown"
		if a != nil {
			state, err := a.MailboxAttemptStatus(ctx, msg.LeaseToken)
			if err == nil {
				switch state {
				case "live":
					outcome = "delivered"
				case "handled", "failed":
					outcome = state
				}
			}
		}
		if _, err := m.store.RecordDelivery(ctx, msg.ID, msg.LeaseToken, outcome); err != nil && !errors.Is(err, ErrNotLeaseHolder) {
			return err
		}
	}
	return nil
}

func (m *MailboxIngress) scan() {
	agents, err := m.store.PendingAgents(m.ctx)
	if err != nil {
		return
	}
	for _, name := range agents {
		if IsRealtimeAgent(name) {
			continue
		}
		m.mu.Lock()
		if m.active[name] || m.ctx.Err() != nil {
			m.mu.Unlock()
			continue
		}
		m.active[name] = true
		m.wg.Add(1)
		m.mu.Unlock()
		go m.process(name)
	}
}

func (m *MailboxIngress) process(name string) {
	defer m.wg.Done()
	defer func() {
		m.mu.Lock()
		delete(m.active, name)
		m.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	a, err := m.resolve(ctx, name)
	cancel()
	if err != nil {
		a = nil
	}
	if m.ReconcileTarget(m.ctx, name, a) != nil || a == nil {
		return
	}
	ctx, cancel = context.WithTimeout(m.ctx, 5*time.Second)
	h, herr := a.Health(ctx)
	st, serr := a.Status(ctx)
	cancel()
	if herr != nil || h == nil || !h.Alive || serr != nil || st == nil || st.BusyState != "idle" {
		return
	}
	m.deliver(name, a)
}

func (m *MailboxIngress) deliver(name string, a Agent) {
	if IsRealtimeAgent(name) {
		return
	}
	ctx, cancel := context.WithTimeout(m.ctx, 30*time.Minute)
	defer cancel()
	// Resolution can outlive a Stop while reconciliation or health checks run.
	// Read the persisted lifecycle again before claiming any queued work.
	resolveCtx, resolveCancel := context.WithTimeout(ctx, 5*time.Second)
	a, err := m.resolve(resolveCtx, name)
	resolveCancel()
	if err != nil || a == nil {
		return
	}
	msg, err := m.store.ClaimDelivery(ctx, name, m.owner, 31*time.Minute)
	if err != nil {
		return
	}
	// Receipt writes must survive shutdown or a dispatch deadline.
	record := func(outcome string) {
		receiptCtx, receiptCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer receiptCancel()
		_, _ = m.store.RecordDelivery(receiptCtx, msg.ID, msg.LeaseToken, outcome)
	}
	var b mailboxBody
	if json.Unmarshal([]byte(msg.Body), &b) != nil || b.Hash != mailboxHash(msg.Agent, msg.Sender, b.SessionKey, b.Text) {
		record("failed")
		return
	}
	prompt := fmt.Sprintf("[Mailbox message %s; attempt %s from %s; content SHA-256 %s]\n%s", msg.ID, msg.LeaseToken, msg.Sender, b.Hash, b.Text)
	// A lifecycle change during the claim must also refuse dispatch. Since no
	// turn was sent, defer the message and refund the claim's attempt count.
	resolveCtx, resolveCancel = context.WithTimeout(ctx, 5*time.Second)
	a, err = m.resolve(resolveCtx, name)
	resolveCancel()
	if err != nil || a == nil {
		record("deferred")
		return
	}
	ch, err := a.StreamMailboxAttempt(ctx, prompt, b.SessionKey, msg.LeaseToken)
	if errors.Is(err, adapter.ErrMailboxBusy) || errors.Is(err, adapter.ErrMailboxStopped) {
		record("deferred")
		return
	}
	if err != nil {
		if errors.Is(err, adapter.ErrMailboxNotAccepted) {
			record("failed")
		} else {
			record("unknown")
		}
		return
	}
	record("delivered")
	for {
		select {
		case <-ctx.Done():
			record("unknown")
			return
		case event, ok := <-ch:
			if !ok {
				state, err := a.MailboxAttemptStatus(ctx, msg.LeaseToken)
				if err == nil && (state == "handled" || state == "failed") {
					record(state)
				} else {
					record("unknown")
				}
				return
			}
			if event.Type == "done" {
				record("handled")
				return
			}
			// Error notifications can be intermediate; only terminal evidence
			// or a closed stream establishes the attempt's outcome.
		}
	}
}

// Submit persists a text turn for a provisioned runtime agent. The worker
// delivers it when the target is idle; callers get no outcome from Submit.
func (m *MailboxIngress) Submit(ctx context.Context, messageID, agent, sender, sessionKey, text string) error {
	if sessionKey == "" {
		sessionKey = "mailbox"
	}
	hash := mailboxHash(agent, sender, sessionKey, text)
	payload, _ := json.Marshal(mailboxBody{SessionKey: sessionKey, Text: text, Hash: hash})
	_, _, err := m.store.Enqueue(ctx, messageID, agent, sender, string(payload))
	return err
}
