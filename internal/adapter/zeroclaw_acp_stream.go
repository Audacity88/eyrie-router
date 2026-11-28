package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	acpSessionNewTimeout = 60 * time.Second
	acpTurnTimeout       = 30 * time.Minute
	acpCallTimeout       = 5 * time.Second
	// acpFinishGrace: the daemon sends turn_complete and then the
	// session/prompt response; wait this long for whichever is missing.
	acpFinishGrace = 5 * time.Second
	// acpMaxGenerations bounds the killed-session fallback in acpSessionID.
	acpMaxGenerations = 8
)

// acpInflight maps adapter id + session key to the running ACP turn, so
// Interrupt can cancel it on the connection that owns the session.
var acpInflight sync.Map // string -> *acpInflightEntry

type acpInflightEntry struct{ cancel context.CancelFunc }

// acpSessionInfo is what session/new and turn_complete report. Tests and the
// live check observe it through acpObserver.
type acpSessionInfo struct {
	SessionID        string
	Generation       int
	MessageCountNew  int // history entries when opened (-1 if not reported)
	MessageCountDone int // daemon's count after the turn (-1 if not reported)
	WorkspaceDir     string
	CancelConfirmed  *bool
}

var acpObserver func(acpSessionInfo)

// interruptACP cancels an in-flight ACP turn for sessionKey. It reports
// false when no ACP turn is running, so the caller can fall back to the
// gateway abort used by ws sessions.
func (z *ZeroClawAdapter) interruptACP(sessionKey string) bool {
	if sessionKey == "" {
		return false // the ACP path refuses empty keys, so no turn has one
	}
	v, ok := acpInflight.Load(z.id + "\x00" + sessionKey)
	if !ok {
		return false
	}
	v.(*acpInflightEntry).cancel()
	return true
}

// streamMessageACP runs one turn over an initialized daemon connection.
// It owns c and closes it when the turn ends.
//
// full, when not empty, is sent instead of message if the session the turn
// opens turns out to be fresh (see acpRecordOpen and StreamMessageContext).
func (z *ZeroClawAdapter) streamMessageACP(ctx context.Context, c *acpConn, message, full, sessionKey string) (<-chan ChatEvent, error) {
	alias := z.agentAlias()
	if alias == "" {
		c.Close()
		return nil, fmt.Errorf("%w: zeroclaw acp: no agent alias (set EYRIE_ZEROCLAW_AGENT or [acp].default_agent in %s)", ErrChatNotDispatched, z.configPath)
	}
	// Review N12: no shared fallback session. An empty key used to map to
	// "default", so every caller without a key landed in one ZeroCode
	// session. (streamBriefing passes "" only when CreateSession fails,
	// and ZeroClawAdapter.CreateSession never fails.)
	if sessionKey == "" {
		c.Close()
		return nil, fmt.Errorf("%w: zeroclaw acp: a session key is required (an empty key would share one ZeroCode session across every caller without a key)", ErrChatNotDispatched)
	}
	key := sessionKey
	turnCtx, turnCancel := chatTurnContext(ctx, acpTurnTimeout)
	entry := &acpInflightEntry{cancel: turnCancel}
	regKey := z.id + "\x00" + key
	// Reserve the (agent, session) slot before anything else. Storing
	// unconditionally let an overlapping send replace the running turn's
	// entry; when that send then failed as busy, its cleanup removed the
	// entry and the running turn could no longer be interrupted. An
	// overlapping send is refused here instead, without touching the
	// daemon or the running turn.
	if _, taken := acpInflight.LoadOrStore(regKey, entry); taken {
		turnCancel()
		c.Close()
		return nil, fmt.Errorf("%w: zeroclaw acp: session busy: Eyrie already has a turn running for %q; message not sent and not queued", ErrChatNotDispatched, key)
	}

	ch := make(chan ChatEvent, 64)
	t := &acpTurn{z: z, c: c, ch: ch, parent: ctx, alias: alias, key: key, sessionKey: sessionKey, message: message, full: full}
	go func() {
		defer close(ch)
		defer c.Close()
		defer turnCancel()
		defer acpInflight.CompareAndDelete(regKey, entry)
		t.run(turnCtx)
	}()
	return ch, nil
}

