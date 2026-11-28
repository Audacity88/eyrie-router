package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
)

func TestApprovalAccountConfirmationShowsInvisibleBindingCharacters(t *testing.T) {
	for _, invisible := range []rune{'\ufe0f', '\U000e0100', '\u034f', '\u115f', '\u3164', '\uffa0', '\u202e', '\n'} {
		t.Run(fmt.Sprintf("%U", invisible), func(t *testing.T) {
			text := "notes" + string(invisible) + ".txt"
			escape := fmt.Sprintf(`\u%04x`, invisible)
			if invisible > 0xffff {
				escape = fmt.Sprintf(`\U%08x`, invisible)
			} else if invisible == '\n' {
				escape = `\n`
			}
			binding := approvals.Binding{Project: text, Actor: text, Target: text, Action: text, PayloadHash: "fixture-hash"}
			prompt := approvalPrompt{binding: binding, Record: approvals.Request{ID: "fixture-id"}}
			reason := approvalConfirmationReason(prompt, adapter.ApprovalApprove)
			for _, label := range []string{"Project", "agent", "target", "action"} {
				want := label + ` "notes` + escape + `.txt"`
				if !strings.Contains(reason, want) {
					t.Errorf("confirmation hides %s binding: %q; want %q", label, reason, want)
				}
			}
			if strings.ContainsRune(reason, invisible) || prompt.binding != binding {
				t.Fatal("confirmation contains an invisible rune or changed its binding")
			}
		})
	}
}

func approvalFixture(t *testing.T) (*Server, adapter.ApprovalRequest) {
	t.Helper()
	return approvalFixtureWithOptions(t, approvals.Options{})
}

func approvalFixtureWithOptions(t *testing.T, opts approvals.Options) (*Server, adapter.ApprovalRequest) {
	t.Helper()
	store, err := approvals.Open(filepath.Join(t.TempDir(), "ap", "db"), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	relay := newApprovalRelay(store)
	relay.confirm = func(context.Context, string) error { return nil }
	return &Server{approvals: relay}, adapter.ApprovalRequest{WaitsForDecision: true, Agent: "fixture", Method: "item/commandExecution/requestApproval", Target: "thread/turn", Payload: []byte("private-payload-marker"), Options: []string{adapter.ApprovalApprove, adapter.ApprovalDeny}, Summary: "private-payload-marker", Command: "private-payload-marker", Raw: "private-payload-marker"}
}

func liveApproval(t *testing.T, s *Server) approvalPrompt {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.approvals.mu.Lock()
		for _, p := range s.approvals.live {
			s.approvals.mu.Unlock()
			return p
		}
		s.approvals.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	t.Fatal("no live approval")
	return approvalPrompt{}
}

func decideFixture(s *Server, projectID, id, option, origin, peer string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "http://localhost:7200/api/projects/"+projectID+"/approvals/"+id, strings.NewReader(`{"decision":"`+option+`"}`))
	r.RemoteAddr = peer
	r.Header.Set("Content-Type", "application/json")
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	r.SetPathValue("id", projectID)
	r.SetPathValue("aid", id)
	w := httptest.NewRecorder()
	localApprovalUI(s.handleDecideApproval)(w, r)
	return w
}

func TestDurableApprovalScopedUIDecisionAndConsumption(t *testing.T) {
	s, req := approvalFixture(t)
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan adapter.ApprovalDecision, 1)
	go func() { d, _ := s.approvals.approver("project", nil)(ctx, req); done <- d }()
	p := liveApproval(t, s)
	cases := []struct {
		project, option, origin, peer string
		status                        int
	}{
		{"project", "approve", "", "127.0.0.1:1", 403},
		{"project", "approve", "http://evil.test", "127.0.0.1:1", 403},
		{"project", "approve", "http://localhost:7200", "192.0.2.1:1", 403},
		{"other", "approve", "http://localhost:7200", "127.0.0.1:1", 404},
		{"project", "approve_session", "http://localhost:7200", "127.0.0.1:1", 400},
	}
	for _, c := range cases {
		if w := decideFixture(s, c.project, p.Record.ID, c.option, c.origin, c.peer); w.Code != c.status {
			t.Fatalf("decision %+v = %d %s", c, w.Code, w.Body)
		}
	}
	if w := decideFixture(s, "project", p.Record.ID, "approve", "http://localhost:7200", "127.0.0.1:1"); w.Code != 200 {
		t.Fatalf("UI = %d %s", w.Code, w.Body)
	}
	select {
	case d := <-done:
		if d.Decision != adapter.ApprovalApprove {
			t.Fatal(d)
		}
	case <-time.After(time.Second):
		t.Fatal("approval stalled")
	}
	r, err := s.approvals.store.Get(context.Background(), p.Record.ID)
	if err != nil || r.State != approvals.Consumed || r.DecidedVia != approvals.ViaLocalUI {
		t.Fatalf("record = %+v %v", r, err)
	}
	if _, err := s.approvals.store.Consume(context.Background(), r.ID, p.binding); !errors.Is(err, approvals.ErrAlreadyConsumed) {
		t.Fatalf("replay = %v", err)
	}
	if w := decideFixture(s, "project", r.ID, "approve", "http://localhost:7200", "127.0.0.1:1"); w.Code != 409 {
		t.Fatalf("duplicate = %d", w.Code)
	}
	data, _ := json.Marshal(r)
	if strings.Contains(logs.String(), "private-payload-marker") || strings.Contains(string(data), "private-payload-marker") {
		t.Fatal("payload leaked into audit/log")
	}
}

