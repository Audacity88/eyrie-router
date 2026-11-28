package adapter

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// Codex approval relay. Shapes follow the JSON Schemas generated from Codex
// 0.160.0 (codex app-server generate-json-schema; ServerRequest.json and the
// *Approval{Params,Response}.json files):
//
//   item/commandExecution/requestApproval -> {decision: accept | acceptForSession | decline | cancel | {...amendments}}
//   item/fileChange/requestApproval       -> {decision: accept | acceptForSession | decline | cancel}
//   item/permissions/requestApproval      -> {permissions: GrantedPermissionProfile, scope: turn | session}
//   execCommandApproval, applyPatchApproval (legacy) -> {decision: ReviewDecision}
//     ReviewDecision: approved | approved_for_session | {denied: {rejection}} | abort | ...
//
// Eyrie never sends the amendment variants (execpolicy, network policy):
// they persist rules beyond the session, and Eyrie keeps no "always" rules.

const (
	codexMethodCommandApproval     = "item/commandExecution/requestApproval"
	codexMethodFileChangeApproval  = "item/fileChange/requestApproval"
	codexMethodPermissionsApproval = "item/permissions/requestApproval"
	codexMethodExecApproval        = "execCommandApproval"
	codexMethodPatchApproval       = "applyPatchApproval"
)

// codexIsApprovalRequest reports whether a server request is one the
// approval relay handles. item/tool/requestUserInput is not: it asks for
// answers, not a decision, and stays declined.
func codexIsApprovalRequest(method string) bool {
	switch method {
	case codexMethodCommandApproval, codexMethodFileChangeApproval, codexMethodPermissionsApproval,
		codexMethodExecApproval, codexMethodPatchApproval:
		return true
	}
	return false
}

// codexLegacyDenied is the legacy ReviewDecision for a refusal. The schema
// has no bare "denied" string: denied is {denied: {rejection}}.
func codexLegacyDenied(reason string) map[string]any {
	if reason == "" {
		reason = "Denied in Eyrie."
	}
	return map[string]any{"denied": map[string]any{"rejection": reason}}
}

