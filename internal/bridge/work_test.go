package bridge

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/approvals"
	"github.com/Audacity88/eyrie-router/internal/projectstate"
)

func workHTTPToken(t *testing.T) string {
	t.Helper()
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		t.Fatal(err)
	}
	return "eyl_" + base64.RawURLEncoding.EncodeToString(secret[:])
}
func workHTTPGrant(t *testing.T, f *stateFixture, target string, agents ...string) {
	t.Helper()
	ctx := context.Background()
	r, err := f.guard.RequestOwnerChange(ctx, "owner-bot", stateTestProject, target, agents)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.appr.Decide(ctx, r.ID, true, "dan", approvals.ViaLocalUI); err != nil {
		t.Fatal(err)
	}
	if _, err = f.guard.ApplyOwnerChange(ctx, r.ID, "owner-bot", stateTestProject, target, agents); err != nil {
		t.Fatal(err)
	}
}
func workHTTP(t *testing.T, f *stateFixture, method, suffix, key, body string, version int64) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, stateProjectPath+"/work"+suffix, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:4321"
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	if version > 0 {
		r.Header.Set("If-Match", fmt.Sprintf(`"w%d"`, version))
	}
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, r)
	return w
}
func workHTTPCreate(t *testing.T, f *stateFixture, id string) projectstate.WorkItem {
	t.Helper()
	body := fmt.Sprintf(`{"request_id":%q,"id":%q,"kind":"code","title":"Queue item","spec":"Build it","acceptance":"Tests pass","owner":"owner-bot","target_branch":"main"}`, "create-"+id, id)
	w := workHTTP(t, f, "POST", "", f.owner, body, 0)
	stateWantStatus(t, w, 201)
	var out struct {
		Item projectstate.WorkItem `json:"item"`
	}
	stateDecode(t, w, &out)
	return out.Item
}

func TestWorkRoutesAuthAndDecoding(t *testing.T) {
	f := newStateFixture(t)
	workHTTPGrant(t, f, "work", "owner-bot")
	stateWantStatus(t, workHTTP(t, f, "GET", "", "", "", 0), 401)
	stateWantStatus(t, workHTTP(t, f, "GET", "", testToken, "", 0), 401)
	stateWantStatus(t, workHTTP(t, f, "GET", "", f.reader, "", 0), 200)
	for _, body := range []string{`[]`, `null`, `{}`, `{} {}`, `{"request_id":"bad","actor":"dan"}`, `{"request_id":"bad","from":"dan"}`, `{"request_id":"bad","version":1}`} {
		stateWantStatus(t, workHTTP(t, f, "POST", "", f.owner, body, 0), 400)
	}
	stateWantStatus(t, workHTTP(t, f, "POST", "", f.owner, `{"request_id":"large","spec":"`+strings.Repeat("a", maxStateBodyBytes)+`"}`, 0), 413)
	// Use another principal after the body checks to keep this test independent
	// of the production burst limit.
	stateWantStatus(t, workHTTP(t, f, "GET", "/a%2Fb", f.reader, "", 0), 400)
	stateWantStatus(t, workHTTP(t, f, "GET", "/../item", f.reader, "", 0), 400)
	stateWantStatus(t, workHTTP(t, f, "GET", "?status=open&status=claimed", f.reader, "", 0), 400)
	stateWantStatus(t, workHTTP(t, f, "GET", "?unknown=x", f.reader, "", 0), 400)
	item := workHTTPCreate(t, f, "routes")
	w := workHTTP(t, f, "GET", "/routes", f.reader, "", 0)
	stateWantStatus(t, w, 200)
	if w.Header().Get("ETag") != fmt.Sprintf(`"w%d"`, item.Version) {
		t.Fatalf("ETag %q", w.Header().Get("ETag"))
	}
	stateWantStatus(t, workHTTP(t, f, "PATCH", "/routes", f.owner, `{"request_id":"edit","spec":"New spec"}`, 0), 409)
	stateWantStatus(t, workHTTP(t, f, "GET", "/routes/done", f.reader, "", 0), 405)
	stateWantStatus(t, workHTTP(t, f, "GET", "/missing", f.reader, "", 0), 404)
	log, err := os.ReadFile(f.logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(log), "New spec") || strings.Contains(string(log), "Build it") || strings.Contains(string(log), f.owner) {
		t.Fatal("access log includes request content or credential")
	}
}

