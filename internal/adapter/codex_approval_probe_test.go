package adapter

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode"
)

// An argv element containing a visual blank is one argument, not two paths.
func TestProbeEYA2ArgvUnicodeBlankChangesShownTokens(t *testing.T) {
	for _, blank := range codexApprovalTestBlanks() {
		t.Run(fmt.Sprintf("%U", blank), func(t *testing.T) {
			path := "build" + string(blank) + "/"
			argv := []any{"rm", "-rf", path}
			want := fmt.Sprintf(`rm -rf 'build\u%04x/'`, blank)
			for _, method := range []string{codexMethodExecApproval, codexMethodCommandApproval} {
				params := map[string]any{"itemId": "i", "callId": "i"}
				item := map[string]any{"command": argv}
				if method == codexMethodExecApproval {
					params["command"] = argv
				}
				raw, _ := json.Marshal(params)
				req := codexApprovalRequest("fixture", method, raw, map[string]map[string]any{"i": item})
				if req.Command != want || req.Summary != "run: "+want {
					t.Errorf("%s shows different argv boundaries: command=%q summary=%q; want %q", method, req.Command, req.Summary, want)
				}
				wantPayload, _ := json.Marshal(struct {
					Method string
					Params json.RawMessage
					Item   map[string]any
				}{method, raw, item})
				if string(req.Payload) != string(wantPayload) {
					t.Fatal("presentation changed the exact runtime binding")
				}
			}
		})
	}
}

func codexApprovalTestBlanks() []rune {
	blanks := []rune{'\u00a0', '\u1680', '\u202f', '\u205f', '\u3000', '\u2800'}
	for r := rune('\u2000'); r <= '\u200a'; r++ {
		blanks = append(blanks, r)
	}
	return blanks
}

func TestCodexApprovalCardShowsUnicodeBlanks(t *testing.T) {
	testCodexApprovalCardShowsRunes(t, codexApprovalTestBlanks())
}

func TestProbeEYA2ApprovalCardHidesDefaultIgnorables(t *testing.T) {
	testCodexApprovalCardShowsRunes(t, []rune{'\ufe0f', '\U000e0100', '\u034f', '\u115f', '\u3164', '\uffa0'})
}

func testCodexApprovalCardShowsRunes(t *testing.T, runes []rune) {
	t.Helper()
	for _, invisible := range runes {
		for _, method := range []string{codexMethodCommandApproval, codexMethodExecApproval, codexMethodFileChangeApproval, codexMethodPatchApproval, codexMethodPermissionsApproval} {
			t.Run(fmt.Sprintf("%U/%s", invisible, method), func(t *testing.T) {
				text := "/w/notes" + string(invisible) + ".txt"
				escape := fmt.Sprintf(`\u%04x`, invisible)
				if invisible > 0xffff {
					escape = fmt.Sprintf(`\U%08x`, invisible)
				}
				shown := "/w/notes" + escape + ".txt"
				id := "item" + string(invisible)
				params := map[string]any{
					"itemId": id, "callId": id, "threadId": id, "turnId": id,
					"command": text, "cwd": text, "reason": text, "grantRoot": text,
					"permissions": map[string]any{"fileSystem": map[string]any{"write": []string{text}}},
					"fileChanges": map[string]any{text: map[string]any{"type": "update", "move_path": text, "unified_diff": text}},
				}
				item := map[string]any{"changes": []any{map[string]any{"path": text, "kind": map[string]any{"type": "update", "move_path": text}, "diff": text}}}
				raw, err := json.Marshal(params)
				if err != nil {
					t.Fatal(err)
				}
				req := codexApprovalRequest("fixture", method, raw, map[string]map[string]any{id: item})
				fields := map[string]string{"summary": req.Summary, "command": req.Command, "cwd": req.CWD, "reason": req.Reason, "scope": req.SessionScope, "diff": req.Diff, "raw": req.Raw}
				for i, file := range req.Files {
					fields[fmt.Sprintf("file %d", i)] = file
				}
				for name, field := range fields {
					if strings.ContainsRune(field, invisible) {
						t.Errorf("%s contains an invisible rune: %q", name, field)
					}
				}
				for _, field := range []string{req.Summary, req.CWD, req.Reason} {
					if !strings.Contains(field, shown) {
						t.Errorf("card hides the literal path: %q; want %q", field, shown)
					}
				}
				if method == codexMethodCommandApproval || method == codexMethodExecApproval {
					if req.Command != shown {
						t.Errorf("command = %q; want %q", req.Command, shown)
					}
				}
				if method == codexMethodFileChangeApproval || method == codexMethodPatchApproval {
					if len(req.Files) != 1 || req.Files[0] != shown || !strings.Contains(req.Diff, "move to "+shown) {
						t.Errorf("file/rename display hides literal paths: %q %q", req.Files, req.Diff)
					}
				}
				wantPayload, _ := json.Marshal(struct {
					Method string
					Params json.RawMessage
					Item   map[string]any
				}{method, raw, item})
				if string(req.Payload) != string(wantPayload) || req.ID != id || req.Target != id+"/"+id {
					t.Fatal("display escaping changed the runtime identity or approval binding")
				}
				if method == codexMethodPermissionsApproval {
					response := codexApprovalResponse(method, raw, ApprovalDecision{Decision: ApprovalApprove})
					got, _ := json.Marshal(response["permissions"])
					want, _ := json.Marshal(params["permissions"])
					if string(got) != string(want) {
						t.Fatal("display escaping changed granted permissions")
					}
				}
			})
		}
	}
}

