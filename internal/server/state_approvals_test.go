package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/approvals"
	"github.com/Audacity88/eyrie-router/internal/projectstate"
)

type stateApprovalFixture struct {
	s     *Server
	state *projectstate.Store
	guard *projectstate.Guard
	now   atomic.Int64
}

func newStateApprovalFixture(t *testing.T) *stateApprovalFixture {
	t.Helper()
	f := &stateApprovalFixture{}
	f.now.Store(time.Now().UTC().UnixNano())
	clock := func() time.Time { return time.Unix(0, f.now.Load()).UTC() }
	f.s, _ = approvalFixtureWithOptions(t, approvals.Options{Now: clock})
	var err error
	f.state, err = projectstate.Open(filepath.Join(t.TempDir(), "state", "state.db"), projectstate.Options{Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.state.Close() })
	for _, agent := range []string{"alice", "bob"} {
		if _, err := f.state.RegisterAgent(context.Background(), agent); err != nil {
			t.Fatal(err)
		}
	}
	for _, project := range []string{"project", "other"} {
		if _, err := f.state.CreateProject(context.Background(), project, project, projectstate.OperatorDecider); err != nil {
			t.Fatal(err)
		}
	}
	f.guard = projectstate.NewGuard(f.state, f.s.approvals.store)
	return f
}

func (f *stateApprovalFixture) request(t *testing.T, kind string) (approvals.Request, func() error) {
	t.Helper()
	ctx := context.Background()
	if kind == "owners" {
		r, err := f.guard.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob"})
		if err != nil {
			t.Fatal(err)
		}
		return r, func() error {
			_, err := f.guard.ApplyOwnerChange(ctx, r.ID, "alice", "project", "state", []string{"bob"})
			return err
		}
	}
	d, err := f.guard.ProposeDecision(ctx, "alice", "project", "Use the agreed design")
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.guard.RequestDecided(ctx, "alice", "project", d.ID)
	if err != nil {
		t.Fatal(err)
	}
	return r, func() error { _, err := f.guard.ApplyDecided(ctx, r.ID, "alice", "project", d.ID); return err }
}

func (f *stateApprovalFixture) decide(project, id, decision string) *httptest.ResponseRecorder {
	return decideFixture(f.s, project, id, decision, "http://localhost:7200", "127.0.0.1:1")
}

type inboxTestItem struct {
	Kind    string          `json:"kind"`
	Record  json.RawMessage `json:"record"`
	Request json.RawMessage `json:"request"`
}

func listInbox(t *testing.T, s *Server, project string) ([]inboxTestItem, *httptest.ResponseRecorder) {
	t.Helper()
	r := httptest.NewRequest("GET", "http://localhost:7200/api/projects/"+project+"/approvals", nil)
	r.SetPathValue("id", project)
	w := httptest.NewRecorder()
	s.handleListApprovals(w, r)
	if w.Code != 200 {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	var items []inboxTestItem
	if err := json.Unmarshal(w.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	return items, w
}

func TestStateApprovalListedInInbox(t *testing.T) {
	f := newStateApprovalFixture(t)
	owners, _ := f.request(t, "owners")
	decided, _ := f.request(t, "decided")
	_, req := approvalFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); _, _ = f.s.approvals.approver("project", nil)(ctx, req) }()
	defer func() { cancel(); <-done }()
	runtime := liveApproval(t, f.s)
	items, w := listInbox(t, f.s, "project")
	if len(items) != 3 || w.Header().Get("X-State-Approvals-Truncated") != "false" {
		t.Fatalf("items: %s", w.Body)
	}
	found := map[string]bool{}
	for _, item := range items {
		if item.Kind == "state" {
			var rec map[string]any
			if err := json.Unmarshal(item.Record, &rec); err != nil {
				t.Fatal(err)
			}
			id, _ := rec["id"].(string)
			found[id] = true
			if rec["project"] != "project" || rec["actor"] != "alice" || rec["state"] != "requested" || rec["summary"] == "" || rec["target"] == "" || rec["action"] == "" || rec["created_at"] == nil || rec["expires_at"] == nil {
				t.Fatalf("state record: %s", item.Record)
			}
			if len(rec) != 9 || len(item.Request) != 0 {
				t.Fatalf("unexpected state fields: %s", item.Record)
			}
		} else {
			var rec approvals.Request
			if err := json.Unmarshal(item.Record, &rec); err != nil {
				t.Fatal(err)
			}
			found[rec.ID] = true
			if rec.ID != runtime.Record.ID || len(item.Request) == 0 {
				t.Fatalf("runtime shape changed: %+v", item)
			}
		}
	}
	if !found[owners.ID] || !found[decided.ID] || !found[runtime.Record.ID] {
		t.Fatalf("missing approvals: %v", found)
	}
	other, _ := listInbox(t, f.s, "other")
	if len(other) != 0 {
		t.Fatalf("other project lists foreign approvals: %+v", other)
	}
}