// codexApprovalRequest turns a server request into an ApprovalRequest.
// items holds the item/started payloads seen so far in the turn, by item
// id: a fileChange approval names only its item, so the paths and diff come
// from there.
func codexApprovalRequest(agent, method string, raw json.RawMessage, items map[string]map[string]any) ApprovalRequest {
	var p map[string]any
	_ = json.Unmarshal(raw, &p)
	str := func(k string) string { return codexMapString(p, k) }
	req := ApprovalRequest{
		// The pinned app-server protocol waits for a response or turn end;
		// it supplies no per-request approval timeout.
		WaitsForDecision: true,
		Agent:            agent,
		Reason:           str("reason"),
		CWD:              str("cwd"),
		Raw:              string(raw),
	}
	full := []string{ApprovalApprove, ApprovalApproveSession, ApprovalDeny}

	switch method {
	case codexMethodCommandApproval:
		req.Kind = ApprovalKindCommand
		req.ID = firstNonEmpty(str("approvalId"), str("itemId"))
		req.Command = str("command")
		item := items[str("itemId")]
		if req.Command == "" {
			req.Command = codexCommandText(item["command"])
		}
		if req.CWD == "" {
			req.CWD = codexMapString(item, "cwd")
		}
		req.Options = codexCommandOptions(p["availableDecisions"])
		if contains(req.Options, ApprovalApproveSession) {
			req.SessionScope = "Codex runs this and later prompts in the same session-scoped approval cache without asking (acceptForSession), until the thread ends."
		}
		switch {
		case codexMap(p, "networkApprovalContext") != nil:
			n := codexMap(p, "networkApprovalContext")
			req.Summary = fmt.Sprintf("network access to %s (%s)", codexMapString(n, "host"), codexMapString(n, "protocol"))
			if req.Command != "" {
				req.Summary += " for: " + req.Command
			}
		case str("kind") == "writeStdin":
			req.Summary = "write to a running terminal's stdin"
			if req.Command != "" {
				req.Summary += ": " + req.Command
			}
		default:
			req.Summary = "run: " + req.Command
		}
		if extra := codexPermissionSummary(codexMap(p, "additionalPermissions")); extra != "" {
			req.Summary += " (with " + extra + ")"
		}

	case codexMethodFileChangeApproval:
		req.Kind = ApprovalKindFileChange
		req.ID = str("itemId")
		req.Options = full
		req.SessionScope = "Codex applies later changes to the same files in this session without asking (acceptForSession)."
		item := items[str("itemId")]
		var actions []string
		req.Files, req.Diff, actions = codexItemChanges(item)
		if root := str("grantRoot"); root != "" {
			req.Summary = "write access under " + root
			req.SessionScope = "Codex applies later changes to the same files in this session without asking (acceptForSession). It asked for write access under " + root + " for the session; whether Codex honours that grant is marked unstable in its schema."
		} else {
			req.Summary = codexFilesSummary(req.Files)
		}
		if len(actions) > 0 {
			req.Summary += "; " + strings.Join(actions, "; ")
		}

	case codexMethodPermissionsApproval:
		req.Kind = ApprovalKindPermissions
		req.ID = str("itemId")
		req.Options = full
		req.SessionScope = "The grant lasts for the rest of the Codex session (scope: session), not just this turn."
		req.Summary = "grant " + firstNonEmpty(codexPermissionSummary(codexMap(p, "permissions")), "additional permissions")

	case codexMethodExecApproval:
		req.Kind = ApprovalKindCommand
		req.ID = firstNonEmpty(str("approvalId"), str("callId"))
		req.Command = codexCommandText(p["command"])
		req.Options = full
		req.SessionScope = "Codex approves later prompts in the same session-scoped approval cache without asking (approved_for_session)."
		req.Summary = "run: " + req.Command

	case codexMethodPatchApproval:
		req.Kind = ApprovalKindFileChange
		req.ID = str("callId")
		req.Options = full
		req.SessionScope = "Codex approves later prompts in the same session-scoped approval cache without asking (approved_for_session)."
		var actions []string
		req.Files, req.Diff, actions = codexPatchChanges(codexMap(p, "fileChanges"))
		if root := str("grantRoot"); root != "" {
			req.Summary = "write access under " + root
		} else {
			req.Summary = codexFilesSummary(req.Files)
		}
		if len(actions) > 0 {
			req.Summary += "; " + strings.Join(actions, "; ")
		}
	}
	req.Method = method
	req.Target = firstNonEmpty(str("threadId"), str("conversationId"), agent) + "/" + firstNonEmpty(str("turnId"), req.ID)
	req.Payload, _ = json.Marshal(struct {
		Method string
		Params json.RawMessage
		Item   map[string]any
	}{method, raw, items[str("itemId")]})
	// Escape only presentation text, after building the immutable runtime
	// binding. Dropping controls would hide characters in the actual action.
	req.Summary = codexApprovalDisplayText(req.Summary)
	req.Command = codexApprovalDisplayText(req.Command)
	req.CWD = codexApprovalDisplayText(req.CWD)
	req.Reason = codexApprovalDisplayText(req.Reason)
	req.SessionScope = codexApprovalDisplayText(req.SessionScope)
	req.Files = capFiles(req.Files)
	for i, file := range req.Files {
		req.Files[i] = codexApprovalDisplayText(file)
	}
	// Apply byte limits to the expanded display, not the smaller wire text.
	req.Diff = truncateApproval(codexApprovalDisplayText(req.Diff), ApprovalDiffLimit)
	req.Raw = truncateApproval(codexApprovalDisplayText(req.Raw), ApprovalRawLimit)
	return req
}

// Keep ordinary Unicode and multiline diffs readable, but make default
// ignorables and display controls visible. Cf alone misses variation selectors,
// combining grapheme joiners, fillers, and reserved invisible code points.
// Non-ASCII space separators and the Braille blank can also hide path bytes.
// Escape literal backslashes so they cannot impersonate generated rune escapes.
func codexApprovalDisplayText(s string) string {
	var out strings.Builder
	for _, r := range s {
		if r == '\\' {
			out.WriteString(`\\`)
		} else if codexApprovalBlank(r) || unicode.IsOneOf([]*unicode.RangeTable{unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point}, r) || (unicode.IsControl(r) && r != '\n' && r != '\t') || r == '\u2028' || r == '\u2029' {
			if r <= 0xffff {
				fmt.Fprintf(&out, `\u%04x`, r)
			} else {
				fmt.Fprintf(&out, `\U%08x`, r)
			}
		} else {
			out.WriteRune(r)
		}
	}
	return out.String()
}

// ASCII spaces stay readable as separators. Other visual blanks must be
// visible inside action text, and argv quoting must preserve their boundaries.
func codexApprovalBlank(r rune) bool {
	return (r != ' ' && unicode.Is(unicode.Zs, r)) || r == '\u2800'
}

