package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/approvals"
	"github.com/Audacity88/eyrie-router/internal/config"
)

func TestProbePickerDecisionCookieLeaksToOtherLoopbackPort(t *testing.T) {
	s, dir, sel := productionPickerFixtureState(t)
	p := pickerWorkerRequest(t, s, sel)
	bootstrap := pickerBootstrap(t, s)
	exchanged := pickerWorkerCall(s, "/api/picker/workers/session", map[string]string{"bootstrap": bootstrap})
	if exchanged.Code != http.StatusNoContent && exchanged.Code != http.StatusOK {
		t.Fatal("trusted session exchange failed")
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	dashboard, _ := url.Parse("http://127.0.0.1:7200/api/picker/workers/session")
	collector, _ := url.Parse("http://127.0.0.1:7201/api/picker/workers/collect")
	jar.SetCookies(dashboard, exchanged.Result().Cookies())
	// A hostile local server receives every cookie sent to its port, then
	// replays it to Eyrie with forged browser metadata and typed approval.
	stolen := jar.Cookies(collector)
	data, _ := json.Marshal(pickerWorkerDecision(p))
	r := httptest.NewRequest("POST", dashboard.Scheme+"://"+dashboard.Host+"/api/picker/workers/decide", strings.NewReader(string(data)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", requestOrigin(r))
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	for _, cookie := range stolen {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	s.server.Handler.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		if w.Code == http.StatusAccepted {
			waitWorkerJob(t, s, sel.Worker.AttemptID)
		}
		t.Fatalf("cross-port cookie theft allowed forged decision: status %d", w.Code)
	}
	approval, err := s.pickerApprovals.Get(context.Background(), p.ApprovalID)
	if err != nil || approval.State != approvals.Requested {
		t.Fatal("cross-port request changed approval state")
	}
	assertPickerNoProcess(t, dir)
}

func pickerSessionCredential(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var session struct {
		Credential string    `json:"credential"`
		ExpiresAt  time.Time `json:"expires_at"`
	}
	if w.Code != http.StatusOK || w.Header().Get("Set-Cookie") != "" || w.Header().Get("Cache-Control") != "no-store" ||
		json.Unmarshal(w.Body.Bytes(), &session) != nil || session.Credential == "" || !time.Now().Before(session.ExpiresAt) {
		t.Fatal("trusted exchange must return an unexpired explicit credential without a cookie")
	}
	return session.Credential
}

func TestPickerSessionLegacyCookiesAndOtherOriginsCannotReadOrDecide(t *testing.T) {
	s, dir, sel := productionPickerFixtureState(t)
	p := pickerWorkerRequest(t, s, sel)
	var launch string
	s.pickerBrowserLaunch = func(_ context.Context, value string) error { launch = value; return nil }
	opened := pickerWorkerCall(s, "/api/picker/workers/open-session", map[string]any{
		"selection": p.Scope.Selection, "approval_id": p.ApprovalID, "payload_hash": p.PayloadHash,
	})
	if opened.Code != http.StatusAccepted {
		t.Fatal("pending approval browser launch failed")
	}
	u, _ := url.Parse(launch)
	fragment, _ := url.ParseQuery(u.Fragment)
	credential := pickerSessionCredential(t, pickerWorkerCall(s, "/api/picker/workers/session", map[string]string{"bootstrap": fragment.Get("picker_session")}))
	for _, operation := range []string{"pending", "approve", "deny"} {
		for _, origin := range []string{"http://127.0.0.1:7200", "http://127.0.0.1:7201", "http://localhost:7200"} {
			t.Run(operation+"/"+origin, func(t *testing.T) {
				body := pickerWorkerDecision(p)
				body["decision"] = operation
				data, _ := json.Marshal(body)
				route, method := "/api/picker/workers/decide", "POST"
				if operation == "pending" {
					route, method = "/api/picker/workers/pending?approval_id="+url.QueryEscape(p.ApprovalID), "GET"
				}
				r := httptest.NewRequest(method, origin+route, strings.NewReader(string(data)))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Origin", origin)
				r.Header.Set("Sec-Fetch-Site", "same-origin")
				// Even a cookie containing the current credential grants nothing.
				r.AddCookie(&http.Cookie{Name: "eyrie-picker-decision", Value: credential})
				if origin != "http://127.0.0.1:7200" {
					r.Header.Set(pickerDecisionHeader, credential)
				}
				w := httptest.NewRecorder()
				s.server.Handler.ServeHTTP(w, r)
				if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), credential) {
					t.Fatalf("untrusted read/decision = %d", w.Code)
				}
			})
		}
	}
	r := httptest.NewRequest("GET", "http://127.0.0.1:7200/api/picker/workers/pending?approval_id="+url.QueryEscape(p.ApprovalID), nil)
	r.Header.Set(pickerDecisionHeader, credential)
	w := httptest.NewRecorder()
	s.server.Handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatal("explicit canonical-origin credential could not retrieve pending scope")
	}
	approval, err := s.pickerApprovals.Get(context.Background(), p.ApprovalID)
	if err != nil || approval.State != approvals.Requested {
		t.Fatal("untrusted requests changed approval state")
	}
	assertPickerNoProcess(t, dir)
}

