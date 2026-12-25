package bridge

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/approvals"
	"github.com/Audacity88/eyrie-router/internal/projectstate"
)

const stateTestProject = "shared-project-private-xyz"
const stateProjectsPath = "/bridge/v1/state/projects"
const stateProjectPath = stateProjectsPath + "/" + stateTestProject

type stateFixture struct {
	store   *projectstate.Store
	appr    *approvals.Store
	guard   *projectstate.Guard
	srv     *Server
	owner   string
	reader  string
	logPath string
}

func newStateFixture(t *testing.T) *stateFixture {
	t.Helper()
	dir := t.TempDir()
	s, err := projectstate.Open(filepath.Join(dir, "state", "state.db"), projectstate.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	a, err := approvals.Open(filepath.Join(dir, "approvals", "approvals.db"), approvals.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	f := &stateFixture{store: s, appr: a, guard: projectstate.NewGuard(s, a), logPath: filepath.Join(dir, "access.jsonl")}
	f.owner, err = s.RegisterAgent(context.Background(), "owner-bot")
	if err != nil {
		t.Fatal(err)
	}
	f.reader, err = s.RegisterAgent(context.Background(), "reader-bot")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateProject(context.Background(), stateTestProject, "Shared project", "dan"); err != nil {
		t.Fatal(err)
	}
	alog, err := OpenAccessLog(f.logPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = alog.Close() })
	f.srv = NewServer(Config{BridgeTokenSHA256: HashToken(testToken)}, nil, nil, alog)
	f.srv.AttachState(NewStateAPI(s, f.guard))
	// Keep rate-limit tests independent of filesystem and race-run timing.
	now := time.Now()
	f.srv.limits.now = func() time.Time { return now }
	return f
}

func (f *stateFixture) do(t *testing.T, method, path, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = "192.0.2.123:4321"
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, r)
	return w
}

func stateWantStatus(t *testing.T, w *httptest.ResponseRecorder, want int) {
	t.Helper()
	if w.Code != want {
		t.Fatalf("status = %d, want %d; response %s", w.Code, want, w.Body.String())
	}
}

func stateDecode(t *testing.T, w *httptest.ResponseRecorder, dest any) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), dest); err != nil {
		t.Fatalf("decode response: %v", err)
	}
}

