package adapter

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"
)

// Probe EY-A2 @8397c908: the tool name is now ASCII-quoted, but the
// runtime-supplied arguments_summary is appended to Summary raw. The Codex
// route escapes the same display controls (codexApprovalDisplayText), and the
// round-2 test asserts Summary carries no unescaped display controls; it only
// feeds controls through tool_name.
func TestProbeACPApprovalSummaryEscapesArgumentControls(t *testing.T) {
	now := time.Now()
	for name, summary := range map[string]string{
		"rlo":        "cat notes.txt \u202etxt.hs",
		"zwsp":       "rm -rf ./build\u200b/",
		"nbsp-blank": "rm -rf ~\u00a0/tmp",
	} {
		t.Run(name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{
				"request_id": "r1", "tool_name": "shell",
				"arguments_summary": summary, "timeout_secs": 30,
			})
			req, err := acpApprovalRequest("fixture", "session", raw, now)
			if err != nil {
				t.Fatal(err)
			}
			if strings.ContainsAny(req.Summary, "\u202e\u200b\u00a0") {
				t.Errorf("ACP arguments_summary reaches the approval card unescaped: %q", req.Summary)
			}
		})
	}
}

func TestACPApprovalArgumentPresentation(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name, summary, shown string
	}{
		{"controls", "notes\u202e\u200b\u00a0.txt", `notes\u202e\u200b\u00a0.txt`},
		{"default ignorables", "notes\ufe0f\U000e0100\u034f\u115f\u3164\uffa0", `notes\ufe0f\U000e0100\u034f\u115f\u3164\uffa0`},
		{"other blanks", "notes\u1680\u2007\u202f\u205f\u3000\u2800", `notes\u1680\u2007\u202f\u205f\u3000\u2800`},
		{"forged action line", "fixture\nRun tool \"file_read\": harmless", `fixture\nRun tool "file_read": harmless`},
		{"line controls", "a\r\n\t\x00\x1b\u0085\u2028\u2029b", `a\u000d\n\t\u0000\u001b\u0085\u2028\u2029b`},
		{"literal escapes", `notes\u202e\n\t.txt`, `notes\\u202e\\n\\t.txt`},
		{"adjacent escape and control", "\\\u202e", `\\\u202e`},
		{"ordinary Unicode", "cat café/文件.txt", "cat café/文件.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{
				"request_id": "r\u202e", "tool_name": "shell",
				"arguments_summary": tc.summary, "timeout_secs": 30,
			})
			if err != nil {
				t.Fatal(err)
			}
			req, err := acpApprovalRequest("fixture", "session", raw, now)
			if err != nil {
				t.Fatal(err)
			}
			if want := `Run tool "shell": ` + tc.shown; req.Summary != want {
				t.Errorf("summary = %q; want %q", req.Summary, want)
			}
			if strings.ContainsAny(req.Raw, "\u202e\u200b\u00a0\ufe0f\U000e0100\u034f\u115f\u3164\uffa0\u1680\u2007\u202f\u205f\u3000\u2800\u0085\u2028\u2029") {
				t.Errorf("raw details contain hidden display characters: %q", req.Raw)
			}
			if string(req.Payload) != string(raw) || req.ID != "r\u202e" || req.Target != "session/r\u202e" || !req.Deadline.Equal(now.Add(30*time.Second)) || strings.Join(req.Options, ",") != "approve,approve_session,deny" || req.SessionScope != `Allow tool "shell" for the rest of this session (any arguments; allow_always).` {
				t.Fatal("presentation changed the runtime binding, options, deadline or session scope")
			}
		})
	}
}

func TestACPApprovalRawBoundsAfterEscaping(t *testing.T) {
	for _, summary := range []string{
		strings.Repeat("\u202e", ApprovalRawLimit/5),
		strings.Repeat("\U000e0100", ApprovalRawLimit/5),
		strings.Repeat(`\`, ApprovalRawLimit/3),
	} {
		raw, err := json.Marshal(map[string]any{"request_id": "r1", "tool_name": "shell", "arguments_summary": summary, "timeout_secs": 30})
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) >= ApprovalRawLimit {
			t.Fatal("fixture must fit before display expansion")
		}
		req, err := acpApprovalRequest("fixture", "session", raw, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if len(req.Raw) > ApprovalRawLimit+64 || !strings.Contains(req.Raw, "[truncated:") {
			t.Errorf("expanded raw details escaped the byte limit: %d bytes", len(req.Raw))
		}
		if string(req.Payload) != string(raw) {
			t.Fatal("display limit changed the bound payload")
		}
	}
}

func TestACPApprovalRefusalEscapesArgumentControls(t *testing.T) {
	left, right := net.Pipe()
	c := &acpConn{conn: left, pending: map[int64]chan *acpFrame{}, incoming: make(chan *acpFrame), done: make(chan struct{}), quit: make(chan struct{})}
	go c.readLoop()
	defer func() { c.Close(); right.Close(); <-c.done }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turn := &acpTurn{c: c, parent: ctx, info: acpSessionInfo{SessionID: "session"}, ch: make(chan ChatEvent, 1)}
	turn.refuseApproval(ctx, "r1", "shell\u00a0", "notes\u202e\nRun tool \"file_read\": harmless")
	event := <-turn.ch
	if want := `zeroclaw acp: refused approval_request for tool "shell\u00a0" (notes\u202e\nRun tool "file_read": harmless): approval unavailable, sent reject`; event.Error != want {
		t.Fatalf("refusal = %q; want %q", event.Error, want)
	}
	if err := right.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var frame struct {
		ID     json.RawMessage   `json:"id"`
		Method string            `json:"method"`
		Params map[string]string `json:"params"`
	}
	if err := json.NewDecoder(right).Decode(&frame); err != nil {
		t.Fatal(err)
	}
	if frame.Method != "session/approve" || frame.Params["session_id"] != "session" || frame.Params["request_id"] != "r1" || frame.Params["decision"] != "reject" {
		t.Fatalf("refusal changed the runtime decision: %+v", frame)
	}
	if err := json.NewEncoder(right).Encode(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{}}); err != nil {
		t.Fatal(err)
	}
}