type acpTurn struct {
	execution  *zeroClawACPHandle
	z          *ZeroClawAdapter
	c          *acpConn
	ch         chan ChatEvent
	parent     context.Context
	alias      string
	key        string // session key used for the id (never empty)
	sessionKey string // as given, for Eyrie's enriched store (same as key)
	message    string
	full       string // sent instead of message when the opened session is fresh
	fresh      bool   // set by openSession
	promptSent bool   // successful write; later failures may have run the prompt

	info      acpSessionInfo
	rotated   bool // moved to a new generation (see acpRecordOpen)
	text      strings.Builder
	toolCalls []ChatPart

	dispatchReported bool
}

// emit delivers an event unless the caller has gone away.
func (t *acpTurn) emit(ev ChatEvent) bool {
	if ev.NotDelivered {
		select {
		case t.ch <- ev:
			return true
		default:
		}
	}
	select {
	case t.ch <- ev:
		return true
	case <-t.parent.Done():
		return false
	case <-t.c.quit:
		// Preserve a terminal notice if there is room, but never let a
		// stalled consumer retain the turn's slot after socket teardown.
		select {
		case t.ch <- ev:
			return true
		default:
			return false
		}
	}
}

func (t *acpTurn) fail(format string, args ...any) {
	if t.execution != nil {
		t.execution.complete(nil)
		return
	}
	t.emit(ChatEvent{Type: "error", Error: "zeroclaw acp: " + fmt.Sprintf(format, args...), NotDelivered: !t.promptSent && !t.dispatchReported, NotDispatched: !t.promptSent && !t.dispatchReported})
}

// Before prompt admission, only a possible session-rotation notice was emitted.
// Keep this buffered receipt even when the caller has cancelled the turn.
func (t *acpTurn) failBeforeDispatch(format string, args ...any) {
	t.ch <- ChatEvent{Type: "error", Error: "zeroclaw acp: " + fmt.Sprintf(format, args...), NotDispatched: true, NotDelivered: true}
}

func (t *acpTurn) reportDispatch() {
	// Execution uses H-01 receipts and must not persist the private brief or
	// publish on a chat channel, even when its context requests chat receipts.
	if t.execution != nil || t.dispatchReported {
		return
	}
	t.dispatchReported = true
	reportChatDispatch(t.parent, t.ch)
	t.z.saveEnrichedMessage(t.sessionKey, &ChatMessage{Timestamp: time.Now(), Role: "user", Content: t.message})
}

// failUsage is fail for a turn that ran: the daemon's usage, when
// reported, rides on the error event.
func (t *acpTurn) failUsage(u *acpTurnUsage, format string, args ...any) {
	ev := ChatEvent{Type: "error", Error: "zeroclaw acp: " + fmt.Sprintf(format, args...)}
	u.apply(&ev)
	t.emit(ev)
}

func (t *acpTurn) observe() {
	if acpObserver != nil {
		acpObserver(t.info)
	}
}