func productionPickerFixture(t *testing.T) (*Server, string, pickerWorkerSelection) {
	t.Helper()
	requireWorkerContainment(t)
	return productionPickerFixtureState(t)
}

func productionPickerFixtureState(t *testing.T) (*Server, string, pickerWorkerSelection) {
	t.Helper()
	// Reuse only the persisted project/runtime data and fake CLI. New creates
	// its own session state and approval store; no credential is injected.
	_, dir, sel, _, _ := pickerWorkerFixtureState(t)
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	s, err := New(config.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	if s.pickerDecisionSession == nil || s.pickerDecisionSession.digest != ([sha256.Size]byte{}) || s.pickerBrowserLaunch == nil {
		t.Fatal("New must await a trusted browser launch")
	}
	return s, dir, sel
}

func pickerBootstrap(t *testing.T, s *Server) string {
	t.Helper()
	var launch string
	// Replace only the OS transport so tests don't open Operator's actual browser.
	s.pickerBrowserLaunch = func(_ context.Context, value string) error { launch = value; return nil }
	w := pickerWorkerCall(s, "/api/picker/workers/open-session", struct{}{})
	if w.Code != http.StatusAccepted || w.Header().Get("Set-Cookie") != "" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("production browser-opening action unavailable")
	}
	u, err := url.Parse(launch)
	if err != nil {
		t.Fatal("trusted browser URL invalid")
	}
	params, err := url.ParseQuery(u.Fragment)
	if err != nil || params.Get("picker_session") == "" || u.RawQuery != "" || u.Host != "127.0.0.1:7200" {
		t.Fatal("browser capability must be in the fragment only")
	}
	if strings.Contains(w.Body.String(), params.Get("picker_session")) || strings.Contains(w.Body.String(), launch) {
		t.Fatal("browser-opening response exposed approval authority")
	}
	return params.Get("picker_session")
}