func TestStateApprovalDecideRecordsOperatorDecider(t *testing.T) {
	for _, kind := range []string{"owners", "decided"} {
		t.Run(kind, func(t *testing.T) {
			f := newStateApprovalFixture(t)
			r, apply := f.request(t, kind)
			before, err := f.state.Get(context.Background(), "project")
			if err != nil {
				t.Fatal(err)
			}
			var reason string
			f.s.approvals.confirm = func(_ context.Context, why string) error { reason = why; return nil }
			if w := f.decide("project", r.ID, "approve"); w.Code != 200 {
				t.Fatalf("decide: %d %s", w.Code, w.Body)
			}
			got, err := f.s.approvals.store.Get(context.Background(), r.ID)
			if err != nil || got.DecidedBy != "operator" || got.DecidedVia != approvals.ViaLocalUI || got.State != approvals.Approved || got.ConsumerRef != "" {
				t.Fatalf("decision: %+v %v", got, err)
			}
			for _, text := range []string{r.Action, r.Project, r.Target, r.Summary, r.ID} {
				if !strings.Contains(reason, strconv.QuoteToASCII(text)) && !strings.Contains(reason, text) {
					t.Fatalf("confirmation omits %q: %q", text, reason)
				}
			}
			after, err := f.state.Get(context.Background(), "project")
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("dashboard decision wrote state")
			}
			if err := apply(); err != nil {
				t.Fatal(err)
			}
			after, err = f.state.Get(context.Background(), "project")
			if err != nil {
				t.Fatal(err)
			}
			rendered := false
			for _, section := range after.Sections {
				if kind == "owners" && section.Name == "owners" && strings.Contains(section.Body, "- state: bob") {
					rendered = true
				}
				if kind == "decided" && section.Name == "decisions" && strings.Contains(section.Body, "decided by operator") {
					rendered = true
				}
			}
			if !rendered {
				t.Fatalf("apply did not render %s: %+v", kind, after.Sections)
			}
		})
	}
}

func TestStateApprovalDenyBlocksApply(t *testing.T) {
	for _, kind := range []string{"owners", "decided"} {
		t.Run(kind, func(t *testing.T) {
			f := newStateApprovalFixture(t)
			r, apply := f.request(t, kind)
			before, _ := f.state.Get(context.Background(), "project")
			if w := f.decide("project", r.ID, "deny"); w.Code != 200 {
				t.Fatalf("deny: %d %s", w.Code, w.Body)
			}
			if err := apply(); !errors.Is(err, approvals.ErrNotApproved) {
				t.Fatalf("denied apply: %v", err)
			}
			after, err := f.state.Get(context.Background(), "project")
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("denial changed state")
			}
			got, err := f.s.approvals.store.Get(context.Background(), r.ID)
			if err != nil || got.State != approvals.Denied {
				t.Fatalf("denied record: %+v %v", got, err)
			}
		})
	}
}

func TestStateApprovalRequiresAccountConfirmation(t *testing.T) {
	for _, unavailable := range []bool{false, true} {
		f := newStateApprovalFixture(t)
		r, _ := f.request(t, "owners")
		f.s.approvals.confirm = func(context.Context, string) error { return errors.New("refused") }
		if unavailable {
			f.s.approvals.confirm = nil
		}
		if w := f.decide("project", r.ID, "approve"); w.Code != 403 {
			t.Fatalf("confirmation: %d %s", w.Code, w.Body)
		}
		got, err := f.s.approvals.store.Get(context.Background(), r.ID)
		if err != nil || got.State != approvals.Requested {
			t.Fatalf("failed confirmation decided record: %+v %v", got, err)
		}
	}
}

