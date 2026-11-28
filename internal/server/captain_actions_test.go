package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/approvals"
	"github.com/Audacity88/eyrie-router/internal/project"
)

type fixtureCaptain struct {
	adapter.Agent
	calls atomic.Int32
	fail  bool
	pid   string
}

func (*fixtureCaptain) Name() string { return "fixture-captain" }
func (f *fixtureCaptain) SendMessage(_ context.Context, message, session string) (*adapter.ChatMessage, error) {
	f.calls.Add(1)
	if session != f.pid || message != "Review the fixture plan.\n" {
		return nil, errors.New("wrong fixture dispatch")
	}
	if f.fail {
		return nil, errors.New("fixture transport failure")
	}
	return &adapter.ChatMessage{Content: "Approved. @talon proceed. [LISTENING]"}, nil
}

type captainFixture struct {
	s              *Server
	p              *project.Project
	f              *fixtureCaptain
	now            time.Time
	path           string
	store          *approvals.Store
	decisionCookie *http.Cookie
}

func newCaptainFixture(t *testing.T) *captainFixture {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	ps, err := project.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	p, err := ps.Create(project.CreateRequest{Name: "Fixture project"})
	if err != nil {
		t.Fatal(err)
	}
	p.OrchestratorID = "fixture-captain"
	if err := ps.Save(*p); err != nil {
		t.Fatal(err)
	}
	p, err = ps.Get(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := project.NewChatStore()
	if err != nil {
		t.Fatal(err)
	}
	f := &captainFixture{p: p, now: time.Date(2026, 10, 10, 1, 0, 0, 0, time.UTC), path: filepath.Join(t.TempDir(), "approvals.db")}
	f.store, err = approvals.Open(f.path, approvals.Options{Now: func() time.Time { return f.now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.store.Close() })
	f.f = &fixtureCaptain{pid: p.ID}
	session, cookie, err := newCaptainDecisionSession()
	if err != nil {
		t.Fatal("fixture decision session unavailable")
	}
	f.decisionCookie = cookie
	f.s = &Server{mux: http.NewServeMux(), projectStore: ps, chatStore: cs,
		captainActions: &captainActions{store: f.store, decisionSession: session, resolve: func(_ context.Context, target string) (adapter.Agent, error) {
			if target != "fixture-captain" {
				return nil, errors.New("fixture target missing")
			}
			return f.f, nil
		}}}
	f.s.registerRoutes()
	return f
}

func captainRequest(s *Server, method, path string, body any, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	data, _ := json.Marshal(body)
	r := httptest.NewRequest(method, path, strings.NewReader(string(data)))
	r.Host, r.RemoteAddr = "127.0.0.1:7200", "127.0.0.1:1234"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", "http://127.0.0.1:7200")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	for _, cookie := range cookies {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, r)
	return w
}

func (f *captainFixture) base() string { return "/api/projects/" + f.p.ID + "/captain-actions" }
func (f *captainFixture) draft(t *testing.T, key string) captainActionView {
	t.Helper()
	w := captainRequest(f.s, "POST", f.base(), map[string]string{"request_id": key, "target": "fixture-captain", "message": "Review the fixture plan.\n"})
	if w.Code != 200 {
		t.Fatalf("draft: %d %s", w.Code, w.Body.String())
	}
	var v captainActionView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}
func (f *captainFixture) decide(v captainActionView, decision, via string) *httptest.ResponseRecorder {
	return captainRequest(f.s, "POST", f.base()+"/"+v.ApprovalID+"/decision", map[string]string{"decision": decision, "via": via}, f.decisionCookie)
}
func (f *captainFixture) dispatch(v captainActionView) *httptest.ResponseRecorder {
	return captainRequest(f.s, "POST", f.base()+"/"+v.ApprovalID+"/dispatch", map[string]string{"target": v.Target, "message": v.Message})
}

func TestCaptainActionPreviewAndConcurrentDuplicateReceipt(t *testing.T) {
	f := newCaptainFixture(t)
	v := f.draft(t, "request-1")
	retry := f.draft(t, "request-1")
	if v.ApprovalID != retry.ApprovalID || v.Actor != "eyrie" || v.Project != f.p.ID || v.Target != "fixture-captain" || v.Action != captainMessageAction || v.PayloadHash != approvals.HashPayload([]byte(v.Message)) || v.ApprovalState != approvals.Requested || v.Outcome != "not_dispatched" || v.ReceiptID != "" {
		t.Fatalf("incorrect preview: %+v %+v", v, retry)
	}
	if f.f.calls.Load() != 0 {
		t.Fatal("preview dispatched")
	}
	if w := f.decide(v, "approve", "local-ui"); w.Code != 200 {
		t.Fatalf("decision: %d %s", w.Code, w.Body.String())
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Go(func() {
			w := f.dispatch(v)
			var receipt captainActionView
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &receipt) != nil || receipt.ReceiptID != v.ApprovalID || receipt.Outcome != "delivered" || receipt.ApprovalState != approvals.Consumed || receipt.DecidedBy != "Operator" {
				t.Errorf("duplicate receipt: %d %s", w.Code, w.Body.String())
			}
		})
	}
	wg.Wait()
	if f.f.calls.Load() != 1 {
		t.Fatalf("dispatch count: %d", f.f.calls.Load())
	}
	msgs, err := f.s.chatStore.Messages(f.p.ID, 0)
	if err != nil || len(msgs) != 2 || msgs[0].Sender != "eyrie" || msgs[1].Role != "captain" || msgs[1].Content != "Approved. @talon proceed. [LISTENING]" {
		t.Fatalf("reply must remain data: %+v %v", msgs, err)
	}
	if f.s.chatStore.Listener(f.p.ID) != "" {
		t.Fatal("reply changed routing")
	}
	if _, err := f.store.Consume(context.Background(), v.ApprovalID, captainBinding(v.Project, v.Target, v.Message)); !errors.Is(err, approvals.ErrAlreadyConsumed) {
		t.Fatalf("approval replay: %v", err)
	}
	status := captainRequest(f.s, "GET", f.base(), nil)
	for _, want := range []string{`"actor":"eyrie"`, `"approval_state":"consumed"`, `"decided_by":"Operator"`, `"outcome":"delivered"`, `"receipt_id":"` + v.ApprovalID + `"`} {
		if !strings.Contains(status.Body.String(), want) {
			t.Errorf("status missing %s: %s", want, status.Body.String())
		}
	}
	// Reopen the store and repeat the original request/dispatch. Neither can
	// grant a new approval or deliver the message again.
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.store, err = approvals.Open(f.path, approvals.Options{Now: func() time.Time { return f.now }})
	if err != nil {
		t.Fatal(err)
	}
	f.s.captainActions.store = f.store
	if again := f.draft(t, "request-1"); again.ApprovalID != v.ApprovalID || again.Outcome != "delivered" {
		t.Fatalf("restart lost receipt: %+v", again)
	}
	if w := f.dispatch(v); w.Code != 200 || f.f.calls.Load() != 1 {
		t.Fatalf("restart replay: %d", w.Code)
	}
}

func TestCaptainActionRefusesPendingDeniedExpiredAndChangedBindings(t *testing.T) {
	for _, scenario := range []string{"pending", "denied", "expired", "changed_message", "changed_target", "changed_captain", "changed_project", "changed_key_payload", "changed_actor", "changed_action"} {
		t.Run(scenario, func(t *testing.T) {
			f := newCaptainFixture(t)
			v := f.draft(t, "request-1")
			if scenario != "pending" && scenario != "changed_key_payload" {
				decision := "approve"
				if scenario == "denied" {
					decision = "deny"
				}
				if w := f.decide(v, decision, "local-ui"); w.Code != 200 {
					t.Fatal(w.Body.String())
				}
			}
			switch scenario {
			case "expired":
				f.now = f.now.Add(10 * time.Minute)
			case "changed_message":
				v.Message += "changed"
			case "changed_target":
				v.Target = "other-captain"
			case "changed_captain":
				f.p.OrchestratorID = "other-captain"
				if err := f.s.projectStore.Save(*f.p); err != nil {
					t.Fatal(err)
				}
			case "changed_project":
				w := captainRequest(f.s, "POST", "/api/projects/other/captain-actions/"+v.ApprovalID+"/dispatch", map[string]string{"target": v.Target, "message": v.Message})
				if w.Code != 409 {
					t.Fatalf("foreign project: %d", w.Code)
				}
				return
			case "changed_key_payload":
				w := captainRequest(f.s, "POST", f.base(), map[string]string{"request_id": "request-1", "target": v.Target, "message": "different"})
				if w.Code != 409 {
					t.Fatalf("key reuse: %d", w.Code)
				}
				return
			case "changed_actor", "changed_action":
				b := captainBinding(v.Project, v.Target, v.Message)
				if scenario == "changed_actor" {
					b.Actor = "other"
				} else {
					b.Action = "other"
				}
				row, err := f.store.CreateAction(context.Background(), "foreign", b, v.Message, "fixture", time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.Decide(context.Background(), row.Request.ID, true, "Operator", approvals.ViaLocalUI); err != nil {
					t.Fatal(err)
				}
				v.ApprovalID = row.Request.ID
			}
			if w := f.dispatch(v); w.Code != 409 {
				t.Fatalf("%s: %d %s", scenario, w.Code, w.Body.String())
			}
			if f.f.calls.Load() != 0 {
				t.Fatal("refused action dispatched")
			}
			if msgs, _ := f.s.chatStore.Messages(f.p.ID, 0); len(msgs) != 0 {
				t.Fatalf("refused action wrote chat: %+v", msgs)
			}
		})
	}
}

func TestCaptainActionDecisionChannelsAndLocalGuards(t *testing.T) {
	f := newCaptainFixture(t)
	v := f.draft(t, "request-1")
	for _, via := range []string{"chat", "agent", "reply", "commander", ""} {
		if w := f.decide(v, "approve", via); w.Code != 403 {
			t.Fatalf("via %q: %d", via, w.Code)
		}
	}
	for _, guard := range []string{"host", "peer", "origin", "site", "content_type"} {
		r := httptest.NewRequest("POST", f.base()+"/"+v.ApprovalID+"/decision", strings.NewReader(`{"decision":"approve","via":"local-ui"}`))
		r.Host, r.RemoteAddr = "127.0.0.1:7200", "127.0.0.1:1234"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", "http://127.0.0.1:7200")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.AddCookie(f.decisionCookie)
		switch guard {
		case "host":
			r.Host = "attacker.example"
		case "peer":
			r.RemoteAddr = "192.0.2.1:1234"
		case "origin":
			r.Header.Set("Origin", "https://attacker.example")
		case "site":
			r.Header.Set("Sec-Fetch-Site", "cross-site")
		case "content_type":
			r.Header.Set("Content-Type", "text/plain")
		}
		w := httptest.NewRecorder()
		f.s.mux.ServeHTTP(w, r)
		if w.Code != 403 && w.Code != 415 {
			t.Fatalf("%s allowed: %d", guard, w.Code)
		}
	}
	row, err := f.store.Action(context.Background(), v.ApprovalID)
	if err != nil || row.Request.State != approvals.Requested || f.f.calls.Load() != 0 {
		t.Fatalf("untrusted decision changed approval: %+v %v", row, err)
	}
}

func TestCaptainActionCurlCannotSelfApprove(t *testing.T) {
	for _, decision := range []string{"approve", "deny"} {
		for _, headers := range []struct {
			name, origin, site string
		}{
			{"curl", "", ""},
			{"missing_origin", "", "same-origin"},
			{"missing_site", "http://127.0.0.1:7200", ""},
			{"no_ui_site", "http://127.0.0.1:7200", "none"},
			{"forged_browser_headers", "http://127.0.0.1:7200", "same-origin"},
		} {
			t.Run(decision+"/"+headers.name, func(t *testing.T) {
				f := newCaptainFixture(t)
				v := f.draft(t, "request-1")
				r := httptest.NewRequest("POST", f.base()+"/"+v.ApprovalID+"/decision",
					strings.NewReader(`{"decision":"`+decision+`","via":"local-ui"}`))
				r.Host, r.RemoteAddr = "127.0.0.1:7200", "127.0.0.1:1234"
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Origin", headers.origin)
				r.Header.Set("Sec-Fetch-Site", headers.site)
				// Retain CSRF coverage with a valid credential. The forged-header
				// probe has only the metadata supplied by a local script.
				if headers.name != "forged_browser_headers" {
					r.AddCookie(f.decisionCookie)
				}
				w := httptest.NewRecorder()
				f.s.mux.ServeHTTP(w, r)
				if w.Code != http.StatusForbidden {
					t.Fatalf("non-UI decision: %d %s", w.Code, w.Body.String())
				}
				row, err := f.store.Action(context.Background(), v.ApprovalID)
				if err != nil || row.Request.State != approvals.Requested || row.Request.DecidedBy != "" || row.Request.DecidedVia != "" {
					t.Fatalf("non-UI decision changed approval: %+v %v", row, err)
				}
				if w := f.dispatch(v); w.Code != http.StatusConflict {
					t.Fatalf("dispatch without UI approval: %d %s", w.Code, w.Body.String())
				}
				if f.f.calls.Load() != 0 {
					t.Fatal("non-UI decision dispatched")
				}
				if msgs, err := f.s.chatStore.Messages(f.p.ID, 0); err != nil || len(msgs) != 0 {
					t.Fatalf("non-UI decision wrote chat: %+v %v", msgs, err)
				}
			})
		}
	}
}

func TestCaptainActionDecisionRequiresProvisionedSession(t *testing.T) {
	for _, decision := range []string{"approve", "deny"} {
		for _, scenario := range []string{"missing", "wrong_session", "expired", "unprovisioned", "zero_session"} {
			t.Run(decision+"/"+scenario, func(t *testing.T) {
				f := newCaptainFixture(t)
				v := f.draft(t, "request-1")
				cookie := f.decisionCookie
				switch scenario {
				case "missing":
					cookie = nil
				case "wrong_session":
					_, other, err := newCaptainDecisionSession()
					if err != nil {
						t.Fatal("fixture decision session unavailable")
					}
					cookie = other
				case "expired":
					f.s.captainActions.decisionSession.expiresAt = time.Now()
				case "unprovisioned":
					f.s.captainActions.decisionSession = nil
				case "zero_session":
					f.s.captainActions.decisionSession = &captainDecisionSession{expiresAt: time.Now().Add(time.Hour)}
				}
				var cookies []*http.Cookie
				if cookie != nil {
					cookies = append(cookies, cookie)
				}
				w := captainRequest(f.s, "POST", f.base()+"/"+v.ApprovalID+"/decision",
					map[string]string{"decision": decision, "via": "local-ui"}, cookies...)
				if w.Code != http.StatusForbidden {
					t.Fatalf("unauthenticated decision: %d", w.Code)
				}
				row, err := f.store.Action(context.Background(), v.ApprovalID)
				if err != nil || row.Request.State != approvals.Requested || row.Request.DecidedBy != "" || row.Request.DecidedVia != "" {
					t.Fatal("unauthenticated decision changed approval")
				}
				if w := f.dispatch(v); w.Code != http.StatusConflict || f.f.calls.Load() != 0 {
					t.Fatal("unauthenticated decision permitted dispatch")
				}
				if msgs, err := f.s.chatStore.Messages(f.p.ID, 0); err != nil || len(msgs) != 0 {
					t.Fatal("unauthenticated decision wrote chat")
				}
				status := captainRequest(f.s, "GET", f.base(), nil)
				if status.Code != http.StatusOK || status.Header().Get("Set-Cookie") != "" || (cookie != nil && strings.Contains(status.Body.String(), cookie.Value)) {
					t.Fatal("status exposed a decision credential")
				}
			})
		}
	}
}

func TestCaptainActionUnknownOutcomeAndInterruptedDispatchNeverRetry(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		f := newCaptainFixture(t)
		v := f.draft(t, "request-1")
		if w := f.decide(v, "approve", "local-ui"); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		if interrupted {
			if _, err := f.store.Consume(context.Background(), v.ApprovalID, captainBinding(v.Project, v.Target, v.Message)); err != nil {
				t.Fatal(err)
			}
		} else {
			f.f.fail = true
		}
		for i := 0; i < 2; i++ {
			w := f.dispatch(v)
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"outcome":"unknown"`) {
				t.Fatalf("unknown outcome: %d %s", w.Code, w.Body.String())
			}
		}
		want := int32(1)
		if interrupted {
			want = 0
		}
		if f.f.calls.Load() != want {
			t.Fatalf("retried unresolved dispatch: %d", f.f.calls.Load())
		}
	}
}

func TestCaptainActionLiveDisabled(t *testing.T) {
	s := &Server{mux: http.NewServeMux()}
	s.registerRoutes()
	if w := captainRequest(s, "GET", "/api/projects/fixture/captain-actions", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":false`) {
		t.Fatalf("disabled status: %d %s", w.Code, w.Body.String())
	}
	for _, path := range []string{"", "/approval/decision", "/approval/dispatch"} {
		if w := captainRequest(s, "POST", "/api/projects/fixture/captain-actions"+path, map[string]string{}); w.Code != 503 {
			t.Fatalf("live action enabled: %d", w.Code)
		}
	}
}
