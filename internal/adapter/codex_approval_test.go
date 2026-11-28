package adapter

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Audacity88/eyrie-router/internal/approvals"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- schema check ---------------------------------------------------------

// The response schemas in testdata are copied unchanged from
// `codex app-server generate-json-schema` (Codex 0.160.0, on the mini at
// ~/.codex-eyrie/schema-exp/). validateSchema covers the subset they use:
// $ref, oneOf, anyOf, allOf, enum, type, properties, required,
// additionalProperties, items.
func loadCodexSchema(t *testing.T, name string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "codex-schema-0.160.0", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func validateSchema(root, s map[string]any, v any) error {
	if ref, ok := s["$ref"].(string); ok {
		name := strings.TrimPrefix(ref, "#/definitions/")
		def, _ := root["definitions"].(map[string]any)[name].(map[string]any)
		if def == nil {
			return fmt.Errorf("unknown ref %s", ref)
		}
		return validateSchema(root, def, v)
	}
	if all, ok := s["allOf"].([]any); ok {
		for _, sub := range all {
			if err := validateSchema(root, sub.(map[string]any), v); err != nil {
				return err
			}
		}
	}
	if one, ok := s["oneOf"].([]any); ok {
		n := 0
		for _, sub := range one {
			if validateSchema(root, sub.(map[string]any), v) == nil {
				n++
			}
		}
		if n != 1 {
			return fmt.Errorf("oneOf: %d branches match %v", n, v)
		}
	}
	if anyOf, ok := s["anyOf"].([]any); ok {
		ok := false
		for _, sub := range anyOf {
			if validateSchema(root, sub.(map[string]any), v) == nil {
				ok = true
			}
		}
		if !ok {
			return fmt.Errorf("anyOf: no branch matches %v", v)
		}
	}
	if enum, ok := s["enum"].([]any); ok {
		found := false
		for _, e := range enum {
			if e == v {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("%v not in enum %v", v, enum)
		}
	}
	if typ, ok := s["type"]; ok {
		var types []string
		switch tt := typ.(type) {
		case string:
			types = []string{tt}
		case []any:
			for _, x := range tt {
				types = append(types, x.(string))
			}
		}
		if !jsonTypeIn(v, types) {
			return fmt.Errorf("%v is not of type %v", v, types)
		}
	}
	if obj, ok := v.(map[string]any); ok {
		props, _ := s["properties"].(map[string]any)
		for _, r := range asList(s["required"]) {
			if _, ok := obj[r.(string)]; !ok {
				return fmt.Errorf("missing required %q in %v", r, obj)
			}
		}
		for k, val := range obj {
			if ps, ok := props[k].(map[string]any); ok {
				if err := validateSchema(root, ps, val); err != nil {
					return fmt.Errorf("%s: %w", k, err)
				}
				continue
			}
			switch ap := s["additionalProperties"].(type) {
			case bool:
				if !ap {
					return fmt.Errorf("unexpected property %q", k)
				}
			case map[string]any:
				if err := validateSchema(root, ap, val); err != nil {
					return fmt.Errorf("%s: %w", k, err)
				}
			}
		}
	}
	if arr, ok := v.([]any); ok {
		if items, ok := s["items"].(map[string]any); ok {
			for _, it := range arr {
				if err := validateSchema(root, items, it); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func asList(v any) []any { l, _ := v.([]any); return l }

func jsonTypeIn(v any, types []string) bool {
	for _, t := range types {
		switch t {
		case "string":
			if _, ok := v.(string); ok {
				return true
			}
		case "object":
			if _, ok := v.(map[string]any); ok {
				return true
			}
		case "array":
			if _, ok := v.([]any); ok {
				return true
			}
		case "boolean":
			if _, ok := v.(bool); ok {
				return true
			}
		case "integer", "number":
			if _, ok := v.(float64); ok {
				return true
			}
		case "null":
			if v == nil {
				return true
			}
		}
	}
	return false
}

// roundTrip marshals a Go response the way respond does and decodes it.
func roundTrip(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

func TestCodexSchemaCheckerRejectsBadBodies(t *testing.T) {
	// The checker must be able to fail, or the schema test proves nothing.
	cmd := loadCodexSchema(t, "CommandExecutionRequestApprovalResponse")
	legacy := loadCodexSchema(t, "ExecCommandApprovalResponse")
	for name, c := range map[string]struct {
		root map[string]any
		body any
	}{
		"unknown command decision":   {cmd, map[string]any{"decision": "approve"}},
		"missing decision":           {cmd, map[string]any{}},
		"bare legacy denied string":  {legacy, map[string]any{"decision": "denied"}},
		"legacy denied no rejection": {legacy, map[string]any{"decision": map[string]any{"denied": map[string]any{}}}},
	} {
		if err := validateSchema(c.root, c.root, roundTrip(t, c.body)); err == nil {
			t.Errorf("%s: schema accepted %v", name, c.body)
		}
	}
}

// --- request mapping and response bodies ------------------------------------

func TestCodexApprovalResponsesMatchSchemas(t *testing.T) {
	type tc struct {
		method, schema, params string
		want                   map[string]string // decision -> JSON of the expected body
	}
	cases := []tc{
		{codexMethodCommandApproval, "CommandExecutionRequestApprovalResponse",
			`{"itemId":"i1","threadId":"t","turnId":"u","startedAtMs":1,"command":"ssh mini true","cwd":"/w","reason":"needs network"}`,
			map[string]string{"approve": `{"decision":"accept"}`, "approve_session": `{"decision":"acceptForSession"}`, "deny": `{"decision":"decline"}`}},
		{codexMethodFileChangeApproval, "FileChangeRequestApprovalResponse",
			`{"itemId":"i2","threadId":"t","turnId":"u","startedAtMs":1}`,
			map[string]string{"approve": `{"decision":"accept"}`, "approve_session": `{"decision":"acceptForSession"}`, "deny": `{"decision":"decline"}`}},
		{codexMethodPermissionsApproval, "PermissionsRequestApprovalResponse",
			`{"itemId":"i3","threadId":"t","turnId":"u","startedAtMs":1,"cwd":"/w","permissions":{"network":{"enabled":true}}}`,
			map[string]string{
				"approve":         `{"permissions":{"network":{"enabled":true}},"scope":"turn"}`,
				"approve_session": `{"permissions":{"network":{"enabled":true}},"scope":"session"}`,
				"deny":            `{"permissions":{},"scope":"turn"}`}},
		{codexMethodExecApproval, "ExecCommandApprovalResponse",
			`{"callId":"c1","conversationId":"t","command":["ssh","mini","true"],"cwd":"/w","parsedCmd":[]}`,
			map[string]string{"approve": `{"decision":"approved"}`, "approve_session": `{"decision":"approved_for_session"}`,
				"deny": `{"decision":{"denied":{"rejection":"not now"}}}`}},
		{codexMethodPatchApproval, "ApplyPatchApprovalResponse",
			`{"callId":"c2","conversationId":"t","fileChanges":{"/w/a.go":{"type":"update","unified_diff":"@@ -1 +1 @@\n-a\n+b"}}}`,
			map[string]string{"approve": `{"decision":"approved"}`, "approve_session": `{"decision":"approved_for_session"}`,
				"deny": `{"decision":{"denied":{"rejection":"not now"}}}`}},
	}
	for _, c := range cases {
		root := loadCodexSchema(t, c.schema)
		for decision, want := range c.want {
			t.Run(c.method+"/"+decision, func(t *testing.T) {
				body := codexApprovalResponse(c.method, json.RawMessage(c.params), ApprovalDecision{Decision: decision, Reason: "not now"})
				got := roundTrip(t, body)
				if err := validateSchema(root, root, got); err != nil {
					t.Fatalf("body %v does not match %s: %v", got, c.schema, err)
				}
				var wantV any
				_ = json.Unmarshal([]byte(want), &wantV)
				gb, _ := json.Marshal(got)
				wb, _ := json.Marshal(wantV)
				if string(gb) != string(wb) {
					t.Fatalf("body = %s, want %s", gb, wb)
				}
			})
		}
	}
}

func TestCodexNoApproverLegacyDenyMatchesSchema(t *testing.T) {
	root := loadCodexSchema(t, "ExecCommandApprovalResponse")
	_, resp := codexChatEventFromServerRequest(codexMethodExecApproval, json.RawMessage(`{}`))
	if err := validateSchema(root, root, roundTrip(t, resp)); err != nil {
		t.Fatalf("no-approver legacy deny %v: %v", resp, err)
	}
}

func TestCodexApprovalRequestMapping(t *testing.T) {
	items := map[string]map[string]any{
		"i2": {"id": "i2", "type": "fileChange", "changes": []any{
			map[string]any{"path": "/w/a.go", "kind": map[string]any{"type": "update"}, "diff": "@@\n-a\n+b"},
			map[string]any{"path": "/w/b.go", "kind": "add", "diff": "+new"},
		}},
		"i9": {"id": "i9", "type": "commandExecution", "command": "go test ./...", "cwd": "/w"},
	}
	t.Run("command with reason and limited options", func(t *testing.T) {
		r := codexApprovalRequest("coordinator", codexMethodCommandApproval, json.RawMessage(
			`{"itemId":"i1","threadId":"t","turnId":"u","startedAtMs":1,"command":"ssh -o BatchMode=yes mini true","cwd":"/w","reason":"needs network","availableDecisions":["accept","decline",{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["ssh"]}}]}`), items)
		if r.Kind != ApprovalKindCommand || r.ID != "i1" || r.Agent != "coordinator" || r.Command != "ssh -o BatchMode=yes mini true" || r.CWD != "/w" || r.Reason != "needs network" {
			t.Fatalf("request = %+v", r)
		}
		if strings.Join(r.Options, ",") != "approve,deny" || r.SessionScope != "" {
			t.Fatalf("options = %v scope %q; want approve,deny (no acceptForSession offered)", r.Options, r.SessionScope)
		}
	})
	t.Run("command without text falls back to the item", func(t *testing.T) {
		r := codexApprovalRequest("coordinator", codexMethodCommandApproval, json.RawMessage(`{"itemId":"i9","approvalId":"cb-1","threadId":"t","turnId":"u","startedAtMs":1}`), items)
		if r.ID != "cb-1" || r.Command != "go test ./..." || r.CWD != "/w" || len(r.Options) != 3 {
			t.Fatalf("request = %+v", r)
		}
	})
	t.Run("network approval", func(t *testing.T) {
		r := codexApprovalRequest("coordinator", codexMethodCommandApproval, json.RawMessage(`{"itemId":"i1","threadId":"t","turnId":"u","startedAtMs":1,"command":"curl x","networkApprovalContext":{"host":"example.com","protocol":"https"}}`), items)
		if !strings.HasPrefix(r.Summary, "network access to example.com (https)") {
			t.Fatalf("summary = %q", r.Summary)
		}
	})
	t.Run("file change takes paths and diff from item/started", func(t *testing.T) {
		r := codexApprovalRequest("coordinator", codexMethodFileChangeApproval, json.RawMessage(`{"itemId":"i2","threadId":"t","turnId":"u","startedAtMs":1,"reason":"write"}`), items)
		if r.Kind != ApprovalKindFileChange || strings.Join(r.Files, ",") != "/w/a.go,/w/b.go" ||
			!strings.Contains(r.Diff, "--- /w/a.go (update)") || !strings.Contains(r.Diff, "+new") || r.Summary != "change 2 files: /w/a.go, /w/b.go; update /w/a.go; add /w/b.go" {
			t.Fatalf("request = %+v", r)
		}
	})
	t.Run("permissions", func(t *testing.T) {
		r := codexApprovalRequest("coordinator", codexMethodPermissionsApproval, json.RawMessage(`{"itemId":"i3","threadId":"t","turnId":"u","startedAtMs":1,"cwd":"/w","permissions":{"network":{"enabled":true},"fileSystem":{"write":["/x"]}}}`), items)
		if r.Kind != ApprovalKindPermissions || r.Summary != "grant network access; write: /x" {
			t.Fatalf("request = %+v", r)
		}
	})
	t.Run("legacy exec argv is quoted", func(t *testing.T) {
		r := codexApprovalRequest("coordinator", codexMethodExecApproval, json.RawMessage(`{"callId":"c1","conversationId":"t","command":["sh","-c","echo hi"],"cwd":"/w","parsedCmd":[]}`), items)
		if r.ID != "c1" || r.Command != "sh -c 'echo hi'" {
			t.Fatalf("request = %+v", r)
		}
	})
	t.Run("legacy patch", func(t *testing.T) {
		r := codexApprovalRequest("coordinator", codexMethodPatchApproval, json.RawMessage(`{"callId":"c2","conversationId":"t","fileChanges":{"/w/z.go":{"type":"delete","content":"x"},"/w/a.go":{"type":"add","content":"package a"}}}`), items)
		if strings.Join(r.Files, ",") != "/w/a.go,/w/z.go" || !strings.Contains(r.Diff, "(new file)") || !strings.Contains(r.Diff, "(delete)") {
			t.Fatalf("request = %+v", r)
		}
	})
	t.Run("truncation", func(t *testing.T) {
		big := strings.Repeat("x", ApprovalDiffLimit+100)
		many := map[string]any{}
		for i := 0; i < ApprovalFileLimit+5; i++ {
			many[fmt.Sprintf("/w/f%03d", i)] = map[string]any{"type": "add", "content": big}
		}
		raw, _ := json.Marshal(map[string]any{"callId": "c3", "conversationId": "t", "fileChanges": many})
		r := codexApprovalRequest("coordinator", codexMethodPatchApproval, raw, nil)
		if len(r.Files) != ApprovalFileLimit+1 || r.Files[ApprovalFileLimit] != "… 5 more" {
			t.Fatalf("files not capped: %d, last %q", len(r.Files), r.Files[len(r.Files)-1])
		}
		if len(r.Diff) > ApprovalDiffLimit+64 || !strings.Contains(r.Diff, "[truncated: ") {
			t.Fatalf("diff not truncated: %d bytes", len(r.Diff))
		}
		if len(r.Raw) > ApprovalRawLimit+64 || !strings.Contains(r.Raw, "[truncated: ") {
			t.Fatalf("raw not truncated: %d bytes", len(r.Raw))
		}
	})
}

// Codex 0.162 puts the rename destination inside PatchChangeKind.update.
func TestProbeCodexFileChangeApprovalShowsMovePath(t *testing.T) {
	for _, tc := range []struct {
		name, diff, grantRoot string
	}{
		{"update with diff", "@@\n-a\n+b", ""},
		{"rename without diff", "", ""},
		{"rename with grant root", "", "/w"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := map[string]any{"id": "i2", "type": "fileChange", "changes": []any{
				map[string]any{"path": "/w/a.go", "kind": map[string]any{"type": "update", "move_path": "/elsewhere/b.go"}, "diff": tc.diff},
			}}
			params := json.RawMessage(`{"itemId":"i2","threadId":"t","turnId":"u","grantRoot":"` + tc.grantRoot + `"}`)
			req := codexApprovalRequest("fixture", codexMethodFileChangeApproval, params, map[string]map[string]any{"i2": item})
			for _, text := range []string{req.Summary, req.Diff} {
				if !strings.Contains(text, "/w/a.go") || !strings.Contains(text, "/elsewhere/b.go") || !strings.Contains(text, "move") {
					t.Fatalf("rename approval omits source or destination: %q", text)
				}
			}
			// Presentation must not replace the full request used for binding.
			var payload struct {
				Method string
				Params json.RawMessage
				Item   map[string]any
			}
			if err := json.Unmarshal(req.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			wantItem, _ := json.Marshal(item)
			gotItem, _ := json.Marshal(payload.Item)
			if payload.Method != codexMethodFileChangeApproval || string(payload.Params) != string(params) || string(gotItem) != string(wantItem) {
				t.Fatal("rename approval lost its full request binding")
			}
			if strings.Join(req.Options, ",") != "approve,approve_session,deny" {
				t.Fatalf("rename options = %v", req.Options)
			}
		})
	}
	t.Run("legacy move rendering", func(t *testing.T) {
		req := codexApprovalRequest("fixture", codexMethodPatchApproval, json.RawMessage(`{"callId":"c2","conversationId":"t","fileChanges":{"/w/a.go":{"type":"update","move_path":"/elsewhere/b.go","unified_diff":"@@\n-a\n+b"}}}`), nil)
		if !strings.Contains(req.Diff, "--- /w/a.go (update, move to /elsewhere/b.go)") {
			t.Fatalf("legacy rename approval = %q", req.Diff)
		}
	})
}

// --- fake app-server end to end --------------------------------------------

// TestCodexFakeAppServerProcess is not a test: run as a child process (see
// fakeCodexAdapter) it plays Codex app-server for one turn. It sends the
// approval request named by EYRIE_FAKE_CODEX_METHOD, then a delta while
// the request is still unanswered, writes Eyrie's response to
// EYRIE_FAKE_CODEX_OUT, and completes the turn.
func TestCodexFakeAppServerProcess(t *testing.T) {
	if os.Getenv("EYRIE_FAKE_CODEX") != "1" {
		t.Skip("helper process for the approval relay tests")
	}
	method := os.Getenv("EYRIE_FAKE_CODEX_METHOD")
	params := os.Getenv("EYRIE_FAKE_CODEX_PARAMS")
	out := os.Getenv("EYRIE_FAKE_CODEX_OUT")
	w := bufio.NewWriter(os.Stdout)
	send := func(v any) {
		b, _ := json.Marshal(v)
		w.Write(append(b, '\n'))
		w.Flush()
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		switch {
		case m.Method == "initialize":
			send(map[string]any{"id": m.ID, "result": map[string]any{}})
		case m.Method == "thread/start":
			send(map[string]any{"id": m.ID, "result": map[string]any{"thread": map[string]any{"id": "thr_fake"}}})
		case m.Method == "turn/start":
			send(map[string]any{"id": m.ID, "result": map[string]any{}})
			send(map[string]any{"method": "item/started", "params": map[string]any{"item": map[string]any{
				"id": "i2", "type": "fileChange", "changes": []any{map[string]any{"path": "/w/a.go", "kind": "update", "diff": "@@\n-a\n+b"}}}}})
			send(map[string]any{"id": "srv-1", "method": method, "params": json.RawMessage(params)})
			// Sent while the approval is open: Eyrie must deliver it now.
			send(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"delta": "waiting-"}})
		case len(m.ID) > 0 && m.Method == "" && string(m.ID) == `"srv-1"`:
			_ = os.WriteFile(out, m.Result, 0o600)
			send(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"delta": "after"}})
			send(map[string]any{"method": "turn/completed", "params": map[string]any{"turn": map[string]any{"status": "completed"}}})
		}
	}
	os.Exit(0)
}

func fakeCodexAdapter(t *testing.T, method, params string) (*CodexAdapter, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "eyrie-fake-codex-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	script := filepath.Join(dir, "codex")
	body := "#!/bin/sh\nexec \"$EYRIE_FAKE_CODEX_BIN\" -test.run='^TestCodexFakeAppServerProcess$' \"$@\"\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "response.json")
	t.Setenv("EYRIE_FAKE_CODEX", "1")
	t.Setenv("EYRIE_FAKE_CODEX_BIN", os.Args[0])
	t.Setenv("EYRIE_FAKE_CODEX_METHOD", method)
	t.Setenv("EYRIE_FAKE_CODEX_PARAMS", params)
	t.Setenv("EYRIE_FAKE_CODEX_OUT", out)
	t.Setenv("CODEX_HOME", filepath.Join(dir, "src-codex-home")) // no auth.json to seed
	cfg := filepath.Join(dir, "config.json")
	cj, _ := json.Marshal(map[string]any{"binary_path": script, "cwd": dir, "codex_home": filepath.Join(dir, "codex-home")})
	if err := os.WriteFile(cfg, cj, 0o600); err != nil {
		t.Fatal(err)
	}
	return NewCodexAdapter("codex-test", "coordinator", cfg, dir), out
}

func TestCodexApprovalRelayEndToEnd(t *testing.T) {
	const cmdParams = `{"itemId":"i1","threadId":"thr_fake","turnId":"u","startedAtMs":1,"command":"ssh -o BatchMode=yes mini true","cwd":"/w","reason":"reach the laptop"}`
	const fileParams = `{"itemId":"i2","threadId":"thr_fake","turnId":"u","startedAtMs":1}`
	cases := []struct {
		name, method, params, schema string
		decide                       func(ApprovalRequest) (ApprovalDecision, error)
		wantBody                     string
	}{
		{"command approve", codexMethodCommandApproval, cmdParams, "CommandExecutionRequestApprovalResponse",
			func(ApprovalRequest) (ApprovalDecision, error) {
				return ApprovalDecision{Decision: ApprovalApprove}, nil
			}, `{"decision":"accept"}`},
		{"command approve for session", codexMethodCommandApproval, cmdParams, "CommandExecutionRequestApprovalResponse",
			func(ApprovalRequest) (ApprovalDecision, error) {
				return ApprovalDecision{Decision: ApprovalApproveSession}, nil
			}, `{"decision":"acceptForSession"}`},
		{"command deny", codexMethodCommandApproval, cmdParams, "CommandExecutionRequestApprovalResponse",
			func(ApprovalRequest) (ApprovalDecision, error) {
				return ApprovalDecision{Decision: ApprovalDeny, Reason: "no"}, nil
			}, `{"decision":"decline"}`},
		{"command approver times out", codexMethodCommandApproval, cmdParams, "CommandExecutionRequestApprovalResponse",
			func(ApprovalRequest) (ApprovalDecision, error) { return ApprovalDecision{}, context.DeadlineExceeded }, `{"decision":"decline"}`},
		{"file change approve", codexMethodFileChangeApproval, fileParams, "FileChangeRequestApprovalResponse",
			func(r ApprovalRequest) (ApprovalDecision, error) {
				if len(r.Files) != 1 || r.Files[0] != "/w/a.go" {
					return ApprovalDecision{}, errors.New("file list not taken from item/started")
				}
				return ApprovalDecision{Decision: ApprovalApprove}, nil
			}, `{"decision":"accept"}`},
		{"permissions approve for session", codexMethodPermissionsApproval,
			`{"itemId":"i3","threadId":"thr_fake","turnId":"u","startedAtMs":1,"cwd":"/w","permissions":{"network":{"enabled":true}}}`,
			"PermissionsRequestApprovalResponse",
			func(ApprovalRequest) (ApprovalDecision, error) {
				return ApprovalDecision{Decision: ApprovalApproveSession}, nil
			},
			`{"permissions":{"network":{"enabled":true}},"scope":"session"}`},
		{"legacy exec deny", codexMethodExecApproval,
			`{"callId":"c1","conversationId":"thr_fake","command":["ssh","mini","true"],"cwd":"/w","parsedCmd":[]}`,
			"ExecCommandApprovalResponse",
			func(ApprovalRequest) (ApprovalDecision, error) {
				return ApprovalDecision{Decision: ApprovalDeny, Reason: "not today"}, nil
			},
			`{"decision":{"denied":{"rejection":"not today"}}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, out := fakeCodexAdapter(t, c.method, c.params)
			sawDelta := make(chan struct{})
			var mu sync.Mutex
			var got []ApprovalRequest
			approver := func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
				mu.Lock()
				got = append(got, req)
				mu.Unlock()
				// Hold the decision until the delta sent after the request
				// has reached the stream: readLoop and the event loop must
				// keep working while an approval is open.
				select {
				case <-sawDelta:
				case <-time.After(5 * time.Second):
					return ApprovalDecision{}, errors.New("delta did not arrive while the approval was open")
				}
				// Use the durable store for the original relay gate. The fixture
				// supplies a local UI decision; HTTP provenance is checked
				// separately by the server endpoint tests.
				store, err := approvals.Open(filepath.Join(t.TempDir(), "approvals", "db"), approvals.Options{})
				if err != nil {
					return ApprovalDecision{}, err
				}
				defer store.Close()
				b := approvals.Binding{Actor: req.Agent, Project: "fixture", Target: req.Target, Action: req.Method, PayloadHash: approvals.HashPayload(req.Payload)}
				r, err := store.CreateNative(ctx, b, "Native runtime approval", time.Minute, req.Options)
				if err != nil {
					return ApprovalDecision{}, err
				}
				dec, err := c.decide(req)
				if err != nil {
					_ = store.Cancel(context.Background(), r.ID, b)
					return ApprovalDecision{}, err
				}
				if _, err := store.DecideNative(ctx, r.ID, dec.Decision, "operator (fixture)", approvals.ViaLocalUI); err != nil {
					return ApprovalDecision{}, err
				}
				if dec.Decision != ApprovalDeny {
					consumed, err := store.Consume(ctx, r.ID, b)
					if err != nil {
						return ApprovalDecision{}, err
					}
					dec.Decision = consumed.NativeDecision
					if consumed.State != approvals.Consumed {
						return ApprovalDecision{}, errors.New("not consumed")
					}
				}
				return dec, nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			ch, err := a.StreamMessage(WithApprover(ctx, approver), "hi", "s1")
			if err != nil {
				t.Fatal(err)
			}
			var text strings.Builder
			var events []ChatEvent
			for ev := range ch {
				events = append(events, ev)
				if ev.Type == "delta" {
					text.WriteString(ev.Content)
					if ev.Content == "waiting-" {
						close(sawDelta)
					}
				}
			}
			if text.String() != "waiting-after" {
				t.Fatalf("deltas = %q, want waiting-after; events %+v", text.String(), events)
			}
			for _, ev := range events {
				if ev.Type == "error" {
					t.Fatalf("unexpected error event: %+v", ev)
				}
			}
			mu.Lock()
			if len(got) != 1 || got[0].Agent != "coordinator" {
				t.Fatalf("approver calls = %+v", got)
			}
			mu.Unlock()
			body, err := os.ReadFile(out)
			if err != nil {
				t.Fatalf("fake app-server got no response: %v", err)
			}
			var bodyV any
			_ = json.Unmarshal(body, &bodyV)
			root := loadCodexSchema(t, c.schema)
			if err := validateSchema(root, root, bodyV); err != nil {
				t.Fatalf("response %s does not match %s: %v", body, c.schema, err)
			}
			nb, _ := json.Marshal(bodyV)
			var want any
			_ = json.Unmarshal([]byte(c.wantBody), &want)
			wb, _ := json.Marshal(want)
			if string(nb) != string(wb) {
				t.Fatalf("response = %s, want %s", nb, wb)
			}
		})
	}
}

// Without an approver the request is declined as before, and the turn
// reports it.
func TestCodexApprovalWithoutApproverDeclines(t *testing.T) {
	a, out := fakeCodexAdapter(t, codexMethodCommandApproval, `{"itemId":"i1","threadId":"thr_fake","turnId":"u","startedAtMs":1,"command":"ssh mini true"}`)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ch, err := a.StreamMessage(ctx, "hi", "s1")
	if err != nil {
		t.Fatal(err)
	}
	sawErr := false
	for ev := range ch {
		if ev.Type == "error" && strings.Contains(ev.Error, "declined automatically") {
			sawErr = true
		}
	}
	body, _ := os.ReadFile(out)
	if string(body) != `{"decision":"decline"}` || !sawErr {
		t.Fatalf("response %q, error event %v", body, sawErr)
	}
}

func TestCodexApprovalRejectsUnofferedDecision(t *testing.T) {
	a, out := fakeCodexAdapter(t, codexMethodCommandApproval, `{"itemId":"i1","threadId":"thr_fake","turnId":"u","command":"echo fixture","availableDecisions":["accept","cancel"]}`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ch, err := a.StreamMessage(WithApprover(ctx, func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
		return ApprovalDecision{Decision: ApprovalApproveSession}, nil
	}), "fixture", "s1")
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}
	body, err := os.ReadFile(out)
	if err != nil || string(body) != `{"decision":"cancel"}` {
		t.Fatalf("response=%s error=%v", body, err)
	}
}

func TestCodexApprovalBindingUsesUntruncatedPayload(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{"itemId": "file", "threadId": "thread", "turnId": "turn", "reason": strings.Repeat("x", ApprovalRawLimit*2)})
	item := map[string]any{"id": "file", "changes": []any{map[string]any{"path": "fixture.go", "diff": strings.Repeat("y", ApprovalDiffLimit*2)}}}
	req := codexApprovalRequest("fixture", codexMethodFileChangeApproval, raw, map[string]map[string]any{"file": item})
	if len(req.Raw) >= len(raw) || !strings.Contains(string(req.Payload), strings.Repeat("y", ApprovalDiffLimit*2)) {
		t.Fatal("binding used truncated display")
	}
	changed := append(json.RawMessage(nil), raw...)
	changed[len(changed)-3] = 'z'
	req2 := codexApprovalRequest("fixture", codexMethodFileChangeApproval, changed, map[string]map[string]any{"file": item})
	if approvals.HashPayload(req.Payload) == approvals.HashPayload(req2.Payload) {
		t.Fatal("binding ignores bytes beyond display limit")
	}
}
