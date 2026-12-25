package bridge

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Audacity88/eyrie-router/internal/projectstate"
)

// Work routes share the state wrapper's authentication, admission and budgets.
// The action label contains no client-supplied identifiers.
func parseWorkRoute(out stateRoute, parts []string) (stateRoute, error) {
	out.method = http.MethodPost
	switch len(parts) {
	case 0:
		out.work, out.method = "collection", "GET, POST"
	case 1:
		switch parts[0] {
		case "claim":
			out.work = "claim"
		case "events":
			out.work, out.method = "events", http.MethodGet
		default:
			if err := projectstate.ValidateID(parts[0]); err != nil {
				return out, err
			}
			out.item, out.work, out.method = parts[0], "item", "GET, PATCH"
		}
	case 2, 3:
		if err := projectstate.ValidateID(parts[0]); err != nil {
			return out, err
		}
		out.item = parts[0]
		if len(parts) == 2 {
			switch parts[1] {
			case "detail":
				// Explicit item access avoids collisions with the collection's
				// claim and events routes without reserving otherwise valid IDs.
				out.work, out.method = "item", "GET, PATCH"
			case "renew", "release", "submit", "block", "unblock", "send-back", "done", "merge":
				out.work = parts[1]
			}
		} else {
			switch parts[1] {
			case "gates":
				switch parts[2] {
				case "tests", "dow", "astra", "probe", "rubric", "accept", "merge_yes":
					out.work, out.gate = "gate", parts[2]
				}
			case "merge":
				if parts[2] == "begin" || parts[2] == "abort" {
					out.work = "merge/" + parts[2]
				}
			case "merge-yes", "lower-gates", "abort-dispatch":
				if parts[2] == "request" || parts[2] == "apply" {
					out.work = parts[1] + "/" + parts[2]
				}
			}
		}
	}
	if out.work == "" {
		return out, projectstate.ErrNotFound
	}
	out.label = "state.work." + strings.ReplaceAll(out.work, "/", ".")
	return out, nil
}

var workFields = map[string]string{
	"create":                 "id kind title spec acceptance skill_tags risky depends_on owner target_branch max_attempts",
	"claim":                  "item_id skill_tags lease_s lease_token",
	"renew":                  "epoch lease_token lease_s",
	"release":                "epoch lease_token",
	"submit":                 "epoch lease_token head branch",
	"gate":                   "submission head target_branch result detail",
	"edit":                   "kind title spec acceptance skill_tags risky depends_on target_branch gates_required reason",
	"block":                  "epoch lease_token reason",
	"unblock":                "",
	"send-back":              "reason",
	"done":                   "",
	"merge/begin":            "submission head target_branch target_tip",
	"merge":                  "dispatch_id merge_commit submission head target_branch target_tip",
	"merge/abort":            "dispatch_id reason",
	"merge-yes/request":      "submission head target_branch",
	"merge-yes/apply":        "approval_id",
	"lower-gates/request":    "gates_required risky",
	"lower-gates/apply":      "approval_id gates_required risky",
	"abort-dispatch/request": "dispatch_id",
	"abort-dispatch/apply":   "approval_id",
}

// Whitelist each operation before decoding into the shared store request. In
// particular, actor/from, client timestamps and versions are never accepted.
func decodeWorkBody(w http.ResponseWriter, r *http.Request, action string) (projectstate.WorkRequest, bool) {
	var req projectstate.WorkRequest
	data, err := io.ReadAll(r.Body)
	if err != nil {
		stateFail(w, projectstate.ErrBadBody)
		return req, false
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' || !utf8.Valid(data) {
		stateFail(w, projectstate.ErrBadBody)
		return req, false
	}
	var fields map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(data))
	if dec.Decode(&fields) != nil || dec.Decode(new(any)) != io.EOF {
		stateFail(w, projectstate.ErrBadBody)
		return req, false
	}
	// Preserve the complete canonical body before duration clamping and typed
	// decoding can collapse distinct requests into the same Go value.
	var canonicalBody any
	canonicalDecoder := json.NewDecoder(bytes.NewReader(data))
	canonicalDecoder.UseNumber()
	if canonicalDecoder.Decode(&canonicalBody) != nil {
		stateFail(w, projectstate.ErrBadBody)
		return req, false
	}
	canonical, _ := json.Marshal(canonicalBody)
	bodyHash := sha256.Sum256(canonical)
	allowed := " " + workFields[action] + " request_id "
	for field := range fields {
		if !strings.Contains(allowed, " "+field+" ") {
			stateFail(w, projectstate.ErrBadBody)
			return req, false
		}
	}
	// Lease durations are clamped before converting to the store's signed
	// seconds. JSON integers beyond int64 must not wrap into a short lease.
	if raw, present := fields["lease_s"]; present {
		var number json.Number
		numberDecoder := json.NewDecoder(bytes.NewReader(raw))
		numberDecoder.UseNumber()
		var value any
		if numberDecoder.Decode(&value) != nil {
			stateFail(w, projectstate.ErrBadBody)
			return req, false
		}
		var numeric bool
		number, numeric = value.(json.Number)
		if !numeric || strings.ContainsAny(string(number), ".eE") {
			stateFail(w, projectstate.ErrBadBody)
			return req, false
		}
		seconds, parseErr := strconv.ParseInt(string(number), 10, 64)
		if parseErr != nil {
			seconds = math.MaxInt64
			if strings.HasPrefix(string(number), "-") {
				seconds = math.MinInt64
			}
		}
		fields["lease_s"], _ = json.Marshal(seconds)
		data, _ = json.Marshal(fields)
	}
	dec = json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || req.RequestID == "" || len(req.RequestID) > 64 {
		stateFail(w, projectstate.ErrBadBody)
		return req, false
	}
	req.BodySHA256 = hex.EncodeToString(bodyHash[:])
	if action != "create" && action != "claim" && action != "renew" && action != "release" && action != "submit" && !(action == "block" && req.LeaseToken != "") {
		version, ok := workIfMatch(r.Header.Get("If-Match"))
		if !ok {
			stateFail(w, projectstate.ErrWorkStaleVersion)
			return req, false
		}
		req.Version = version
	}
	return req, true
}