func (f *stateFixture) version(t *testing.T) uint64 {
	t.Helper()
	v, _, err := f.store.Version(context.Background(), stateTestProject)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func (f *stateFixture) grant(t *testing.T, target string) {
	t.Helper()
	ctx := context.Background()
	r, err := f.guard.RequestOwnerChange(ctx, "owner-bot", stateTestProject, target, []string{"owner-bot"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.appr.Decide(ctx, r.ID, true, "dan", approvals.ViaLocalUI); err != nil {
		t.Fatal(err)
	}
	if _, err := f.guard.ApplyOwnerChange(ctx, r.ID, "owner-bot", stateTestProject, target, []string{"owner-bot"}); err != nil {
		t.Fatal(err)
	}
}

func TestStateAuthSplitAndRevocation(t *testing.T) {
	f := newStateFixture(t)
	for _, tc := range []struct {
		name, path, key string
		want            int
	}{
		{"missing", stateProjectsPath, "", 401},
		{"chief on state", stateProjectsPath, testToken, 401},
		{"agent on roots", "/bridge/v1/fs/roots", f.owner, 401},
		{"agent on mailbox", "/bridge/v1/mailbox", f.owner, 401},
		{"registered reader", stateProjectsPath, f.reader, 200},
		{"registered owner", stateProjectsPath, f.owner, 200},
		{"chief on roots", "/bridge/v1/fs/roots", testToken, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateWantStatus(t, f.do(t, "GET", tc.path, tc.key, ""), tc.want)
		})
	}
	if err := f.store.RevokeAgent(context.Background(), "reader-bot"); err != nil {
		t.Fatal(err)
	}
	stateWantStatus(t, f.do(t, "GET", stateProjectsPath, f.reader, ""), 401)
}

func TestRevokedAgentDoesNotLockOutOthers(t *testing.T) {
	f := newStateFixture(t)
	fsys, errs := NewFS(map[string]string{"files": t.TempDir()}, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	t.Cleanup(fsys.Close)
	f.srv.fs = fsys
	if err := f.store.RevokeAgent(context.Background(), "reader-bot"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= authFailPerMin; i++ {
		stateWantStatus(t, f.do(t, "GET", stateProjectsPath, f.reader, ""), 401)
	}
	for i := 0; i < 3; i++ {
		w := f.do(t, "GET", stateProjectsPath, f.reader, "")
		stateWantStatus(t, w, 429)
		if w.Header().Get("Retry-After") == "" {
			t.Fatal("missing Retry-After")
		}
	}
	stateWantStatus(t, f.do(t, "GET", stateProjectsPath, f.owner, ""), 200)
	stateWantStatus(t, f.do(t, "GET", "/bridge/v1/fs/roots", testToken, ""), 200)
}

func TestRotatingInvalidCredentialsCacheBoundedHTTP(t *testing.T) {
	f := newStateFixture(t)
	fsys, errs := NewFS(map[string]string{"files": t.TempDir()}, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	t.Cleanup(fsys.Close)
	f.srv.fs = fsys
	now := time.Now()
	f.srv.limits.now = func() time.Time { return now }
	const capacity = maxAuthFailureWindows
	for i := 0; i < 4*capacity; i++ {
		path := stateProjectsPath
		if i%2 == 0 {
			path = "/bridge/v1/fs/roots"
		}
		key := fmt.Sprintf("invalid-credential-%d", i)
		stateWantStatus(t, f.do(t, "GET", path, key, ""), 401)
		if n := len(f.srv.limits.fails); n > capacity {
			t.Fatalf("rotating invalid credentials retained %d failure windows, limit %d", n, capacity)
		}
		if i%256 == 0 {
			stateWantStatus(t, f.do(t, "GET", stateProjectsPath, f.owner, ""), 200)
			stateWantStatus(t, f.do(t, "GET", "/bridge/v1/fs/roots", testToken, ""), 200)
		}
	}
	// The most recent credential still gets its full failure window at capacity.
	key := fmt.Sprintf("invalid-credential-%d", 4*capacity-1)
	for i := 0; i < authFailPerMin; i++ {
		stateWantStatus(t, f.do(t, "GET", stateProjectsPath, key, ""), 401)
	}
	w := f.do(t, "GET", stateProjectsPath, key, "")
	stateWantStatus(t, w, 429)
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After for repeated invalid credential")
	}
	// Expiry resets throttling without a cache-wide sweep.
	now = now.Add(time.Minute)
	stateWantStatus(t, f.do(t, "GET", stateProjectsPath, key, ""), 401)
	stateWantStatus(t, f.do(t, "GET", stateProjectsPath, f.owner, ""), 200)
	stateWantStatus(t, f.do(t, "GET", "/bridge/v1/fs/roots", testToken, ""), 200)
}

func TestAuthFailureBookkeepingDoesNotBlockValidRequests(t *testing.T) {
	f := newStateFixture(t)
	fsys, errs := NewFS(map[string]string{"files": t.TempDir()}, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	t.Cleanup(fsys.Close)
	f.srv.fs = fsys
	// Hold failure bookkeeping to model an in-flight invalid request. Both
	// kinds of valid credential must reach their handlers independently.
	f.srv.limits.failMu.Lock()
	defer f.srv.limits.failMu.Unlock()
	done := make(chan *httptest.ResponseRecorder, 2)
	go func() { done <- f.do(t, "GET", stateProjectsPath, f.owner, "") }()
	go func() { done <- f.do(t, "GET", "/bridge/v1/fs/roots", testToken, "") }()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for range 2 {
		select {
		case w := <-done:
			stateWantStatus(t, w, 200)
		case <-timer.C:
			t.Fatal("valid request waited for auth-failure bookkeeping")
		}
	}
}

func TestStateRateLimitsArePerAgentAndIndependentOfChief(t *testing.T) {
	f := newStateFixture(t)
	for i := 0; i < rateBurst; i++ {
		stateWantStatus(t, f.do(t, "GET", stateProjectsPath, f.owner, ""), 200)
	}
	stateWantStatus(t, f.do(t, "GET", stateProjectsPath, f.owner, ""), 429)
	stateWantStatus(t, f.do(t, "GET", stateProjectsPath, f.reader, ""), 200)
	for i := 0; i < rateBurst; i++ {
		stateWantStatus(t, f.do(t, "GET", "/bridge/v1/fs/roots", testToken, ""), 404)
	}
	stateWantStatus(t, f.do(t, "GET", "/bridge/v1/fs/roots", testToken, ""), 429)
	stateWantStatus(t, f.do(t, "GET", stateProjectsPath, f.reader, ""), 200)
}

func TestStateUsesBridgeConcurrencyCap(t *testing.T) {
	f := newStateFixture(t)
	// Saturate the agent read capacity. Chief admission remains independent.
	for i := 0; i < maxConcurrent; i++ {
		principal := fmt.Sprintf("agent/test-%d", i)
		if !f.srv.slots.acquire(principal, true, false) {
			t.Fatal("could not occupy agent slot")
		}
		defer f.srv.slots.release(principal, true, false)
	}
	assertQueuedStateRead(t, f, stateProjectsPath, f.owner)
	stateWantStatus(t, f.do(t, "GET", "/bridge/v1/fs/roots", testToken, ""), 404)
}

func TestStateReadShapesETagAndChanges(t *testing.T) {
	f := newStateFixture(t)
	f.grant(t, "state")
	ctx := context.Background()
	for i := uint64(0); i < 2; i++ {
		if _, _, err := f.guard.PutSection(ctx, "owner-bot", projectstate.PutRequest{ProjectID: stateTestProject, Section: "state", Body: fmt.Sprintf("body %d", i), Summary: "updated", BasedOn: i}); err != nil {
			t.Fatal(err)
		}
	}
	w := f.do(t, "GET", stateProjectsPath, f.reader, "")
	stateWantStatus(t, w, 200)
	var list struct {
		Projects []struct {
			ID        string    `json:"id"`
			Title     string    `json:"title"`
			Version   uint64    `json:"version"`
			UpdatedAt time.Time `json:"updated_at"`
		} `json:"projects"`
	}
	stateDecode(t, w, &list)
	if len(list.Projects) != 1 || list.Projects[0].ID != stateTestProject || list.Projects[0].Title != "Shared project" || list.Projects[0].Version != f.version(t) || list.Projects[0].UpdatedAt.IsZero() {
		t.Fatalf("unexpected project listing: %+v", list)
	}
	w = f.do(t, "GET", stateProjectPath, f.reader, "")
	stateWantStatus(t, w, 200)
	var record struct {
		Project struct {
			ID      string `json:"id"`
			Version uint64 `json:"version"`
		} `json:"project"`
		Sections []struct {
			Name      string    `json:"name"`
			Body      string    `json:"body"`
			Version   uint64    `json:"version"`
			UpdatedBy string    `json:"updated_by"`
			UpdatedAt time.Time `json:"updated_at"`
		} `json:"sections"`
		Recent []json.RawMessage `json:"recent"`
	}
	stateDecode(t, w, &record)
	if record.Project.ID != stateTestProject || len(record.Sections) != 2 || len(record.Recent) != 3 {
		t.Fatalf("unexpected full record: %+v", record)
	}
	section := record.Sections[0]
	if section.Name != "state" || section.Body != "body 1" || section.Version != 2 || section.UpdatedBy != "owner-bot" || section.UpdatedAt.IsZero() {
		t.Fatalf("unexpected section: %+v", section)
	}
	etag := fmt.Sprintf("\"v%d\"", f.version(t))
	if w.Header().Get("ETag") != etag {
		t.Fatalf("ETag = %q, want %q", w.Header().Get("ETag"), etag)
	}
	r := httptest.NewRequest("GET", stateProjectPath, nil)
	r.Header.Set("Authorization", "Bearer "+f.reader)
	r.Header.Set("If-None-Match", etag)
	w = httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, r)
	stateWantStatus(t, w, 304)
	if w.Body.Len() != 0 {
		t.Fatal("304 returned a body")
	}
	w = f.do(t, "GET", stateProjectPath+"/version", f.reader, "")
	stateWantStatus(t, w, 200)
	var version struct {
		Version   uint64    `json:"version"`
		UpdatedAt time.Time `json:"updated_at"`
	}
	stateDecode(t, w, &version)
	if version.Version != f.version(t) || version.UpdatedAt.IsZero() {
		t.Fatalf("unexpected version response: %+v", version)
	}
	w = f.do(t, "GET", stateProjectPath+"/changes?since=1&limit=1", f.reader, "")
	stateWantStatus(t, w, 200)
	var changes struct {
		Changes []struct {
			ProjectVersion uint64 `json:"project_version"`
			Section        string `json:"section"`
			Actor          string `json:"actor"`
		} `json:"changes"`
	}
	stateDecode(t, w, &changes)
	if len(changes.Changes) != 1 || changes.Changes[0].ProjectVersion != 2 || changes.Changes[0].Actor != "owner-bot" {
		t.Fatalf("unexpected bounded changes: %+v", changes)
	}
	w = f.do(t, "GET", stateProjectPath+"/changes", f.reader, "")
	stateWantStatus(t, w, 200)
	stateDecode(t, w, &changes)
	if len(changes.Changes) != 3 || changes.Changes[0].ProjectVersion != 1 || changes.Changes[2].ProjectVersion != 3 {
		t.Fatalf("changes are not oldest first: %+v", changes)
	}
	w = f.do(t, "GET", stateProjectPath+"/changes?since=3", f.reader, "")
	stateWantStatus(t, w, 200)
	if strings.TrimSpace(w.Body.String()) != `{"changes":[]}` {
		t.Fatalf("empty changes must be an array: %s", w.Body.String())
	}
	stateWantStatus(t, f.do(t, "GET", stateProjectsPath+"/missing-project", f.reader, ""), 404)
}

func TestStateChangesRejectInvalidRanges(t *testing.T) {
	for _, query := range []string{"since=-1", "since=x", "since=1.5", "since=18446744073709551616", "limit=-1", "limit=x", "limit=1.5", "limit=999999999999999999999999"} {
		t.Run(query, func(t *testing.T) {
			f := newStateFixture(t)
			w := f.do(t, "GET", stateProjectPath+"/changes?"+query, f.reader, "")
			stateWantStatus(t, w, 400)
			if !strings.Contains(w.Body.String(), `"error":"bad_request"`) {
				t.Fatal("invalid range did not return bad_request")
			}
		})
	}
	f := newStateFixture(t)
	for _, query := range []string{"limit=0", "limit=999999", "since=18446744073709551615"} {
		stateWantStatus(t, f.do(t, "GET", stateProjectPath+"/changes?"+query, f.reader, ""), 200)
	}
}

func TestStatePutOwnerStaleAndNonOwner(t *testing.T) {
	f := newStateFixture(t)
	f.grant(t, "state")
	w := f.do(t, "PUT", stateProjectPath+"/sections/state", f.owner, `{"body":"first body","summary":"first","based_on":0}`)
	stateWantStatus(t, w, 200)
	var result struct {
		Section struct {
			Name      string `json:"name"`
			Body      string `json:"body"`
			Version   uint64 `json:"version"`
			UpdatedBy string `json:"updated_by"`
		} `json:"section"`
		Change struct {
			Actor string `json:"actor"`
		} `json:"change"`
	}
	stateDecode(t, w, &result)
	if result.Section.Name != "state" || result.Section.Body != "first body" || result.Section.Version != 1 || result.Section.UpdatedBy != "owner-bot" || result.Change.Actor != "owner-bot" {
		t.Fatalf("unexpected write result: %+v", result)
	}
	before := f.version(t)
	w = f.do(t, "PUT", stateProjectPath+"/sections/state", f.owner, `{"body":"stale body","summary":"stale","based_on":0}`)
	stateWantStatus(t, w, 409)
	var stale struct {
		Error   string `json:"error"`
		Current struct {
			Body    string `json:"body"`
			Version uint64 `json:"version"`
		} `json:"current"`
	}
	stateDecode(t, w, &stale)
	if stale.Error != "stale" || stale.Current.Body != "first body" || stale.Current.Version != 1 {
		t.Fatalf("unexpected stale result: %+v", stale)
	}
	w = f.do(t, "PUT", stateProjectPath+"/sections/state", f.reader, `{"body":"forbidden body","summary":"forbidden","based_on":1}`)
	stateWantStatus(t, w, 403)
	if f.version(t) != before {
		t.Fatal("stale or forbidden PUT changed project version")
	}
	changes, err := f.store.ChangesSince(context.Background(), stateTestProject, before, 0)
	if err != nil || len(changes) != 0 {
		t.Fatalf("rejected PUT wrote a change: count %d, error %v", len(changes), err)
	}
	w = f.do(t, "PUT", stateProjectPath+"/sections/state/3", f.owner, `{"body":"strand body","summary":"strand","based_on":0}`)
	stateWantStatus(t, w, 200)
	stateDecode(t, w, &result)
	if result.Section.Name != "state/3" || result.Section.Version != 1 {
		t.Fatalf("strand write result: %+v", result)
	}
	w = f.do(t, "PUT", stateProjectPath+"/sections/state", f.owner, `{"body":"second body","summary":"second","based_on":1}`)
	stateWantStatus(t, w, 200)
	w = f.do(t, "POST", stateProjectPath+"/sections/state/revert", f.owner, `{"to_version":1,"based_on":2}`)
	stateWantStatus(t, w, 200)
	stateDecode(t, w, &result)
	if result.Section.Body != "first body" || result.Section.Version != 3 {
		t.Fatalf("revert result: %+v", result)
	}
}

func TestStateStrictWriteBodiesDoNotMutate(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"actor injection", `{"body":"replacement","summary":"attempt","based_on":0,"actor":"dan"}`, 400},
		{"agent injection", `{"body":"replacement","summary":"attempt","based_on":0,"agent":"owner-bot"}`, 400},
		{"unknown field", `{"body":"replacement","summary":"attempt","based_on":0,"surprise":true}`, 400},
		{"trailing JSON", `{"body":"replacement","summary":"attempt","based_on":0} {}`, 400},
		{"trailing junk", `{"body":"replacement","summary":"attempt","based_on":0} x`, 400},
		{"negative version", `{"body":"replacement","summary":"attempt","based_on":-1}`, 400},
		{"not JSON", `not-json`, 400},
		{"over body cap", `{"body":"` + strings.Repeat("x", maxStateBodyBytes) + `","summary":"attempt","based_on":0}`, 413},
		{"over section cap", `{"body":"` + strings.Repeat("x", 32769) + `","summary":"attempt","based_on":0}`, 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStateFixture(t)
			f.grant(t, "state")
			before := f.version(t)
			w := f.do(t, "PUT", stateProjectPath+"/sections/state", f.owner, tc.body)
			stateWantStatus(t, w, tc.want)
			if f.version(t) != before {
				t.Fatal("rejected body changed project version")
			}
			changes, err := f.store.ChangesSince(context.Background(), stateTestProject, before, 0)
			if err != nil || len(changes) != 0 {
				t.Fatalf("rejected body wrote change: count %d, error %v", len(changes), err)
			}
		})
	}
}

func TestStateRejectsEyrieCredentialsWithoutMutationOrReflection(t *testing.T) {
	for _, credential := range []string{"agent", "bridge"} {
		for _, route := range []struct {
			name, method, path, body string
		}{
			{"section body", "PUT", "/sections/state", `{"body":%q,"summary":"update","based_on":2}`},
			{"strand body", "PUT", "/sections/state/3", `{"body":%q,"summary":"update","based_on":0}`},
			{"open items body", "PUT", "/sections/open_items", `{"body":%q,"summary":"update","based_on":0}`},
			{"put summary", "PUT", "/sections/state", `{"body":"replacement","summary":%q,"based_on":2}`},
			{"revert summary", "POST", "/sections/state/revert", `{"to_version":1,"based_on":2,"summary":%q}`},
			{"open item", "POST", "/open_items", `{"text":%q}`},
			{"decision", "POST", "/decisions", `{"text":%q}`},
		} {
			t.Run(credential+"/"+route.name, func(t *testing.T) {
				f := newStateFixture(t)
				f.grant(t, "state")
				f.grant(t, "open_items")
				ctx := context.Background()
				if _, _, err := f.guard.PutSection(ctx, "owner-bot", projectstate.PutRequest{ProjectID: stateTestProject, Section: "state", Body: "initial", Summary: "initial"}); err != nil {
					t.Fatal(err)
				}
				if _, _, err := f.guard.PutSection(ctx, "owner-bot", projectstate.PutRequest{ProjectID: stateTestProject, Section: "state", Body: "second", Summary: "second", BasedOn: 1}); err != nil {
					t.Fatal(err)
				}
				key := f.reader
				if credential == "bridge" {
					var err error
					key, _, err = NewToken()
					if err != nil {
						t.Fatal(err)
					}
				}
				// Keep runtime credentials out of test names and failure output.
				body := fmt.Sprintf(route.body, "prefix"+key+"suffix")
				before, err := f.store.Get(ctx, stateTestProject)
				if err != nil {
					t.Fatal(err)
				}
				pending, err := f.store.Pending(ctx, 0)
				if err != nil {
					t.Fatal(err)
				}
				w := f.do(t, route.method, stateProjectPath+route.path, f.owner, body)
				if w.Code != 400 || strings.TrimSpace(w.Body.String()) != `{"error":"secret_like"}` {
					t.Fatalf("credential write was not rejected safely: status %d", w.Code)
				}
				after, err := f.store.Get(ctx, stateTestProject)
				if err != nil || !reflect.DeepEqual(before, after) {
					t.Fatal("credential write changed the project record or changes")
				}
				afterPending, err := f.store.Pending(ctx, 0)
				if err != nil || !reflect.DeepEqual(pending, afterPending) {
					t.Fatal("credential write changed the outbox")
				}
				for _, path := range []string{stateProjectPath, stateProjectPath + "/changes"} {
					w = f.do(t, "GET", path, f.reader, "")
					if w.Code != 200 || strings.Contains(w.Body.String(), key) {
						t.Fatal("credential was reflected in a subsequent read")
					}
				}
				log, err := os.ReadFile(f.logPath)
				if err != nil || strings.Contains(string(log), key) || strings.Contains(string(log), f.owner) {
					t.Fatal("credential appeared in access log or log could not be read")
				}
			})
		}
	}
}

func TestStateRejectsMalformedJSONTextWithoutMutation(t *testing.T) {
	valid := `{"text":"safe text"}`
	for _, tc := range []struct{ name, body string }{
		{"invalid UTF-8", "{\"text\":\"bad \xff text\"}"},
		{"leading nonbreaking space", "\u00a0" + valid},
		{"trailing nonbreaking space", valid + "\u00a0"},
		{"leading vertical tab", "\v" + valid},
		{"trailing form feed", valid + "\f"},
		{"leading next line", "\u0085" + valid},
		{"trailing em space", valid + "\u2003"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStateFixture(t)
			ctx := context.Background()
			before, err := f.store.Get(ctx, stateTestProject)
			if err != nil {
				t.Fatal(err)
			}
			w := f.do(t, "POST", stateProjectPath+"/open_items", f.reader, tc.body)
			if w.Code != 400 || strings.TrimSpace(w.Body.String()) != `{"error":"bad_request"}` {
				t.Fatalf("malformed JSON was not rejected safely: status %d", w.Code)
			}
			after, err := f.store.Get(ctx, stateTestProject)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("malformed JSON changed project state or changes")
			}
			pending, err := f.store.Pending(ctx, 0)
			if err != nil || len(pending) != 0 {
				t.Fatal("malformed JSON wrote an outbox entry")
			}
		})
	}
}