func TestDurableApprovalExpiryAndCancellationDeny(t *testing.T) {
	for _, kind := range []string{"expiry", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			s, req := approvalFixture(t)
			if kind == "expiry" {
				s.approvals.ttl = 50 * time.Millisecond
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan adapter.ApprovalDecision, 1)
			go func() { d, _ := s.approvals.approver("project", nil)(ctx, req); done <- d }()
			p := liveApproval(t, s)
			if kind == "cancel" {
				cancel()
			}

			select {
			case d := <-done:
				if d.Decision != adapter.ApprovalDeny {
					t.Fatal(d)
				}
			case <-time.After(time.Second):
				t.Fatal("deny stalled")
			}
			r, err := s.approvals.store.Get(context.Background(), p.Record.ID)
			if err != nil || r.State != approvals.Expired {
				t.Fatalf("record %+v %v", r, err)
			}
			if w := decideFixture(s, "project", r.ID, "approve", "http://localhost:7200", "127.0.0.1:1"); w.Code != 409 {
				t.Fatalf("late decision=%d", w.Code)
			}
		})
	}
}

func TestApprovalRuntimeExpiry(t *testing.T) {
	now := time.Now()
	policy := 15 * time.Minute
	for _, tc := range []struct {
		name     string
		deadline time.Time
		waits    bool
		turn     time.Time
		want     time.Time
	}{
		{"short ACP", now.Add(30 * time.Second), false, time.Time{}, now.Add(30*time.Second - approvalRuntimeMargin)},
		{"Codex waits", time.Time{}, true, time.Time{}, now.Add(policy)},
		{"policy cap", now.Add(time.Hour), false, time.Time{}, now.Add(policy)},
		{"turn cap", time.Time{}, true, now.Add(10 * time.Second), now.Add(10*time.Second - approvalRuntimeMargin)},
		{"unknown", time.Time{}, false, time.Time{}, time.Time{}},
		{"unknown with turn deadline", time.Time{}, false, now.Add(time.Minute), time.Time{}},
		{"abandoned", now.Add(-time.Second), false, time.Time{}, time.Time{}},
		{"inside margin", now.Add(approvalRuntimeMargin), false, time.Time{}, time.Time{}},
		{"expired despite wait flag", now.Add(-time.Second), true, time.Time{}, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if !tc.turn.IsZero() {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, tc.turn)
				defer cancel()
			}
			expires, err := approvalExpiry(ctx, adapter.ApprovalRequest{Deadline: tc.deadline, WaitsForDecision: tc.waits}, policy, now)
			if (err != nil) != tc.want.IsZero() || !expires.Equal(tc.want) {
				t.Fatalf("expiry=%s err=%v want=%s", expires, err, tc.want)
			}
		})
	}
}