func (t *acpTurn) run(ctx context.Context) {
	t.info.MessageCountDone = -1
	if err := t.openSession(ctx); err != nil {
		t.failBeforeDispatch("%v", err)
		return
	}
	if t.rotated {
		// "info", not "error": SendMessage and the agent chat panel treat
		// any error event as the end of the turn.
		t.emit(ChatEvent{Type: "info", Content: fmt.Sprintf(
			"zeroclaw acp: opened a new ZeroCode session for %q (generation %d, %s); the earlier id was killed (in ZeroCode, or by the daemon), so this session does not have the earlier conversation",
			t.key, t.info.Generation, strconv.QuoteToASCII(t.info.SessionID))})
	}

	// The context choice is made here, on the session this turn actually
	// opened, not before the send (Codex #595: a reset between a check
	// and the open would otherwise get the delta).
	if t.fresh && t.full != "" {
		slog.Info("zeroclaw acp: session is fresh, sending full project context",
			"agent", t.z.id, "session_key", t.key, "session_id", t.info.SessionID)
		t.message = t.full
	}
	if err := ctx.Err(); err != nil {
		t.failBeforeDispatch("not sent: %v", err)
		return
	}
	_, respCh, err := t.c.send("session/prompt", map[string]any{
		"session_id":             t.info.SessionID,
		"prompt":                 t.message,
		"client_turn_generation": 1,
	})
	if err != nil {
		t.promptSent = errors.Is(err, ErrChatDeliveryUnknown)
		t.fail("session/prompt: %v", err)
		return
	}
	t.promptSent = true
	t.loop(ctx, respCh)
}

// openSession attaches to (or creates) the deterministic session for this
// project and agent. A killed id is skipped for the next generation.
//
// Busy check first (review S5). session/new on a live session is a
// takeover: resume_existing (session.rs:336-369) makes this connection the
// owner, so the client that was driving it (ZeroCode) can no longer
// session/cancel its own turn, and finish_existing_session_resume
// (dispatch.rs:1542-1580) rebinds the session's approval back-channel to
// this connection. So each candidate id gets session/state before
// session/new, and a running session is never attached to. session/state
// needs no ownership (dispatch.rs handle_session_state reads the live
// store; no owner check). SESSION_NOT_FOUND there means "not live" (never
// created, killed, or not rehydrated since a daemon restart), which
// session/new sorts out.
//
// What remains: the approval rebind happens on every Eyrie turn, idle
// session or not. After an Eyrie turn, approval prompts for ZeroCode's
// turns in that session go to Eyrie's closed connection and resolve as
// deny (approval_channel.rs:194-213, Unreachable) until ZeroCode attaches
// again with its own session/new. And a turn ZeroCode starts between
// session/state and session/prompt still races: the prompt queues up to
// 30 s and comes back SESSION_BUSY, which promptError reports as busy.
func (t *acpTurn) openSession(ctx context.Context) error {
	for gen := 0; gen < acpMaxGenerations; gen++ {
		sid := acpSessionID(t.key, t.alias, gen)
		if t.execution != nil && t.execution.req.ResumeSession != "" && sid != t.execution.req.ResumeSession {
			continue
		}
		running, err := t.sessionRunning(ctx, sid)
		if err != nil {
			return fmt.Errorf("session/state %s: %w", sid, err)
		}
		if running {
			return fmt.Errorf("session busy: ZeroCode session %s already has a turn running (another client, e.g. ZeroCode); not attached, message not sent and not queued", sid)
		}
		nctx, cancel := context.WithTimeout(ctx, acpSessionNewTimeout)
		params := map[string]any{
			"agent_alias":         t.alias,
			"session_id":          sid,
			"chat_mode":           "acp",
			"interaction_surface": "zerocode_code",
			"exclude_memory":      acpExcludeMemory(),
			"keep_siblings":       true,
			// Chat uses the persisted cwd or agent workspace. Contract
			// execution below requires an explicitly confirmed target.
		}
		if t.execution != nil {
			params["cwd"] = t.execution.req.Workspace
			params["model"] = t.execution.req.Model
		}
		res, err := t.c.call(nctx, "session/new", params)
		cancel()
		if acpErrCode(err) == acpErrSessionNotFound {
			if t.execution != nil && t.execution.req.ResumeSession != "" {
				return fmt.Errorf("zeroclaw acp: requested native session cannot be resumed; prompt not sent")
			}
			slog.Warn("zeroclaw acp: session id refused (killed in ZeroCode?), trying next generation",
				"agent", t.z.id, "session_key", t.key, "session_id", sid, "generation", gen)
			continue
		}
		if err != nil {
			return fmt.Errorf("session/new %s: %w", sid, err)
		}
		var r struct {
			SessionID    string `json:"session_id"`
			MessageCount *int   `json:"message_count"`
			WorkspaceDir string `json:"workspace_dir"`
			Model        string `json:"model"`
		}
		if err := json.Unmarshal(res, &r); err != nil || r.SessionID == "" {
			if t.execution != nil {
				return fmt.Errorf("zeroclaw acp: invalid session/new result; prompt not sent")
			}
			return fmt.Errorf("session/new %s: unexpected result %s", sid, strconv.QuoteToASCII(string(res)))
		}
		if t.execution != nil && (r.SessionID != sid || r.WorkspaceDir != t.execution.req.Workspace ||
			r.Model != t.execution.req.Model || (t.execution.req.ResumeSession == "" && (r.MessageCount == nil || *r.MessageCount != 0))) {
			return fmt.Errorf("zeroclaw acp: session/new did not confirm the requested target; prompt not sent")
		}
		messageCount := -1
		if r.MessageCount != nil {
			messageCount = *r.MessageCount
		}
		t.info.SessionID = r.SessionID
		t.info.Generation = gen
		t.info.MessageCountNew = messageCount
		t.info.WorkspaceDir = r.WorkspaceDir
		// Review S7: remember whether this session started empty, for
		// SessionFresh. Moving to a new generation (the earlier id was
		// killed) is announced by run(); a reset reuses the id and is not.
		// created_at tells a session deleted and created again under the
		// same id (even with history from ZeroCode since) from the one
		// Eyrie talked to last (Codex #595).
		createdAt := t.sessionCreatedAt(ctx, r.SessionID)
		if err := ctx.Err(); err != nil {
			// Stop or the deadline hit during the lookup: don't record
			// anything and don't send (Codex #615 item 2).
			return fmt.Errorf("session/new %s: %w", sid, err)
		}
		fresh, rotated := acpRecordOpen(t.z.id, t.key, gen, messageCount, createdAt)
		t.fresh = fresh
		t.rotated = rotated
		slog.Info("zeroclaw acp session opened", "agent", t.z.id, "session_key", t.key,
			"session_id", r.SessionID, "generation", gen, "message_count", messageCount,
			"fresh", fresh, "workspace", r.WorkspaceDir)
		return nil
	}
	return fmt.Errorf("session/new: all %d session ids for %q/%s were refused", acpMaxGenerations, t.key, t.alias)
}