func TestWorkRoutesErrorVocabulary(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{projectstate.ErrAlreadyClaimed, 409, "already_claimed"},
		{projectstate.ErrLeaseLost, 409, "lease_lost"},
		{projectstate.ErrStaleHead, 409, "stale_head"},
		{projectstate.ErrWorkStaleVersion, 409, "stale_version"},
		{projectstate.ErrRequestIDReused, 409, "request_id_reused"},
		{projectstate.ErrBadTransition, 409, "bad_transition"},
		{projectstate.ErrRetrySameChange, 503, "retry_same_change"},
		{projectstate.ErrBusy, 503, "busy"},
		{projectstate.ErrQuota, 429, "quota"},
		{projectstate.ErrForbidden, 403, "forbidden"},
		{projectstate.ErrNotFound, 404, "not_found"},
		{projectstate.ErrReconcile, 409, "reconcile"},
		{approvals.ErrMismatch, 409, "approval_mismatch"},
		{approvals.ErrExpired, 410, "approval_expired"},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			w := httptest.NewRecorder()
			stateFail(w, fmt.Errorf("wrapped: %w", tc.err))
			stateWantStatus(t, w, tc.status)
			var out map[string]string
			stateDecode(t, w, &out)
			if out["error"] != tc.code {
				t.Fatalf("got %q", out["error"])
			}
			if (tc.status == 503 || tc.status == 429) && w.Header().Get("Retry-After") != "1" {
				t.Fatal("missing bounded retry hint")
			}
		})
	}
}

func TestWorkRoutesCollectionNamesRemainAccessible(t *testing.T) {
	for _, id := range []string{"claim", "events", "detail", "item"} {
		t.Run(id, func(t *testing.T) {
			f := newStateFixture(t)
			workHTTPGrant(t, f, "work", "owner-bot")
			item := workHTTPCreate(t, f, id)
			path := "/" + id + "/detail"
			w := workHTTP(t, f, "GET", path, f.reader, "", 0)
			stateWantStatus(t, w, 200)
			var record projectstate.WorkRecord
			stateDecode(t, w, &record)
			if record.Item.ID != id || w.Header().Get("ETag") != fmt.Sprintf(`"w%d"`, item.Version) {
				t.Fatal("item detail did not return the requested item and version")
			}
			w = workHTTP(t, f, "PATCH", path, f.owner, `{"request_id":"edit","spec":"Updated spec"}`, item.Version)
			stateWantStatus(t, w, 200)
			w = workHTTP(t, f, "GET", path, f.reader, "", 0)
			stateWantStatus(t, w, 200)
			stateDecode(t, w, &record)
			if record.Item.Spec != "Updated spec" || record.Item.Version != item.Version+1 {
				t.Fatal("item edit was not visible through detail route")
			}
			stateWantStatus(t, workHTTP(t, f, "GET", "/events", f.reader, "", 0), 200)
			body := fmt.Sprintf(`{"request_id":"claim-item","item_id":%q,"lease_token":%q}`, id, workHTTPToken(t))
			stateWantStatus(t, workHTTP(t, f, "POST", "/claim", f.owner, body, 0), 200)
		})
	}
}