func TestDurableRuntimeDeadlineRejectsLateDecision(t *testing.T) {
	s, req := approvalFixture(t)
	req.WaitsForDecision = false
	req.Method = "session/approve"
	req.Deadline = time.Now().Add(approvalRuntimeMargin + 200*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan adapter.ApprovalDecision, 1)
	go func() { d, _ := s.approvals.approver("project", nil)(ctx, req); done <- d }()
	p := liveApproval(t, s)
	if !p.Record.ExpiresAt.Equal(req.Deadline.Add(-approvalRuntimeMargin)) {
		t.Fatalf("runtime deadline extended: %s", p.Record.ExpiresAt)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	s.approvals.confirm = func(context.Context, string) error { close(entered); <-release; return nil }
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response <- decideFixture(s, "project", p.Record.ID, "approve", "http://localhost:7200", "127.0.0.1:1")
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("no account confirmation")
	}
	select {
	case d := <-done:
		if d.Decision != adapter.ApprovalDeny {
			t.Fatal(d)
		}
	case <-time.After(time.Second):
		t.Fatal("runtime expiry stalled")
	}
	close(release)
	if w := <-response; w.Code != http.StatusConflict {
		t.Fatalf("late decision=%d", w.Code)
	}
	if _, err := s.approvals.store.Consume(context.Background(), p.Record.ID, p.binding); !errors.Is(err, approvals.ErrExpired) {
		t.Fatalf("late consume=%v", err)
	}
	// Retry of the abandoned wire request cannot create another approval.
	req.Deadline = time.Now().Add(-time.Second)
	if d, err := s.approvals.approver("project", nil)(ctx, req); err == nil || d.Decision != adapter.ApprovalDeny {
		t.Fatalf("abandoned request=%+v %v", d, err)
	}
	s.approvals.mu.Lock()
	defer s.approvals.mu.Unlock()
	if len(s.approvals.live) != 0 {
		t.Fatal("abandoned request revived")
	}
}

func TestApprovalHeadersCannotImpersonateAccountConfirmation(t *testing.T) {
	s, req := approvalFixture(t)
	s.approvals.confirm = func(context.Context, string) error { return errApprovalAuthority }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan adapter.ApprovalDecision, 1)
	go func() { d, _ := s.approvals.approver("project", nil)(ctx, req); done <- d }()
	p := liveApproval(t, s)
	// Exactly the headers a local non-browser process can supply, with a known
	// pending ID from the public list. No account authentication took place.
	for _, choice := range []string{"approve", "deny"} {
		w := decideFixture(s, "project", p.Record.ID, choice, "http://localhost:7200", "127.0.0.1:1")
		if w.Code != http.StatusForbidden {
			t.Fatalf("forged decision=%d", w.Code)
		}
		record, err := s.approvals.store.Get(ctx, p.Record.ID)
		if err != nil || record.State != approvals.Requested || record.DecidedBy != "" || record.DecidedVia != "" {
			t.Fatalf("forged decision recorded: %+v %v", record, err)
		}
	}
	cancel()
	select {
	case d := <-done:
		if d.Decision != adapter.ApprovalDeny {
			t.Fatal(d)
		}
	case <-time.After(time.Second):
		t.Fatal("cancel stalled")
	}
}

func TestApprovalAccountConfirmationIsBoundAndCannotOutliveTurn(t *testing.T) {
	for _, kind := range []string{"cancel", "expiry", "consumed"} {
		t.Run(kind, func(t *testing.T) {
			var clock atomic.Int64
			clock.Store(time.Now().UnixNano())
			s, req := approvalFixtureWithOptions(t, approvals.Options{Now: func() time.Time {
				return time.Unix(0, clock.Load())
			}})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var sse *SSEWriter
			var releaseRelay func()
			if kind == "consumed" {
				// Pause the relay before its first store read so the competing UI
				// deterministically wins consumption while authentication is pending.
				w := &approvalBlockedWriter{entered: make(chan struct{}), release: make(chan struct{})}
				sse = &SSEWriter{w: w, f: nopFlusher{}}
				releaseRelay = sync.OnceFunc(func() { close(w.release) })
				defer releaseRelay()
			}
			done := make(chan adapter.ApprovalDecision, 1)
			go func() { d, _ := s.approvals.approver("project", sse)(ctx, req); done <- d }()
			p := liveApproval(t, s)
			entered, release := make(chan string, 1), make(chan struct{})
			releaseConfirmation := sync.OnceFunc(func() { close(release) })
			defer releaseConfirmation()
			s.approvals.confirm = func(_ context.Context, reason string) error { entered <- reason; <-release; return nil }
			response := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				response <- decideFixture(s, "project", p.Record.ID, "approve", "http://localhost:7200", "127.0.0.1:1")
			}()
			select {
			case reason := <-entered:
				for _, binding := range []string{p.Record.ID, p.binding.PayloadHash, p.binding.Project, p.binding.Actor, p.binding.Target, p.binding.Action, "Approve once"} {
					if !strings.Contains(reason, binding) {
						t.Fatalf("OS confirmation omitted binding %q", binding)
					}
				}
			case <-time.After(time.Second):
				t.Fatal("no account confirmation")
			}
			switch kind {
			case "cancel":
				cancel()
			case "expiry":
				clock.Store(p.Record.ExpiresAt.UnixNano())
			case "consumed":
				if _, err := s.approvals.store.DecideNative(context.Background(), p.Record.ID, "approve", "trusted competing UI", approvals.ViaLocalUI); err != nil {
					t.Fatal(err)
				}
				consumed, err := s.approvals.store.Consume(context.Background(), p.Record.ID, p.binding)
				if err != nil || consumed.State != approvals.Consumed {
					t.Fatalf("competing consumption = %+v %v", consumed, err)
				}
				releaseRelay()
			}
			// The relay must deny a cancelled/expired/already-consumed request while
			// authentication is still pending, before any grant is returned.
			select {
			case d := <-done:
				if d.Decision != adapter.ApprovalDeny {
					t.Fatal(d)
				}
			case <-time.After(time.Second):
				t.Fatal("late auth blocked turn cleanup")
			}
			if kind == "expiry" {
				record, err := s.approvals.store.Get(context.Background(), p.Record.ID)
				if err != nil || record.State != approvals.Expired || record.DecidedBy != "" {
					t.Fatalf("expired during authentication = %+v %v", record, err)
				}
			}
			releaseConfirmation()
			select {
			case w := <-response:
				if w.Code != http.StatusConflict {
					t.Fatalf("late confirmation=%d", w.Code)
				}
			case <-time.After(time.Second):
				t.Fatal("late confirmation stalled")
			}
		})
	}
}

