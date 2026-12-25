package bridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Audacity88/eyrie-router/internal/approvals"
	"github.com/Audacity88/eyrie-router/internal/projectstate"
)

const statePrefix = "/bridge/v1/state/"

// StateAPI exposes Store reads and only Guard writes. Identity always comes
// from the per-request authentication performed by Server.wrap.
type StateAPI struct {
	store *projectstate.Store
	guard *projectstate.Guard
	// Set before serving only by cancellation tests.
	testBeforeApplyDecided func(*http.Request)
}

func NewStateAPI(store *projectstate.Store, guard *projectstate.Guard) *StateAPI {
	return &StateAPI{store: store, guard: guard}
}

// AttachState enables shared state before the listener starts. An incomplete
// attachment is treated as disabled rather than granting partial access.
func (s *Server) AttachState(api *StateAPI) {
	if api == nil || api.store == nil || api.guard == nil {
		s.state = nil
		return
	}
	if len(s.cfg.WorkRepositories) != 0 {
		api.guard.SetWorkMergeVerifier(workGitVerifier(s.cfg.WorkRepositories))
	}
	s.state = api
}

func isStatePath(path string) bool { return strings.HasPrefix(path, statePrefix) }

type stateRoute struct {
	label, method, project, section, decision string
	work, item, gate                          string
}

// parseStateRoute never cleans a path or uses it as a filesystem path. Split
// before unescaping so an encoded slash cannot add a route component.
func parseStateRoute(path string) (stateRoute, error) {
	var out stateRoute
	if !strings.HasPrefix(path, statePrefix) {
		return out, projectstate.ErrNotFound
	}
	parts := strings.Split(strings.TrimPrefix(path, statePrefix), "/")
	for i, part := range parts {
		decoded, err := url.PathUnescape(part)
		if err != nil || decoded == "" || decoded == "." || decoded == ".." || strings.Contains(decoded, "/") {
			return out, projectstate.ErrBadID
		}
		parts[i] = decoded
	}
	if parts[0] != "projects" {
		return out, projectstate.ErrNotFound
	}
	if len(parts) == 1 {
		out.label, out.method = "state.list", "GET"
		return out, nil
	}
	if err := projectstate.ValidateID(parts[1]); err != nil {
		return out, err
	}
	out.project = parts[1]
	if len(parts) == 2 {
		out.label, out.method = "state.get", "GET"
		return out, nil
	}
	switch parts[2] {
	case "work":
		return parseWorkRoute(out, parts[3:])
	case "version", "changes":
		if len(parts) == 3 {
			out.label, out.method = "state."+parts[2], "GET"
			return out, nil
		}
	case "open_items":
		if len(parts) == 3 {
			out.label, out.method = "state.open_item", "POST"
			return out, nil
		}
	case "decisions":
		if len(parts) == 3 {
			out.label, out.method = "state.decision", "POST"
			return out, nil
		}
		if len(parts) == 5 {
			if err := projectstate.ValidateID(parts[3]); err != nil {
				return out, err
			}
			out.decision = parts[3]
			switch parts[4] {
			case "request-decided":
				out.label, out.method = "state.request_decided", "POST"
				return out, nil
			case "apply-decided":
				out.label, out.method = "state.apply_decided", "POST"
				return out, nil
			}
		}
	case "owners":
		if len(parts) == 4 {
			switch parts[3] {
			case "request":
				out.label, out.method = "state.owners_request", "POST"
				return out, nil
			case "apply":
				out.label, out.method = "state.owners_apply", "POST"
				return out, nil
			}
		}
	case "sections":
		if len(parts) < 4 {
			break
		}
		end := len(parts)
		revert := parts[end-1] == "revert"
		if revert {
			end--
		}
		if end != 4 && end != 5 {
			break
		}
		out.section = strings.Join(parts[3:end], "/")
		if err := projectstate.ValidateSection(out.section); err != nil {
			return out, err
		}
		out.label, out.method = "state.put", "PUT"
		if revert {
			out.label, out.method = "state.revert", "POST"
		}
		return out, nil
	}
	return out, projectstate.ErrNotFound
}

