package adapter

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

// ZeroClawACPExecution maps the reviewed daemon transport onto H-01. It is
// deliberately not registered with a live route. The caller supplies a pinned
// target; session/new must confirm its exact model and workspace before any
// prompt is sent. Daemons that cannot confirm those fields are unsupported.
// Runtime deadlines belong to harness.Run (EY-A3), not the chat adapter cap.
type ZeroClawACPExecution struct {
	agent                               *ZeroClawAdapter
	alias, model, workspace, sessionKey string
	dial                                func(context.Context) (*acpConn, error)
}

func NewZeroClawACPExecution(agent *ZeroClawAdapter, socket, alias, model, workspace, sessionKey string) (*ZeroClawACPExecution, error) {
	if agent == nil || agent.id == "" || !filepath.IsAbs(socket) || !filepath.IsAbs(workspace) ||
		strings.TrimSpace(alias) == "" || strings.TrimSpace(model) == "" || sessionKey == "" {
		return nil, fmt.Errorf("%w: ACP needs an explicit local target", harness.ErrUnsupported)
	}
	return &ZeroClawACPExecution{agent: agent, alias: alias, model: model, workspace: workspace, sessionKey: sessionKey,
		dial: func(ctx context.Context) (*acpConn, error) { return dialACP(ctx, socket, acpProbeTimeout) }}, nil
}

func (a *ZeroClawACPExecution) Name() string { return "zeroclaw-acp" }
func (a *ZeroClawACPExecution) Capabilities(context.Context) (harness.Capabilities, error) {
	// Older daemons omit usage. Optional reported totals are retained, but
	// required usage is refused before dispatch rather than filled with zero.
	// Native approval requests omit turn identity and options. Keep interactive
	// execution unsupported until the daemon can supply both safely.
	return harness.Capabilities{Launch: true, Resume: true, Cancel: true, Models: []string{a.model}}, nil
}

func (a *ZeroClawACPExecution) Start(ctx context.Context, req harness.Request) (harness.Handle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	caps, _ := a.Capabilities(ctx)
	if err := harness.Check(a.Name(), caps, req); err != nil {
		return nil, err
	}
	if req.Workspace != a.workspace || req.Prompt == "" || len(req.Prompt) > 64<<10 {
		return nil, fmt.Errorf("%w: ACP workspace or brief does not match the target", harness.ErrUnsupported)
	}
	// This field is an opaque correlation value, not a turn counter. Other
	// clients restart their counters at 1, even on a resumed native session.
	// Generate it per dispatch, including retries with the same AttemptID.
	// Keep all 53 bits exactly representable by JSON consumers in JavaScript.
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, fmt.Errorf("zeroclaw acp: cannot allocate turn identity: %w", err)
	}
	turnGeneration := binary.LittleEndian.Uint64(nonce[:])&((1<<52)-1) | (1 << 52)
	key := a.sessionKey
	if req.ResumeSession == "" {
		key = "eyrie-execution:" + req.AttemptID
	}
	// Same atomic reservation and identity-checked cleanup as the reviewed
	// overlap/Interrupt implementation at 7556954f96a1.
	turnCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	entry := &acpInflightEntry{cancel: cancel}
	regKey := a.agent.id + "\x00" + key
	if _, taken := acpInflight.LoadOrStore(regKey, entry); taken {
		cancel()
		return nil, fmt.Errorf("zeroclaw acp: session busy; message not sent")
	}
	cleanup := func() { cancel(); acpInflight.CompareAndDelete(regKey, entry) }
	startupCtx, stopStartup := context.WithCancel(ctx)
	defer stopStartup()
	stopOnInterrupt := context.AfterFunc(turnCtx, stopStartup)
	defer stopOnInterrupt()
	c, err := a.dial(startupCtx) // ACP only, never selectTransport or websocket fallback.
	if err != nil {
		cleanup()
		return nil, err
	}
	h := &zeroClawACPHandle{events: make(chan harness.Event, 64), done: make(chan struct{}), cancel: cancel,
		pending: map[string]harness.NativePrompt{}, req: req, turnGeneration: turnGeneration}
	t := &acpTurn{z: a.agent, c: c, parent: turnCtx, alias: a.alias, key: key, sessionKey: key,
		message: req.Prompt, full: req.Prompt, execution: h}
	h.turn = t
	if err := t.openSession(startupCtx); err != nil {
		c.Close()
		cleanup()
		return nil, err
	}
	// H-01 cancels Start's context as soon as it returns. Only startup is
	// tied to it; thereafter Run's Cancel owns the turn's lifetime.
	if err := startupCtx.Err(); err != nil {
		c.Close()
		cleanup()
		return nil, err
	}
	_, responses, err := c.sendContext(startupCtx, "session/prompt", map[string]any{
		"session_id": t.info.SessionID, "prompt": req.Prompt, "client_turn_generation": h.turnGeneration,
	})
	if err != nil {
		c.Close()
		cleanup()
		return nil, fmt.Errorf("%w: ACP prompt write not confirmed", harness.ErrStartAmbiguous)
	}
	go func() {
		defer close(h.done)
		defer close(h.events)
		defer cleanup()
		defer c.Close()
		t.loop(turnCtx, responses)
	}()
	return h, nil
}