// sessionCreatedAt returns sid's created_at from session/list-acp, or ""
// when the list fails or does not show it (then acpRecordOpen treats a
// reopened session as fresh: a repeat costs tokens, a gap loses context).
func (t *acpTurn) sessionCreatedAt(ctx context.Context, sid string) string {
	lctx, cancel := context.WithTimeout(ctx, acpCallTimeout)
	defer cancel()
	res, err := t.c.call(lctx, "session/list-acp", map[string]any{})
	if err != nil {
		slog.Warn("zeroclaw acp: session/list-acp failed; treating a reopened session as fresh",
			"agent", t.z.id, "session_key", t.key, "error", err)
		return ""
	}
	var list struct {
		Sessions []struct {
			SessionID string `json:"session_id"`
			CreatedAt string `json:"created_at"`
		} `json:"sessions"`
	}
	if json.Unmarshal(res, &list) != nil {
		return ""
	}
	for _, s := range list.Sessions {
		if s.SessionID == sid {
			return s.CreatedAt
		}
	}
	return ""
}

// sessionRunning asks the daemon whether a turn is in flight in sid
// ("running" covers in-flight and queued turns). A session that is not
// live answers SESSION_NOT_FOUND, which is "not running". Other errors are
// returned: on a daemon with session persistence disabled, a non-live id
// answers INTERNAL_ERROR ("Session persistence is disabled",
// dispatch.rs handle_session_state) and the turn fails rather than guess.
func (t *acpTurn) sessionRunning(ctx context.Context, sid string) (bool, error) {
	sctx, cancel := context.WithTimeout(ctx, acpCallTimeout)
	defer cancel()
	res, err := t.c.call(sctx, "session/state", map[string]any{"session_id": sid})
	if acpErrCode(err) == acpErrSessionNotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var r struct {
		State string `json:"state"`
	}
	err = json.Unmarshal(res, &r)
	if t.execution != nil && (err != nil || (r.State != "idle" && r.State != "running")) {
		return false, fmt.Errorf("daemon did not confirm session state; not attached")
	}
	return r.State == "running", nil
}

