package adapter

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// fakeDaemon is a unix-socket stand-in for the ZeroClaw daemon's JSON-RPC
// surface (initialize, session/new|state|prompt|cancel|approve).
type fakeDaemon struct {
	t    *testing.T
	sock string
	ln   net.Listener

	mu      sync.Mutex
	counts  map[string]int  // session id -> message count
	killed  map[string]bool // session ids that answer SESSION_NOT_FOUND
	running map[string]bool // session/state reports running
	// live: opened by session/new and not killed. session/state answers
	// SESSION_NOT_FOUND for anything else, as the daemon does for an id
	// that is not in its live store (dispatch.rs handle_session_state).
	live       map[string]bool
	stored     map[string]bool // durable ACP rows (session/list-acp lists those not killed)
	newParams  []map[string]any
	methods    []string
	calls      []fakeCall // method + session_id, in order
	approvals  []map[string]any
	cancels    int
	cancelCh   chan struct{}
	promptFail *acpRPCError // session/prompt answers this error

	confirmExecutionTarget bool                 // opt-in fixture protocol, not a live capability claim
	sessionNewResult       func(map[string]any) // mutate fixture evidence before replying

	// created: created_at per stored session, stamped when session/new
	// creates the row (like create_session_with_interaction_surface).
	created  map[string]string
	nCreated int
	prompts  []string // session/prompt texts, in order
	// beforeNew runs (unlocked) when session/new arrives, before it is
	// answered: a reset or kill racing the open.
	beforeNew func(sid string)
	listFail  bool // session/list-acp answers an error
	// beforeList runs (unlocked) when session/list-acp arrives.
	beforeList func()

	// prompt runs a turn; default sends "O","K" then completes.
	prompt func(fc *fakeConn, sid string, id json.RawMessage)
}

type fakeCall struct{ Method, SessionID string }

// callsTo returns the session ids sent with method, in order.
func (d *fakeDaemon) callsTo(method string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var ids []string
	for _, c := range d.calls {
		if c.Method == method {
			ids = append(ids, c.SessionID)
		}
	}
	return ids
}

type fakeConn struct {
	d              *fakeDaemon
	conn           net.Conn
	wmu            sync.Mutex
	nextID         int
	turnGeneration uint64              // protected by wmu; echo the prompt's wire identity
	replies        chan map[string]any // responses to server-initiated requests
}

func newFakeDaemon(t *testing.T) *fakeDaemon {
	t.Helper()
	// Short path: macOS caps unix socket paths at 104 bytes.
	dir, err := os.MkdirTemp("", "zcacp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	d := &fakeDaemon{
		t: t, sock: sock, ln: ln,
		counts: map[string]int{}, killed: map[string]bool{}, running: map[string]bool{},
		live: map[string]bool{}, stored: map[string]bool{}, created: map[string]string{},
		cancelCh: make(chan struct{}, 4),
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			fc := &fakeConn{d: d, conn: c, replies: make(chan map[string]any, 8)}
			go fc.serve()
		}
	}()
	return d
}

func (d *fakeDaemon) sawMethod(m string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, x := range d.methods {
		if x == m {
			return true
		}
	}
	return false
}

func (fc *fakeConn) write(v any) {
	b, _ := json.Marshal(v)
	fc.wmu.Lock()
	defer fc.wmu.Unlock()
	fc.conn.Write(append(b, '\n'))
}

func (fc *fakeConn) result(id json.RawMessage, v any) {
	fc.write(map[string]any{"jsonrpc": "2.0", "id": id, "result": v})
}

func (fc *fakeConn) fail(id json.RawMessage, code int, msg string) {
	fc.write(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}})
}

func (fc *fakeConn) update(params map[string]any) {
	fc.write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": params})
}

func (fc *fakeConn) promptGeneration() uint64 {
	fc.wmu.Lock()
	defer fc.wmu.Unlock()
	return fc.turnGeneration
}

// request sends a server-initiated request and returns its id.
func (fc *fakeConn) request(method string, params any) string {
	fc.wmu.Lock()
	fc.nextID++
	id := "srv-" + itoa(fc.nextID)
	fc.wmu.Unlock()
	fc.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	return id
}

// complete ends a turn the way the daemon does: turn_complete, then {}.
func (fc *fakeConn) complete(sid string, id json.RawMessage, outcome, content string) {
	fc.d.mu.Lock()
	fc.d.counts[sid] += 2
	n := fc.d.counts[sid]
	fc.d.mu.Unlock()
	fc.update(map[string]any{"type": "turn_complete", "session_id": sid, "outcome": outcome,
		"content": content, "client_turn_generation": fc.promptGeneration(), "message_count": n})
	fc.result(id, map[string]any{})
}