// codexApprovalResponse maps a decision onto the method's response body.
func codexApprovalResponse(method string, raw json.RawMessage, d ApprovalDecision) map[string]any {
	var p map[string]any
	_ = json.Unmarshal(raw, &p)
	switch method {
	case codexMethodCommandApproval:
		offered := codexOfferedStrings(p["availableDecisions"])
		switch d.Decision {
		case ApprovalApprove:
			return map[string]any{"decision": "accept"}
		case ApprovalApproveSession:
			return map[string]any{"decision": "acceptForSession"}
		}
		// Deny: decline keeps the turn going. Only when Codex does not
		// offer decline and does offer cancel is cancel sent.
		if offered != nil && !offered["decline"] && offered["cancel"] {
			return map[string]any{"decision": "cancel"}
		}
		return map[string]any{"decision": "decline"}

	case codexMethodFileChangeApproval:
		switch d.Decision {
		case ApprovalApprove:
			return map[string]any{"decision": "accept"}
		case ApprovalApproveSession:
			return map[string]any{"decision": "acceptForSession"}
		}
		return map[string]any{"decision": "decline"}

	case codexMethodPermissionsApproval:
		requested := codexMap(p, "permissions")
		if requested == nil {
			requested = map[string]any{}
		}
		switch d.Decision {
		case ApprovalApprove:
			return map[string]any{"permissions": requested, "scope": "turn"}
		case ApprovalApproveSession:
			return map[string]any{"permissions": requested, "scope": "session"}
		}
		return map[string]any{"permissions": map[string]any{}, "scope": "turn"}

	case codexMethodExecApproval, codexMethodPatchApproval:
		switch d.Decision {
		case ApprovalApprove:
			return map[string]any{"decision": "approved"}
		case ApprovalApproveSession:
			return map[string]any{"decision": "approved_for_session"}
		}
		return map[string]any{"decision": codexLegacyDenied(d.Reason)}
	}
	return map[string]any{}
}

// codexCommandOptions maps availableDecisions onto Eyrie's options. Absent
// (null on older servers) means the plain three. Deny is always offered:
// decline or, failing that, cancel.
func codexCommandOptions(v any) []string {
	offered := codexOfferedStrings(v)
	if offered == nil {
		return []string{ApprovalApprove, ApprovalApproveSession, ApprovalDeny}
	}
	var out []string
	if offered["accept"] {
		out = append(out, ApprovalApprove)
	}
	if offered["acceptForSession"] {
		out = append(out, ApprovalApproveSession)
	}
	return append(out, ApprovalDeny)
}

// codexOfferedStrings returns the string decisions in availableDecisions,
// or nil when the field is absent. Object decisions (amendments) are left
// out: Eyrie does not send them.
func codexOfferedStrings(v any) map[string]bool {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	out := map[string]bool{}
	for _, d := range list {
		if s, ok := d.(string); ok {
			out[s] = true
		}
	}
	return out
}

// codexCommandText renders a command given as a string or an argv array.
func codexCommandText(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		parts := make([]string, 0, len(c))
		for _, a := range c {
			s, _ := a.(string)
			// Unicode punctuation and symbols can resemble shell syntax. Quote
			// their argument boundaries without maintaining a confusable list.
			if s == "" || strings.ContainsAny(s, " \t\n'\"$`\\|&;<>()*?#~!{}[]") || strings.ContainsFunc(s, func(r rune) bool {
				return codexApprovalBlank(r) || (r > unicode.MaxASCII && (unicode.IsPunct(r) || unicode.IsSymbol(r)))
			}) {
				// Use quote concatenation without a synthetic backslash, so the
				// display pass escapes only backslashes from the actual argument.
				s = "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
			}
			parts = append(parts, s)
		}
		return strings.Join(parts, " ")
	}
	return ""
}

// codexPermissionSummary describes a (Request|Additional|Granted)PermissionProfile.
func codexPermissionSummary(m map[string]any) string {
	if m == nil {
		return ""
	}
	var parts []string
	if n := codexMap(m, "network"); n != nil {
		if on, _ := n["enabled"].(bool); on {
			parts = append(parts, "network access")
		}
	}
	if fs := codexMap(m, "fileSystem"); fs != nil {
		if w := stringList(fs["write"]); len(w) > 0 {
			parts = append(parts, "write: "+strings.Join(w, ", "))
		}
		if r := stringList(fs["read"]); len(r) > 0 {
			parts = append(parts, "read: "+strings.Join(r, ", "))
		}
		if entries, _ := fs["entries"].([]any); len(entries) > 0 {
			var es []string
			for _, e := range entries {
				es = append(es, codexPermissionEntrySummary(e))
			}
			parts = append(parts, "filesystem: "+strings.Join(es, ", "))
		}
		if depth, ok := fs["globScanMaxDepth"]; ok && depth != nil {
			parts = append(parts, fmt.Sprintf("glob scan maximum depth: %v", depth))
		}
	}
	return strings.Join(parts, "; ")
}

