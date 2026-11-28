package projectstate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type recordingWake struct {
	mu       sync.Mutex
	payloads []StateWakePayload
	err      error
	hook     func(StateWakePayload)
}

func (w *recordingWake) SendStateWake(_ context.Context, _ string, p StateWakePayload) error {
	w.mu.Lock()
	w.payloads = append(w.payloads, p)
	w.mu.Unlock()
	if w.hook != nil {
		w.hook(p)
	}
	return w.err
}
func (w *recordingWake) all() []StateWakePayload {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]StateWakePayload(nil), w.payloads...)
}
func notifySubscribe(t *testing.T, s *Store, agent string, sections ...string) {
	t.Helper()
	register(t, s, agent)
	if err := s.Subscribe(ctx, Subscription{ProjectID: "project", AgentID: agent, Sections: sections, WakeRef: "wake-ref"}); err != nil {
		t.Fatal(err)
	}
}
func notifyPut(t *testing.T, s *Store, section, actor, body, summary string) {
	t.Helper()
	req := PutRequest{ProjectID: "project", Section: section, Actor: actor, Body: body, Summary: summary}
	record := mustGet(t, s, "project")
	for _, sec := range record.Sections {
		if sec.Name == section {
			req.BasedOn = sec.Version
		}
	}
	mustPut(t, s, req)
}
func notifyAdvance(c *testClock, d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.t = c.t.Add(d) }
func notifyStep(t *testing.T, n *Notifier) {
	t.Helper()
	if err := n.Step(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestSubscriptionSectionsFilter(t *testing.T) {
	s, c, _ := projectStore(t)
	notifySubscribe(t, s, "reader", "state", "decisions")
	w := &recordingWake{}
	n := NewNotifier(s, w, NotifyOptions{})
	notifyPut(t, s, "owners", "other", "owners body", "owners change")
	notifyStep(t, n)
	if len(w.all()) != 0 {
		t.Fatal("unsubscribed section caused a wake")
	}
	notifyPut(t, s, "state/1", "other", "first shard", "shard change")
	notifyStep(t, n)
	if p := w.all(); len(p) != 1 || !reflect.DeepEqual(p[0].Sections, []string{"state/1"}) {
		t.Fatalf("state family filter = %+v", p)
	}
	notifyPut(t, s, "open_items", "other", "item body", "item change")
	notifyStep(t, n)
	notifyAdvance(c, time.Minute)
	notifyStep(t, n)
	if len(w.all()) != 1 {
		t.Fatal("unmatched writes entered a trailing batch")
	}
	if err := s.Subscribe(ctx, Subscription{ProjectID: "project", AgentID: "reader", Sections: []string{"all"}, WakeRef: "wake-ref"}); err != nil {
		t.Fatal(err)
	}
	notifyPut(t, s, "decisions", "other", "decision body", "decision change")
	notifyStep(t, n)
	if len(w.all()) != 2 {
		t.Fatal("all subscription ignored change")
	}
	for _, sections := range [][]string{nil, {"all", "state"}, {"state/1"}, {"state", "state"}, {"unknown"}} {
		if err := s.Subscribe(ctx, Subscription{ProjectID: "project", AgentID: "reader", Sections: sections, WakeRef: "wake-ref"}); !errors.Is(err, ErrBadSubscription) {
			t.Fatalf("invalid sections accepted: %v", sections)
		}
	}
}
func TestNotifyNoSelfWake(t *testing.T) {
	s, c, _ := projectStore(t)
	notifySubscribe(t, s, "reader", "all")
	w := &recordingWake{}
	n := NewNotifier(s, w, NotifyOptions{})
	notifyPut(t, s, "state", "reader", "self one", "self summary")
	notifyStep(t, n)
	if len(w.all()) != 0 {
		t.Fatal("self-only batch woke subscriber")
	}
	notifyPut(t, s, "state", "other", "other one", "other summary")
	notifyStep(t, n)
	if p := w.all(); len(p) != 1 || p[0].AgentID != "other" || p[0].Version != 2 {
		t.Fatalf("other writer did not lead: %+v", p)
	}
	notifyPut(t, s, "state", "reader", "self two", "self second")
	notifyStep(t, n)
	notifyAdvance(c, time.Minute)
	notifyStep(t, n)
	if len(w.all()) != 1 {
		t.Fatal("self write caused trailing wake")
	}
}
func TestNotifyLeadingEdgeThenBatch(t *testing.T) {
	s, c, _ := projectStore(t)
	notifySubscribe(t, s, "reader", "all")
	w := &recordingWake{}
	n := NewNotifier(s, w, NotifyOptions{BatchWindow: time.Minute})
	notifyPut(t, s, "state", "alice", "leading", "leading summary")
	notifyStep(t, n)
	if len(w.all()) != 1 {
		t.Fatal("leading edge not immediate")
	}
	notifyPut(t, s, "state", "alice", "second", "second summary")
	notifyStep(t, n)
	notifyPut(t, s, "open_items", "bob", "third", "third summary")
	notifyStep(t, n)
	notifyPut(t, s, "state", "reader", "own fourth", "self summary")
	notifyStep(t, n)
	notifyAdvance(c, 59*time.Second)
	notifyStep(t, n)
	if len(w.all()) != 1 {
		t.Fatal("trailing wake sent before window ended")
	}
	notifyAdvance(c, time.Second)
	notifyStep(t, n)
	notifyStep(t, n)
	p := w.all()
	if len(p) != 2 {
		t.Fatalf("wakes = %d, want leading plus one trailing", len(p))
	}
	if p[1].Version != 3 || p[1].AgentID != "bob" || !reflect.DeepEqual(p[1].Sections, []string{"open_items", "state"}) {
		t.Fatalf("trailing payload = %+v", p[1])
	}
	summaries, _ := json.Marshal([]string{"second summary", "third summary"})
	sum := sha256.Sum256(summaries)
	if p[1].SummarySHA256 != hex.EncodeToString(sum[:]) {
		t.Fatal("trailing digest includes wrong summaries")
	}
	notifyPut(t, s, "state", "carol", "new quiet window", "new summary")
	notifyStep(t, n)
	if len(w.all()) != 3 {
		t.Fatal("next quiet-window leading edge delayed")
	}
}
func TestNotifyDeliveryPersistedBeforeSend(t *testing.T) {
	s, _, path := projectStore(t)
	notifySubscribe(t, s, "reader", "all")
	notifyPut(t, s, "state", "writer", "body", "summary")
	w := &recordingWake{hook: func(p StateWakePayload) {
		other, err := Open(path, Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		var state, token string
		var attempts int
		if err := other.db.QueryRow(`SELECT state,attempts,lease_token FROM notify_delivery WHERE message_id=?`, p.MessageID).Scan(&state, &attempts, &token); err != nil {
			t.Fatal(err)
		}
		if state != "pending" || attempts != 1 || token == "" {
			t.Fatal("delivery not durably claimed before send")
		}
		pending, err := other.Pending(ctx, 0)
		if err != nil || len(pending) != 1 {
			t.Fatal("outbox finalized before send")
		}
		if err := other.MarkSent(ctx, pending[0].ID); !errors.Is(err, ErrBadTransition) {
			t.Fatal("old API bypassed pending delivery")
		}
	}}
	notifyStep(t, NewNotifier(s, w, NotifyOptions{}))
	status, err := s.NotifyStatus(ctx, "project")
	if err != nil || status.Projects[0].Sent != 1 {
		t.Fatalf("completion status = %+v, %v", status, err)
	}
}
func TestNotifyResumesAfterRestart(t *testing.T) {
	for _, crash := range []bool{false, true} {
		t.Run(map[bool]string{false: "between retries", true: "claimed before send"}[crash], func(t *testing.T) {
			s, c, path := projectStore(t)
			notifySubscribe(t, s, "reader", "all")
			notifyPut(t, s, "state", "writer", "body", "summary")
			first := &recordingWake{err: errors.New("offline")}
			n := NewNotifier(s, first, NotifyOptions{})
			var id string
			if crash {
				if err := s.prepareNotifications(ctx, time.Minute); err != nil {
					t.Fatal(err)
				}
				d, err := s.claimNotification(ctx)
				if err != nil || d == nil {
					t.Fatalf("claim: %v", err)
				}
				id = d.payload.MessageID
			} else {
				notifyStep(t, n)
				id = first.all()[0].MessageID
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(path, Options{Now: c.now})
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			second := &recordingWake{}
			n = NewNotifier(reopened, second, NotifyOptions{})
			notifyStep(t, n)
			if len(second.all()) != 0 {
				t.Fatal("retry ignored persisted due time or active lease")
			}
			notifyAdvance(c, notificationLease+time.Second)
			notifyStep(t, n)
			if p := second.all(); len(p) != 1 || p[0].MessageID != id {
				t.Fatalf("restart delivery = %+v", p)
			}
			status, err := reopened.NotifyStatus(ctx, "project")
			if err != nil || status.Projects[0].Sent != 1 {
				t.Fatalf("restart status = %+v, %v", status, err)
			}
		})
	}
}
func TestNotifyFailedAfterRetries(t *testing.T) {
	s, c, _ := projectStore(t)
	notifySubscribe(t, s, "reader", "all")
	notifyPut(t, s, "state", "writer", "body", "summary")
	w := &recordingWake{err: errors.New("http://private.invalid/?key=private")}
	n := NewNotifier(s, w, NotifyOptions{})
	notifyStep(t, n)
	notifyStep(t, n)
	if len(w.all()) != 1 {
		t.Fatal("retried before delay")
	}
	for _, delay := range []time.Duration{2 * time.Second, 10 * time.Second, 30 * time.Second} {
		notifyAdvance(c, delay)
		notifyStep(t, n)
	}
	notifyAdvance(c, time.Hour)
	notifyStep(t, n)
	if len(w.all()) != 4 {
		t.Fatalf("attempts=%d", len(w.all()))
	}
	for _, p := range w.all() {
		if p.MessageID != w.all()[0].MessageID {
			t.Fatal("retry changed message ID")
		}
	}
	status, err := s.NotifyStatus(ctx, "project")
	if err != nil || len(status.Failed) != 1 || status.Failed[0].Attempts != 4 || status.Failed[0].LastErrorClass != "wake_failed" {
		t.Fatalf("failure = %+v, %v", status, err)
	}
	var state string
	if err := s.db.QueryRow(`SELECT state FROM outbox`).Scan(&state); err != nil || state != "failed" {
		t.Fatalf("outbox=%s, %v", state, err)
	}
	events, err := s.StateEventsSince(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	failures := 0
	for _, e := range events {
		if e.Type == "project_state.notify_failed" {
			if e.AgentID != "reader" {
				t.Fatal("failed event identifies writer instead of subscriber")
			}
			failures++
		}
	}
	if failures != 1 {
		t.Fatalf("terminal events=%d", failures)
	}
}
func TestNotifyTwoWorkersDeliverOnce(t *testing.T) {
	s, c, path := projectStore(t)
	notifySubscribe(t, s, "reader", "all")
	notifyPut(t, s, "state", "writer", "body", "summary")
	other, err := Open(path, Options{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	w := &recordingWake{hook: func(StateWakePayload) { close(entered); <-release }}
	first := NewNotifier(s, w, NotifyOptions{})
	second := NewNotifier(other, w, NotifyOptions{})
	done := make(chan error, 1)
	go func() { done <- first.Step(ctx) }()
	<-entered
	notifyStep(t, second)
	if len(w.all()) != 1 {
		t.Fatal("concurrent worker sent claimed delivery")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	notifyStep(t, second)
	if len(w.all()) != 1 {
		t.Fatal("second worker resent completed delivery")
	}
}

// Wall-clock lease expiry must neither start a second HTTP request nor exhaust
// an active final attempt. Both Stores see the same clock jump while the first
// request still has its original monotonic deadline.
func TestNotifyClockAdvanceDoesNotOverlapSend(t *testing.T) {
	for _, attempts := range []int{0, 3} {
		t.Run(fmt.Sprintf("previous attempts %d", attempts), func(t *testing.T) {
			s, clock, path := projectStore(t)
			notifySubscribe(t, s, "reader", "all")
			notifyPut(t, s, "state", "writer", "body", "summary")
			if err := s.prepareNotifications(ctx, time.Minute); err != nil {
				t.Fatal(err)
			}
			if attempts != 0 {
				if _, err := s.db.Exec(`UPDATE notify_delivery SET attempts=?,last_error_class='wake_failed'`, attempts); err != nil {
					t.Fatal(err)
				}
			}
			other, err := Open(path, Options{Now: clock.now})
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			entered, release := make(chan struct{}), make(chan struct{})
			var sends atomic.Int32
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if sends.Add(1) == 1 {
					close(entered)
					select {
					case <-release:
					case <-r.Context().Done():
					}
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer endpoint.Close()
			sender := contextWake(func(ctx context.Context) error {
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.URL, nil)
				if err != nil {
					return err
				}
				resp, err := endpoint.Client().Do(req)
				if err == nil {
					err = resp.Body.Close()
				}
				return err
			})
			done := make(chan error, 1)
			go func() { done <- NewNotifier(s, sender, NotifyOptions{}).Step(ctx) }()
			defer func() {
				close(release)
				if err := <-done; err != nil {
					t.Error(err)
				}
				var state string
				var gotAttempts int
				if err := s.db.QueryRow(`SELECT state,attempts FROM notify_delivery WHERE project_id='project' AND agent_id='reader'`).Scan(&state, &gotAttempts); err != nil {
					t.Error(err)
				} else if state != "sent" || gotAttempts != attempts+1 {
					t.Errorf("first sender could not complete: state=%s attempts=%d", state, gotAttempts)
				}
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("first HTTP request did not start")
			}
			notifyAdvance(clock, notificationLease+time.Second)
			notifyStep(t, NewNotifier(other, sender, NotifyOptions{}))
			if got := sends.Load(); got != 1 {
				t.Fatalf("clock jump allowed concurrent HTTP sends: %d", got)
			}
			var state string
			var gotAttempts, failures int
			if err := other.db.QueryRow(`SELECT state,attempts FROM notify_delivery`).Scan(&state, &gotAttempts); err != nil {
				t.Fatal(err)
			}
			if err := other.db.QueryRow(`SELECT COUNT(*) FROM notify_failure`).Scan(&failures); err != nil {
				t.Fatal(err)
			}
			if state != "pending" || gotAttempts != attempts+1 || failures != 0 {
				t.Fatalf("active attempt reclaimed or finalized: state=%s attempts=%d failures=%d", state, gotAttempts, failures)
			}
			// The contender must skip the active delivery rather than stop looking
			// for unrelated work after the clock jump.
			if _, err := other.CreateProject(ctx, "fast-project", "Fast", "writer"); err != nil {
				t.Fatal(err)
			}
			if err := other.Subscribe(ctx, Subscription{ProjectID: "fast-project", AgentID: "reader", Sections: []string{"all"}, WakeRef: "wake-ref"}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := other.PutSection(ctx, PutRequest{ProjectID: "fast-project", Section: "state", Actor: "writer", Body: "fast body", Summary: "fast summary"}); err != nil {
				t.Fatal(err)
			}
			notifyStep(t, NewNotifier(other, sender, NotifyOptions{}))
			if sends.Load() != 2 {
				t.Fatal("active delivery prevented another project's leading wake")
			}
		})
	}
}
func TestNotifyHistoryUntouched(t *testing.T) {
	s, c, _ := projectStore(t)
	notifySubscribe(t, s, "reader", "all")
	notifyPut(t, s, "state", "alice", "one", "one summary")
	notifyPut(t, s, "state", "bob", "two", "two summary")
	before := snapshotV1Rows(t, s.db)
	w := &recordingWake{}
	n := NewNotifier(s, w, NotifyOptions{})
	notifyStep(t, n)
	notifyAdvance(c, time.Minute)
	notifyStep(t, n)
	after := snapshotV1Rows(t, s.db)
	for _, table := range []string{"changes", "section_history", "projects", "sections"} {
		if !reflect.DeepEqual(before[table], after[table]) {
			t.Fatalf("notifier mutated %s", table)
		}
	}
	// The append-only triggers remain installed after delivery activity.
	for _, statement := range []string{`UPDATE changes SET summary='changed'`, `DELETE FROM changes`, `UPDATE section_history SET body='changed'`, `DELETE FROM section_history`} {
		if _, err := s.db.Exec(statement); err == nil {
			t.Fatal("history immutability guard lost")
		}
	}
}

func TestNotifyOutboxWaitsForAllSubscribers(t *testing.T) {
	s, c, _ := projectStore(t)
	notifySubscribe(t, s, "alice", "all")
	notifySubscribe(t, s, "bob", "all")
	notifyPut(t, s, "state", "writer", "body", "summary")
	w := &recordingWake{}
	n := NewNotifier(s, w, NotifyOptions{})
	notifyStep(t, n)
	pending, err := s.Pending(ctx, 0)
	if err != nil || len(pending) != 1 {
		t.Fatal("outbox finalized after only one subscriber")
	}
	w.err = errors.New("offline")
	for i := 0; i < 4; i++ {
		notifyStep(t, n)
		notifyAdvance(c, time.Minute)
	}
	var state string
	if err := s.db.QueryRow(`SELECT state FROM outbox`).Scan(&state); err != nil || state != "failed" {
		t.Fatalf("mixed final states outbox=%s, %v", state, err)
	}
}

// A burst of slow endpoints must not occupy a global sender pool and delay a
// different project's first wake until those endpoints time out.
func TestNotifySlowSubscribersDoNotDelayLeadingEdge(t *testing.T) {
	s, _, _ := projectStore(t)
	for _, agent := range []string{"slow1", "slow2", "slow3", "slow4", "slow5", "slow6", "slow7", "slow8"} {
		notifySubscribe(t, s, agent, "all")
	}
	started := make(chan struct{}, 8)
	fast := make(chan struct{}, 1)
	release := make(chan struct{})
	w := &recordingWake{hook: func(p StateWakePayload) {
		if p.ProjectID == "project" {
			started <- struct{}{}
			<-release
		} else {
			fast <- struct{}{}
		}
	}}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	defer func() { close(release); cancel(); <-done }()
	go func() { done <- NewNotifier(s, w, NotifyOptions{PollInterval: time.Millisecond}).Run(runCtx) }()
	notifyPut(t, s, "state", "writer", "slow project body", "slow summary")
	for range 8 {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("slow subscriber not dispatched")
		}
	}
	if _, err := s.CreateProject(ctx, "fast-project", "Fast", "writer"); err != nil {
		t.Fatal(err)
	}
	register(t, s, "fast-reader")
	if err := s.Subscribe(ctx, Subscription{ProjectID: "fast-project", AgentID: "fast-reader", Sections: []string{"all"}, WakeRef: "wake-ref"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PutSection(ctx, PutRequest{ProjectID: "fast-project", Section: "state", Actor: "writer", Body: "fast body", Summary: "fast summary"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fast:
	case <-time.After(2 * time.Second):
		t.Fatal("slow subscribers delayed a quiet project's leading wake")
	}
}

func TestNotifyAttemptedBatchFrozenAcrossClockRollback(t *testing.T) {
	s, c, _ := projectStore(t)
	notifySubscribe(t, s, "reader", "all")
	w := &recordingWake{}
	n := NewNotifier(s, w, NotifyOptions{})
	notifyPut(t, s, "state", "writer", "first", "first summary")
	notifyStep(t, n)
	notifyPut(t, s, "state", "writer", "second", "second summary")
	notifyStep(t, n)
	notifyAdvance(c, time.Minute)
	w.err = errors.New("offline")
	notifyStep(t, n)
	attempted := w.all()[1]
	notifyAdvance(c, -time.Second)
	notifyPut(t, s, "open_items", "writer", "third", "third summary")
	notifyStep(t, n)
	notifyAdvance(c, 3*time.Second)
	notifyStep(t, n)
	notifyStep(t, n)
	sends := w.all()
	found := false
	newBatch := false
	for _, p := range sends[2:] {
		if p.MessageID == attempted.MessageID {
			found = true
			if !reflect.DeepEqual(p, attempted) {
				t.Fatal("retry payload changed after wall-clock rollback")
			}
		}
		if p.Version == 3 && p.MessageID != attempted.MessageID {
			newBatch = true
		}
	}
	if !found || !newBatch {
		t.Fatalf("frozen retry or new batch missing: %+v", sends)
	}
}

func TestNotifyManagedDecisionNoSelfWake(t *testing.T) {
	g, c := guardStore(t)
	s := g.store
	if err := s.Subscribe(ctx, Subscription{ProjectID: "project", AgentID: "alice", Sections: []string{"decisions"}, WakeRef: "wake-ref"}); err != nil {
		t.Fatal(err)
	}
	w := &recordingWake{}
	n := NewNotifier(s, w, NotifyOptions{})
	if _, err := g.ProposeDecision(ctx, "alice", "project", "Alice proposal"); err != nil {
		t.Fatal(err)
	}
	notifyStep(t, n)
	if len(w.all()) != 0 {
		t.Fatal("system render woke its own initiating agent")
	}
	if sectionNamed(t, s, "decisions").UpdatedBy != "eyrie" {
		t.Fatal("notification attribution changed audit actor")
	}
	decision, err := g.ProposeDecision(ctx, "bob", "project", "Bob proposal")
	if err != nil {
		t.Fatal(err)
	}
	notifyStep(t, n)
	if payloads := w.all(); len(payloads) != 1 || payloads[0].AgentID != "bob" {
		t.Fatalf("other proposal attribution=%+v", payloads)
	}
	r, err := g.RequestDecided(ctx, "alice", "project", decision.ID)
	if err != nil {
		t.Fatal(err)
	}
	approve(t, g, r)
	if _, err := g.ApplyDecided(ctx, r.ID, "alice", "project", decision.ID); err != nil {
		t.Fatal(err)
	}
	notifyStep(t, n)
	notifyAdvance(c, time.Minute)
	notifyStep(t, n)
	if payloads := w.all(); len(payloads) != 2 || payloads[1].AgentID != "operator" {
		t.Fatalf("approved decision attribution=%+v", payloads)
	}
}

// A paused dispatcher must not acquire a fresh request deadline after its
// durable lease has expired, regardless of whether another worker reclaimed it.
func TestNotifyExpiredClaimCannotSend(t *testing.T) {
	for _, reclaim := range []bool{false, true} {
		t.Run(map[bool]string{false: "expired", true: "reclaimed"}[reclaim], func(t *testing.T) {
			s, c, path := projectStore(t)
			notifySubscribe(t, s, "reader", "all")
			notifyPut(t, s, "state", "writer", "body", "summary")
			if err := s.prepareNotifications(ctx, time.Minute); err != nil {
				t.Fatal(err)
			}
			d, err := s.claimNotification(ctx)
			if err != nil || d == nil {
				t.Fatalf("claim: %v", err)
			}
			notifyAdvance(c, notificationLease+time.Second)
			w := &recordingWake{}
			if reclaim {
				other, err := Open(path, Options{Now: c.now})
				if err != nil {
					t.Fatal(err)
				}
				defer other.Close()
				notifyStep(t, NewNotifier(other, w, NotifyOptions{}))
			}
			before := len(w.all())
			if err := NewNotifier(s, w, NotifyOptions{}).send(ctx, d); err != nil {
				t.Fatal(err)
			}
			if len(w.all()) != before {
				t.Fatal("expired holder sent a webhook")
			}
			if !reclaim {
				notifyStep(t, NewNotifier(s, w, NotifyOptions{}))
			}
			if len(w.all()) != 1 {
				t.Fatalf("sends=%d", len(w.all()))
			}
		})
	}
}

func TestNotifyBoundaryWriteJoinsTrailing(t *testing.T) {
	for _, twoWorkers := range []bool{false, true} {
		t.Run(map[bool]string{false: "one worker", true: "two workers"}[twoWorkers], func(t *testing.T) {
			s, c, path := projectStore(t)
			notifySubscribe(t, s, "reader", "all")
			w := &recordingWake{}
			n := NewNotifier(s, w, NotifyOptions{})
			notifyPut(t, s, "state", "alice", "leading", "leading")
			notifyStep(t, n)
			notifyAdvance(c, 10*time.Second)
			notifyPut(t, s, "state", "alice", "middle", "middle")
			notifyStep(t, n)
			notifyAdvance(c, 49950*time.Millisecond)
			notifyPut(t, s, "open_items", "bob", "boundary", "boundary")
			notifyAdvance(c, 150*time.Millisecond)
			if twoWorkers {
				other, err := Open(path, Options{Now: c.now})
				if err != nil {
					t.Fatal(err)
				}
				defer other.Close()
				done := make(chan error, 2)
				for _, worker := range []*Notifier{n, NewNotifier(other, w, NotifyOptions{})} {
					go func() { done <- worker.Step(ctx) }()
				}
				for range 2 {
					if err := <-done; err != nil {
						t.Fatal(err)
					}
				}
			} else {
				notifyStep(t, n)
			}
			notifyStep(t, n)
			p := w.all()
			if len(p) != 2 || p[1].Version != 3 || p[1].AgentID != "bob" || !reflect.DeepEqual(p[1].Sections, []string{"open_items", "state"}) {
				t.Fatalf("want leading plus complete trailing, got %+v", p)
			}
		})
	}
}

func TestNotifySubscriptionReplacementKeepsDestinations(t *testing.T) {
	for _, mode := range []string{"replace", "remove and readd", "legacy removal with surviving window", "remove and readd same reference"} {
		t.Run(mode, func(t *testing.T) {
			s, c, _ := projectStore(t)
			notifySubscribe(t, s, "reader", "all")
			n := NewNotifier(s, &recordingWake{}, NotifyOptions{})
			notifyPut(t, s, "state", "writer", "first", "first")
			notifyStep(t, n)
			notifyAdvance(c, 10*time.Second)
			notifyPut(t, s, "state", "writer", "old trailing", "old trailing")
			notifyStep(t, n)
			if mode == "legacy removal with surviving window" {
				// The reviewed revision left a window behind on removal.
				if _, err := s.db.Exec(`DELETE FROM subscription WHERE project_id='project' AND agent_id='reader'`); err != nil {
					t.Fatal(err)
				}
			} else if mode != "replace" {
				if err := s.Unsubscribe(ctx, "project", "reader"); err != nil {
					t.Fatal(err)
				}
			}
			newRef := "new-ref"
			if mode == "remove and readd same reference" {
				newRef = "wake-ref"
			}
			if err := s.Subscribe(ctx, Subscription{ProjectID: "project", AgentID: "reader", Sections: []string{"all"}, WakeRef: newRef}); err != nil {
				t.Fatal(err)
			}
			notifyPut(t, s, "open_items", "writer", "new destination", "new destination")
			notifyStep(t, n)
			notifyAdvance(c, time.Minute)
			notifyStep(t, n)
			rows, err := s.db.Query(`SELECT o.project_version,d.wake_ref,d.state,d.message_id FROM notify_delivery_changes dc JOIN notify_delivery d USING(message_id) JOIN outbox o ON o.id=dc.outbox_id ORDER BY o.project_version`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			ids := map[int]string{}
			count := 0
			for rows.Next() {
				var version int
				var ref, state, id string
				if err := rows.Scan(&version, &ref, &state, &id); err != nil {
					t.Fatal(err)
				}
				want := "wake-ref"
				if version == 3 {
					want = newRef
				}
				if ref != want || state != "sent" {
					t.Fatalf("version %d went to %s (%s), want %s sent", version, ref, state, want)
				}
				ids[version] = id
				count++
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if ids[2] == ids[3] {
				t.Fatal("new changes joined the old subscription's delivery")
			}
			if count != 3 {
				t.Fatalf("delivered changes=%d", count)
			}
		})
	}
}

// A worker that already completed its prepare pass must not freeze the due
// trailing batch while a newly committed, pre-boundary write is still unbatched.
func TestNotifyClaimWaitsForCommittedBoundaryWrite(t *testing.T) {
	s, c, path := projectStore(t)
	notifySubscribe(t, s, "reader", "all")
	w := &recordingWake{}
	n := NewNotifier(s, w, NotifyOptions{})
	notifyPut(t, s, "state", "alice", "leading", "leading")
	notifyStep(t, n)
	notifyAdvance(c, 10*time.Second)
	notifyPut(t, s, "state", "alice", "middle", "middle")
	notifyStep(t, n)
	other, err := Open(path, Options{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := other.prepareNotifications(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
	notifyAdvance(c, 49950*time.Millisecond)
	notifyPut(t, s, "open_items", "bob", "boundary", "boundary")
	notifyAdvance(c, 150*time.Millisecond)
	if d, err := other.claimNotification(ctx); err != nil || d != nil {
		t.Fatalf("claimed before draining committed changes: %+v, %v", d, err)
	}
	notifyStep(t, n)
	notifyStep(t, NewNotifier(other, w, NotifyOptions{}))
	if p := w.all(); len(p) != 2 || p[1].Version != 3 || p[1].AgentID != "bob" {
		t.Fatalf("incomplete trailing batch: %+v", p)
	}
}

type contextWake func(context.Context) error

func (w contextWake) SendStateWake(ctx context.Context, _ string, _ StateWakePayload) error {
	return w(ctx)
}

func TestNotifyDispatchDeadlineBoundToLease(t *testing.T) {
	s, c, _ := projectStore(t)
	notifySubscribe(t, s, "reader", "all")
	notifyPut(t, s, "state", "writer", "body", "summary")
	if err := s.prepareNotifications(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
	d, err := s.claimNotification(ctx)
	if err != nil || d == nil {
		t.Fatalf("claim: %v", err)
	}
	notifyAdvance(c, notificationLease-time.Second)
	called := false
	w := contextWake(func(ctx context.Context) error {
		called = true
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > time.Second || deadline.After(d.deadline) {
			t.Fatal("dispatch deadline exceeds remaining lease")
		}
		return nil
	})
	if err := NewNotifier(s, w, NotifyOptions{}).send(ctx, d); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("valid lease did not dispatch")
	}
}

// Preparing a large restart backlog is bounded to 500 rows per poll. That
// bound must not postpone the first leading edge until the backlog is empty.
func TestNotifyBacklogDoesNotDelayLeadingEdge(t *testing.T) {
	s, _, _ := projectStore(t)
	notifySubscribe(t, s, "reader", "all")
	for i := range 501 {
		notifyPut(t, s, "state", "writer", fmt.Sprint("body ", i), "summary")
	}
	w := &recordingWake{}
	notifyStep(t, NewNotifier(s, w, NotifyOptions{}))
	if p := w.all(); len(p) != 1 || p[0].Version != 1 {
		t.Fatalf("backlog delayed leading edge: %+v", p)
	}
	var remaining int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM outbox o WHERE NOT EXISTS(SELECT 1 FROM notify_processed p WHERE p.outbox_id=o.id)`).Scan(&remaining); err != nil || remaining != 1 {
		t.Fatalf("backlog=%d, %v", remaining, err)
	}
}