// resetACPSession deletes the ACP session currently behind sessionKey, so
// the next turn opens the same id empty (review S8). It does nothing when
// the ws transport is in use.
//
// session/delete, not session/kill (the review suggested kill): a kill
// tombstones the id for good (mark_session_killed_atomic), so each reset
// would use up one of the acpMaxGenerations ids for the key. ResetSession
// runs on every project reset and, for "eyrie-captain-briefing" (one key
// per agent across all projects), on every captain assignment too; after a
// few of those the key would have no ids left. session/delete hard-deletes
// the ACP row (acp_session_store delete_session), so the id can be created
// again, empty, and SessionFresh reports it through message_count 0. It
// also matches the ws half, which DELETEs the gateway session. Neither
// session/delete nor session/list-acp checks ownership (dispatch.rs
// handle_session_delete, handle_session_list_acp).
//
// The current generation is the lowest one that is not killed, so it is
// found with session/list-acp, which lists only ACP sessions that are not
// killed (list_sessions: WHERE killed_at IS NULL). Lower generations that
// were killed in ZeroCode keep their tombstones.
func (z *ZeroClawAdapter) resetACPSession(ctx context.Context, sessionKey string) error {
	choice, err := z.selectTransport(ctx)
	if err != nil {
		return fmt.Errorf("zeroclaw acp reset: %w", err)
	}
	if choice.Transport != zcTransportACP {
		return nil
	}
	c := choice.conn
	defer c.Close()
	alias := z.agentAlias()
	if alias == "" {
		return fmt.Errorf("zeroclaw acp reset: no agent alias (set EYRIE_ZEROCLAW_AGENT or [acp].default_agent in %s)", z.configPath)
	}

	lctx, cancel := context.WithTimeout(ctx, acpCallTimeout)
	res, err := c.call(lctx, "session/list-acp", map[string]any{})
	cancel()
	if err != nil {
		return fmt.Errorf("zeroclaw acp reset: session/list-acp: %w", err)
	}
	var list struct {
		Sessions []struct {
			SessionID string `json:"session_id"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(res, &list); err != nil {
		return fmt.Errorf("zeroclaw acp reset: session/list-acp: unexpected result %s", strconv.QuoteToASCII(string(res)))
	}
	present := make(map[string]bool, len(list.Sessions))
	for _, s := range list.Sessions {
		present[s.SessionID] = true
	}

	for gen := 0; gen < acpMaxGenerations; gen++ {
		sid := acpSessionID(sessionKey, alias, gen)
		if !present[sid] {
			continue // killed, or never created
		}
		dctx, cancel := context.WithTimeout(ctx, acpCallTimeout)
		_, err := c.call(dctx, "session/delete", map[string]any{"session_id": sid})
		cancel()
		// SESSION_NOT_FOUND ("Session was replaced") means it is gone.
		if err != nil && acpErrCode(err) != acpErrSessionNotFound {
			return fmt.Errorf("zeroclaw acp reset: session/delete %s: %w", sid, err)
		}
		slog.Info("zeroclaw acp session reset", "agent", z.id, "session_key", sessionKey,
			"session_id", sid, "generation", gen, "delete_error", err)
		return nil
	}
	slog.Debug("zeroclaw acp reset: no ACP session for key", "agent", z.id, "session_key", sessionKey)
	return nil
}