// Keep literal paths and subpaths: cleaning them can hide a broader grant.
// Unknown shapes are called out instead of presenting a partial scope as complete.
func codexPermissionEntrySummary(entry any) string {
	em, _ := entry.(map[string]any)
	path := codexMap(em, "path")
	access := codexMapString(em, "access")
	parts := []string{firstNonEmpty(access, "access not specified")}
	complete := access == "read" || access == "write" || access == "deny"
	typ := codexMapString(path, "type")
	parts = append(parts, "type="+firstNonEmpty(typ, "unspecified"))
	for _, key := range []string{"path", "pattern", "subpath"} {
		if value := codexMapString(path, key); value != "" {
			parts = append(parts, fmt.Sprintf("%s=%q", key, value))
		}
	}
	switch typ {
	case "path":
		complete = complete && codexMapString(path, "path") != ""
	case "glob_pattern":
		complete = complete && codexMapString(path, "pattern") != ""
	case "special":
		v := codexMap(path, "value")
		kind := codexMapString(v, "kind")
		parts = append(parts, "kind="+firstNonEmpty(kind, "unspecified"))
		for _, key := range []string{"path", "subpath"} {
			if value := codexMapString(v, key); value != "" {
				parts = append(parts, fmt.Sprintf("%s=%q", key, value))
			}
		}
		switch kind {
		case "root":
			parts = append(parts, "entire filesystem")
		case "minimal", "project_roots", "tmpdir", "slash_tmp":
			parts = append(parts, "Codex resolves this special scope; exact paths are not provided")
		default:
			complete = false
		}
	default:
		complete = false
	}
	if !complete {
		parts = append(parts, "scope cannot be fully described")
	}
	return strings.Join(parts, " ")
}

// codexItemChanges reads paths, diffs and actions from a fileChange item.
// Keep every action outside Diff so display truncation cannot hide its path.
func codexItemChanges(item map[string]any) ([]string, string, []string) {
	changes, _ := item["changes"].([]any)
	var files []string
	var actions []string
	var diff strings.Builder
	for _, raw := range changes {
		c, _ := raw.(map[string]any)
		path := codexMapString(c, "path")
		if path == "" {
			continue
		}
		files = append(files, path)
		label := codexChangeKind(c["kind"])
		var move string
		if label == "update" {
			move = codexMapString(codexMap(c, "kind"), "move_path")
			if move != "" {
				label += ", move to " + move
				actions = append(actions, "move "+path+" to "+move)
			}
		}
		if move == "" {
			actions = append(actions, label+" "+path)
		}
		if d := codexMapString(c, "diff"); d != "" || move != "" {
			fmt.Fprintf(&diff, "--- %s (%s)\n%s\n", path, label, d)
		}
	}
	return files, diff.String(), actions
}

// codexChangeKind renders a fileChange kind (a string, or {type: ...}).
func codexChangeKind(v any) string {
	switch k := v.(type) {
	case string:
		return k
	case map[string]any:
		return codexMapString(k, "type")
	}
	return "change"
}

// codexPatchChanges reads applyPatchApproval fileChanges (path -> change).
// Actions remain visible even when earlier diffs exhaust the display limit.
func codexPatchChanges(m map[string]any) ([]string, string, []string) {
	files := make([]string, 0, len(m))
	for path := range m {
		files = append(files, path)
	}
	sort.Strings(files)
	var actions []string
	var diff strings.Builder
	for _, path := range files {
		c, _ := m[path].(map[string]any)
		switch codexMapString(c, "type") {
		case "add":
			actions = append(actions, "add "+path)
			fmt.Fprintf(&diff, "--- %s (new file)\n%s\n", path, codexMapString(c, "content"))
		case "delete":
			actions = append(actions, "delete "+path)
			fmt.Fprintf(&diff, "--- %s (delete)\n", path)
		case "update":
			label := "update"
			if mv := codexMapString(c, "move_path"); mv != "" {
				label = "update, move to " + mv
				actions = append(actions, "move "+path+" to "+mv)
			} else {
				actions = append(actions, "update "+path)
			}
			fmt.Fprintf(&diff, "--- %s (%s)\n%s\n", path, label, codexMapString(c, "unified_diff"))
		}
	}
	return files, diff.String(), actions
}

func codexFilesSummary(files []string) string {
	switch len(files) {
	case 0:
		return "change files (Codex did not list them)"
	case 1:
		return "change " + files[0]
	}
	shown := files
	if len(shown) > 3 {
		shown = shown[:3]
	}
	s := fmt.Sprintf("change %d files: %s", len(files), strings.Join(shown, ", "))
	if len(files) > 3 {
		s += ", …"
	}
	return s
}

func stringList(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, x := range list {
		if s, ok := x.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

func contains(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}