func requestRouteLabel(r *http.Request) string {
	if isStatePath(r.URL.Path) {
		route, err := parseStateRoute(r.URL.EscapedPath())
		if err == nil {
			return route.label
		}
		return "other"
	}
	return routeLabel(r.URL.Path)
}

// decodeStateBody reads the capped body before decoding so even malformed or
// trailing input over the cap produces too_large. No parser error is exposed.
func decodeStateBody(w http.ResponseWriter, r *http.Request, dst any, optional bool) bool {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var oversized *http.MaxBytesError
		if errors.As(err, &oversized) {
			stateFail(w, projectstate.ErrTooLarge)
		} else {
			stateBadRequest(w)
		}
		return false
	}
	// encoding/json replaces invalid UTF-8 inside strings instead of rejecting
	// it. Check the original bytes before decoding can alter writable text.
	if !utf8.Valid(body) {
		stateBadRequest(w)
		return false
	}
	// JSON permits only these four whitespace bytes outside strings.
	body = bytes.Trim(body, " \t\r\n")
	if len(body) == 0 && optional {
		return true
	}
	if len(body) == 0 || body[0] != '{' {
		stateBadRequest(w)
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if dec.Decode(dst) != nil || dec.Decode(new(any)) != io.EOF {
		stateBadRequest(w)
		return false
	}
	return true
}

func stateBadRequest(w http.ResponseWriter) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request"})
}

type statePutBody struct {
	Body    *string `json:"body"`
	Summary string  `json:"summary"`
	BasedOn *uint64 `json:"based_on"`
}

func decodeStatePut(w http.ResponseWriter, r *http.Request) (statePutBody, bool) {
	var b statePutBody
	if !decodeStateBody(w, r, &b, false) {
		return b, false
	}
	if b.Body == nil || b.BasedOn == nil {
		stateBadRequest(w)
		return b, false
	}
	return b, true
}

type stateRevertBody struct {
	ToVersion *uint64 `json:"to_version"`
	BasedOn   *uint64 `json:"based_on"`
	Summary   string  `json:"summary"`
}

func decodeStateRevert(w http.ResponseWriter, r *http.Request) (stateRevertBody, bool) {
	var b stateRevertBody
	if !decodeStateBody(w, r, &b, false) {
		return b, false
	}
	if b.ToVersion == nil || b.BasedOn == nil {
		stateBadRequest(w)
		return b, false
	}
	return b, true
}

// preflightWrite preserves strict decoding before the read-only rights check.
// The wrapper restores this already-buffered body before handler admission.
func (api *StateAPI) preflightWrite(w http.ResponseWriter, r *http.Request, agent string) bool {
	route, err := parseStateRoute(r.URL.EscapedPath())
	if err != nil || r.Method != route.method {
		return true
	}
	switch route.label {
	case "state.put":
		if _, ok := decodeStatePut(w, r); !ok {
			return false
		}
	case "state.revert":
		if _, ok := decodeStateRevert(w, r); !ok {
			return false
		}
	default:
		return true
	}
	if err := api.guard.CheckWrite(r.Context(), agent, route.project, route.section, ""); err != nil {
		stateFail(w, err)
		return false
	}
	return true
}