func TestStateJSONWhitespaceAndUnicode(t *testing.T) {
	f := newStateFixture(t)
	text := "Plan\u00a0with\u2003Unicode \ufffd"
	w := f.do(t, "POST", stateProjectPath+"/open_items", f.reader, " \t\r\n"+fmt.Sprintf(`{"text":%q}`, text)+"\n\r\t ")
	stateWantStatus(t, w, 200)
	if !strings.Contains(w.Body.String(), text) {
		t.Fatal("valid Unicode text was altered")
	}
}

func TestStateOptionalBodyRejectsNonJSONWhitespace(t *testing.T) {
	f := newStateFixture(t)
	ctx := context.Background()
	d, err := f.guard.ProposeDecision(ctx, "reader-bot", stateTestProject, "Use a shared plan")
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"\u00a0", "\u00a0{}", "{}\u00a0", "\xff"} {
		w := f.do(t, "POST", stateProjectPath+"/decisions/"+d.ID+"/request-decided", f.reader, body)
		stateWantStatus(t, w, 400)
	}
	pending, err := f.appr.Pending(ctx)
	if err != nil || len(pending) != 0 {
		t.Fatal("malformed optional body created an approval request")
	}
	stateWantStatus(t, f.do(t, "POST", stateProjectPath+"/decisions/"+d.ID+"/request-decided", f.reader, " \t\r\n"), 202)
}

func TestStatePathsAndMethods(t *testing.T) {
	f := newStateFixture(t)
	for _, tc := range []struct {
		method, suffix string
		want           int
		allow          string
	}{
		{"POST", "", 405, "GET"},
		{"POST", "/" + stateTestProject, 405, "GET"},
		{"PUT", "/" + stateTestProject + "/version", 405, "GET"},
		{"GET", "/" + stateTestProject + "/sections/state", 405, "PUT"},
		{"GET", "/" + stateTestProject + "/sections/state/3/revert", 405, "POST"},
		{"GET", "/" + stateTestProject + "/open_items", 405, "POST"},
		{"GET", "/" + stateTestProject + "/decisions", 405, "POST"},
		{"GET", "/" + stateTestProject + "/decisions/dec_123/request-decided", 405, "POST"},
		{"GET", "/" + stateTestProject + "/decisions/dec_123/apply-decided", 405, "POST"},
		{"GET", "/" + stateTestProject + "/owners/request", 405, "POST"},
		{"GET", "/" + stateTestProject + "/owners/apply", 405, "POST"},
		{"GET", "/" + stateTestProject + "/unknown", 404, ""},
	} {
		w := f.do(t, tc.method, stateProjectsPath+tc.suffix, f.owner, "")
		stateWantStatus(t, w, tc.want)
		if w.Header().Get("Allow") != tc.allow {
			t.Fatalf("Allow = %q, want %q", w.Header().Get("Allow"), tc.allow)
		}
	}
	for _, section := range []string{"owners", "decisions"} {
		before := f.version(t)
		stateWantStatus(t, f.do(t, "PUT", stateProjectPath+"/sections/"+section, f.owner, `{"body":"no","summary":"no","based_on":0}`), 403)
		stateWantStatus(t, f.do(t, "POST", stateProjectPath+"/sections/"+section+"/revert", f.owner, `{"to_version":1,"based_on":0}`), 403)
		if f.version(t) != before {
			t.Fatal("protected section changed")
		}
	}
}

func TestStateRejectsUnsafePaths(t *testing.T) {
	for _, path := range []string{
		stateProjectPath + "/sections/state%2f3",
		stateProjectsPath + "/bad%2Fproject",
		stateProjectsPath + "/../" + stateTestProject,
		stateProjectsPath + "/%2e%2e",
		stateProjectsPath + "//" + stateTestProject,
		stateProjectPath + "/sections//state",
		stateProjectPath + "/sections/state/0",
		stateProjectPath + "/sections/state/03",
		stateProjectPath + "/sections/state/100",
		stateProjectPath + "/sections/state/3/4",
		stateProjectsPath + "/-invalid",
		stateProjectsPath + "/invalid%20id",
		stateProjectsPath + "/" + strings.Repeat("a", 129),
		stateProjectPath + "/decisions/.bad/request-decided",
		stateProjectPath + "/decisions/dec%2f123/request-decided",
	} {
		t.Run(path, func(t *testing.T) {
			f := newStateFixture(t)
			before := f.version(t)
			w := f.do(t, "PUT", path, f.owner, `{"body":"no","summary":"no","based_on":0}`)
			if w.Code != 400 && w.Code != 404 {
				t.Fatalf("unsafe path status %d, want 400 or 404", w.Code)
			}
			if f.version(t) != before {
				t.Fatal("unsafe path changed state")
			}
		})
	}
}