func TestPickerSessionProductionLaunchAllowsApprovalAndDenial(t *testing.T) {
	for _, decision := range []string{"approve", "deny"} {
		t.Run(decision, func(t *testing.T) {
			s, dir, sel := productionPickerFixture(t)
			p := pickerWorkerRequest(t, s, sel)
			body := pickerWorkerDecision(p)
			body["decision"] = decision
			if w := pickerWorkerCall(s, "/api/picker/workers/decide", body); w.Code != http.StatusForbidden {
				t.Fatalf("unpaired production decision = %d", w.Code)
			}
			bootstrap := pickerBootstrap(t, s)
			if w := pickerWorkerCall(s, "/api/picker/workers/decide", body); w.Code != http.StatusForbidden {
				t.Fatal("browser-opening caller could self-approve")
			}
			page := httptest.NewRecorder()
			s.server.Handler.ServeHTTP(page, httptest.NewRequest("GET", "http://127.0.0.1:7200/picker", nil))
			if page.Code != http.StatusOK || page.Header().Get("Set-Cookie") != "" || strings.Contains(page.Body.String(), bootstrap) {
				t.Fatal("plain UI load exposed approval authority")
			}
			w := pickerWorkerCall(s, "/api/picker/workers/session", map[string]string{"bootstrap": bootstrap})
			credential := pickerSessionCredential(t, w)
			if w := pickerWorkerCall(s, "/api/picker/workers/session", map[string]string{"bootstrap": bootstrap}); w.Code != http.StatusForbidden || w.Header().Get("Set-Cookie") != "" {
				t.Fatal("bootstrap replay issued another credential")
			}
			assertPickerNoProcess(t, dir)
			if w := pickerWorkerCall(s, "/api/picker/workers/decide", body, credential); decision == "approve" && w.Code != http.StatusAccepted || decision == "deny" && w.Code != http.StatusOK {
				t.Fatalf("authenticated production %s = %d", decision, w.Code)
			}
			approval, err := s.pickerApprovals.Get(context.Background(), p.ApprovalID)
			if err != nil || approval.DecidedBy != "operator" || approval.DecidedVia != approvals.ViaLocalUI {
				t.Fatal("production decision lost authenticated identity")
			}
			if decision == "approve" {
				job := waitWorkerJob(t, s, sel.Worker.AttemptID)
				receipts := job.recorder.Receipts()
				if len(receipts) != 3 || receipts[2].OfferingID != sel.OfferingID || receipts[2].Model != sel.Model ||
					receipts[2].Harness != sel.Harness || receipts[2].ApprovalID != p.ApprovalID || approval.State != approvals.Consumed {
					t.Fatal("production dispatch lost the frozen selection")
				}
			} else {
				if approval.State != approvals.Denied {
					t.Fatal("production denial not recorded")
				}
				assertPickerNoProcess(t, dir)
			}
			if w := pickerWorkerCall(s, "/api/picker/workers/decide", body, credential); w.Code != http.StatusConflict {
				t.Fatal("production decision replay accepted")
			}
		})
	}
}

func TestPickerSessionBootstrapRefusesForgeryExpiryAndWrongOrigin(t *testing.T) {
	for _, kind := range []string{"missing", "forged", "expired", "wrong_origin", "no_launch"} {
		t.Run(kind, func(t *testing.T) {
			s, dir, _ := productionPickerFixture(t)
			bootstrap := pickerBootstrap(t, s)
			route := "http://127.0.0.1:7200/api/picker/workers/session"
			switch kind {
			case "missing":
				bootstrap = ""
			case "forged":
				_, other, err := newPickerDecisionSession()
				if err != nil {
					t.Fatal("fixture credential unavailable")
				}
				bootstrap = other
			case "expired":
				s.pickerDecisionSession.bootstrapExpiry = time.Now()
			case "wrong_origin":
				route = "http://localhost:7201/api/picker/workers/session"
			case "no_launch":
				s.pickerDecisionSession = &pickerDecisionSession{}
			}
			r := httptest.NewRequest("POST", route, strings.NewReader(`{"bootstrap":"`+bootstrap+`"}`))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Origin", requestOrigin(r))
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			w := httptest.NewRecorder()
			s.server.Handler.ServeHTTP(w, r)
			if w.Code != http.StatusForbidden || w.Header().Get("Set-Cookie") != "" || strings.Contains(w.Body.String(), bootstrap) && bootstrap != "" {
				t.Fatal("untrusted exchange issued or exposed a credential")
			}
			assertPickerNoProcess(t, dir)
		})
	}
}