func (api *StateAPI) serveHTTP(w http.ResponseWriter, r *http.Request, agent string) {
	route, err := parseStateRoute(r.URL.EscapedPath())
	if err != nil {
		stateFail(w, err)
		return
	}
	if route.work != "" {
		api.serveWork(w, r, agent, route)
		return
	}
	if r.Method != route.method {
		methodNotAllowed(w, route.method)
		return
	}
	ctx := r.Context()
	switch route.label {
	case "state.list":
		projects, err := api.store.ListProjects(ctx)
		if err != nil {
			stateFail(w, err)
			return
		}
		type listing struct {
			ID        string    `json:"id"`
			Title     string    `json:"title"`
			Version   uint64    `json:"version"`
			UpdatedAt time.Time `json:"updated_at"`
		}
		out := make([]listing, 0, len(projects))
		for _, p := range projects {
			out = append(out, listing{p.ID, p.Title, p.Version, p.UpdatedAt})
		}
		writeJSON(w, http.StatusOK, map[string]any{"projects": out})
	case "state.get":
		rec, err := api.store.Get(ctx, route.project)
		if err != nil {
			stateFail(w, err)
			return
		}
		etag := fmt.Sprintf(`"v%d"`, rec.Project.Version)
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if rec.Sections == nil {
			rec.Sections = []projectstate.Section{}
		}
		if rec.Recent == nil {
			rec.Recent = []projectstate.Change{}
		}
		writeJSON(w, http.StatusOK, rec)
	case "state.version":
		version, updated, err := api.store.Version(ctx, route.project)
		if err != nil {
			stateFail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"version": version, "updated_at": updated})
	case "state.changes":
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			stateBadRequest(w)
			return
		}
		var since uint64
		var limit int
		for _, name := range []string{"since", "limit"} {
			if vals, present := q[name]; present {
				if len(vals) != 1 || vals[0] == "" {
					stateBadRequest(w)
					return
				}
				if name == "since" {
					since, err = strconv.ParseUint(vals[0], 10, 64)
				} else {
					limit, err = strconv.Atoi(vals[0])
				}
				if err != nil || limit < 0 {
					stateBadRequest(w)
					return
				}
			}
		}
		changes, err := api.store.ChangesSince(ctx, route.project, since, limit)
		if err != nil {
			stateFail(w, err)
			return
		}
		if changes == nil {
			changes = []projectstate.Change{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"changes": changes})
	case "state.put":
		b, ok := decodeStatePut(w, r)
		if !ok {
			return
		}
		section, change, err := api.guard.PutSection(ctx, agent, projectstate.PutRequest{ProjectID: route.project, Section: route.section, Body: *b.Body, Summary: b.Summary, BasedOn: *b.BasedOn})
		stateSectionResult(w, section, change, err)
	case "state.revert":
		b, ok := decodeStateRevert(w, r)
		if !ok {
			return
		}
		section, change, err := api.guard.Revert(ctx, agent, projectstate.RevertRequest{ProjectID: route.project, Section: route.section, ToVersion: *b.ToVersion, BasedOn: *b.BasedOn, Summary: b.Summary})
		stateSectionResult(w, section, change, err)
	case "state.open_item", "state.decision":
		var b struct {
			Text string `json:"text"`
		}
		if !decodeStateBody(w, r, &b, false) {
			return
		}
		if route.label == "state.open_item" {
			section, change, err := api.guard.AppendOpenItem(ctx, agent, route.project, b.Text)
			stateSectionResult(w, section, change, err)
		} else {
			decision, err := api.guard.ProposeDecision(ctx, agent, route.project, b.Text)
			if err != nil {
				stateFail(w, err)
				return
			}
			writeJSON(w, http.StatusCreated, map[string]any{"decision": decision})
		}
	case "state.request_decided":
		if !decodeStateBody(w, r, &struct{}{}, true) {
			return
		}
		req, err := api.guard.RequestDecided(ctx, agent, route.project, route.decision)
		stateApprovalResult(w, req, err)
	case "state.apply_decided":
		var b struct {
			ApprovalID string `json:"approval_id"`
		}
		if !decodeStateBody(w, r, &b, false) {
			return
		}
		if b.ApprovalID == "" {
			stateBadRequest(w)
			return
		}
		if api.testBeforeApplyDecided != nil {
			api.testBeforeApplyDecided(r)
		}
		decision, err := api.guard.ApplyDecided(ctx, b.ApprovalID, agent, route.project, route.decision)
		if err != nil {
			stateFail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"decision": decision})
	case "state.owners_request", "state.owners_apply":
		// Distinct request types keep approval_id out of the request route.
		var target string
		var owners *[]string
		var approvalID string
		if route.label == "state.owners_request" {
			var b struct {
				Target string    `json:"target"`
				Owners *[]string `json:"owners"`
			}
			if !decodeStateBody(w, r, &b, false) {
				return
			}
			target, owners = b.Target, b.Owners
		} else {
			var b struct {
				ApprovalID string    `json:"approval_id"`
				Target     string    `json:"target"`
				Owners     *[]string `json:"owners"`
			}
			if !decodeStateBody(w, r, &b, false) {
				return
			}
			target, owners, approvalID = b.Target, b.Owners, b.ApprovalID
			if approvalID == "" {
				stateBadRequest(w)
				return
			}
		}
		if owners == nil {
			stateBadRequest(w)
			return
		}
		if route.label == "state.owners_request" {
			req, err := api.guard.RequestOwnerChange(ctx, agent, route.project, target, *owners)
			stateApprovalResult(w, req, err)
		} else {
			change, err := api.guard.ApplyOwnerChange(ctx, approvalID, agent, route.project, target, *owners)
			if err != nil {
				stateFail(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"change": change})
		}
	}
}