func TestStateOpenItemsAndDecisionApprovalFlow(t *testing.T) {
	f := newStateFixture(t)
	w := f.do(t, "POST", stateProjectPath+"/open_items", f.reader, `{"text":"check the shared plan"}`)
	stateWantStatus(t, w, 200)
	if !strings.Contains(w.Body.String(), "check the shared plan") || !strings.Contains(w.Body.String(), "reader-bot") {
		t.Fatal("append did not identify authenticated contributor")
	}
	w = f.do(t, "POST", stateProjectPath+"/decisions", f.reader, `{"text":"Use a shared plan"}`)
	stateWantStatus(t, w, 201)
	var proposed struct {
		Decision struct {
			ID         string `json:"id"`
			Status     string `json:"status"`
			ProposedBy string `json:"proposed_by"`
			DecidedBy  string `json:"decided_by"`
		} `json:"decision"`
	}
	stateDecode(t, w, &proposed)
	if proposed.Decision.ID == "" || proposed.Decision.Status != "proposed" || proposed.Decision.ProposedBy != "reader-bot" {
		t.Fatalf("unexpected proposal: %+v", proposed)
	}
	decisionPath := stateProjectPath + "/decisions/" + proposed.Decision.ID
	w = f.do(t, "POST", decisionPath+"/request-decided", f.reader, "")
	stateWantStatus(t, w, 202)
	var request struct {
		ApprovalID string    `json:"approval_id"`
		ExpiresAt  time.Time `json:"expires_at"`
	}
	stateDecode(t, w, &request)
	if request.ApprovalID == "" || !request.ExpiresAt.After(time.Now()) {
		t.Fatalf("unexpected approval request: %+v", request)
	}
	payload := fmt.Sprintf(`{"approval_id":%q}`, request.ApprovalID)
	before := f.version(t)
	stateWantStatus(t, f.do(t, "POST", decisionPath+"/apply-decided", f.reader, payload), 409)
	if f.version(t) != before {
		t.Fatal("unapproved decision changed state")
	}
	if _, err := f.appr.Decide(context.Background(), request.ApprovalID, true, "dan", approvals.ViaLocalUI); err != nil {
		t.Fatal(err)
	}
	w = f.do(t, "POST", decisionPath+"/apply-decided", f.reader, payload)
	stateWantStatus(t, w, 200)
	stateDecode(t, w, &proposed)
	if proposed.Decision.Status != "decided" || proposed.Decision.DecidedBy != "dan" {
		t.Fatalf("unexpected applied decision: %+v", proposed)
	}
	w = f.do(t, "POST", decisionPath+"/apply-decided", f.reader, payload)
	stateWantStatus(t, w, 409)
	if !strings.Contains(w.Body.String(), `"error":"already_consumed"`) {
		t.Fatal("decision replay did not return already_consumed")
	}
}

func TestStateOwnerApprovalsBindPayloadAndConsumeOnce(t *testing.T) {
	f := newStateFixture(t)
	w := f.do(t, "POST", stateProjectPath+"/owners/request", f.reader, `{"target":"state","owners":["owner-bot"]}`)
	stateWantStatus(t, w, 202)
	var request struct {
		ApprovalID string    `json:"approval_id"`
		ExpiresAt  time.Time `json:"expires_at"`
	}
	stateDecode(t, w, &request)
	if request.ApprovalID == "" || request.ExpiresAt.IsZero() {
		t.Fatal("missing approval request fields")
	}
	if _, err := f.appr.Decide(context.Background(), request.ApprovalID, true, "dan", approvals.ViaLocalUI); err != nil {
		t.Fatal(err)
	}
	before := f.version(t)
	for _, tc := range []struct{ key, target, owners string }{
		{f.reader, "state", `["reader-bot"]`},
		{f.reader, "open_items", `["owner-bot"]`},
		{f.owner, "state", `["owner-bot"]`},
	} {
		body := fmt.Sprintf(`{"approval_id":%q,"target":%q,"owners":%s}`, request.ApprovalID, tc.target, tc.owners)
		w = f.do(t, "POST", stateProjectPath+"/owners/apply", tc.key, body)
		stateWantStatus(t, w, 409)
		if !strings.Contains(w.Body.String(), `"error":"approval_mismatch"`) {
			t.Fatal("changed approval binding did not return approval_mismatch")
		}
		if f.version(t) != before {
			t.Fatal("mismatched approval changed project")
		}
	}
	body := fmt.Sprintf(`{"approval_id":%q,"target":"state","owners":["owner-bot"]}`, request.ApprovalID)
	w = f.do(t, "POST", stateProjectPath+"/owners/apply", f.reader, body)
	stateWantStatus(t, w, 200)
	var result struct {
		Change struct {
			Section string `json:"section"`
			Actor   string `json:"actor"`
		} `json:"change"`
	}
	stateDecode(t, w, &result)
	if result.Change.Section != "owners" || result.Change.Actor != "dan" {
		t.Fatalf("unexpected owner change: %+v", result)
	}
	before = f.version(t)
	w = f.do(t, "POST", stateProjectPath+"/owners/apply", f.reader, body)
	stateWantStatus(t, w, 409)
	if !strings.Contains(w.Body.String(), `"error":"already_consumed"`) || f.version(t) != before {
		t.Fatal("owner replay did not fail without changes")
	}
	stateWantStatus(t, f.do(t, "PUT", stateProjectPath+"/sections/state", f.owner, `{"body":"approved owner write","summary":"write","based_on":0}`), 200)
	stateWantStatus(t, f.do(t, "PUT", stateProjectPath+"/sections/state", f.reader, `{"body":"unapproved owner write","summary":"write","based_on":1}`), 403)
}

func TestStateErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
		code string
	}{
		{"unauthorized", projectstate.ErrUnauthorized, 401, "unauthorized"},
		{"forbidden", projectstate.ErrForbidden, 403, "forbidden"},
		{"stale", &projectstate.StaleError{Current: projectstate.Section{Name: "state/3", Body: "current body", Version: 7}}, 409, "stale"},
		{"no change", projectstate.ErrNoChange, 409, "no_change"},
		{"not found", projectstate.ErrNotFound, 404, "not_found"},
		{"exists", projectstate.ErrExists, 409, "exists"},
		{"quota", projectstate.ErrQuota, 429, "quota"},
		{"busy", projectstate.ErrBusy, 503, "busy"},
		{"canceled", context.Canceled, 503, "busy"},
		{"timeout", context.DeadlineExceeded, 503, "busy"},
		{"bad ID", projectstate.ErrBadID, 400, "bad_id"},
		{"bad section", projectstate.ErrBadSection, 400, "bad_section"},
		{"bad summary", projectstate.ErrBadSummary, 400, "bad_summary"},
		{"bad title", projectstate.ErrBadTitle, 400, "bad_title"},
		{"bad body", projectstate.ErrBadBody, 400, "bad_body"},
		{"too large", projectstate.ErrTooLarge, 413, "too_large"},
		{"secret like", projectstate.ErrSecretLike, 400, "secret_like"},
		{"bad transition", projectstate.ErrBadTransition, 409, "bad_transition"},
		{"not approved", approvals.ErrNotApproved, 409, "not_approved"},
		{"consumed", approvals.ErrAlreadyConsumed, 409, "already_consumed"},
		{"mismatch", approvals.ErrMismatch, 409, "approval_mismatch"},
		{"expired", approvals.ErrExpired, 410, "approval_expired"},
		{"approval not found", approvals.ErrNotFound, 404, "not_found"},
		{"approval not pending", approvals.ErrNotPending, 409, "not_pending"},
		{"approval malformed", approvals.ErrMalformed, 400, "malformed"},
		{"internal", errors.New("private internal database error detail"), 500, "internal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, err := range []error{tc.err, fmt.Errorf("private wrapper detail: %w", tc.err)} {
				w := httptest.NewRecorder()
				stateFail(w, err)
				stateWantStatus(t, w, tc.want)
				var response struct {
					Error   string `json:"error"`
					Current struct {
						Name    string `json:"name"`
						Body    string `json:"body"`
						Version uint64 `json:"version"`
					} `json:"current"`
				}
				stateDecode(t, w, &response)
				if response.Error != tc.code {
					t.Fatalf("error code = %q, want %q", response.Error, tc.code)
				}
				if tc.want == 503 && w.Header().Get("Retry-After") == "" {
					t.Fatal("busy response missing Retry-After")
				}
				if strings.Contains(w.Body.String(), "private") || strings.Contains(w.Body.String(), "detail") {
					t.Fatal("error text leaked into response")
				}
				if tc.code == "stale" && (response.Current.Name != "state/3" || response.Current.Body != "current body" || response.Current.Version != 7) {
					t.Fatalf("stale current section missing: %+v", response.Current)
				}
			}
		})
	}
}