func TestProbeEYA2ApprovalCardHidesBidiControls(t *testing.T) {
	const text = "/work/\u202esecret\u2066/\u200bfile"
	const shown = `/work/\u202esecret\u2066/\u200bfile`
	for _, method := range []string{codexMethodCommandApproval, codexMethodExecApproval, codexMethodFileChangeApproval, codexMethodPatchApproval, codexMethodPermissionsApproval} {
		t.Run(method, func(t *testing.T) {
			params := map[string]any{
				"itemId": "item\u202e", "callId": "call\u2066", "threadId": "thread\u202e", "turnId": "turn\u2066",
				"command": text, "cwd": text, "reason": text,
				"grantRoot":   text,
				"permissions": map[string]any{"fileSystem": map[string]any{"write": []string{text}}},
				"fileChanges": map[string]any{text: map[string]any{"type": "update", "move_path": text, "unified_diff": text}},
			}
			item := map[string]any{"changes": []any{map[string]any{"path": text, "kind": map[string]any{"type": "update", "move_path": text}, "diff": text}}}
			raw, err := json.Marshal(params)
			if err != nil {
				t.Fatal(err)
			}
			req := codexApprovalRequest("fixture", method, raw, map[string]map[string]any{"item\u202e": item})
			fields := map[string]string{"summary": req.Summary, "cwd": req.CWD, "reason": req.Reason, "command": req.Command, "diff": req.Diff, "scope": req.SessionScope, "raw": req.Raw}
			for _, file := range req.Files {
				fields["file"] = file
			}
			for name, field := range fields {
				if strings.ContainsFunc(field, func(r rune) bool { return unicode.Is(unicode.Cf, r) }) {
					t.Errorf("%s contains invisible format controls: %q", name, field)
				}
			}
			for _, field := range []string{req.Summary, req.CWD, req.Reason} {
				if !strings.Contains(field, shown) {
					t.Errorf("card hides the literal path: %q; want %q", field, shown)
				}
			}
			if method == codexMethodCommandApproval || method == codexMethodExecApproval {
				if req.Command != shown {
					t.Errorf("command = %q; want %q", req.Command, shown)
				}
			}
			if method == codexMethodFileChangeApproval || method == codexMethodPatchApproval {
				if len(req.Files) != 1 || req.Files[0] != shown || !strings.Contains(req.Diff, "move to "+shown) {
					t.Errorf("file/rename display lost literal paths: %q %q", req.Files, req.Diff)
				}
			}
			// Display escaping must not change identifiers, wire permissions, or
			// the exact params/item bytes bound by the durable approval store.
			wantPayload, _ := json.Marshal(struct {
				Method string
				Params json.RawMessage
				Item   map[string]any
			}{method, raw, item})
			if string(req.Payload) != string(wantPayload) || req.Target != "thread\u202e/turn\u2066" || (req.ID != "item\u202e" && req.ID != "call\u2066") {
				t.Fatal("display escaping changed the runtime identity or approval binding")
			}
			if method == codexMethodPermissionsApproval {
				response := codexApprovalResponse(method, raw, ApprovalDecision{Decision: ApprovalApprove})
				got, _ := json.Marshal(response["permissions"])
				want, _ := json.Marshal(params["permissions"])
				if string(got) != string(want) {
					t.Fatal("display escaping changed granted permissions")
				}
			}
		})
	}
}

