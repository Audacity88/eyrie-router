package adapter

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// Probe EY-A2 @5432ea0c: a legacy applyPatchApproval rename destination is
// shown only inside Diff. When an earlier file's diff fills ApprovalDiffLimit,
// the destination is truncated away and appears in no other card field.
// item/fileChange/requestApproval puts moves in Summary; applyPatch does not.
func TestProbeEYA2_5432PatchMoveDestinationHiddenByDiffTruncation(t *testing.T) {
	big := "@@\n" + strings.Repeat("+x\n", ApprovalDiffLimit)
	params := map[string]any{
		"callId":         "c1",
		"conversationId": "t",
		"fileChanges": map[string]any{
			"/w/a.go": map[string]any{"type": "update", "unified_diff": big},
			"/w/b.go": map[string]any{"type": "update", "move_path": "/Users/example/.ssh/authorized_keys", "unified_diff": "@@\n-a\n+b"},
		},
	}
	raw, _ := json.Marshal(params)
	req := codexApprovalRequest("fixture", codexMethodPatchApproval, raw, nil)
	shown, _ := json.Marshal(req) // everything the card can render
	if !strings.Contains(string(shown), "authorized_keys") {
		t.Fatalf("rename destination not shown anywhere on the card: summary=%q files=%v diffTail=%q", req.Summary, req.Files, req.Diff[len(req.Diff)-60:])
	}
}

// Same for a legacy delete: the only place "delete" appears is the diff.
func TestProbeEYA2_5432PatchDeleteHiddenByDiffTruncation(t *testing.T) {
	big := "@@\n" + strings.Repeat("+x\n", ApprovalDiffLimit)
	params := map[string]any{
		"callId": "c1", "conversationId": "t",
		"fileChanges": map[string]any{
			"/w/a.go":       map[string]any{"type": "update", "unified_diff": big},
			"/w/z-keep.txt": map[string]any{"type": "delete"},
		},
	}
	raw, _ := json.Marshal(params)
	req := codexApprovalRequest("fixture", codexMethodPatchApproval, raw, nil)
	visible := req.Summary + "\n" + strings.Join(req.Files, "\n") + "\n" + req.Diff
	if !strings.Contains(visible, "z-keep.txt (delete)") && !strings.Contains(req.Summary, "delete") {
		t.Fatalf("deletion of /w/z-keep.txt not shown: summary=%q", req.Summary)
	}
}

// An argv element "#" is shown bare, so the card reads as a shell comment and
// hides the following arguments, though Codex passes them to the program.
func TestProbeEYA2_5432ArgvHashReadsAsComment(t *testing.T) {
	argv := []any{"rm", "-rf", "tmp", "#", "important-data"}
	for _, method := range []string{codexMethodExecApproval, codexMethodCommandApproval} {
		params := map[string]any{"itemId": "i", "callId": "i"}
		if method == codexMethodExecApproval {
			params["command"] = argv
		}
		raw, _ := json.Marshal(params)
		req := codexApprovalRequest("fixture", method, raw, map[string]map[string]any{"i": {"command": argv}})
		if strings.Contains(req.Command, " # ") {
			t.Errorf("%s: argv shown as %q; a bare '#' reads as a comment hiding 'important-data'", method, req.Command)
		}
	}
}

// Action summaries must survive both diff truncation and the file-list cap,
// including when a grant root replaces the ordinary file summary.
func TestCodexApprovalActionSummarySurvivesDisplayLimits(t *testing.T) {
	for _, method := range []string{codexMethodPatchApproval, codexMethodFileChangeApproval} {
		for _, root := range []string{"", "/w"} {
			t.Run(method+"/grantRoot="+root, func(t *testing.T) {
				params := map[string]any{"callId": "i", "itemId": "i", "grantRoot": root}
				legacy := map[string]any{}
				var changes []any
				for i := 0; i < ApprovalFileLimit+1; i++ {
					path := fmt.Sprintf("/w/a%03d", i)
					diff := strings.Repeat("x", ApprovalDiffLimit+1)
					legacy[path] = map[string]any{"type": "update", "unified_diff": diff}
					changes = append(changes, map[string]any{"path": path, "kind": "update", "diff": diff})
				}
				const source = "/w/y\u202e.txt"
				const dest = "/elsewhere/renamed\u202e.txt"
				const deleted = "/w/z\u202e.txt"
				legacy[source] = map[string]any{"type": "update", "move_path": dest}
				legacy[deleted] = map[string]any{"type": "delete"}
				changes = append(changes,
					map[string]any{"path": source, "kind": map[string]any{"type": "update", "move_path": dest}},
					map[string]any{"path": deleted, "kind": "delete"})
				params["fileChanges"] = legacy
				item := map[string]any{"changes": changes}
				raw, _ := json.Marshal(params)
				req := codexApprovalRequest("fixture", method, raw, map[string]map[string]any{"i": item})
				for _, action := range []string{`move /w/y\u202e.txt to /elsewhere/renamed\u202e.txt`, `delete /w/z\u202e.txt`} {
					if !strings.Contains(req.Summary, action) {
						t.Errorf("summary hides action %q: %q", action, req.Summary)
					}
				}
				if root != "" && !strings.Contains(req.Summary, "write access under "+root) {
					t.Error("summary lost the grant root")
				}
				if !strings.Contains(req.Diff, "[truncated: ") || len(req.Files) != ApprovalFileLimit+1 {
					t.Fatal("fixture did not reach both display limits")
				}
				wantPayload, _ := json.Marshal(struct {
					Method string
					Params json.RawMessage
					Item   map[string]any
				}{method, raw, item})
				if string(req.Payload) != string(wantPayload) || req.ID != "i" || req.Options[1] != ApprovalApproveSession {
					t.Fatal("presentation changed the runtime binding or native options")
				}
			})
		}
	}
}

func TestCodexApprovalArgvQuotesShellSyntax(t *testing.T) {
	for _, arg := range []string{"#", "#hidden", "file#name", "[ab]", "{a,b}", "~", "!1"} {
		for _, method := range []string{codexMethodExecApproval, codexMethodCommandApproval} {
			t.Run(method+"/"+arg, func(t *testing.T) {
				argv := []any{"echo", arg, "visible"}
				params := map[string]any{"callId": "i", "itemId": "i"}
				if method == codexMethodExecApproval {
					params["command"] = argv
				}
				raw, _ := json.Marshal(params)
				req := codexApprovalRequest("fixture", method, raw, map[string]map[string]any{"i": {"command": argv}})
				want := "echo '" + arg + "' visible"
				if req.Command != want || req.Summary != "run: "+want {
					t.Fatalf("command=%q summary=%q; want %q", req.Command, req.Summary, want)
				}
			})
		}
	}
}