func TestStateAccessLogContainsOnlyFixedLabelsAndIdentity(t *testing.T) {
	f := newStateFixture(t)
	f.grant(t, "state")
	for _, tc := range []struct{ method, suffix, body, label string }{
		{"GET", "", "", "state.list"},
		{"GET", "/" + stateTestProject, "", "state.get"},
		{"GET", "/" + stateTestProject + "/version", "", "state.version"},
		{"GET", "/" + stateTestProject + "/changes?since=0&limit=7&private-query-value", "", "state.changes"},
		{"PUT", "/" + stateTestProject + "/sections/state/3", `{"body":"private-body-text-xyz","summary":"private-summary-xyz","based_on":0}`, "state.put"},
		{"POST", "/" + stateTestProject + "/sections/state/3/revert", `{"to_version":1,"based_on":1}`, "state.revert"},
		{"POST", "/" + stateTestProject + "/open_items", `{"text":"private-item-text-xyz"}`, "state.open_item"},
		{"POST", "/" + stateTestProject + "/decisions", `{"text":"private-decision-text-xyz"}`, "state.decision"},
		{"POST", "/" + stateTestProject + "/decisions/dec_missing/request-decided", "", "state.request_decided"},
		{"POST", "/" + stateTestProject + "/decisions/dec_missing/apply-decided", `{"approval_id":"private-approval-xyz"}`, "state.apply_decided"},
		{"POST", "/" + stateTestProject + "/owners/request", `{"target":"state/3","owners":["owner-bot"]}`, "state.owners_request"},
		{"POST", "/" + stateTestProject + "/owners/apply", `{"approval_id":"private-approval-xyz","target":"state/3","owners":["owner-bot"]}`, "state.owners_apply"},
	} {
		_ = f.do(t, tc.method, stateProjectsPath+tc.suffix, f.owner, tc.body)
		data, err := os.ReadFile(f.logPath)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		var entry AccessEntry
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Route != tc.label || entry.Agent != "owner-bot" || entry.Root != "" || entry.Path != "" {
			t.Fatalf("unexpected state access entry: %+v", entry)
		}
	}
	_ = f.do(t, "GET", "/bridge/v1/fs/roots", testToken, "")
	data, err := os.ReadFile(f.logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{f.owner, f.reader, stateTestProject, "state/3", "private-body-text-xyz", "private-summary-xyz", "private-item-text-xyz", "private-decision-text-xyz", "private-query-value", "since=", "limit=", "private-approval-xyz"} {
		if strings.Contains(string(data), forbidden) {
			t.Fatal("state access log included request content or a key")
		}
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	var chief AccessEntry
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &chief); err != nil {
		t.Fatal(err)
	}
	if chief.Agent != "" {
		t.Fatal("chief route logged a state agent")
	}
}

func TestStateNotAttachedNeverSucceeds(t *testing.T) {
	f := newStateFixture(t)
	f.srv = NewServer(Config{BridgeTokenSHA256: HashToken(testToken)}, nil, nil, nil)
	for _, key := range []string{"", testToken, f.owner} {
		w := f.do(t, "GET", stateProjectsPath, key, "")
		if w.Code != 401 && w.Code != 404 {
			t.Fatalf("unattached state API status %d, want 401 or 404", w.Code)
		}
	}
}

func TestStateEnabledConfigParsing(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		want       bool
		invalid    bool
	}{
		{"absent", "", false, false},
		{"false", "state_enabled = false\n", false, false},
		{"true", "state_enabled = true\n", true, false},
		{"string", "state_enabled = \"private-invalid-value-xyz\"\n", false, true},
		{"integer", "state_enabled = 1\n", false, true},
		{"malformed", "state_enabled = private-invalid-value-xyz\n", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bridge.toml")
			if err := os.WriteFile(path, []byte("bridge_token_sha256 = \""+HashToken(testToken)+"\"\n"+tc.line), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			if tc.invalid {
				if err == nil {
					t.Fatal("invalid state_enabled was accepted")
				}
				if strings.Contains(err.Error(), "private-invalid-value-xyz") {
					t.Fatal("config error exposed its value")
				}
				return
			}
			if err != nil || cfg.StateEnabled != tc.want {
				t.Fatalf("StateEnabled = %v, want %v; error %v", cfg.StateEnabled, tc.want, err)
			}
		})
	}
}

func TestStateAgentIDsCannotCollideWithChiefRateBucket(t *testing.T) {
	for _, prefix := range []string{"", "chief:"} {
		t.Run(fmt.Sprintf("prefix-length-%d", len(prefix)), func(t *testing.T) {
			f := newStateFixture(t)
			id := prefix + f.srv.cfg.BridgeTokenSHA256
			key, err := f.store.RegisterAgent(context.Background(), id)
			if prefix == "chief:" {
				if !errors.Is(err, projectstate.ErrReservedID) {
					t.Fatal("chief-like agent identity must remain reserved")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < rateBurst; i++ {
				stateWantStatus(t, f.do(t, "GET", stateProjectsPath, key, ""), 200)
			}
			stateWantStatus(t, f.do(t, "GET", stateProjectsPath, key, ""), 429)
			stateWantStatus(t, f.do(t, "GET", "/bridge/v1/fs/roots", testToken, ""), 404)
		})
	}
}

func TestStateAllWriteRoutesDecodeStrictlyBeforeActing(t *testing.T) {
	for _, tc := range []struct{ name, method, suffix, body string }{
		{"revert actor", "POST", "/sections/state/revert", `{"to_version":1,"based_on":0,"actor":"dan"}`},
		{"append actor", "POST", "/open_items", `{"text":"injected actor","actor":"dan"}`},
		{"append trailing", "POST", "/open_items", `{"text":"trailing value"} {}`},
		{"decision actor", "POST", "/decisions", `{"text":"injected actor","actor":"dan"}`},
		{"request decided actor", "POST", "/decisions/dec_missing/request-decided", `{"actor":"dan"}`},
		{"request decided trailing", "POST", "/decisions/dec_missing/request-decided", `{} {}`},
		{"apply decided actor", "POST", "/decisions/dec_missing/apply-decided", `{"approval_id":"missing","actor":"dan"}`},
		{"owners request actor", "POST", "/owners/request", `{"target":"state","owners":["owner-bot"],"actor":"dan"}`},
		{"owners apply actor", "POST", "/owners/apply", `{"approval_id":"missing","target":"state","owners":["owner-bot"],"actor":"dan"}`},
		{"null put", "PUT", "/sections/state", `null`},
		{"null append", "POST", "/open_items", `null`},
		{"null request decided", "POST", "/decisions/dec_missing/request-decided", `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStateFixture(t)
			before := f.version(t)
			stateWantStatus(t, f.do(t, tc.method, stateProjectPath+tc.suffix, f.owner, tc.body), 400)
			if f.version(t) != before {
				t.Fatal("malformed request changed project")
			}
			pending, err := f.appr.Pending(context.Background())
			if err != nil || len(pending) != 0 {
				t.Fatalf("malformed request created approvals: count %d, error %v", len(pending), err)
			}
		})
	}
}

func TestClientIPHeaderRequiresTrustedProxy(t *testing.T) {
	for _, tc := range []struct {
		name, peer, forwarded, want string
		trusted                     []string
	}{
		{"default ignores loopback header", "127.0.0.1:443", "198.51.100.1", "127.0.0.1", nil},
		{"untrusted peer", "192.0.2.123:443", "198.51.100.1", "192.0.2.123", []string{"127.0.0.1"}},
		{"rightmost untrusted hop", "127.0.0.1:443", "198.51.100.1, 192.0.2.4, 10.1.2.3", "192.0.2.4", []string{"127.0.0.1", "10.1.0.0/16"}},
		{"mapped CIDR", "127.0.0.1:443", "198.51.100.1, 192.0.2.4, 10.1.2.3", "192.0.2.4", []string{"127.0.0.1", "::ffff:10.1.0.0/112"}},
		{"trusted IPv6 peer", "[::1]:443", "198.51.100.1, 2001:db8::4", "2001:db8::4", []string{"::1/128"}},
		{"malformed nearest hop", "127.0.0.1:443", "198.51.100.1, invalid", "127.0.0.1", []string{"127.0.0.1"}},
		{"only trusted hops", "127.0.0.1:443", "10.1.2.3", "127.0.0.1", []string{"127.0.0.1", "10.1.0.0/16"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServer(Config{ClientIPHeader: "X-Forwarded-For", TrustedProxies: tc.trusted}, nil, nil, nil)
			r := httptest.NewRequest("GET", stateProjectsPath, nil)
			r.RemoteAddr = tc.peer
			r.Header.Set("X-Forwarded-For", tc.forwarded)
			if got := s.clientIP(r); got != tc.want {
				t.Fatalf("clientIP = %q, want %q", got, tc.want)
			}
		})
	}

	for _, trusted := range []bool{false, true} {
		t.Run(fmt.Sprintf("rotating-first-hop/trusted=%v", trusted), func(t *testing.T) {
			f := newStateFixture(t)
			f.srv.cfg.ClientIPHeader = "X-Forwarded-For"
			if trusted {
				f.srv.cfg.TrustedProxies = []string{"127.0.0.1", "10.1.0.0/16"}
			}
			request := func(first, rightmost string, credential bool) *httptest.ResponseRecorder {
				r := httptest.NewRequest("GET", stateProjectsPath, nil)
				r.RemoteAddr = "127.0.0.1:1234"
				r.Header.Set("X-Forwarded-For", first+", "+rightmost+", 10.1.2.3")
				if credential {
					r.Header.Set("Authorization", "Bearer "+f.owner)
				}
				w := httptest.NewRecorder()
				f.srv.Handler().ServeHTTP(w, r)
				return w
			}
			// Missing credentials use a peer bucket. Spoofed first hops neither
			// bypass that bucket nor choose its address behind a trusted proxy.
			for i := 0; i <= authFailPerMin; i++ {
				stateWantStatus(t, request(fmt.Sprintf("198.51.100.%d", i+1), "192.0.2.4", false), 401)
			}
			stateWantStatus(t, request("198.51.100.99", "192.0.2.4", false), 429)
			want := 429 // untrusted peer ignores the entire header
			if trusted {
				want = 401 // different proxy-appended untrusted hop has its own bucket
			}
			stateWantStatus(t, request("192.0.2.4", "192.0.2.5", false), want)
			stateWantStatus(t, request("198.51.100.99", "192.0.2.4", true), 200)
		})
	}
}

func TestAuthTimeoutNotChargedAsFailure(t *testing.T) {
	f := newStateFixture(t)
	for _, expired := range []bool{false, true} {
		for i := 0; i < authFailPerMin+3; i++ {
			var ctx context.Context
			var cancel context.CancelFunc
			if expired {
				ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			} else {
				ctx, cancel = context.WithCancel(context.Background())
				cancel()
			}
			r := httptest.NewRequest("GET", stateProjectsPath, nil).WithContext(ctx)
			r.Header.Set("Authorization", "Bearer "+f.owner)
			w := httptest.NewRecorder()
			f.srv.Handler().ServeHTTP(w, r)
			cancel()
			stateWantStatus(t, w, 503)
			if w.Header().Get("Retry-After") == "" || strings.TrimSpace(w.Body.String()) != `{"error":"busy"}` {
				t.Fatal("auth timeout did not return a retryable busy response")
			}
		}
	}
	if len(f.srv.limits.fails) != 0 {
		t.Fatal("store timeout charged as auth failure")
	}
	data, err := os.ReadFile(f.logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var entry AccessEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil || entry.AuthFailed {
			t.Fatal("auth timeout logged as credential failure")
		}
	}
	stateWantStatus(t, f.do(t, "GET", stateProjectsPath, f.owner, ""), 200)
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	stateWantStatus(t, f.do(t, "GET", stateProjectsPath, f.owner, ""), 503)
	if len(f.srv.limits.fails) != 0 {
		t.Fatal("closed store charged as auth failure")
	}
}

func TestStateEscapedBodiesFitRequestCap(t *testing.T) {
	for _, tc := range []struct {
		name, body string
	}{
		{"escaped controls", strings.Repeat("\x01", 11000)},
		{"quotes", strings.Repeat(`"`, 32000)},
		{"maximum escaped section", strings.Repeat("\x01", 32768)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStateFixture(t)
			f.grant(t, "state")
			body, err := json.Marshal(map[string]any{"body": tc.body, "summary": "escaped body", "based_on": 0})
			if err != nil {
				t.Fatal(err)
			}
			w := f.do(t, "PUT", stateProjectPath+"/sections/state", f.owner, string(body))
			stateWantStatus(t, w, 200)
			var result struct {
				Section struct {
					Body string `json:"body"`
				} `json:"section"`
			}
			stateDecode(t, w, &result)
			if result.Section.Body != tc.body {
				t.Fatal("escaped section did not round-trip")
			}
		})
	}
}

func TestTrustedProxiesConfig(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		valid       bool
	}{
		{"empty", `[]`, true},
		{"IPs and CIDRs", `["127.0.0.1", "::1", "10.1.0.0/16", "2001:db8::/32"]`, true},
		{"host name", `["private-invalid-value"]`, false},
		{"scoped IPv6", `["fe80::1%lo0"]`, false},
		{"bad mask", `["10.1.0.0/99"]`, false},
		{"wrong type", `"private-invalid-value"`, false},
		{"malformed", `private-invalid-value`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bridge.toml")
			text := "bridge_token_sha256 = \"" + HashToken(testToken) + "\"\ntrusted_proxies = " + tc.value + "\n"
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadConfig(path)
			if (err == nil) != tc.valid {
				t.Fatalf("valid = %v, error = %v", tc.valid, err)
			}
			if err != nil && strings.Contains(err.Error(), "private-invalid-value") {
				t.Fatal("invalid proxy value leaked in error")
			}
		})
	}
}