func TestCodexApprovalDisplayControlsAndBounds(t *testing.T) {
	t.Run("other default ignorables", func(t *testing.T) {
		text := "é/../文件\u1160\u17b4\u17b5\u180b\u180c\u180d\u180f\ufe00\ufe0e\U000e01ef\ufff0\U000e0000\U000e0fff\n\t"
		want := `é/../文件\u1160\u17b4\u17b5\u180b\u180c\u180d\u180f\ufe00\ufe0e\U000e01ef\ufff0\U000e0000\U000e0fff` + "\n\t"
		if got := codexApprovalDisplayText(text); got != want {
			t.Fatalf("display = %q; want %q", got, want)
		}
	})
	t.Run("default ignorables in fallback and network scope", func(t *testing.T) {
		raw := json.RawMessage(`{"itemId":"i","networkApprovalContext":{"host":"host\ufe0f","protocol":"https\u034f"}}`)
		item := map[string]any{"command": []any{"echo", "notes\U000e0100.txt"}, "cwd": "/w\u115f"}
		req := codexApprovalRequest("fixture", codexMethodCommandApproval, raw, map[string]map[string]any{"i": item})
		if req.Command != `echo notes\U000e0100.txt` || req.CWD != `/w\u115f` || req.Summary != `network access to host\ufe0f (https\u034f) for: echo notes\U000e0100.txt` {
			t.Fatalf("fallback or network scope hides default ignorables: %q %q %q", req.Command, req.CWD, req.Summary)
		}
	})
	t.Run("item fallback and network scope", func(t *testing.T) {
		raw := json.RawMessage(`{"itemId":"i","networkApprovalContext":{"host":"host\u202e","protocol":"https\u2066"}}`)
		item := map[string]any{"command": []any{"echo", "é/../文件\x00\b\r\x1b\u0085\u2028\u2029\U000e0001"}, "cwd": "/w\u200d"}
		req := codexApprovalRequest("fixture", codexMethodCommandApproval, raw, map[string]map[string]any{"i": item})
		if req.Command != `echo é/../文件\u0000\u0008\u000d\u001b\u0085\u2028\u2029\U000e0001` || req.CWD != `/w\u200d` {
			t.Fatalf("fallback command or cwd hides controls: %q %q", req.Command, req.CWD)
		}
		if !strings.HasPrefix(req.Summary, `network access to host\u202e (https\u2066) for: `) {
			t.Fatalf("network scope hides controls: %q", req.Summary)
		}
	})
	for _, invisible := range []rune{'\u202e', '\ufe0f', '\U000e0100', '\u00a0', '\u2800'} {
		t.Run(fmt.Sprintf("escaped byte limits/%U", invisible), func(t *testing.T) {
			// Both wire strings fit below their limits but their visible escapes
			// exceed them. The exact runtime payload must remain untruncated.
			diff := strings.Repeat(string(invisible), ApprovalDiffLimit/5)
			raw, _ := json.Marshal(map[string]any{"itemId": "i", "reason": strings.Repeat(string(invisible), ApprovalRawLimit/5)})
			item := map[string]any{"changes": []any{map[string]any{"path": "/w/a", "kind": "update", "diff": diff}}}
			req := codexApprovalRequest("fixture", codexMethodFileChangeApproval, raw, map[string]map[string]any{"i": item})
			for _, tc := range []struct {
				text  string
				limit int
			}{{req.Diff, ApprovalDiffLimit}, {req.Raw, ApprovalRawLimit}} {
				if len(tc.text) > tc.limit+64 || !strings.Contains(tc.text, "[truncated: ") || strings.ContainsRune(tc.text, invisible) {
					t.Fatalf("escaped display exceeds its limit or hides controls: %d bytes", len(tc.text))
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
			if string(payload.Params) != string(raw) || len(paths) != 1 || !strings.Contains(gotDiff, diff) {
				t.Fatal("display limits truncated the runtime payload")
			}
		})
	}
}

// Probe EY-A2: what the card shows for a permissions request must name the
// scope the approve response grants. The approve response echoes
// params.permissions verbatim, but the UI renders only Summary (plus
// cwd/reason/files/command/diff, all empty here), so any part of the grant
// the summary drops is approved unseen.
func TestProbeCodexPermissionsSummaryNamesGrantedScope(t *testing.T) {
	cases := []struct {
		name, perms, mustShow string
	}{
		{"project_roots subpath", `{"fileSystem":{"entries":[{"access":"write","path":{"type":"special","value":{"kind":"project_roots","subpath":"../../.."}}}]}}`, "../../.."},
		{"unknown special path", `{"fileSystem":{"entries":[{"access":"write","path":{"type":"special","value":{"kind":"unknown","path":"/Users/example"}}}]}}`, "/Users/example"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := json.RawMessage(`{"itemId":"i3","threadId":"t","turnId":"u","startedAtMs":1,"cwd":"/w","permissions":` + tc.perms + `}`)
			r := codexApprovalRequest("coordinator", codexMethodPermissionsApproval, raw, nil)
			resp, _ := json.Marshal(codexApprovalResponse(codexMethodPermissionsApproval, raw, ApprovalDecision{Decision: ApprovalApprove}))
			if !strings.Contains(string(resp), tc.mustShow) {
				t.Fatalf("precondition: approve response %s does not grant %q", resp, tc.mustShow)
			}
			shown := strings.Join([]string{r.Summary, r.CWD, r.Reason, r.Command, r.Diff, strings.Join(r.Files, " "), r.SessionScope}, "\n")
			if !strings.Contains(shown, tc.mustShow) {
				t.Fatalf("approve grants %s but the card shows only %q (missing %q)", resp, r.Summary, tc.mustShow)
			}
		})
	}
}

func TestCodexPermissionEntriesDescribeEachScope(t *testing.T) {
	raw := json.RawMessage(`{"itemId":"permissions","permissions":{"fileSystem":{"entries":[
  {"access":"write","path":{"type":"path","path":"/work/../outside"}},
  {"access":"read","path":{"type":"glob_pattern","pattern":"/private/**/*.txt"}},
  {"access":"deny","path":{"type":"special","value":{"kind":"root"}}},
  {"access":"write","path":{"type":"special","value":{"kind":"unknown","path":"/Users/example","subpath":"../../.."}}},
  {"access":"read","path":{"type":"future","path":"/future"}},
  {"path":{}}
 ],"globScanMaxDepth":4}}}`)
	for _, method := range []string{codexMethodPermissionsApproval, codexMethodCommandApproval} {
		params := raw
		if method == codexMethodCommandApproval {
			params = json.RawMessage(strings.Replace(string(raw), `"permissions":`, `"additionalPermissions":`, 1))
		}
		summary := codexApprovalRequest("fixture", method, params, nil).Summary
		for _, want := range []string{
			`write type=path path="/work/../outside"`,
			`read type=glob_pattern pattern="/private/**/*.txt"`,
			`deny type=special kind=root entire filesystem`,
			`write type=special kind=unknown path="/Users/example" subpath="../../.." scope cannot be fully described`,
			`read type=future path="/future" scope cannot be fully described`,
			`access not specified type=unspecified scope cannot be fully described`,
			`glob scan maximum depth: 4`,
		} {
			if !strings.Contains(summary, want) {
				t.Errorf("%s summary %q omits %q", method, summary, want)
			}
		}
	}
}