func TestPickerSessionConcurrentBootstrapConsumesOnce(t *testing.T) {
	s, dir, _ := productionPickerFixture(t)
	bootstrap := pickerBootstrap(t, s)
	var wg sync.WaitGroup
	statuses := make(chan int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses <- pickerWorkerCall(s, "/api/picker/workers/session", map[string]string{"bootstrap": bootstrap}).Code
		}()
	}
	wg.Wait()
	close(statuses)
	accepted := 0
	for code := range statuses {
		if code == http.StatusOK {
			accepted++
		} else if code != http.StatusForbidden {
			t.Fatalf("concurrent exchange = %d", code)
		}
	}
	if accepted != 1 {
		t.Fatal("bootstrap issued multiple credentials")
	}
	assertPickerNoProcess(t, dir)
}

func TestPickerSessionBrowserDeliveryUsesOnlyDashboardDestination(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "forged_destination", true: "launcher_failure"}[fail], func(t *testing.T) {
			s, dir, _ := productionPickerFixture(t)
			var launch string
			s.pickerBrowserLaunch = func(_ context.Context, value string) error {
				launch = value
				if fail {
					return errors.New(value) // The HTTP error must discard launcher details.
				}
				return nil
			}
			destination := "http://127.0.0.2:7200/api/picker/workers/open-session"
			if fail {
				destination = "http://localhost:7201/api/picker/workers/open-session"
			}
			r := httptest.NewRequest("POST", destination, strings.NewReader("{}"))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Origin", requestOrigin(r))
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			w := httptest.NewRecorder()
			s.server.Handler.ServeHTTP(w, r)
			want := http.StatusAccepted
			if fail {
				want = http.StatusServiceUnavailable
			}
			if w.Code != want || w.Header().Get("Set-Cookie") != "" {
				t.Fatal("browser-opening response supplied authority or ignored launcher failure")
			}
			u, err := url.Parse(launch)
			if err != nil || u.Host != "127.0.0.1:7200" || u.Path != "/picker" || u.RawQuery != "" {
				t.Fatal("browser capability delivered to client-selected destination")
			}
			params, err := url.ParseQuery(u.Fragment)
			if err != nil || params.Get("picker_session") == "" || strings.Contains(w.Body.String(), params.Get("picker_session")) {
				t.Fatal("browser-opening response exposed capability")
			}
			assertPickerNoProcess(t, dir)
		})
	}
}

func TestPickerSessionProductionReopensAfterExpiry(t *testing.T) {
	s, dir, sel := productionPickerFixture(t)
	p := pickerWorkerRequest(t, s, sel)
	exchange := func() string {
		bootstrap := pickerBootstrap(t, s)
		w := pickerWorkerCall(s, "/api/picker/workers/session", map[string]string{"bootstrap": bootstrap})
		return pickerSessionCredential(t, w)
	}
	old := exchange()
	s.pickerDecisionSession.mu.Lock()
	s.pickerDecisionSession.expiresAt = time.Now()
	s.pickerDecisionSession.mu.Unlock()
	if w := pickerWorkerCall(s, "/api/picker/workers/decide", pickerWorkerDecision(p), old); w.Code != http.StatusForbidden {
		t.Fatal("expired production session dispatched")
	}
	current := exchange()
	if w := pickerWorkerCall(s, "/api/picker/workers/decide", pickerWorkerDecision(p), old); w.Code != http.StatusForbidden {
		t.Fatal("previous production session was restored")
	}
	body := pickerWorkerDecision(p)
	body["decision"] = "deny"
	if w := pickerWorkerCall(s, "/api/picker/workers/decide", body, current); w.Code != http.StatusOK {
		t.Fatal("reopened production session could not deny")
	}
	assertPickerNoProcess(t, dir)
}