func TestStateApprovalSharesRuntimeConfirmationSlot(t *testing.T) {
	for _, first := range []string{"state", "runtime"} {
		t.Run(first+" confirms first", func(t *testing.T) {
			f := newStateApprovalFixture(t)
			state, _ := f.request(t, "owners")
			_, req := approvalFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			runtimeDone := make(chan struct{})
			go func() { defer close(runtimeDone); _, _ = f.s.approvals.approver("project", nil)(ctx, req) }()
			defer func() { cancel(); <-runtimeDone }()
			runtime := liveApproval(t, f.s)
			firstID, secondID := state.ID, runtime.Record.ID
			if first == "runtime" {
				firstID, secondID = secondID, firstID
			}
			entered, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			f.s.approvals.confirm = func(context.Context, string) error {
				if calls.Add(1) == 1 {
					close(entered)
					<-release
				}
				return nil
			}
			firstDone := make(chan *httptest.ResponseRecorder, 1)
			go func() { firstDone <- f.decide("project", firstID, "deny") }()
			defer func() {
				close(release)
				if w := <-firstDone; w.Code != 200 {
					t.Errorf("first confirmation failed: %d %s", w.Code, w.Body)
				}
				if w := f.decide("project", secondID, "approve"); w.Code != 200 {
					t.Errorf("confirmation slot was not released: %d %s", w.Code, w.Body)
				}
			}()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("account confirmation did not start")
			}
			if w := f.decide("project", secondID, "approve"); w.Code != 403 {
				t.Fatalf("competing confirmation: %d %s", w.Code, w.Body)
			}
			if calls.Load() != 1 {
				t.Fatal("runtime and state opened simultaneous confirmation prompts")
			}
			got, err := f.s.approvals.store.Get(context.Background(), secondID)
			if err != nil || got.State != approvals.Requested || got.DecidedBy != "" {
				t.Fatalf("competing request changed: %+v %v", got, err)
			}
		})
	}
}

func TestStateApprovalCompetingDecisionDuringConfirmation(t *testing.T) {
	f := newStateApprovalFixture(t)
	r, apply := f.request(t, "owners")
	f.s.approvals.confirm = func(ctx context.Context, _ string) error {
		_, err := f.s.approvals.store.Decide(ctx, r.ID, false, projectstate.OperatorDecider, approvals.ViaLocalUI)
		return err
	}
	if w := f.decide("project", r.ID, "approve"); w.Code != 409 {
		t.Fatalf("late approval overwrote denial: %d %s", w.Code, w.Body)
	}
	if err := apply(); !errors.Is(err, approvals.ErrNotApproved) {
		t.Fatalf("denied action applied: %v", err)
	}
}