// holdStateWriteLock represents a separate CLI or process holding the state's
// SQLite writer reservation. It does not use the Store's own connection pool.
func holdStateWriteLock(t *testing.T, f *stateFixture) func() {
	t.Helper()
	path := filepath.Join(filepath.Dir(f.logPath), "state", "state.db")
	u := url.URL{Scheme: "file", Path: path, OmitHost: true}
	db, err := sql.Open("sqlite", u.String()+"?mode=rw&_pragma=busy_timeout(100)")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		_ = conn.Close()
		_ = db.Close()
		t.Fatal(err)
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			_, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK")
			connErr := conn.Close()
			dbErr := db.Close()
			if rollbackErr != nil || connErr != nil || dbErr != nil {
				t.Errorf("release external write lock: rollback %v, connection %v, database %v", rollbackErr, connErr, dbErr)
			}
		})
	}
	t.Cleanup(release)
	return release
}

func TestStateDecisionsBurstHTTP(t *testing.T) {
	f := newStateFixture(t)
	var first projectstate.Decision
	quotaRefusals := 0
	propose := func(key, text string) {
		t.Helper()
		body, err := json.Marshal(map[string]string{"text": text})
		if err != nil {
			t.Fatal(err)
		}
		w := f.do(t, "POST", stateProjectPath+"/decisions", key, string(body))
		switch w.Code {
		case 201:
			var result struct {
				Decision projectstate.Decision `json:"decision"`
			}
			stateDecode(t, w, &result)
			if result.Decision.Status != "proposed" || result.Decision.ProposedBy != "reader-bot" {
				t.Fatalf("unexpected proposal identity or status: %+v", result.Decision)
			}
			if first.ID == "" {
				first = result.Decision
			}
		case 429:
			var result struct {
				Error string `json:"error"`
			}
			stateDecode(t, w, &result)
			if result.Error != "quota" {
				t.Fatalf("burst hit %q instead of the decisions quota", result.Error)
			}
			quotaRefusals++
		default:
			t.Fatalf("proposal status = %d, response %s", w.Code, w.Body.String())
		}
	}
	// Punctuation doubles when rendered as literal Markdown. These attempts and
	// shrinking top-ups all fit in the bridge's single twenty-request burst.
	for i := 0; i < 16; i++ {
		propose(f.reader, strings.Repeat("!", 1000))
	}
	for _, size := range []int{250, 100, 10, 1} {
		propose(f.reader, strings.Repeat("!", size))
	}
	if first.ID == "" || quotaRefusals == 0 {
		t.Fatal("burst did not exercise both an accepted proposal and quota refusal")
	}
	var second struct {
		Decision projectstate.Decision `json:"decision"`
	}
	w := f.do(t, "POST", stateProjectPath+"/decisions", f.owner, `{"text":"Another agent can still propose"}`)
	stateWantStatus(t, w, 201)
	stateDecode(t, w, &second)
	if second.Decision.ProposedBy != "owner-bot" {
		t.Fatalf("second proposal identity = %q", second.Decision.ProposedBy)
	}
	record, err := f.store.Get(context.Background(), stateTestProject)
	if err != nil {
		t.Fatal(err)
	}
	foundDecisions := false
	for _, section := range record.Sections {
		if section.Name == "decisions" {
			foundDecisions = true
			if len(section.Body) >= 32768 {
				t.Fatalf("quota did not leave room in decisions: %d bytes", len(section.Body))
			}
		}
	}
	if !foundDecisions {
		t.Fatal("missing decisions section")
	}

	// Refill only the HTTP limiter. Approval expiry still uses the real clock.
	later := time.Now().Add(2 * time.Minute)
	f.srv.limits.now = func() time.Time { return later }
	decisionPath := stateProjectPath + "/decisions/" + first.ID
	w = f.do(t, "POST", decisionPath+"/request-decided", f.reader, "")
	stateWantStatus(t, w, 202)
	var request struct {
		ApprovalID string `json:"approval_id"`
	}
	stateDecode(t, w, &request)
	if _, err := f.appr.Decide(context.Background(), request.ApprovalID, true, "dan", approvals.ViaLocalUI); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]string{"approval_id": request.ApprovalID})
	if err != nil {
		t.Fatal(err)
	}
	before := f.version(t)
	release := holdStateWriteLock(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	r := httptest.NewRequest("POST", decisionPath+"/apply-decided", strings.NewReader(string(payload))).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+f.reader)
	w = httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, r)
	cancel()
	stateWantStatus(t, w, 503)
	if w.Header().Get("Retry-After") == "" || strings.TrimSpace(w.Body.String()) != `{"error":"busy"}` {
		t.Fatalf("failed apply was not retryable: headers %v, response %s", w.Header(), w.Body.String())
	}
	approved, err := f.appr.Get(context.Background(), request.ApprovalID)
	if err != nil || approved.State != approvals.Approved {
		t.Fatalf("failed state write burned approval: state %s, error %v", approved.State, err)
	}
	release()
	if f.version(t) != before {
		t.Fatal("failed apply changed the project version")
	}
	w = f.do(t, "POST", decisionPath+"/apply-decided", f.reader, string(payload))
	stateWantStatus(t, w, 200)
	var applied struct {
		Decision projectstate.Decision `json:"decision"`
	}
	stateDecode(t, w, &applied)
	if applied.Decision.ID != first.ID || applied.Decision.Text != first.Text || applied.Decision.Status != "decided" || applied.Decision.DecidedBy != "dan" {
		t.Fatalf("retry did not decide the earlier proposal: %+v", applied.Decision)
	}
	consumed, err := f.appr.Get(context.Background(), request.ApprovalID)
	if err != nil || consumed.State != approvals.Consumed {
		t.Fatalf("successful apply did not consume approval: state %s, error %v", consumed.State, err)
	}
}