func TestWorkA11_ForgedActorRejected(t *testing.T) {
	f := newStateFixture(t)
	// Use a server-owned clock so expiry can be tested without waiting 30 min.
	var now atomic.Int64
	now.Store(time.Now().UnixMilli())
	store, err := projectstate.Open(filepath.Join(t.TempDir(), "work.db"), projectstate.Options{Now: func() time.Time { return time.UnixMilli(now.Load()) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	f.store, f.guard = store, projectstate.NewGuard(store, f.appr)
	f.owner, err = store.RegisterAgent(context.Background(), "owner-bot")
	if err != nil {
		t.Fatal(err)
	}
	f.reader, err = store.RegisterAgent(context.Background(), "reader-bot")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.CreateProject(context.Background(), stateTestProject, "Work", "dan"); err != nil {
		t.Fatal(err)
	}
	f.srv.AttachState(NewStateAPI(store, f.guard))
	workHTTPGrant(t, f, "work", "owner-bot", "reader-bot")
	item := workHTTPCreate(t, f, "actor")
	for _, field := range []string{"actor", "from"} {
		body := fmt.Sprintf(`{"request_id":%q,"reason":"forgery",%q:"dan"}`, field, field)
		stateWantStatus(t, workHTTP(t, f, "POST", "/actor/block", f.owner, body, item.Version), 400)
	}
	record, err := store.GetWork(context.Background(), stateTestProject, "actor")
	if err != nil || record.Item.Version != item.Version {
		t.Fatalf("forgery changed item: version %d err %v", record.Item.Version, err)
	}
	token := workHTTPToken(t)
	body := fmt.Sprintf(`{"request_id":"claim-actor","item_id":"actor","lease_token":%q}`, token)
	w := workHTTP(t, f, "POST", "/claim", f.owner, body, 0)
	stateWantStatus(t, w, 200)
	var claimed struct {
		Item projectstate.WorkItem `json:"item"`
	}
	stateDecode(t, w, &claimed)
	if strings.Contains(w.Body.String(), token) {
		t.Fatal("claim response leaked token")
	}
	if err = store.RevokeAgent(context.Background(), "owner-bot"); err != nil {
		t.Fatal(err)
	}
	body = fmt.Sprintf(`{"request_id":"renew-revoked","epoch":%d,"lease_token":%q}`, claimed.Item.Epoch, token)
	stateWantStatus(t, workHTTP(t, f, "POST", "/actor/renew", f.owner, body, 0), 401)
	now.Store(claimed.Item.LeaseExpiresAt)
	body = fmt.Sprintf(`{"request_id":"takeover","item_id":"actor","lease_token":%q}`, workHTTPToken(t))
	w = workHTTP(t, f, "POST", "/claim", f.reader, body, 0)
	stateWantStatus(t, w, 200)
	var takeover struct {
		Item projectstate.WorkItem `json:"item"`
	}
	stateDecode(t, w, &takeover)
	if takeover.Item.Epoch != claimed.Item.Epoch+1 || takeover.Item.Claimant != "reader-bot" {
		t.Fatal("revoked lease was not reclaimed at expiry")
	}
	data, err := os.ReadFile(f.logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), token) {
		t.Fatal("lease token reached access log")
	}
}

func TestWorkIfMatch(t *testing.T) {
	for _, bad := range []string{"", `w1`, `"v1"`, `"w0"`, `"w01"`, `"w-1"`, `"w+1"`, `W/"w1"`, `"w1", "w2"`, `"w9223372036854775808"`} {
		if _, ok := workIfMatch(bad); ok {
			t.Fatalf("accepted %q", bad)
		}
	}
	if n, ok := workIfMatch(`"w12"`); !ok || n != 12 {
		t.Fatal("valid work ETag refused")
	}
}

func TestWorkRouteTemplates(t *testing.T) {
	for action := range workFields {
		suffix := "/item/" + action
		switch action {
		case "create":
			suffix = ""
		case "claim":
			suffix = "/claim"
		case "edit":
			suffix = "/item"
		case "gate":
			suffix = "/item/gates/tests"
		}
		route, err := parseStateRoute(stateProjectPath + "/work" + suffix)
		if err != nil || route.work == "" || strings.Contains(route.label, "item/") {
			t.Fatalf("route %q: %+v, %v", action, route, err)
		}
	}
	for _, suffix := range []string{"/item/gates/unknown", "/item/merge/unknown", "/item/merge/abort/trailing"} {
		if _, err := parseStateRoute(stateProjectPath + "/work" + suffix); !errors.Is(err, projectstate.ErrNotFound) {
			t.Fatalf("route %q: %v", suffix, err)
		}
	}
}

func TestWorkSecretScanThroughRoute(t *testing.T) {
	f := newStateFixture(t)
	workHTTPGrant(t, f, "work", "owner-bot")
	token := workHTTPToken(t)
	data, _ := json.Marshal(map[string]any{"request_id": "secret", "id": "secret", "kind": "code", "title": "Secret refusal", "spec": token, "acceptance": "pass", "owner": "owner-bot", "target_branch": "main"})
	w := workHTTP(t, f, "POST", "", f.owner, string(data), 0)
	stateWantStatus(t, w, http.StatusBadRequest)
	if !strings.Contains(w.Body.String(), "secret_like") {
		t.Fatal("secret scan error vocabulary changed")
	}
}

func TestWorkLeaseDurationDecode(t *testing.T) {
	for _, duration := range []string{"-1", "0", "9223372036854775807", "9223372036854775808", "-9223372036854775809"} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(`{"request_id":"duration","lease_s":`+duration+`}`))
		w := httptest.NewRecorder()
		_, ok := decodeWorkBody(w, r, "claim")
		if !ok {
			t.Fatalf("integer duration %s refused: %s", duration, w.Body.String())
		}
	}
	for _, duration := range []string{`"100"`, "null", "true", "1.5", "1e2"} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(`{"request_id":"duration","lease_s":`+duration+`}`))
		if _, ok := decodeWorkBody(httptest.NewRecorder(), r, "claim"); ok {
			t.Fatalf("noninteger duration %s accepted", duration)
		}
	}
}