func TestPickerSessionResumesPendingFromLocalhostAndVite(t *testing.T) {
	for _, origin := range []string{"http://localhost:7200", "http://localhost:5173"} {
		for _, decision := range []string{"approve", "deny"} {
			t.Run(origin+"/"+decision, func(t *testing.T) {
				s, dir, sel := productionPickerFixtureState(t)
				call := func(method, origin, route string, body any, credential string) *httptest.ResponseRecorder {
					data, err := json.Marshal(body)
					if err != nil {
						t.Fatal(err)
					}
					r := httptest.NewRequest(method, origin+route, strings.NewReader(string(data)))
					r.Header.Set("Content-Type", "application/json")
					r.Header.Set("Origin", origin)
					r.Header.Set("Sec-Fetch-Site", "same-origin")
					if credential != "" {
						r.Header.Set(pickerDecisionHeader, credential)
					}
					w := httptest.NewRecorder()
					s.server.Handler.ServeHTTP(w, r)
					return w
				}
				requested := call("POST", origin, "/api/picker/workers/request", sel, "")
				var original pickerWorkerApproval
				if requested.Code != http.StatusCreated || json.Unmarshal(requested.Body.Bytes(), &original) != nil {
					t.Fatal("entry origin could not request approval")
				}
				input := map[string]any{"approval_id": original.ApprovalID, "payload_hash": original.PayloadHash, "selection": original.Scope.Selection}
				var launch string
				s.pickerBrowserLaunch = func(_ context.Context, value string) error { launch = value; return nil }
				opened := call("POST", origin, "/api/picker/workers/open-session", input, "")
				if opened.Code != http.StatusAccepted || opened.Header().Get("Set-Cookie") != "" {
					t.Fatal("entry origin could not open pending approval")
				}
				u, err := url.Parse(launch)
				if err != nil || u.Scheme+"://"+u.Host != "http://127.0.0.1:7200" || u.Path != "/picker/approval" || u.RawQuery != (url.Values{"approval_id": {original.ApprovalID}}).Encode() {
					t.Fatal("pending approval did not open at configured dashboard")
				}
				fragment, _ := url.ParseQuery(u.Fragment)
				bootstrap := fragment.Get("picker_session")
				if bootstrap == "" || strings.Contains(opened.Body.String(), bootstrap) || strings.Contains(launch, sel.Worker.Prompt) {
					t.Fatal("HTTP caller received authority or browser URL exposed scope")
				}
				if w := call("GET", origin, "/api/picker/workers/pending?approval_id="+url.QueryEscape(original.ApprovalID), nil, ""); w.Code != http.StatusForbidden {
					t.Fatal("unpaired caller retrieved authenticated pending request")
				}
				// Simulate a fresh default browser/profile: it exchanges only the
				// launch capability and never inherits the original tab's state.
				exchanged := pickerWorkerCall(s, "/api/picker/workers/session", map[string]string{"bootstrap": bootstrap})
				credential := pickerSessionCredential(t, exchanged)
				var resumed pickerWorkerApproval
				for i := 0; i < 2; i++ { // Refresh retrieves the same frozen request.
					pending := call("GET", "http://127.0.0.1:7200", "/api/picker/workers/pending?approval_id="+url.QueryEscape(original.ApprovalID), nil, credential)
					if pending.Code != http.StatusOK || pending.Header().Get("Cache-Control") != "no-store" ||
						json.Unmarshal(pending.Body.Bytes(), &resumed) != nil || !reflect.DeepEqual(original, resumed) {
						t.Fatal("authenticated browser lost or changed the pending scope")
					}
				}
				assertPickerNoProcess(t, dir)
				body := map[string]any{"selection": resumed.Scope.Selection, "approval_id": resumed.ApprovalID,
					"payload_hash": resumed.PayloadHash, "decision": decision, "typed": "approve " + resumed.ApprovalID}
				if w := call("POST", origin, "/api/picker/workers/decide", body, ""); w.Code != http.StatusForbidden {
					t.Fatal("opening caller gained decision authority")
				}
				if decision == "approve" {
					requireWorkerContainment(t)
				}
				w := pickerWorkerCall(s, "/api/picker/workers/decide", body, credential)
				if decision == "approve" {
					if w.Code != http.StatusAccepted {
						t.Fatalf("resumed approval = %d", w.Code)
					}
					job := waitWorkerJob(t, s, sel.Worker.AttemptID)
					receipts := job.recorder.Receipts()
					if len(receipts) != 3 || receipts[2].ApprovalID != original.ApprovalID || receipts[2].OfferingID != sel.OfferingID || receipts[2].Model != sel.Model || receipts[2].Harness != sel.Harness {
						t.Fatal("resumed runtime did not match frozen selection")
					}
				} else {
					if w.Code != http.StatusOK {
						t.Fatalf("resumed denial = %d", w.Code)
					}
					assertPickerNoProcess(t, dir)
				}
				if w := pickerWorkerCall(s, "/api/picker/workers/decide", body, credential); w.Code != http.StatusConflict {
					t.Fatal("resumed decision replay accepted")
				}
				if w := call("GET", "http://127.0.0.1:7200", "/api/picker/workers/pending?approval_id="+url.QueryEscape(original.ApprovalID), nil, credential); w.Code != http.StatusConflict {
					t.Fatal("decided request still presented as pending")
				}
			})
		}
	}
}