func stateSectionResult(w http.ResponseWriter, section projectstate.Section, change projectstate.Change, err error) {
	if err != nil {
		stateFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"section": section, "change": change})
}

func stateApprovalResult(w http.ResponseWriter, req approvals.Request, err error) {
	if err != nil {
		stateFail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"approval_id": req.ID, "expires_at": req.ExpiresAt})
}

// stateFail is the single error mapping boundary. It never returns error text,
// request values, credentials, or approval binding details.
func stateFail(w http.ResponseWriter, err error) {
	if errors.Is(err, projectstate.ErrRetrySameChange) {
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "retry_same_change"})
		return
	}
	if projectstate.IsTransient(err) {
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "busy"})
		return
	}
	var stale *projectstate.StaleError
	if errors.As(err, &stale) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "stale", "current": stale.Current})
		return
	}
	mappings := []struct {
		err    error
		status int
		code   string
	}{
		{projectstate.ErrUnauthorized, 401, "unauthorized"},
		{projectstate.ErrForbidden, 403, "forbidden"},
		{projectstate.ErrNoChange, 409, "no_change"},
		{projectstate.ErrNotFound, 404, "not_found"},
		{projectstate.ErrExists, 409, "exists"},
		{projectstate.ErrQuota, 429, "quota"},
		{projectstate.ErrApprovalQuota, 429, "approval_quota"},
		{projectstate.ErrBadID, 400, "bad_id"},
		{projectstate.ErrBadSection, 400, "bad_section"},
		{projectstate.ErrBadSummary, 400, "bad_summary"},
		{projectstate.ErrBadTitle, 400, "bad_title"},
		{projectstate.ErrBadBody, 400, "bad_body"},
		{projectstate.ErrTooLarge, 413, "too_large"},
		{projectstate.ErrSecretLike, 400, "secret_like"},
		{projectstate.ErrBadTransition, 409, "bad_transition"},
		{projectstate.ErrAlreadyClaimed, 409, "already_claimed"},
		{projectstate.ErrLeaseLost, 409, "lease_lost"},
		{projectstate.ErrStaleHead, 409, "stale_head"},
		{projectstate.ErrWorkStaleVersion, 409, "stale_version"},
		{projectstate.ErrRequestIDReused, 409, "request_id_reused"},
		{approvals.ErrNotApproved, 409, "not_approved"},
		{projectstate.ErrReconcile, 409, "reconcile"},
		{approvals.ErrAlreadyConsumed, 409, "already_consumed"},
		{approvals.ErrMismatch, 409, "approval_mismatch"},
		{approvals.ErrExpired, 410, "approval_expired"},
		{approvals.ErrNotFound, 404, "not_found"},
		{approvals.ErrNotPending, 409, "not_pending"},
		{approvals.ErrMalformed, 400, "malformed"},
	}
	for _, m := range mappings {
		if errors.Is(err, m.err) {
			if m.status == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "1")
			}
			writeJSON(w, m.status, map[string]string{"error": m.code})
			return
		}
	}
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
}