func TestWorkA13_UntrustedHTMLRemainsLiteral(t *testing.T) {
	f := newStateFixture(t)
	workHTTPGrant(t, f, "work", "owner-bot")
	workHTTPGrant(t, f, "gate:tests", "reader-bot")
	untrusted := `<script>alert("work")</script><img src=x onerror=alert(1)> [link](javascript:alert(1))`
	data, _ := json.Marshal(map[string]any{"request_id": "html-create", "id": "html", "kind": "code", "title": "HTML stays data", "spec": untrusted, "acceptance": "literal data", "owner": "owner-bot", "target_branch": "main"})
	w := workHTTP(t, f, "POST", "", f.owner, string(data), 0)
	stateWantStatus(t, w, 201)
	if strings.Contains(w.Body.String(), "<script>") || !strings.Contains(w.Body.String(), `\u003cscript\u003e`) {
		t.Fatal("response did not HTML-escape untrusted text")
	}
	var out struct {
		Item projectstate.WorkItem `json:"item"`
	}
	stateDecode(t, w, &out)
	if out.Item.Spec != untrusted {
		t.Fatal("untrusted source was interpreted or changed")
	}
	token := workHTTPToken(t)
	data, _ = json.Marshal(map[string]any{"request_id": "html-claim", "item_id": "html", "lease_token": token})
	w = workHTTP(t, f, "POST", "/claim", f.owner, string(data), 0)
	stateWantStatus(t, w, 200)
	stateDecode(t, w, &out)
	data, _ = json.Marshal(map[string]any{"request_id": "html-submit", "epoch": out.Item.Epoch, "lease_token": token, "head": strings.Repeat("a", 40), "branch": "work/html"})
	w = workHTTP(t, f, "POST", "/html/submit", f.owner, string(data), 0)
	stateWantStatus(t, w, 200)
	stateDecode(t, w, &out)
	data, _ = json.Marshal(map[string]any{"request_id": "html-gate", "submission": out.Item.Submission, "head": out.Item.Head, "result": "pass", "detail": untrusted})
	w = workHTTP(t, f, "POST", "/html/gates/tests", f.reader, string(data), out.Item.Version)
	stateWantStatus(t, w, 200)
	w = workHTTP(t, f, "GET", "/html", f.reader, "", 0)
	stateWantStatus(t, w, 200)
	if strings.Contains(w.Body.String(), "<script>") || !strings.Contains(w.Header().Get("Content-Type"), "application/json") {
		t.Fatal("HTML escaped the JSON data boundary")
	}
	var record projectstate.WorkRecord
	stateDecode(t, w, &record)
	if len(record.Gates) != 1 || record.Gates[0].Detail != untrusted {
		t.Fatal("gate detail did not remain literal data")
	}
	w = workHTTP(t, f, "GET", "?status=in_review", f.reader, "", 0)
	stateWantStatus(t, w, 200)
	var listing struct {
		Items []projectstate.WorkSummary `json:"items"`
	}
	stateDecode(t, w, &listing)
	if len(listing.Items) != 1 || listing.Items[0].ID != "html" || listing.Items[0].Gates["tests"] != "pass" || listing.Items[0].Gates["astra"] != "pending" {
		t.Fatal("list did not summarize current gate results")
	}
	if strings.Contains(w.Body.String(), "script") || strings.Contains(w.Body.String(), `"spec"`) || strings.Contains(w.Body.String(), `"detail"`) {
		t.Fatal("list includes full specs or gate report bodies")
	}
}