func workIfMatch(value string) (int64, bool) {
	if len(value) < 4 || !strings.HasPrefix(value, `"w`) || value[len(value)-1] != '"' {
		return 0, false
	}
	digits := value[2 : len(value)-1]
	if digits == "" || digits[0] == '0' {
		return 0, false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(digits, 10, 64)
	return v, err == nil && v > 0
}

func (api *StateAPI) serveWork(w http.ResponseWriter, r *http.Request, agent string, route stateRoute) {
	action := route.work
	if action == "collection" {
		switch r.Method {
		case http.MethodGet:
			action = "list"
		case http.MethodPost:
			action = "create"
		default:
			methodNotAllowed(w, "GET, POST")
			return
		}
	} else if action == "item" {
		switch r.Method {
		case http.MethodGet:
			action = "show"
		case http.MethodPatch:
			action = "edit"
		default:
			methodNotAllowed(w, "GET, PATCH")
			return
		}
	} else if r.Method != route.method {
		methodNotAllowed(w, route.method)
		return
	}
	ctx := r.Context()
	switch action {
	case "list":
		query, err := parseWorkQuery(r, "status tag claimant")
		if err != nil {
			stateFail(w, err)
			return
		}
		items, err := api.store.ListWorkSummaries(ctx, route.project, projectstate.WorkFilter{Status: query.Get("status"), Tag: query.Get("tag"), Claimant: query.Get("claimant")})
		if err != nil {
			stateFail(w, err)
			return
		}
		if items == nil {
			items = []projectstate.WorkSummary{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
	case "show":
		record, err := api.store.GetWork(ctx, route.project, route.item)
		if err != nil {
			stateFail(w, err)
			return
		}
		etag := fmt.Sprintf(`"w%d"`, record.Item.Version)
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		writeJSON(w, http.StatusOK, record)
	case "events":
		query, err := parseWorkQuery(r, "since limit")
		if err != nil {
			stateFail(w, err)
			return
		}
		var since int64
		var limit int
		if query.Has("since") {
			since, err = strconv.ParseInt(query.Get("since"), 10, 64)
		}
		if err != nil || since < 0 {
			stateFail(w, projectstate.ErrBadBody)
			return
		}
		if query.Has("limit") {
			limit, err = strconv.Atoi(query.Get("limit"))
		}
		if err != nil || limit < 0 {
			stateFail(w, projectstate.ErrBadBody)
			return
		}
		events, err := api.store.WorkEvents(ctx, route.project, since, limit)
		if err != nil {
			stateFail(w, err)
			return
		}
		if events == nil {
			events = []projectstate.WorkEvent{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"events": events})
	default:
		req, ok := decodeWorkBody(w, r, action)
		if !ok {
			return
		}
		if strings.HasSuffix(action, "/request") {
			approval, err := api.guard.RequestWorkApproval(ctx, agent, route.project, route.item, action, req)
			stateApprovalResult(w, approval, err)
			return
		}
		item, err := api.guard.Work(ctx, agent, route.project, route.item, action, route.gate, req)
		if err != nil {
			stateFail(w, err)
			return
		}
		w.Header().Set("ETag", fmt.Sprintf(`"w%d"`, item.Version))
		status := http.StatusOK
		if action == "create" {
			status = http.StatusCreated
		}
		response := map[string]any{"item": item}
		if action == "claim" {
			response["epoch"], response["lease_expires_at"] = item.Epoch, item.LeaseExpiresAt
		}
		if action == "merge/begin" {
			response["dispatch_id"] = item.DispatchID
		}
		writeJSON(w, status, response)
	}
}

func parseWorkQuery(r *http.Request, names string) (url.Values, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, projectstate.ErrBadBody
	}
	for key, values := range query {
		if !strings.Contains(" "+names+" ", " "+key+" ") || len(values) != 1 || values[0] == "" {
			return nil, projectstate.ErrBadBody
		}
	}
	return query, nil
}