type zeroClawACPHandle struct {
	turn           *acpTurn
	req            harness.Request
	turnGeneration uint64
	cancel         context.CancelFunc
	events         chan harness.Event
	done           chan struct{}
	mu             sync.Mutex
	pending        map[string]harness.NativePrompt
	result         harness.Result
	rejectedUpdate bool
}

func (h *zeroClawACPHandle) NativeSession() string        { return h.turn.info.SessionID }
func (h *zeroClawACPHandle) Events() <-chan harness.Event { return h.events }
func (h *zeroClawACPHandle) Cancel(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.cancel()
	return nil // A request, never confirmation. Wait needs turn_complete.
}
func (h *zeroClawACPHandle) Wait(ctx context.Context) (harness.Result, error) {
	select {
	case <-ctx.Done():
		return harness.Result{}, ctx.Err()
	case <-h.done:
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.result, nil
}
func (h *zeroClawACPHandle) Respond(ctx context.Context, promptID, optionID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if h.turn.parent.Err() != nil {
		return context.Canceled
	}
	select {
	case <-h.done:
		return harness.ErrOptionNotOffered
	default:
	}
	h.mu.Lock()
	p, ok := h.pending[promptID]
	if !ok || !p.Offers(optionID) {
		h.mu.Unlock()
		return harness.ErrOptionNotOffered
	}
	h.pending[promptID] = harness.NativePrompt{} // retain the ID to fence replays
	h.mu.Unlock()
	_, err := h.turn.c.call(ctx, "session/approve", map[string]any{
		"session_id": h.NativeSession(), "request_id": promptID, "decision": optionID,
	})
	return err
}

func (h *zeroClawACPHandle) publish(ev harness.Event) {
	// Progress can coalesce, but an approval must not silently disappear.
	select {
	case h.events <- ev:
	default:
		if ev.Kind == harness.EventApproval {
			h.rejectUpdate()
		}
	}
}

// Rejecting an update requests cancellation without claiming it was confirmed.
// A later successful terminal frame cannot erase the rejected approval/update.
func (h *zeroClawACPHandle) rejectUpdate() {
	h.mu.Lock()
	h.rejectedUpdate = true
	h.mu.Unlock()
	h.cancel()
}

func (h *zeroClawACPHandle) update(raw json.RawMessage) *acpTurnComplete {
	var envelope struct {
		Session string `json:"session_id"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Session == "" {
		h.rejectUpdate()
		return nil
	}
	// Scope the update before validating fields belonging to another turn.
	if envelope.Session != h.NativeSession() {
		return nil
	}
	var scope struct {
		Generation json.RawMessage `json:"client_turn_generation"`
	}
	if json.Unmarshal(raw, &scope) != nil {
		h.rejectUpdate()
		return nil
	}
	// Terminal/progress evidence needs this attempt's generation echo. Native
	// approvals omit it, so they cannot safely offer a decision. Refuse them
	// rather than silently allowing a later tagged completion to report success.
	if len(scope.Generation) == 0 {
		var u struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &u) == nil && u.Type == "approval_request" {
			h.rejectUpdate()
		}
		return nil
	}
	var generation uint64
	if string(scope.Generation) == "null" || json.Unmarshal(scope.Generation, &generation) != nil {
		h.rejectUpdate()
		return nil
	}
	if generation != h.turnGeneration {
		return nil
	}
	var u struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &u) != nil || u.Type == "" {
		h.rejectUpdate()
		return nil
	}
	switch u.Type {
	case "turn_complete":
		var tc acpTurnComplete
		if json.Unmarshal(raw, &tc) == nil {
			return &tc
		}
		h.rejectUpdate()
	case "approval_request":
		var approval struct {
			RequestID string `json:"request_id"`
			Options   []struct {
				ID string `json:"id"`
			} `json:"options"`
		}
		if json.Unmarshal(raw, &approval) != nil {
			h.rejectUpdate()
			return nil
		}
		// Only options actually carried on the wire are eligible. The older
		// request shape has none; stop rather than invent approve/reject.
		p := harness.NativePrompt{ID: approval.RequestID, Action: "tool"}
		seen := map[string]bool{}
		for _, o := range approval.Options {
			if o.ID == "" || seen[o.ID] {
				h.rejectUpdate()
				return nil
			}
			seen[o.ID] = true
			p.Options = append(p.Options, harness.NativeOption{ID: o.ID, Label: o.ID})
		}
		if p.ID == "" || len(p.Options) == 0 {
			h.rejectUpdate()
			return nil
		}
		h.mu.Lock()
		_, duplicate := h.pending[p.ID]
		if !duplicate {
			h.pending[p.ID] = p
		}
		h.mu.Unlock()
		if duplicate {
			h.rejectUpdate()
			return nil
		}
		h.publish(harness.Event{Kind: harness.EventApproval, Approval: &p})
	case "agent_message_chunk", "tool_call", "tool_result", "plan", "context_usage", "history_trimmed":
		h.publish(harness.Event{Kind: harness.EventProgress, Summary: "ACP progress"})
	}
	return nil
}

func (h *zeroClawACPHandle) complete(tc *acpTurnComplete) {
	r := harness.Result{NativeSession: h.NativeSession(), State: harness.StateUnknown}
	if tc != nil {
		switch tc.Outcome {
		case "completed":
			r.State, r.Success = harness.StateSucceeded, true
		case "failed":
			r.State = harness.StateFailed
		case "cancelled":
			r.State = harness.StateCancelled
		}
		if tc.Model == h.req.Model {
			r.Model = tc.Model
		}
		if tc.Model != "" && tc.Model != h.req.Model && r.State == harness.StateSucceeded {
			r.State, r.Success = harness.StateFailed, false
		}
		if u := tc.Usage; u != nil && u.InputTokens != nil && u.OutputTokens != nil && u.CostUSD != nil &&
			*u.InputTokens >= 0 && *u.OutputTokens >= 0 && *u.CostUSD >= 0 && !math.IsNaN(*u.CostUSD) && !math.IsInf(*u.CostUSD, 0) {
			r.Usage = &harness.Usage{Kind: harness.UsageReported, InputTokens: *u.InputTokens, OutputTokens: *u.OutputTokens, CostUSD: u.CostUSD}
		}
	}
	h.mu.Lock()
	if h.rejectedUpdate && r.State == harness.StateSucceeded {
		r.State, r.Success = harness.StateFailed, false
	}
	if r.State == harness.StateSucceeded {
		acpContextDelivered(h.turn.z.id, h.turn.key, h.turn.info.Generation)
	}
	h.result = r
	h.mu.Unlock()
}

func (h *zeroClawACPHandle) cancelTurn() {
	grace := h.req.Limits.CancelGrace
	if grace <= 0 {
		grace = harness.DefaultCancelGrace
	}
	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	// RPC acknowledgement only says the request was accepted. A terminal
	// turn_complete is needed to establish cancelled/failed/succeeded.
	_, _, _ = h.turn.c.sendContext(ctx, "session/cancel", map[string]any{"session_id": h.NativeSession()})
	for {
		select {
		case f, ok := <-h.turn.c.incoming:
			if !ok {
				h.complete(nil)
				return
			}
			if f.isRequest() {
				h.turn.refuseServerRequest(f)
				continue
			}
			if f.Method == "session/update" {
				if tc := h.update(f.Params); tc != nil {
					h.complete(tc)
					return
				}
			}
		case <-ctx.Done():
			h.complete(nil)
			return
		}
	}
}

var _ harness.Adapter = (*ZeroClawACPExecution)(nil)
var _ harness.Handle = (*zeroClawACPHandle)(nil)