func TestStateApprovalEndedDuringClassification409(t *testing.T) {
	for _, ended := range []string{"expired", "denied"} {
		t.Run(ended, func(t *testing.T) {
			f := newStateApprovalFixture(t)
			current, _ := f.request(t, "owners")
			// Model an approval ending after the route's initial Get but
			// before its native-options classification check.
			if ended == "expired" {
				f.now.Store(current.ExpiresAt.UnixNano())
			} else if _, err := f.s.approvals.store.Decide(context.Background(), current.ID, false, projectstate.OperatorDecider, approvals.ViaLocalUI); err != nil {
				t.Fatal(err)
			}
			f.s.approvals.confirm = func(context.Context, string) error { t.Error("ended request reached confirmation"); return nil }
			request := httptest.NewRequest("POST", "http://localhost:7200/api/projects/project/approvals/"+current.ID, nil)
			request.SetPathValue("id", "project")
			w := httptest.NewRecorder()
			f.s.handleDecideDetachedApproval(w, request, current, "approve")
			if w.Code != 409 || !strings.Contains(w.Body.String(), "approval already decided or expired") {
				t.Fatalf("classification race: %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestStateApprovalInvalidDecisionDoesNotConfirm(t *testing.T) {
	f := newStateApprovalFixture(t)
	r, _ := f.request(t, "owners")
	f.s.approvals.confirm = func(context.Context, string) error { t.Error("invalid decision reached confirmation"); return nil }
	for _, decision := range []string{"", "approve_session", "yes"} {
		if w := f.decide("project", r.ID, decision); w.Code != 400 {
			t.Fatalf("invalid decision: %d %s", w.Code, w.Body)
		}
	}
	got, err := f.s.approvals.store.Get(context.Background(), r.ID)
	if err != nil || got.State != approvals.Requested {
		t.Fatalf("invalid decision changed request: %+v %v", got, err)
	}
}

func TestStateApprovalStoreErrorsAreSanitized(t *testing.T) {
	f := newStateApprovalFixture(t)
	r, _ := f.request(t, "owners")
	if err := f.s.approvals.store.Close(); err != nil {
		t.Fatal(err)
	}
	listRequest := httptest.NewRequest("GET", "http://localhost:7200/api/projects/project/approvals", nil)
	listRequest.SetPathValue("id", "project")
	w := httptest.NewRecorder()
	f.s.handleListApprovals(w, listRequest)
	for _, response := range []*httptest.ResponseRecorder{w, f.decide("project", r.ID, "approve")} {
		if response.Code != 500 || response.Body.String() != "{\"error\":\"approval unavailable\"}\n" {
			t.Fatalf("store error leaked detail: %d %s", response.Code, response.Body)
		}
	}
}

func TestStateApprovalCSRFAndLoopback(t *testing.T) {
	f := newStateApprovalFixture(t)
	r, _ := f.request(t, "owners")
	f.s.approvals.confirm = func(context.Context, string) error { t.Error("invalid caller reached confirmation"); return nil }
	for _, tc := range []struct{ origin, peer string }{{"http://evil.test", "127.0.0.1:1"}, {"", "127.0.0.1:1"}, {"http://localhost:7200", "192.0.2.1:1"}} {
		if w := decideFixture(f.s, "project", r.ID, "approve", tc.origin, tc.peer); w.Code != 403 {
			t.Fatalf("CSRF/loopback: %d %s", w.Code, w.Body)
		}
	}
	got, err := f.s.approvals.store.Get(context.Background(), r.ID)
	if err != nil || got.State != approvals.Requested {
		t.Fatalf("record changed: %+v %v", got, err)
	}
}

func TestStateApprovalWrongProject404(t *testing.T) {
	f := newStateApprovalFixture(t)
	r, _ := f.request(t, "owners")
	for _, id := range []string{r.ID, "missing"} {
		if w := f.decide("other", id, "approve"); w.Code != 404 {
			t.Fatalf("wrong project: %d %s", w.Code, w.Body)
		}
	}
	got, err := f.s.approvals.store.Get(context.Background(), r.ID)
	if err != nil || got.State != approvals.Requested {
		t.Fatalf("foreign decision changed record: %+v %v", got, err)
	}
}

func TestStateApprovalForgedActionNotListed(t *testing.T) {
	for _, tc := range []struct {
		name, action, target, project string
		native                        bool
	}{
		{"target", "projectstate.set_owners", "runtime:state", "project", false},
		{"action", "projectstate.set_owners_extra", "projectstate:state", "project", false},
		{"native", "projectstate.set_owners", "projectstate:state", "project", true},
		{"other project", "projectstate.set_owners", "projectstate:state", "other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStateApprovalFixture(t)
			b := approvals.Binding{Actor: "alice", Project: tc.project, Target: tc.target, Action: tc.action, PayloadHash: approvals.HashPayload([]byte("fixture"))}
			var r approvals.Request
			var err error
			if tc.native {
				r, err = f.s.approvals.store.CreateNative(context.Background(), b, "forged", time.Hour, []string{"approve", "deny"})
			} else {
				r, err = f.s.approvals.store.Create(context.Background(), b, "forged", time.Hour)
			}
			if err != nil {
				t.Fatal(err)
			}
			items, _ := listInbox(t, f.s, "project")
			if len(items) != 0 {
				t.Fatalf("forged record listed: %+v", items)
			}
			f.s.approvals.confirm = func(context.Context, string) error { t.Error("forged record reached confirmation"); return nil }
			w := f.decide("project", r.ID, "approve")
			// A detached native record retains the existing runtime 409 behavior.
			want := 404
			if tc.native || tc.project == "project" && tc.action != "projectstate.set_owners" || tc.target == "runtime:state" {
				want = 409
			}
			if w.Code != want {
				t.Fatalf("forged decide: %d %s, want %d", w.Code, w.Body, want)
			}
			got, err := f.s.approvals.store.Get(context.Background(), r.ID)
			if err != nil || got.State != approvals.Requested || got.DecidedBy != "" {
				t.Fatalf("forged decision: %+v %v", got, err)
			}
		})
	}
}

func TestStateApprovalExpiredOrDecided409(t *testing.T) {
	for _, kind := range []string{"second decision", "expiry", "expiry during confirmation"} {
		t.Run(kind, func(t *testing.T) {
			f := newStateApprovalFixture(t)
			r, _ := f.request(t, "owners")
			if kind == "second decision" {
				if w := f.decide("project", r.ID, "deny"); w.Code != 200 {
					t.Fatalf("first decision: %d %s", w.Code, w.Body)
				}
			} else if kind == "expiry" {
				f.now.Store(r.ExpiresAt.UnixNano())
			} else {
				f.s.approvals.confirm = func(context.Context, string) error { f.now.Store(r.ExpiresAt.UnixNano()); return nil }
			}
			if w := f.decide("project", r.ID, "approve"); w.Code != 409 || !strings.Contains(w.Body.String(), "approval already decided or expired") {
				t.Fatalf("repeat/expired: %d %s", w.Code, w.Body)
			}
			got, err := f.s.approvals.store.Get(context.Background(), r.ID)
			want := approvals.Expired
			if kind == "second decision" {
				want = approvals.Denied
			}
			if err != nil || got.State != want {
				t.Fatalf("ended record: %+v %v", got, err)
			}
		})
	}
}

func TestRuntimeApprovalUnchanged(t *testing.T) {
	s, req := approvalFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan adapter.ApprovalDecision, 1)
	go func() { d, _ := s.approvals.approver("project", nil)(ctx, req); done <- d }()
	p := liveApproval(t, s)
	if w := decideFixture(s, "project", p.Record.ID, "approve", "http://localhost:7200", "127.0.0.1:1"); w.Code != 200 {
		t.Fatalf("runtime: %d %s", w.Code, w.Body)
	}
	select {
	case d := <-done:
		if d.Decision != adapter.ApprovalApprove {
			t.Fatal(d)
		}
	case <-time.After(time.Second):
		t.Fatal("runtime stalled")
	}
	r, err := s.approvals.store.Get(context.Background(), p.Record.ID)
	if err != nil || r.DecidedBy != "operator (eyrie web; account confirmed)" || r.State != approvals.Consumed {
		t.Fatalf("runtime record: %+v %v", r, err)
	}
	if w := decideFixture(s, "project", p.Record.ID, "approve", "http://localhost:7200", "127.0.0.1:1"); w.Code != 409 || !strings.Contains(w.Body.String(), "approval no longer live") {
		t.Fatalf("ended runtime: %d %s", w.Code, w.Body)
	}
}

func TestStateApprovalListCap(t *testing.T) {
	f := newStateApprovalFixture(t)
	for i := 0; i < 53; i++ {
		f.now.Add(int64(time.Second))
		b := approvals.Binding{Actor: "alice", Project: "project", Target: "projectstate:state", Action: "projectstate.set_owners", PayloadHash: approvals.HashPayload([]byte("fixture"))}
		if _, err := f.s.approvals.store.Create(context.Background(), b, "fixture", time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := f.s.approvals.store.Pending(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	items, w := listInbox(t, f.s, "project")
	if len(items) != 50 || w.Header().Get("X-State-Approvals-Truncated") != "true" {
		t.Fatalf("cap: %d %s", len(items), w.Header())
	}
	for i, item := range items {
		var record struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(item.Record, &record); err != nil {
			t.Fatal(err)
		}
		if item.Kind != "state" || record.ID != pending[i].ID {
			t.Fatalf("not the oldest state approvals at %d: %s", i, item.Record)
		}
	}
}