func TestPickerSessionRefusesChangedOrExpiredPendingRequest(t *testing.T) {
	for _, kind := range []string{"selection", "hash", "expired", "denied"} {
		t.Run(kind, func(t *testing.T) {
			s, dir, sel, now, _ := pickerWorkerFixtureState(t)
			s.cfg = config.DefaultConfig()
			p := pickerWorkerRequest(t, s, sel)
			input := map[string]any{"approval_id": p.ApprovalID, "payload_hash": p.PayloadHash, "selection": p.Scope.Selection}
			switch kind {
			case "selection":
				sel.Worker.Prompt = "A different task"
				input["selection"] = sel
			case "hash":
				input["payload_hash"] = approvals.HashPayload([]byte("changed"))
			case "expired":
				*now = now.Add(pickerWorkerApprovalTTL)
			case "denied":
				if _, err := s.pickerApprovals.Decide(context.Background(), p.ApprovalID, false, "operator", approvals.ViaLocalUI); err != nil {
					t.Fatal(err)
				}
			}
			s.pickerBrowserLaunch = func(context.Context, string) error { t.Fatal("invalid pending request opened browser"); return nil }
			if w := pickerWorkerCall(s, "/api/picker/workers/open-session", input); w.Code != http.StatusConflict || w.Header().Get("Set-Cookie") != "" {
				t.Fatalf("invalid pending request = %d", w.Code)
			}
			assertPickerNoProcess(t, dir)
		})
	}
}