type approvalBlockedWriter struct {
	header  http.Header
	entered chan struct{}
	release chan struct{}
}

func (w *approvalBlockedWriter) Header() http.Header { return w.header }
func (w *approvalBlockedWriter) WriteHeader(int)     {}
func (w *approvalBlockedWriter) Write(p []byte) (int, error) {
	close(w.entered)
	<-w.release
	return len(p), nil
}

func TestApprovalBlockedResponsesDoNotHoldRelay(t *testing.T) {
	for _, kind := range []string{"list", "decide", "decision error"} {
		t.Run(kind, func(t *testing.T) {
			s, req := approvalFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			firstDone := make(chan adapter.ApprovalDecision, 1)
			go func() { d, _ := s.approvals.approver("first-project", nil)(ctx, req); firstDone <- d }()
			p := liveApproval(t, s)
			w := &approvalBlockedWriter{header: make(http.Header), entered: make(chan struct{}), release: make(chan struct{})}
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				if kind == "list" {
					r := httptest.NewRequest("GET", "http://localhost:7200/api/projects/first-project/approvals", nil)
					r.SetPathValue("id", "first-project")
					s.handleListApprovals(w, r)
				} else {
					option := "approve"
					if kind == "decision error" {
						option = "approve_session"
					}
					r := httptest.NewRequest("POST", "http://localhost:7200/api/projects/first-project/approvals/"+p.Record.ID, strings.NewReader(`{"decision":"`+option+`"}`))
					r.RemoteAddr = "127.0.0.1:1"
					r.Header.Set("Content-Type", "application/json")
					r.Header.Set("Origin", "http://localhost:7200")
					r.SetPathValue("id", "first-project")
					r.SetPathValue("aid", p.Record.ID)
					localApprovalUI(s.handleDecideApproval)(w, r)
				}
			}()
			defer func() { close(w.release); <-finished }()
			select {
			case <-w.entered:
			case <-time.After(time.Second):
				t.Fatal("response did not block")
			}
			// Cancellation of the first turn and creation/decision in another project
			// must all progress before the stopped reader is released.
			cancel()
			select {
			case <-firstDone:
			case <-time.After(time.Second):
				t.Fatal("blocked writer prevented cancellation")
			}
			secondCtx, secondCancel := context.WithCancel(context.Background())
			defer secondCancel()
			secondDone := make(chan adapter.ApprovalDecision, 1)
			go func() { d, _ := s.approvals.approver("second-project", nil)(secondCtx, req); secondDone <- d }()
			second := liveApproval(t, s)
			result := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				result <- decideFixture(s, "second-project", second.Record.ID, "approve", "http://localhost:7200", "127.0.0.1:1")
			}()
			select {
			case response := <-result:
				if response.Code != 200 {
					t.Fatalf("second decision=%d", response.Code)
				}
			case <-time.After(time.Second):
				t.Fatal("blocked writer prevented other decision")
			}
			select {
			case d := <-secondDone:
				if d.Decision != adapter.ApprovalApprove {
					t.Fatal(d)
				}
			case <-time.After(time.Second):
				t.Fatal("blocked writer prevented dispatch")
			}
		})
	}
}

func TestNativeApprovalCancellationDoesNotPrompt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := confirmNativeApproval(ctx, "fixture"); err == nil {
		t.Fatal("cancelled context authorized")
	}
}