func TestWorkDoWGateOwnership(t *testing.T) {
	f := newStateFixture(t)
	workHTTPGrant(t, f, "work", "owner-bot")
	workHTTPGrant(t, f, "gate:tests", "reader-bot")
	item := workHTTPCreate(t, f, "dow-card")
	token := workHTTPToken(t)
	body, _ := json.Marshal(map[string]any{"request_id": "dow-claim", "item_id": item.ID, "lease_token": token})
	w := workHTTP(t, f, "POST", "/claim", f.owner, string(body), 0)
	stateWantStatus(t, w, 200)
	var out struct {
		Item projectstate.WorkItem `json:"item"`
	}
	stateDecode(t, w, &out)
	body, _ = json.Marshal(map[string]any{"request_id": "dow-submit", "epoch": out.Item.Epoch, "lease_token": token, "head": strings.Repeat("a", 40), "branch": "work/" + item.ID})
	w = workHTTP(t, f, "POST", "/dow-card/submit", f.owner, string(body), 0)
	stateWantStatus(t, w, 200)
	stateDecode(t, w, &out)
	body, _ = json.Marshal(map[string]any{"request_id": "dow-gate", "submission": out.Item.Submission, "head": out.Item.Head, "result": "pass", "detail": "DoW checked"})
	w = workHTTP(t, f, "POST", "/dow-card/gates/dow", f.reader, string(body), out.Item.Version)
	stateWantStatus(t, w, http.StatusForbidden)
	workHTTPGrant(t, f, "gate:dow", "reader-bot")
	w = workHTTP(t, f, "POST", "/dow-card/gates/dow", f.reader, string(body), out.Item.Version)
	stateWantStatus(t, w, http.StatusOK)
	w = workHTTP(t, f, "GET", "/dow-card/detail", f.reader, "", 0)
	stateWantStatus(t, w, http.StatusOK)
	var record projectstate.WorkRecord
	stateDecode(t, w, &record)
	if len(record.Gates) != 1 || record.Gates[0].Gate != "dow" || record.Gates[0].ByAgent != "reader-bot" || record.Gates[0].Head != out.Item.Head || record.Gates[0].Submission != out.Item.Submission {
		t.Fatal("DoW route did not retain its gate owner and exact artifact")
	}
	w = workHTTP(t, f, "GET", "?status=in_review", f.reader, "", 0)
	stateWantStatus(t, w, http.StatusOK)
	var listing struct {
		Items []projectstate.WorkSummary `json:"items"`
	}
	stateDecode(t, w, &listing)
	if len(listing.Items) != 1 || listing.Items[0].Gates["dow"] != "pass" || listing.Items[0].Gates["tests"] != "pending" {
		t.Fatal("DoW and tests verdicts were not summarized independently")
	}
}