func TestPickerSessionEachTabKeepsItsPendingRequestAfterAnotherExchange(t *testing.T) {
	s, dir, sel := productionPickerFixture(t)
	a := pickerWorkerRequest(t, s, sel)
	sel.Worker.RequestID = "request-b"
	sel.Worker.TaskID = "task-b"
	sel.Worker.AttemptID = "attempt-b"
	sel.Worker.Prompt = "Read the second fixture"
	b := pickerWorkerRequest(t, s, sel)
	open := func(p pickerWorkerPreview) (*url.URL, string) {
		t.Helper()
		var launch string
		s.pickerBrowserLaunch = func(_ context.Context, value string) error { launch = value; return nil }
		input := map[string]any{"approval_id": p.ApprovalID, "payload_hash": p.PayloadHash, "selection": p.Scope.Selection}
		opened := pickerWorkerCall(s, "/api/picker/workers/open-session", input)
		if opened.Code != http.StatusAccepted || opened.Header().Get("Set-Cookie") != "" {
			t.Fatal("pending browser launch unavailable")
		}
		u, err := url.Parse(launch)
		if err != nil || u.Path != "/picker/approval" || u.Query().Get("approval_id") != p.ApprovalID || len(u.Query()) != 1 {
			t.Fatal("approval tab is not bound to its requested identity")
		}
		fragment, _ := url.ParseQuery(u.Fragment)
		bootstrap := fragment.Get("picker_session")
		if bootstrap == "" || strings.Contains(opened.Body.String(), bootstrap) || strings.Contains(u.RawQuery, bootstrap) {
			t.Fatal("launch capability missing or exposed outside browser fragment")
		}
		w := pickerWorkerCall(s, "/api/picker/workers/session", map[string]string{"bootstrap": bootstrap})
		return u, pickerSessionCredential(t, w)
	}
	get := func(query string, credential string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", "http://127.0.0.1:7200/api/picker/workers/pending"+query, nil)
		if credential != "" {
			r.Header.Set(pickerDecisionHeader, credential)
		}
		w := httptest.NewRecorder()
		s.server.Handler.ServeHTTP(w, r)
		return w
	}
	aURL, _ := open(a)
	bURL, credential := open(b)
	// Browser storage shares the replaced credential across same-origin tabs. Refresh each
	// page using its own unchanged URL and the latest shared credential.
	var resumedA pickerWorkerPreview
	for i := 0; i < 2; i++ {
		for _, tab := range []struct {
			page     *url.URL
			expected pickerWorkerPreview
		}{{aURL, a}, {bURL, b}} {
			w := get("?"+tab.page.RawQuery, credential)
			var resumed pickerWorkerPreview
			if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" ||
				json.Unmarshal(w.Body.Bytes(), &resumed) != nil || !reflect.DeepEqual(resumed, tab.expected) {
				t.Fatal("refresh retrieved another tab's frozen request")
			}
			if resumed.ApprovalID == a.ApprovalID {
				resumedA = resumed
			}
		}
	}
	if w := get("?"+aURL.RawQuery, ""); w.Code != http.StatusForbidden {
		t.Fatal("stable request identifier granted decision-session authority")
	}
	sel.Worker.AttemptID = "unpaired-attempt"
	unpaired := pickerWorkerRequest(t, s, sel)
	for _, query := range []string{"", "?approval_id=", "?approval_id=" + url.QueryEscape(unpaired.ApprovalID)} {
		if w := get(query, credential); w.Code != http.StatusConflict {
			t.Fatal("missing or unpaired identity fell back to another pending request")
		}
	}
	assertPickerNoProcess(t, dir)
	deny := pickerWorkerDecision(resumedA)
	deny["decision"] = "deny"
	if w := pickerWorkerCall(s, "/api/picker/workers/decide", deny, credential); w.Code != http.StatusOK {
		t.Fatal("refreshed first tab could not deny its own request")
	}
	aRecord, aErr := s.pickerApprovals.Get(context.Background(), a.ApprovalID)
	bRecord, bErr := s.pickerApprovals.Get(context.Background(), b.ApprovalID)
	if aErr != nil || bErr != nil || aRecord.State != approvals.Denied || bRecord.State != approvals.Requested {
		t.Fatal("first tab's denial changed the second request")
	}
	if w := get("?"+aURL.RawQuery, credential); w.Code != http.StatusConflict {
		t.Fatal("decided tab fell back to the other pending request")
	}
	assertPickerNoProcess(t, dir)
	if w := pickerWorkerCall(s, "/api/picker/workers/decide", pickerWorkerDecision(b), credential); w.Code != http.StatusAccepted {
		t.Fatal("second request could not launch its own frozen attempt")
	}
	job := waitWorkerJob(t, s, b.Scope.Selection.Worker.AttemptID)
	receipts := job.recorder.Receipts()
	if len(receipts) != 3 || receipts[2].ApprovalID != b.ApprovalID || receipts[2].AttemptID != b.Scope.Selection.Worker.AttemptID ||
		receipts[2].TaskID != b.Scope.Selection.Worker.TaskID || receipts[2].OfferingID != b.Scope.Selection.OfferingID ||
		receipts[2].Model != b.Scope.Selection.Model || receipts[2].Harness != b.Scope.Selection.Harness {
		t.Fatal("second tab dispatched another request or runtime")
	}
}