func TestStateReadsDoNotStallUnderWriteLock(t *testing.T) {
	f := newStateFixture(t)
	f.grant(t, "state")
	otherReader, err := f.store.RegisterAgent(context.Background(), "second-reader")
	if err != nil {
		t.Fatal(err)
	}
	w := f.do(t, "PUT", stateProjectPath+"/sections/state", f.owner, `{"body":"before lock","summary":"initial","based_on":0}`)
	stateWantStatus(t, w, 200)
	release := holdStateWriteLock(t, f)
	paths := []string{stateProjectPath, stateProjectPath + "/version", stateProjectPath + "/changes?since=0", stateProjectsPath}
	type readResult struct {
		path    string
		elapsed time.Duration
		status  int
	}
	reads := make(chan readResult, len(paths))
	read := func(path string) {
		start := time.Now()
		key := f.reader
		if path == stateProjectPath+"/changes?since=0" || path == stateProjectsPath {
			key = otherReader
		}
		w := f.do(t, "GET", path, key, "")
		reads <- readResult{path: path, elapsed: time.Since(start), status: w.Code}
	}
	awaitRead := func() {
		t.Helper()
		select {
		case result := <-reads:
			if result.status != 200 || result.elapsed >= time.Second {
				t.Fatalf("read %s under write lock: status %d after %s", result.path, result.status, result.elapsed)
			}
		case <-time.After(time.Second):
			t.Fatal("state read stalled under an external writer")
		}
	}
	// First exercise all four read routes concurrently with the external lock.
	for _, path := range paths {
		go read(path)
	}
	for range paths {
		awaitRead()
	}

	putDone := make(chan *httptest.ResponseRecorder, 1)
	putStart := time.Now()
	go func() {
		putDone <- f.do(t, "PUT", stateProjectPath+"/sections/state", f.owner, `{"body":"must wait","summary":"blocked","based_on":1}`)
	}()
	// Write-pool occupancy confirms that the PUT passed authentication and
	// reached the handler. Reads use a separate pool.
	deadline := time.Now().Add(time.Second)
	for f.srv.slots.occupied(false) == 0 {
		select {
		case w := <-putDone:
			t.Fatalf("PUT returned before waiting for the write lock: %d", w.Code)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("PUT did not reach the route handler")
		}
		time.Sleep(time.Millisecond)
	}
	for _, path := range paths[:3] {
		go read(path)
	}
	awaitRead()
	go read(paths[3])
	for i := 0; i < 3; i++ {
		awaitRead()
	}
	select {
	case w := <-putDone:
		stateWantStatus(t, w, 503)
		if w.Header().Get("Retry-After") == "" || strings.TrimSpace(w.Body.String()) != `{"error":"busy"}` {
			t.Fatalf("blocked PUT was not retryable: headers %v, response %s", w.Header(), w.Body.String())
		}
		if elapsed := time.Since(putStart); elapsed > 7*time.Second {
			t.Fatalf("PUT exceeded its bounded wait: %s", elapsed)
		}
	case <-time.After(7 * time.Second):
		t.Fatal("PUT did not finish its bounded wait")
	}
	release()
	w = f.do(t, "GET", stateProjectPath, f.reader, "")
	stateWantStatus(t, w, 200)
	var record projectstate.Record
	stateDecode(t, w, &record)
	for _, section := range record.Sections {
		if section.Name == "state" && (section.Body != "before lock" || section.Version != 1) {
			t.Fatalf("blocked PUT changed the section: %+v", section)
		}
	}
}

func fairnessServer(t *testing.T, s *Server) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(s.Handler())
	ts.Config.ReadTimeout = s.http.ReadTimeout
	ts.Config.ReadHeaderTimeout = s.http.ReadHeaderTimeout
	ts.Config.WriteTimeout = s.http.WriteTimeout
	ts.Config.IdleTimeout = s.http.IdleTimeout
	ts.Config.MaxHeaderBytes = s.http.MaxHeaderBytes
	ts.Start()
	t.Cleanup(ts.Close)
	return ts
}

func fairnessChiefFS(t *testing.T, s *Server) {
	t.Helper()
	fsys, errs := NewFS(map[string]string{"files": t.TempDir()}, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	t.Cleanup(fsys.Close)
	s.fs = fsys
}

func fairnessGET(t *testing.T, client *http.Client, base, path, key string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || time.Since(start) >= time.Second {
		t.Fatalf("GET %s: status %d after %s", path, resp.StatusCode, time.Since(start))
	}
}

func TestSlowBodyAgentDoesNotLockOutOthers(t *testing.T) {
	for _, count := range []int{4, 8} {
		t.Run(fmt.Sprintf("connections=%d", count), func(t *testing.T) {
			f := newStateFixture(t)
			fairnessChiefFS(t, f.srv)
			f.srv.bodyTimeout = 500 * time.Millisecond
			ts := fairnessServer(t, f.srv)
			client := &http.Client{Timeout: time.Second}
			var connections []net.Conn
			defer func() {
				for _, c := range connections {
					_ = c.Close()
				}
			}()
			for i := 0; i < count; i++ {
				c, err := net.DialTimeout("tcp", ts.Listener.Addr().String(), time.Second)
				if err != nil {
					t.Fatal(err)
				}
				connections = append(connections, c)
				_ = c.SetDeadline(time.Now().Add(3 * time.Second))
				if _, err := fmt.Fprintf(c, "POST %s/open_items HTTP/1.1\r\nHost: test\r\nAuthorization: Bearer %s\r\nContent-Length: 1000\r\nContent-Type: application/json\r\n\r\n{", stateProjectPath, f.owner); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 3; i++ {
				time.Sleep(50 * time.Millisecond)
				fairnessGET(t, client, ts.URL, stateProjectPath+"/version", f.reader)
				fairnessGET(t, client, ts.URL, "/bridge/v1/fs/roots", testToken)
				if f.srv.slots.occupied(false) != 0 {
					t.Fatal("stalled upload acquired a handler slot")
				}
			}
			for _, c := range connections {
				resp, err := http.ReadResponse(bufio.NewReader(c), nil)
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != 408 && resp.StatusCode != 400 {
					t.Fatalf("slow body status %d", resp.StatusCode)
				}
			}
		})
	}
}

func TestChiefReservedSlot(t *testing.T) {
	f := newStateFixture(t)
	fairnessChiefFS(t, f.srv)
	third, err := f.store.RegisterAgent(context.Background(), "third-bot")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, maxConcurrent)
	release := make(chan struct{})
	f.srv.beforeHandler = func(r *http.Request) {
		if info(r).agent != "" {
			started <- struct{}{}
			<-release
		}
	}
	done := make(chan int, maxConcurrent)
	defer func() {
		close(release)
		for i := 0; i < maxConcurrent; i++ {
			select {
			case code := <-done:
				if code != 200 {
					t.Errorf("admitted agent status %d", code)
				}
			case <-time.After(time.Second):
				t.Error("agent handler did not finish")
			}
		}
	}()
	for _, key := range []string{f.owner, f.reader} {
		for i := 0; i < maxPerPrincipal; i++ {
			go func(key string) { done <- f.do(t, "GET", stateProjectPath+"/version", key, "").Code }(key)
		}
	}
	for i := 0; i < maxConcurrent; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("agent request was not admitted")
		}
	}
	stateWantStatus(t, f.do(t, "GET", "/bridge/v1/fs/roots", testToken, ""), 200)
	for _, key := range []string{f.owner, f.reader} {
		w := f.do(t, "GET", stateProjectPath+"/version", key, "")
		stateWantStatus(t, w, 429)
		if w.Header().Get("Retry-After") == "" {
			t.Fatal("missing Retry-After")
		}
	}
	assertQueuedStateRead(t, f, stateProjectPath+"/version", third)
}