func (fc *fakeConn) serve() {
	defer fc.conn.Close()
	r := bufio.NewReader(fc.conn)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return
		}
		var f struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
			Result map[string]any  `json:"result"`
			Error  map[string]any  `json:"error"`
		}
		if json.Unmarshal(line, &f) != nil {
			continue
		}
		if f.Method == "" {
			resp := map[string]any{"id": string(f.ID), "result": f.Result, "error": f.Error}
			fc.replies <- resp
			continue
		}
		d := fc.d
		sid, _ := f.Params["session_id"].(string)
		d.mu.Lock()
		d.methods = append(d.methods, f.Method)
		d.calls = append(d.calls, fakeCall{f.Method, sid})
		d.mu.Unlock()
		switch f.Method {
		case "initialize":
			fc.result(f.ID, map[string]any{"protocol_version": 1, "tui_id": "fake-tui"})
		case "session/new":
			d.mu.Lock()
			hook := d.beforeNew
			d.mu.Unlock()
			if hook != nil {
				hook(sid)
			}
			d.mu.Lock()
			d.newParams = append(d.newParams, f.Params)
			killed := d.killed[sid]
			n := d.counts[sid]
			d.mu.Unlock()
			if killed {
				fc.fail(f.ID, acpErrSessionNotFound, "Session not found")
				continue
			}
			d.mu.Lock()
			d.live[sid] = true
			if !d.stored[sid] {
				d.nCreated++
				d.created[sid] = fmt.Sprintf("2026-10-09T00:00:%02dZ", d.nCreated)
			}
			d.stored[sid] = true
			d.mu.Unlock()
			result := map[string]any{"session_id": sid, "agent_alias": f.Params["agent_alias"],
				"message_count": n, "workspace_dir": "/fake/workspace"}
			if d.confirmExecutionTarget {
				result["workspace_dir"], result["model"] = f.Params["cwd"], f.Params["model"]
			}
			if d.sessionNewResult != nil {
				d.sessionNewResult(result)
			}
			fc.result(f.ID, result)
		case "session/state":
			d.mu.Lock()
			state := ""
			switch {
			case d.running[sid]:
				state = "running"
			case d.live[sid] && !d.killed[sid]:
				state = "idle"
			}
			d.mu.Unlock()
			if state == "" {
				fc.fail(f.ID, acpErrSessionNotFound, "Session not found")
				continue
			}
			fc.result(f.ID, map[string]any{"session_id": sid, "state": state})
		case "session/prompt":
			fc.wmu.Lock()
			generation, _ := f.Params["client_turn_generation"].(float64)
			fc.turnGeneration = uint64(generation)
			fc.wmu.Unlock()
			d.mu.Lock()
			if pt, ok := f.Params["prompt"].(string); ok {
				d.prompts = append(d.prompts, pt)
			}
			pf, script := d.promptFail, d.prompt
			d.mu.Unlock()
			if pf != nil {
				fc.fail(f.ID, pf.Code, pf.Message)
				continue
			}
			if script == nil {
				script = func(fc *fakeConn, sid string, id json.RawMessage) {
					fc.update(map[string]any{"type": "agent_message_chunk", "session_id": sid, "text": "O"})
					fc.update(map[string]any{"type": "agent_message_chunk", "session_id": sid, "text": "K"})
					fc.update(map[string]any{"type": "context_usage", "session_id": sid, "input_tokens": 100, "max_context_tokens": 1000})
					fc.complete(sid, id, "completed", "OK")
				}
			}
			go script(fc, sid, f.ID)
		case "session/cancel":
			d.mu.Lock()
			d.cancels++
			d.mu.Unlock()
			fc.result(f.ID, map[string]any{"session_id": sid, "cancelled": true})
			d.cancelCh <- struct{}{}
		case "session/list-acp":
			d.mu.Lock()
			lh := d.beforeList
			d.mu.Unlock()
			if lh != nil {
				lh()
			}
			d.mu.Lock()
			if d.listFail {
				d.mu.Unlock()
				fc.fail(f.ID, -32603, "acp session list failed")
				continue
			}
			var list []map[string]any
			for id := range d.stored {
				if !d.killed[id] {
					list = append(list, map[string]any{"session_id": id, "session_key": id, "message_count": d.counts[id], "created_at": d.created[id]})
				}
			}
			d.mu.Unlock()
			fc.result(f.ID, map[string]any{"sessions": list})
		case "session/delete":
			// Hard delete, like acp_session_store delete_session: the id
			// can be created again, empty. A tombstone (killed) would be
			// deleted too, which is why Eyrie must not delete killed ids.
			d.mu.Lock()
			delete(d.stored, sid)
			delete(d.live, sid)
			delete(d.counts, sid)
			delete(d.killed, sid)
			delete(d.created, sid)
			d.mu.Unlock()
			fc.result(f.ID, map[string]any{"session_id": sid, "deleted": true})
		case "session/approve":
			d.mu.Lock()
			d.approvals = append(d.approvals, f.Params)
			d.mu.Unlock()
			fc.result(f.ID, map[string]any{"session_id": sid, "request_id": f.Params["request_id"], "acknowledged": true})
		default:
			fc.fail(f.ID, acpErrMethodNotFound, "unknown method")
		}
	}
}

// acpTestAdapter returns a local adapter whose socket is the fake daemon's,
// with HOME pointed at a temp dir so Eyrie's enriched store stays out of ~.
func acpTestAdapter(t *testing.T, d *fakeDaemon) *ZeroClawAdapter {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := filepath.Join(home, "config.toml")
	if err := os.WriteFile(cfg, []byte("[acp]\ndefault_agent = \"fable\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if d != nil {
		t.Setenv(envZCSocket, d.sock)
	}
	t.Setenv(envZCTransport, "")
	t.Setenv("EYRIE_ZEROCLAW_AGENT", "")
	// Package-level ACP state is keyed by adapter id, and every test uses
	// the same id.
	acpForgetAdapter("zc-test")
	t.Cleanup(func() { acpForgetAdapter("zc-test") })
	return NewZeroClawAdapter("zc-test", "zc-test", "http://127.0.0.1:1", "", cfg)
}

// silentSocket accepts connections and never answers, like a daemon that
// is up but too slow to answer initialize.
func silentSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "zcsil")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		for _, c := range conns {
			c.Close()
		}
		mu.Unlock()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	return sock
}

// collect drains a stream with a deadline.
func collect(t *testing.T, ch <-chan ChatEvent) []ChatEvent {
	t.Helper()
	var evs []ChatEvent
	timeout := time.After(10 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return evs
			}
			evs = append(evs, ev)
		case <-timeout:
			t.Fatalf("stream did not close; events so far: %+v", evs)
		}
	}
}
