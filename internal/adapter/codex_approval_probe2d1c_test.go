package adapter

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// U+037E looks like a shell separator, but Codex passes it as an argument.
func TestProbeEYA2_2d1cArgvConfusableSeparatorShownBare(t *testing.T) {
	for _, arg := range []string{"\u037e", "\uff1b", "\uff03", "\uff06", "\uff5c", "\u2018", "\u2019", "\u201c", "\u201d"} {
		for _, method := range []string{codexMethodExecApproval, codexMethodCommandApproval} {
			t.Run(fmt.Sprintf("%s/%U", method, []rune(arg)[0]), func(t *testing.T) {
				req := codexProbeArgvRequest(t, method, []any{"rm", "-rf", "tmp", arg, "important-data"})
				if strings.Contains(req.Command, " "+arg+" ") || !strings.Contains(req.Command, " '"+arg+"' ") {
					t.Fatalf("confusable separator shown bare: command=%q summary=%q", req.Command, req.Summary)
				}
				if req.Summary != "run: "+req.Command {
					t.Fatal("summary lost the quoted argument")
				}
			})
		}
	}
}

func TestCodexApprovalLiteralEscapeIsDistinct(t *testing.T) {
	for _, method := range []string{codexMethodExecApproval, codexMethodCommandApproval} {
		for _, pair := range [][2]string{{"build\u00a0/", `build\u00a0/`}, {"build\u2800/", `build\u2800/`}, {"notes\u202e.txt", `notes\u202e.txt`}, {"notes\U000e0100.txt", `notes\U000e0100.txt`}} {
			t.Run(method+"/"+pair[1], func(t *testing.T) {
				escaped := codexProbeArgvRequest(t, method, []any{"echo", pair[0]})
				literal := codexProbeArgvRequest(t, method, []any{"echo", pair[1]})
				if escaped.Command == literal.Command || escaped.Summary == literal.Summary {
					t.Fatalf("literal escape and code point look identical: %q", literal.Command)
				}
				if !strings.Contains(literal.Command, `\\`) {
					t.Fatalf("literal backslash is not distinguished: %q", literal.Command)
				}
			})
		}
	}
}

func codexProbeArgvRequest(t *testing.T, method string, argv []any) ApprovalRequest {
	t.Helper()
	params := map[string]any{"itemId": "i", "callId": "i"}
	if method == codexMethodExecApproval {
		params["command"] = argv
	}
	item := map[string]any{"command": argv}
	raw, _ := json.Marshal(params)
	req := codexApprovalRequest("fixture", method, raw, map[string]map[string]any{"i": item})
	want, _ := json.Marshal(struct {
		Method string
		Params json.RawMessage
		Item   map[string]any
	}{method, raw, item})
	if string(req.Payload) != string(want) || req.ID != "i" || req.Options[1] != ApprovalApproveSession {
		t.Fatal("presentation changed payload binding, identity or offered options")
	}
	return req
}

func TestCodexApprovalAllFileActionsSurviveDisplayLimits(t *testing.T) {
	for _, method := range []string{codexMethodPatchApproval, codexMethodFileChangeApproval} {
		for _, root := range []string{"", "/w"} {
			for _, kind := range []string{"add", "update"} {
				t.Run(method+"/"+root+"/"+kind, func(t *testing.T) {
					params := map[string]any{"callId": "i", "itemId": "i", "grantRoot": root}
					legacy := map[string]any{}
					var changes []any
					for i := 0; i <= ApprovalFileLimit; i++ {
						path := fmt.Sprintf("/w/a%03d", i)
						diff := "+small"
						if i == 0 {
							diff = strings.Repeat("x", ApprovalDiffLimit+1)
						}
						legacy[path] = map[string]any{"type": "update", "unified_diff": diff}
						changes = append(changes, map[string]any{"path": path, "kind": "update", "diff": diff})
					}
					const late = "/w/z-sensitive-destination"
					legacy[late] = map[string]any{"type": kind, "content": "+new", "unified_diff": "+new"}
					changes = append(changes, map[string]any{"path": late, "kind": kind, "diff": "+new"})
					params["fileChanges"] = legacy
					item := map[string]any{"changes": changes}
					raw, _ := json.Marshal(params)
					req := codexApprovalRequest("fixture", method, raw, map[string]map[string]any{"i": item})
					if !strings.Contains(req.Summary, kind+" "+late) {
						t.Fatalf("card hides late file action: summary=%q", req.Summary)
					}
					if strings.Contains(strings.Join(req.Files, "\n")+req.Diff, late) || !strings.Contains(req.Diff, "[truncated:") {
						t.Fatal("fixture did not hide the late path behind both display limits")
					}
					if root != "" && !strings.Contains(req.Summary, "write access under "+root) {
						t.Fatal("summary lost the grant root")
					}
					want, _ := json.Marshal(struct {
						Method string
						Params json.RawMessage
						Item   map[string]any
					}{method, raw, item})
					if string(req.Payload) != string(want) {
						t.Fatal("display limits changed the runtime payload")
					}
				})
			}
		}
	}
}

func TestCodexApprovalBackslashDisplayAndBounds(t *testing.T) {
	// Adjacent literal backslashes and controls must also stay distinguishable.
	if codexApprovalDisplayText("\\\u202e") == codexApprovalDisplayText(`\u202e`) {
		t.Fatal("literal backslash followed by a control impersonates literal escape text")
	}
	for _, method := range []string{codexMethodExecApproval, codexMethodCommandApproval} {
		req := codexProbeArgvRequest(t, method, []any{"echo", "it's", "文件"})
		if req.Command != `echo 'it'"'"'s' 文件` {
			t.Fatalf("apostrophe quoting introduces display backslashes: %q", req.Command)
		}
	}
	diff := strings.Repeat(`\`, ApprovalDiffLimit*3/4)
	raw, _ := json.Marshal(map[string]any{"itemId": "i", "reason": strings.Repeat(`\`, ApprovalRawLimit)})
	item := map[string]any{"changes": []any{map[string]any{"path": `/w/literal\u202e`, "kind": "update", "diff": diff}}}
	req := codexApprovalRequest("fixture", codexMethodFileChangeApproval, raw, map[string]map[string]any{"i": item})
	if req.Files[0] != `/w/literal\\u202e` || !strings.Contains(req.Summary, `/w/literal\\u202e`) {
		t.Fatal("file path and summary hide literal escape bytes")
	}
	for _, tc := range []struct {
		text  string
		limit int
	}{{req.Diff, ApprovalDiffLimit}, {req.Raw, ApprovalRawLimit}} {
		if len(tc.text) > tc.limit+64 || !strings.Contains(tc.text, "[truncated:") {
			t.Fatalf("expanded backslashes exceed display limit: %d", len(tc.text))
		}
	}
	var payload struct {
		Params json.RawMessage
		Item   map[string]any
	}
	if err := json.Unmarshal(req.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	paths, gotDiff, _ := codexItemChanges(payload.Item)
	if string(payload.Params) != string(raw) || paths[0] != `/w/literal\u202e` || !strings.Contains(gotDiff, diff) {
		t.Fatal("expanded display limits changed the exact runtime payload")
	}
}