func TestWorkCanonicalBodyFingerprint(t *testing.T) {
	decode := func(body string) projectstate.WorkRequest {
		t.Helper()
		r := httptest.NewRequest("POST", "/", strings.NewReader(body))
		req, ok := decodeWorkBody(httptest.NewRecorder(), r, "claim")
		if !ok {
			t.Fatal("valid claim body refused")
		}
		return req
	}
	a := decode(`{"request_id":"same","lease_s":9223372036854775808}`)
	b := decode(`{"lease_s":9223372036854775809,"request_id":"same"}`)
	if a.LeaseS != b.LeaseS || a.BodySHA256 == b.BodySHA256 {
		t.Fatal("overflow normalization hid distinct operation bodies")
	}
	c := decode(`{ "lease_s":9223372036854775808, "request_id":"same" }`)
	if a.BodySHA256 != c.BodySHA256 {
		t.Fatal("canonical body differs only by object order or whitespace")
	}
}

func TestWorkReadOnlyEmptyPatchRefused(t *testing.T) {
	f := newStateFixture(t)
	workHTTPGrant(t, f, "work", "owner-bot")
	item := workHTTPCreate(t, f, "empty-patch")
	for index, body := range []string{`{"request_id":"reader-empty"}`, `{"request_id":"reader-same-kind","kind":"code"}`, `{"request_id":"reader-same-target","target_branch":"main"}`} {
		w := workHTTP(t, f, "PATCH", "/empty-patch", f.reader, body, item.Version)
		if w.Code < 400 || w.Code >= 500 {
			t.Fatalf("empty or same-only reader edit %d status %d", index, w.Code)
		}
	}
	record, err := f.store.GetWork(context.Background(), stateTestProject, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if record.Item.Version != item.Version || len(record.Events) != 1 {
		t.Fatal("refused reader no-op edits advanced state")
	}
}

func TestWorkNoncodeBranchSecretRefused(t *testing.T) {
	f := newStateFixture(t)
	workHTTPGrant(t, f, "work", "owner-bot")
	data, _ := json.Marshal(map[string]any{"request_id": "noncode-create", "id": "noncode-secret", "kind": "noncode", "title": "Noncode deliverable", "spec": "Deliver report", "acceptance": "Reviewed", "owner": "owner-bot"})
	w := workHTTP(t, f, "POST", "", f.owner, string(data), 0)
	stateWantStatus(t, w, 201)
	token := workHTTPToken(t)
	data, _ = json.Marshal(map[string]any{"request_id": "noncode-claim", "item_id": "noncode-secret", "lease_token": token})
	w = workHTTP(t, f, "POST", "/claim", f.owner, string(data), 0)
	stateWantStatus(t, w, 200)
	var out struct {
		Item projectstate.WorkItem `json:"item"`
	}
	stateDecode(t, w, &out)
	data, _ = json.Marshal(map[string]any{"request_id": "noncode-submit", "epoch": out.Item.Epoch, "lease_token": token, "head": strings.Repeat("a", 64), "branch": workHTTPToken(t)})
	w = workHTTP(t, f, "POST", "/noncode-secret/submit", f.owner, string(data), 0)
	stateWantStatus(t, w, 400)
	record, err := f.store.GetWork(context.Background(), stateTestProject, out.Item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if record.Item.Version != out.Item.Version || record.Item.Status != "claimed" || record.Item.Branch != "" {
		t.Fatal("noncode branch credential persisted or changed the lease")
	}
}

func TestWorkMergeRepeatedMetadataMustMatch(t *testing.T) {
	f := newStateFixture(t)
	workHTTPGrant(t, f, "work", "owner-bot")
	for _, target := range []string{"gate:tests", "gate:dow", "gate:astra", "merge"} {
		workHTTPGrant(t, f, target, "reader-bot")
	}
	var verified atomic.Bool
	f.guard.SetWorkMergeVerifier(func(context.Context, string, string, string, string) error { verified.Store(true); return nil })
	item := workHTTPCreate(t, f, "merge-metadata")
	token := workHTTPToken(t)
	transition := func(key, suffix string, body map[string]any, version int64) projectstate.WorkItem {
		t.Helper()
		data, _ := json.Marshal(body)
		w := workHTTP(t, f, "POST", suffix, key, string(data), version)
		stateWantStatus(t, w, 200)
		var out struct {
			Item projectstate.WorkItem `json:"item"`
		}
		stateDecode(t, w, &out)
		return out.Item
	}
	item = transition(f.owner, "/claim", map[string]any{"request_id": "metadata-claim", "item_id": item.ID, "lease_token": token}, 0)
	item = transition(f.owner, "/merge-metadata/submit", map[string]any{"request_id": "metadata-submit", "epoch": item.Epoch, "lease_token": token, "head": strings.Repeat("a", 40), "branch": "work/" + item.ID}, 0)
	for _, gate := range []string{"tests", "dow", "astra", "merge_yes"} {
		item = transition(f.reader, "/merge-metadata/gates/"+gate, map[string]any{"request_id": "metadata-gate-" + gate, "submission": item.Submission, "head": item.Head, "target_branch": item.TargetBranch, "result": "pass"}, item.Version)
	}
	tip := strings.Repeat("b", 40)
	item = transition(f.reader, "/merge-metadata/merge/begin", map[string]any{"request_id": "metadata-begin", "submission": item.Submission, "head": item.Head, "target_branch": item.TargetBranch, "target_tip": tip}, item.Version)
	for field, value := range map[string]any{"submission": item.Submission + 1, "head": strings.Repeat("c", 40), "target_branch": "other", "target_tip": strings.Repeat("d", 40)} {
		body := map[string]any{"request_id": "metadata-wrong-" + field, "dispatch_id": item.DispatchID, "merge_commit": strings.Repeat("e", 40), "submission": item.Submission, "head": item.Head, "target_branch": item.TargetBranch, "target_tip": tip}
		body[field] = value
		data, _ := json.Marshal(body)
		w := workHTTP(t, f, "POST", "/merge-metadata/merge", f.reader, string(data), item.Version)
		stateWantStatus(t, w, 409)
	}
	if verified.Load() {
		t.Fatal("merge ancestry verifier ran before reservation metadata validation")
	}
	record, err := f.store.GetWork(context.Background(), stateTestProject, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if record.Item.Version != item.Version || record.Item.Status != "merging" {
		t.Fatal("mismatched merge body changed reservation")
	}
}

func TestWorkHolderBlockNeedsNoETag(t *testing.T) {
	f := newStateFixture(t)
	workHTTPGrant(t, f, "work", "owner-bot")
	w := workHTTPCreate(t, f, "holder-block")
	token := workHTTPToken(t)
	claim := workHTTP(t, f, "POST", "/claim", f.owner, fmt.Sprintf(`{"request_id":"holder-claim","item_id":%q,"lease_token":%q}`, w.ID, token), 0)
	stateWantStatus(t, claim, 200)
	var out struct {
		Item projectstate.WorkItem `json:"item"`
	}
	stateDecode(t, claim, &out)
	bad := workHTTP(t, f, "POST", "/holder-block/block", f.owner, fmt.Sprintf(`{"request_id":"bad-token","epoch":%d,"lease_token":%q,"reason":"pause"}`, out.Item.Epoch, workHTTPToken(t)), 0)
	stateWantStatus(t, bad, 409)
	good := workHTTP(t, f, "POST", "/holder-block/block", f.owner, fmt.Sprintf(`{"request_id":"good-token","epoch":%d,"lease_token":%q,"reason":"pause"}`, out.Item.Epoch, token), 0)
	stateWantStatus(t, good, 200)
}