func TestReadsNotBlockedBehindQueuedWrites(t *testing.T) {
	f := newStateFixture(t)
	ctx := context.Background()
	keys := []string{f.owner}
	owners := []string{"owner-bot"}
	for i := 1; i < maxConcurrent; i++ {
		id := fmt.Sprintf("writer-%d", i)
		key, err := f.store.RegisterAgent(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
		owners = append(owners, id)
	}
	approval, err := f.guard.RequestOwnerChange(ctx, "owner-bot", stateTestProject, "state", owners)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.appr.Decide(ctx, approval.ID, true, "dan", approvals.ViaLocalUI); err != nil {
		t.Fatal(err)
	}
	if _, err := f.guard.ApplyOwnerChange(ctx, approval.ID, "owner-bot", stateTestProject, "state", owners); err != nil {
		t.Fatal(err)
	}
	release := holdStateWriteLock(t, f)
	defer release()
	started := make(chan struct{}, maxConcurrent)
	f.srv.beforeHandler = func(r *http.Request) {
		if r.Method == http.MethodPut {
			started <- struct{}{}
		}
	}
	ts := fairnessServer(t, f.srv)
	type result struct {
		status int
		retry  string
		err    error
	}
	done := make(chan result, maxConcurrent)
	client := &http.Client{Timeout: 8 * time.Second}
	for _, key := range keys {
		go func(key string) {
			req, err := http.NewRequest(http.MethodPut, ts.URL+stateProjectPath+"/sections/state", strings.NewReader(`{"body":"queued","summary":"waiting","based_on":0}`))
			if err != nil {
				done <- result{err: err}
				return
			}
			req.Header.Set("Authorization", "Bearer "+key)
			resp, err := client.Do(req)
			if err != nil {
				done <- result{err: err}
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			done <- result{status: resp.StatusCode, retry: resp.Header.Get("Retry-After")}
		}(key)
	}
	for range keys {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("owner PUT did not reach handler")
		}
	}
	for _, path := range []string{stateProjectPath + "/version", stateProjectPath, stateProjectPath + "/changes?since=0"} {
		fairnessGET(t, &http.Client{Timeout: time.Second}, ts.URL, path, f.reader)
	}
	for range keys {
		select {
		case r := <-done:
			if r.err != nil || r.status != 503 || r.retry == "" {
				t.Fatalf("queued PUT: status %d retry %q err %v", r.status, r.retry, r.err)
			}
		case <-time.After(8 * time.Second):
			t.Fatal("queued PUT did not finish")
		}
	}
}

func TestApplyDecidedHTTPDisconnectDoesNotBurnApproval(t *testing.T) {
	for _, phase := range []string{"before_consume", "during_consume"} {
		t.Run(phase, func(t *testing.T) {
			f := newStateFixture(t)
			entered := make(chan struct{})
			var requestCtx context.Context
			var clockCalls atomic.Int32
			a, err := approvals.Open(filepath.Join(t.TempDir(), "approvals.db"), approvals.Options{Now: func() time.Time {
				if clockCalls.Load() > 0 && clockCalls.Add(-1) == 0 {
					close(entered)
					select {
					case <-requestCtx.Done():
					case <-time.After(2 * time.Second):
					}
				}
				return time.Now()
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			f.appr = a
			f.guard = projectstate.NewGuard(f.store, a)
			f.srv.AttachState(NewStateAPI(f.store, f.guard))
			d, err := f.guard.ProposeDecision(context.Background(), "owner-bot", stateTestProject, "A disconnected application")
			if err != nil {
				t.Fatal(err)
			}
			approval, err := f.guard.RequestDecided(context.Background(), "owner-bot", stateTestProject, d.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.Decide(context.Background(), approval.ID, true, "dan", approvals.ViaLocalUI); err != nil {
				t.Fatal(err)
			}
			var first atomic.Bool
			first.Store(true)
			f.srv.state.testBeforeApplyDecided = func(r *http.Request) {
				if !first.Swap(false) {
					return
				}
				requestCtx = r.Context()
				if phase == "before_consume" {
					close(entered)
					select {
					case <-requestCtx.Done():
					case <-time.After(2 * time.Second):
					}
				} else {
					// checkApproval reads the clock first; ConsumeFor's first getTx is
					// second, after its independent transaction lifetime is established.
					clockCalls.Store(2)
				}
			}
			served := make(chan struct{}, 2)
			ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				f.srv.Handler().ServeHTTP(w, r)
				served <- struct{}{}
			}))
			ts.Config.ReadHeaderTimeout = f.srv.http.ReadHeaderTimeout
			ts.Config.ReadTimeout = f.srv.http.ReadTimeout
			ts.Config.WriteTimeout = f.srv.http.WriteTimeout
			ts.Config.IdleTimeout = f.srv.http.IdleTimeout
			ts.Start()
			defer ts.Close()
			c, cancel := context.WithCancel(context.Background())
			defer cancel()
			path := ts.URL + stateProjectPath + "/decisions/" + d.ID + "/apply-decided"
			body := fmt.Sprintf(`{"approval_id":%q}`, approval.ID)
			req, _ := http.NewRequestWithContext(c, "POST", path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+f.owner)
			returned := make(chan error, 1)
			go func() {
				resp, err := ts.Client().Do(req)
				if resp != nil {
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
				returned <- err
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("apply did not reach cancellation phase")
			}
			cancel()
			select {
			case <-returned:
			case <-time.After(3 * time.Second):
				t.Fatal("client did not disconnect")
			}
			select {
			case <-served:
			case <-time.After(3 * time.Second):
				t.Fatal("apply did not finish after disconnect")
			}
			used, err := a.Get(context.Background(), approval.ID)
			if err != nil {
				t.Fatal(err)
			}
			rec, err := f.store.Get(context.Background(), stateTestProject)
			if err != nil {
				t.Fatal(err)
			}
			applied := false
			for _, sec := range rec.Sections {
				if sec.Name == "decisions" {
					applied = strings.Contains(sec.Body, "[decided]")
				}
			}
			if phase == "before_consume" {
				if used.State != approvals.Approved || applied {
					t.Fatalf("pre-consume disconnect: %s applied=%t", used.State, applied)
				}
				retry, _ := http.NewRequest("POST", path, strings.NewReader(body))
				retry.Header.Set("Authorization", "Bearer "+f.owner)
				resp, err := ts.Client().Do(retry)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				if resp.StatusCode != 200 {
					data, _ := io.ReadAll(resp.Body)
					t.Fatalf("retry: %d %s", resp.StatusCode, data)
				}
			} else if used.State != approvals.Consumed || !applied {
				t.Fatalf("consume disconnect burned approval: %s applied=%t", used.State, applied)
			}
		})
	}
}

func TestSlowReadersCannotStarveOtherAgents(t *testing.T) {
	for _, agents := range []int{2, 3} {
		t.Run(fmt.Sprintf("agents=%d", agents), func(t *testing.T) {
			f := newStateFixture(t)
			largeResponseProject(t, f)
			var connectionMu sync.Mutex
			states := make(map[string]http.ConnState)
			f.srv.http.ConnState = func(c net.Conn, state http.ConnState) {
				connectionMu.Lock()
				states[c.RemoteAddr().String()] = state
				connectionMu.Unlock()
			}
			ts := responseSocketServer(t, f.srv)
			var readers []net.Conn
			stop := make(chan struct{})
			t.Cleanup(func() { close(stop) })
			for agent := 0; agent < agents; agent++ {
				key, err := f.store.RegisterAgent(context.Background(), fmt.Sprintf("slow-%d", agent))
				if err != nil {
					t.Fatal(err)
				}
				for i := 0; i < 2; i++ {
					c, resp := slowResponse(t, ts, key)
					readers = append(readers, c)
					// Keep the reader connected and making negligible progress.
					go func() {
						tick := time.NewTicker(50 * time.Millisecond)
						defer tick.Stop()
						var one [1]byte
						for {
							select {
							case <-stop:
								return
							case <-tick.C:
								if _, err := resp.Body.Read(one[:]); err != nil {
									return
								}
							}
						}
					}()
				}
			}
			client := &http.Client{Timeout: 2 * time.Second}
			for i := 0; i < 6; i++ {
				fairnessGET(t, client, ts.URL, stateProjectPath+"/version", f.reader)
				fairnessGET(t, client, ts.URL, stateProjectPath, f.reader)
				if got := f.srv.slots.occupied(true); got != 0 {
					t.Fatalf("slow readers retain %d read slots", got)
				}
				connectionMu.Lock()
				for _, c := range readers {
					if state := states[c.LocalAddr().String()]; state != http.StateActive {
						t.Errorf("slow response no longer active: %s", state)
					}
				}
				connectionMu.Unlock()
				time.Sleep(500 * time.Millisecond)
			}
		})
	}
}

type slotCheckingWriter struct {
	*httptest.ResponseRecorder
	t     *testing.T
	slots *requestSlots
}

func TestStateReadReleasesSlotBeforeResponseWrite(t *testing.T) {
	f := newStateFixture(t)
	largeResponseProject(t, f)
	f.srv.stateWriteTimeout = 500 * time.Millisecond
	closed := make(chan struct{}, 1)
	f.srv.http.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- struct{}{}
		}
	}
	ts := responseSocketServer(t, f.srv)
	_, resp := slowResponse(t, ts, f.owner)
	if got := f.srv.slots.occupied(true); got != 0 {
		t.Fatalf("response write retains %d read slots", got)
	}
	// Draining after the deadline must observe truncation, not a complete reply.
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("response remained open past the state write deadline")
	}
	_, err := io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if err == nil {
		t.Fatal("stalled response was not cut off")
	}
}

func TestPrincipalMixedSlotCap(t *testing.T) {
	f := newStateFixture(t)
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	f.srv.beforeHandler = func(r *http.Request) {
		if info(r).agent == "owner-bot" {
			started <- struct{}{}
			<-release
		}
	}
	done := make(chan int, 2)
	defer func() {
		close(release)
		for i := 0; i < 2; i++ {
			select {
			case status := <-done:
				if status != 200 {
					t.Errorf("held request status %d", status)
				}
			case <-time.After(time.Second):
				t.Error("held request did not finish")
			}
		}
	}()
	go func() { done <- f.do(t, "GET", stateProjectPath+"/version", f.owner, "").Code }()
	go func() {
		done <- f.do(t, "POST", stateProjectPath+"/open_items", f.owner, `{"text":"mixed slots"}`).Code
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("request did not enter handler")
		}
	}
	stateWantStatus(t, f.do(t, "GET", stateProjectPath+"/version", f.owner, ""), 429)
	stateWantStatus(t, f.do(t, "GET", stateProjectPath+"/version", f.reader, ""), 200)
}
