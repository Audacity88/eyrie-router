package cursorcloud

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "h-cur0", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func request() harness.Request {
	return harness.Request{RequestID: "fixture-request", TaskID: "display-name", AttemptID: "fixture-attempt",
		OfferingID: "fixture-offering", Harness: Name, Model: "composer-2", Workspace: "/synthetic/cursor-repo",
		Prompt: "synthetic bounded brief", ApprovalMode: harness.ApprovalModeUnattended,
		Approval: &harness.ApprovalBinding{ApprovalID: "synthetic-approval", PayloadHash: "synthetic-frozen-hash"},
		Limits:   harness.Limits{Timeout: time.Second, CancelGrace: 80 * time.Millisecond}}
}

func config(req harness.Request) FixtureConfig {
	return FixtureConfig{ApprovedRequest: req, RepoURL: "https://github.com/your-org/your-repo",
		StartingRef: "eyrie/approved-ref", SchemaPin: SchemaSHA256, PollInterval: time.Millisecond}
}

type call struct {
	method, path string
	body         []byte
}
type script struct {
	mu                                                        sync.Mutex
	calls                                                     []call
	fn                                                        Exchange
	models, create, observedAgent, observedRun, cancel, usage []byte
}

func newScript(t *testing.T, req harness.Request) *script {
	t.Helper()
	create := strings.ReplaceAll(string(fixture(t, "create-agent.response.json")),
		"bc-00000000-0000-0000-0000-0000000000a1", AgentID(req.AttemptID))
	var created struct {
		Agent json.RawMessage `json:"agent"`
	}
	if err := json.Unmarshal([]byte(create), &created); err != nil {
		t.Fatal(err)
	}
	return &script{models: fixture(t, "list-models.response.json"), create: []byte(create), observedAgent: created.Agent,
		observedRun: []byte(strings.ReplaceAll(string(fixture(t, "get-run.finished.json")),
			"bc-00000000-0000-0000-0000-0000000000a1", AgentID(req.AttemptID))),
		cancel: fixture(t, "cancel-run.response.json"), usage: fixture(t, "agent-usage.response.json")}
}

func (s *script) exchange(ctx context.Context, method, path string, body []byte) (Response, error) {
	s.mu.Lock()
	s.calls = append(s.calls, call{method, path, append([]byte(nil), body...)})
	s.mu.Unlock()
	if s.fn != nil {
		return s.fn(ctx, method, path, body)
	}
	return s.defaultResponse(method, path)
}

func (s *script) defaultResponse(method, path string) (Response, error) {
	switch {
	case path == "/v1/models":
		return Response{200, s.models}, nil
	case method == "POST" && path == "/v1/agents":
		return Response{201, s.create}, nil
	case strings.HasSuffix(path, "/cancel"):
		return Response{200, s.cancel}, nil
	case strings.Contains(path, "/usage?"):
		return Response{200, s.usage}, nil
	case strings.Contains(path, "/runs/"):
		return Response{200, s.observedRun}, nil
	default:
		return Response{200, s.observedAgent}, nil
	}
}

func (s *script) snapshot() []call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]call(nil), s.calls...)
}

func adapter(t *testing.T, req harness.Request, s *script) *FixtureAdapter {
	t.Helper()
	a, err := NewFixtureAdapter(config(req), s.exchange)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestPinnedHCUR0Fixtures(t *testing.T) {
	var manifest struct {
		SourceCommit string            `json:"source_commit"`
		OpenAPI      string            `json:"openapi_sha256"`
		Fixtures     map[string]string `json:"fixtures"`
	}
	if err := json.Unmarshal(fixture(t, "manifest.json"), &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.SourceCommit != "0b5c9a1b7ee1caf9e7cc1acae4a1de9190a5b198" || manifest.OpenAPI != SchemaSHA256 || len(manifest.Fixtures) != 14 {
		t.Fatal("source/schema pin changed")
	}
	for name, want := range manifest.Fixtures {
		raw := fixture(t, name)
		sum := sha256.Sum256(raw)
		if hex.EncodeToString(sum[:]) != want || !json.Valid(raw) {
			t.Errorf("fixture drift: %s", name)
		}
	}
	for _, name := range []string{"running", "finished", "error", "expired", "cancelled"} {
		var v run
		if err := json.Unmarshal(fixture(t, "get-run."+name+".json"), &v); err != nil {
			t.Fatal(err)
		}
		if !validRun(v, v.AgentID, v.ID) {
			t.Fatalf("documented run refused: %s", name)
		}
		v.Status = "DONE"
		if validRun(v, v.AgentID, v.ID) {
			t.Fatal("undocumented status accepted")
		}
		v.Status = "RUNNING"
		id := v.AgentID
		v.AgentID = ""
		if validRun(v, id, v.ID) {
			t.Fatal("missing agentId accepted")
		}
	}
}

func TestCancelSequences(t *testing.T) {
	for _, tc := range []struct {
		name, status       string
		code               int
		timeout, failedGET bool
		want               harness.State
	}{
		{"409 then finished", "FINISHED", 409, false, false, harness.StateSucceeded},
		{"200 then cancelled", "CANCELLED", 200, false, false, harness.StateCancelled},
		{"timeout then running", "RUNNING", 0, true, false, harness.StateUnknown},
		{"200 then failed GETs", "RUNNING", 200, false, true, harness.StateUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := request()
			s := newScript(t, req)
			cancelSeen := make(chan struct{})
			var once sync.Once
			var v map[string]any
			if err := json.Unmarshal(s.observedRun, &v); err != nil {
				t.Fatal(err)
			}
			v["status"] = tc.status
			s.observedRun, _ = json.Marshal(v)
			s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
				if strings.HasSuffix(path, "/cancel") {
					once.Do(func() { close(cancelSeen) })
					if tc.timeout {
						<-ctx.Done()
						return Response{}, ctx.Err()
					}
					if tc.code == 409 {
						return Response{409, fixture(t, "error.run-not-cancellable.409.json")}, nil
					}
					return Response{200, s.cancel}, nil
				}
				if strings.Contains(path, "/runs/") {
					select {
					case <-cancelSeen:
					case <-ctx.Done():
						return Response{}, ctx.Err()
					}
					if tc.failedGET {
						return Response{503, []byte(`{}`)}, nil
					}
				}
				return s.defaultResponse(method, path)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			rec := &harness.MemoryRecorder{Fail: func(r harness.Receipt) error {
				if r.State == harness.StateStarted {
					cancel()
				}
				return nil
			}}
			started := time.Now()
			r, err := harness.Run(ctx, adapter(t, req, s), rec, nil, req)
			if err != nil || r.State != tc.want {
				t.Fatalf("receipt=%+v error=%v", r, err)
			}
			if !slices.Equal(rec.States(req.AttemptID), []harness.State{harness.StateDispatching, harness.StateStarted, harness.StateCancelRequested, tc.want}) {
				t.Fatalf("receipts=%v", rec.States(req.AttemptID))
			}
			if tc.want == harness.StateUnknown && time.Since(started) < req.Limits.CancelGrace {
				t.Fatal("returned before reconciliation grace")
			}
			if strings.Contains(fmt.Sprint(rec.Receipts()), "final assistant reply") || r.Usage.CostUSD != nil {
				t.Fatal("runtime text or invented cost in receipt")
			}
			polls := 0
			for _, c := range s.snapshot() {
				if c.method == "GET" && strings.Contains(c.path, "/runs/") {
					polls++
				}
			}
			if polls == 0 || tc.want == harness.StateUnknown && polls < 2 {
				t.Fatal("no GET reconciliation")
			}
		})
	}
}

func TestLaunchScopeIdentityAndObservedOutput(t *testing.T) {
	req := request()
	req.RequireUsage = true
	s := newScript(t, req)
	a := adapter(t, req, s)
	h, err := a.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.Wait(context.Background())
	if err != nil || res.State != harness.StateSucceeded {
		t.Fatalf("result=%+v err=%v", res, err)
	}
	if res.Model != "" || res.Usage.Kind != harness.UsageQuota || res.Usage.CostUSD != nil || res.Usage.InputTokens != 38560 || res.Usage.OutputTokens != 1660 {
		t.Fatalf("usage provenance=%+v result=%+v", res.Usage, res)
	}
	if h.NativeSession() != AgentID(req.AttemptID) || AgentID(req.AttemptID) == AgentID(req.TaskID) {
		t.Fatal("identity uses a name instead of attempt ID")
	}
	for _, c := range s.snapshot() {
		if c.method == "POST" && c.path == "/v1/agents" {
			var sent struct {
				AgentID string `json:"agentId"`
				Model   struct {
					ID string `json:"id"`
				} `json:"model"`
				Repos    []repo `json:"repos"`
				Work, PR *bool
			}
			var raw map[string]json.RawMessage
			if err := json.Unmarshal(c.body, &raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(c.body, &sent); err != nil {
				t.Fatal(err)
			}
			if sent.AgentID != h.NativeSession() || sent.Model.ID != req.Model || len(sent.Repos) != 1 || sent.Repos[0] != (repo{config(req).RepoURL, config(req).StartingRef}) || string(raw["workOnCurrentBranch"]) != "false" || string(raw["autoCreatePR"]) != "false" {
				t.Fatalf("unsafe payload %s", c.body)
			}
		} else if c.path != "/v1/models" && !strings.HasPrefix(c.path, "/v1/agents/"+h.NativeSession()+"/") {
			t.Fatalf("foreign identity %s", c.path)
		}
	}
	branches := h.(*Handle).Branches()
	if len(branches) != 1 || branches[0].Branch != "cursor/example-a1b2" {
		t.Fatalf("observed branches=%v", branches)
	}
	branches[0].Branch = "changed"
	if h.(*Handle).Branches()[0].Branch == "changed" {
		t.Fatal("branch metadata aliases caller")
	}
	if !errors.Is(h.Respond(context.Background(), "prompt", "approve"), harness.ErrUnsupported) {
		t.Fatal("invented native approvals")
	}
}

func TestObservedFailuresAndConcurrentCancel(t *testing.T) {
	for _, status := range []string{"ERROR", "EXPIRED", "CANCELLED"} {
		t.Run(status, func(t *testing.T) {
			req := request()
			s := newScript(t, req)
			s.observedRun = []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", status))
			r, err := harness.Run(context.Background(), adapter(t, req, s), &harness.MemoryRecorder{}, nil, req)
			want := harness.StateFailed
			if status == "CANCELLED" {
				want = harness.StateCancelled
			}
			if err != nil || r.State != want {
				t.Fatalf("observed %s: %+v %v", status, r, err)
			}
		})
	}
	req := request()
	s := newScript(t, req)
	h, err := adapter(t, req, s).Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- h.Cancel(context.Background()) }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	cancels := 0
	for _, c := range s.snapshot() {
		if strings.HasSuffix(c.path, "/cancel") {
			cancels++
		}
	}
	if cancels != 1 {
		t.Fatalf("cancel POSTs = %d", cancels)
	}
	r, err := h.Wait(context.Background())
	if err != nil || r.State != harness.StateSucceeded {
		t.Fatal("cancel acceptance overrode FINISHED")
	}
}

func TestUnsupportedAndChangedScopeNeverPost(t *testing.T) {
	for _, name := range []string{"interactive", "resume", "model", "workspace", "prompt", "approval", "offering", "attempt", "model alias", "model GET failure"} {
		t.Run(name, func(t *testing.T) {
			req := request()
			s := newScript(t, req)
			a := adapter(t, req, s)
			changed := req
			binding := *req.Approval
			changed.Approval = &binding
			switch name {
			case "interactive":
				changed.ApprovalMode = harness.ApprovalModeInteractive
			case "resume":
				changed.ResumeSession = "another-agent"
			case "model":
				changed.Model = "default"
			case "workspace":
				changed.Workspace = "/other"
			case "prompt":
				changed.Prompt = "different brief"
			case "approval":
				changed.Approval.PayloadHash = "different scope"
			case "offering":
				changed.OfferingID = "another"
			case "attempt":
				changed.AttemptID = "another"
			case "model alias":
				s.models = []byte(`{"items":[{"id":"composer-latest"}]}`)
			case "model GET failure":
				s.fn = func(context.Context, string, string, []byte) (Response, error) { return Response{503, nil}, nil }
			}
			if _, err := a.Start(context.Background(), changed); err == nil {
				t.Fatal("unsupported request launched")
			}
			for _, c := range s.snapshot() {
				if c.method == "POST" {
					t.Fatal("unsupported request reached POST")
				}
			}
		})
	}
	req := request()
	s := newScript(t, req)
	cfg := config(req)
	cfg.SchemaPin = "changed-public-beta-schema"
	if _, err := NewFixtureAdapter(cfg, s.exchange); !errors.Is(err, harness.ErrUnsupported) || len(s.snapshot()) != 0 {
		t.Fatal("schema drift reached transport")
	}
	for _, bad := range []FixtureConfig{config(harness.Request{}), {ApprovedRequest: req, SchemaPin: SchemaSHA256}} {
		if _, err := NewFixtureAdapter(bad, s.exchange); err == nil {
			t.Fatal("incomplete scope accepted")
		}
	}
}

func TestAmbiguousStartGETBeforeAnyRetry(t *testing.T) {
	for _, name := range []string{"timeout", "conflict", "bad success", "oversized success", "server failure", "lookup missing", "foreign repo", "foreign agent", "missing safety flags"} {
		t.Run(name, func(t *testing.T) {
			req := request()
			s := newScript(t, req)
			a := adapter(t, req, s)
			s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
				if method == "POST" && path == "/v1/agents" {
					switch name {
					case "timeout":
						return Response{}, context.DeadlineExceeded
					case "bad success":
						return Response{201, []byte(`{"agent":{}}`)}, nil
					case "oversized success":
						return Response{201, make([]byte, MaxResponseBytes+1)}, nil
					case "server failure":
						return Response{503, nil}, nil
					default:
						return Response{409, fixture(t, "error.agent-id-conflict.409.json")}, nil
					}
				}
				if method == "GET" && path == "/v1/agents/"+AgentID(req.AttemptID) {
					switch name {
					case "lookup missing":
						return Response{404, []byte(`{}`)}, nil
					case "foreign repo":
						return Response{200, []byte(strings.ReplaceAll(string(s.observedAgent), "your-repo", "foreign-repo"))}, nil
					case "foreign agent":
						return Response{200, []byte(strings.ReplaceAll(string(s.observedAgent), AgentID(req.AttemptID), AgentID("foreign")))}, nil
					case "missing safety flags":
						var v map[string]any
						_ = json.Unmarshal(s.observedAgent, &v)
						delete(v, "autoCreatePR")
						b, _ := json.Marshal(v)
						return Response{200, b}, nil
					}
				}
				return s.defaultResponse(method, path)
			}
			h, err := a.Start(context.Background(), req)
			unresolved := name == "lookup missing" || name == "foreign repo" || name == "foreign agent" || name == "missing safety flags"
			if unresolved {
				if !errors.Is(err, harness.ErrStartAmbiguous) || h != nil {
					t.Fatalf("unresolved acceptance: %v %v", h, err)
				}
			} else if err != nil || h.NativeSession() != AgentID(req.AttemptID) {
				t.Fatalf("reconcile: %v %v", h, err)
			}
			if _, err := a.Start(context.Background(), req); !errors.Is(err, harness.ErrDuplicateAttempt) {
				t.Fatalf("retry=%v", err)
			}
			posts := 0
			postIndex, getIndex := -1, -1
			for i, c := range s.snapshot() {
				if c.method == "POST" {
					posts++
					postIndex = i
				}
				if c.path == "/v1/agents/"+AgentID(req.AttemptID) {
					getIndex = i
				}
			}
			if posts != 1 || getIndex <= postIndex {
				t.Fatalf("blind re-POST or missing lookup: %+v", s.snapshot())
			}
		})
	}
}

func TestReconcileAfterRestartCannotLaunch(t *testing.T) {
	req := request()
	s := newScript(t, req)
	a := adapter(t, req, s)
	if _, err := a.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Start(context.Background(), req); !errors.Is(err, harness.ErrDuplicateAttempt) {
		t.Fatal("reconciliation allowed launch")
	}
	for _, c := range s.snapshot() {
		if c.method == "POST" {
			t.Fatal("reconcile dispatched")
		}
	}
}

func TestCancelledEligibilityAndConcurrentRegistration(t *testing.T) {
	t.Run("cancel after model check", func(t *testing.T) {
		req := request()
		s := newScript(t, req)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
			r, e := s.defaultResponse(method, path)
			if path == "/v1/models" {
				cancel()
			}
			return r, e
		}
		if _, err := adapter(t, req, s).Start(ctx, req); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel=%v", err)
		}
		for _, c := range s.snapshot() {
			if c.method == "POST" {
				t.Fatal("launch won after cancelled eligibility")
			}
		}
	})
	t.Run("single registration", func(t *testing.T) {
		req := request()
		s := newScript(t, req)
		a := adapter(t, req, s)
		var wg sync.WaitGroup
		errs := make(chan error, 32)
		for i := 0; i < 32; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); _, err := a.Start(context.Background(), req); errs <- err }()
		}
		wg.Wait()
		close(errs)
		accepted := 0
		for err := range errs {
			if err == nil {
				accepted++
			} else if !errors.Is(err, harness.ErrDuplicateAttempt) {
				t.Fatal(err)
			}
		}
		if accepted != 1 {
			t.Fatalf("accepted=%d", accepted)
		}
		posts := 0
		for _, c := range s.snapshot() {
			if c.method == "POST" {
				posts++
			}
		}
		if posts != 1 {
			t.Fatalf("posts=%d", posts)
		}
	})
}

func TestEncodedLimitAndInvalidRunOutput(t *testing.T) {
	t.Run("escaped prompt", func(t *testing.T) {
		req := request()
		req.Prompt = strings.Repeat("\x00", MaxRequestBytes/2)
		s := newScript(t, req)
		if _, err := adapter(t, req, s).Start(context.Background(), req); !errors.Is(err, harness.ErrInvalidRequest) {
			t.Fatalf("encoded limit=%v", err)
		}
		for _, c := range s.snapshot() {
			if c.method == "POST" {
				t.Fatal("escaped payload exceeds wire limit")
			}
		}
	})
	for _, name := range []string{"foreign run", "foreign agent", "unknown status", "missing agent", "oversized"} {
		t.Run(name, func(t *testing.T) {
			req := request()
			req.Limits.CancelGrace = 60 * time.Millisecond
			s := newScript(t, req)
			switch name {
			case "foreign run":
				s.observedRun = []byte(strings.ReplaceAll(string(s.observedRun), "run-00000000-0000-0000-0000-0000000000b1", "foreign-run"))
			case "foreign agent":
				s.observedRun = []byte(strings.ReplaceAll(string(s.observedRun), AgentID(req.AttemptID), AgentID("other")))
			case "unknown status":
				s.observedRun = []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", "DONE"))
			case "missing agent":
				s.observedRun = []byte(`{"id":"run-00000000-0000-0000-0000-0000000000b1","status":"FINISHED"}`)
			case "oversized":
				s.observedRun = make([]byte, MaxResponseBytes+1)
			}
			rec := &harness.MemoryRecorder{}
			r, err := harness.Run(context.Background(), adapter(t, req, s), rec, nil, req)
			if err != nil || r.State != harness.StateUnknown {
				t.Fatalf("invalid output confirmed exit: %+v %v", r, err)
			}
			cancelled := false
			for _, c := range s.snapshot() {
				cancelled = cancelled || strings.HasSuffix(c.path, "/cancel")
			}
			if !cancelled {
				t.Fatal("invalid output did not request stop")
			}
		})
	}
}

func TestUsageUnknownAndCancelInterruptsMetadata(t *testing.T) {
	for _, payload := range []string{`{"runs":[]}`, `{"runs":[{"id":"run-00000000-0000-0000-0000-0000000000b1","usage":{"inputTokens":0,"outputTokens":0}}]}`, `{"runs":[{"id":"foreign","usage":{"inputTokens":100}}]}`, `{"runs":[{"id":"run-00000000-0000-0000-0000-0000000000b1","usage":{"inputTokens":9223372036854775807,"cacheReadTokens":1}}]}`} {
		req := request()
		s := newScript(t, req)
		s.usage = []byte(payload)
		h, err := adapter(t, req, s).Start(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		r, err := h.Wait(context.Background())
		if err != nil || r.Usage.Kind != harness.UsageUnknown || r.Usage.CostUSD != nil {
			t.Fatalf("missing usage invented=%+v err=%v", r, err)
		}
	}
	req := request()
	s := newScript(t, req)
	entered := make(chan struct{})
	s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
		if strings.Contains(path, "/usage?") {
			close(entered)
			<-ctx.Done()
			return Response{}, ctx.Err()
		}
		return s.defaultResponse(method, path)
	}
	h, err := adapter(t, req, s).Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan harness.Result, 1)
	go func() { r, _ := h.Wait(context.Background()); done <- r }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("usage not requested")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := h.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.State != harness.StateSucceeded {
			t.Fatal("metadata loss changed observed success")
		}
	case <-time.After(time.Second):
		t.Fatal("cancel left metadata holding exit")
	}
}

func TestCancelRetriesAfterTransientFailure(t *testing.T) {
	for _, failure := range []string{"transport", "503", "expired context", "invalid success"} {
		t.Run(failure, func(t *testing.T) {
			req := request()
			s := newScript(t, req)
			posts := 0
			var cancelPath string
			s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
				if strings.HasSuffix(path, "/cancel") {
					posts++
					if cancelPath == "" {
						cancelPath = path
					} else if cancelPath != path {
						t.Errorf("retry changed run identity: %s != %s", path, cancelPath)
					}
					if posts == 1 {
						switch failure {
						case "transport":
							return Response{}, errors.New("synthetic transport failure")
						case "503":
							return Response{503, []byte(`{}`)}, nil
						case "expired context":
							<-ctx.Done()
							return Response{}, ctx.Err()
						case "invalid success":
							return Response{200, []byte(`{"id":"foreign-run"}`)}, nil
						}
					}
				}
				return s.defaultResponse(method, path)
			}
			h, err := adapter(t, req, s).Start(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			if err := h.Cancel(ctx); err == nil {
				t.Fatal("first cancellation unexpectedly accepted")
			}
			if err := h.Cancel(context.Background()); err != nil {
				t.Fatalf("fresh cancellation retained first failure: %v", err)
			}
			if cancelPath != h.(*Handle).path()+"/cancel" {
				t.Fatalf("cancel path=%s", cancelPath)
			}
			if err := h.Cancel(context.Background()); err != nil || posts != 2 {
				t.Fatalf("accepted cancellation not retained: err=%v POSTs=%d", err, posts)
			}
		})
	}
}

func TestCancelRetryKeepsInFlightReservation(t *testing.T) {
	req := request()
	s := newScript(t, req)
	entered, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	posts := 0
	s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
		if strings.HasSuffix(path, "/cancel") {
			mu.Lock()
			posts++
			n := posts
			mu.Unlock()
			if n == 1 {
				close(entered)
				<-release
				return Response{}, errors.New("synthetic transport failure")
			}
		}
		return s.defaultResponse(method, path)
	}
	h, err := adapter(t, req, s).Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	first := make(chan error, 1)
	go func() { first <- h.Cancel(context.Background()) }()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err = h.Cancel(ctx)
	mu.Lock()
	n := posts
	mu.Unlock()
	close(release)
	if !errors.Is(err, context.DeadlineExceeded) || n != 1 {
		t.Fatalf("overlapping cancellation: err=%v POSTs=%d", err, n)
	}
	if err := <-first; err == nil {
		t.Fatal("first failure lost")
	}
	if err := h.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if posts != 2 {
		t.Fatalf("retry POSTs=%d", posts)
	}
}

func TestFailedCancelStillSkipsOptionalMetadata(t *testing.T) {
	req := request()
	s := newScript(t, req)
	s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
		if strings.HasSuffix(path, "/cancel") {
			return Response{503, []byte(`{}`)}, nil
		}
		if strings.Contains(path, "/usage?") {
			t.Error("optional metadata fetched after cancellation request")
		}
		return s.defaultResponse(method, path)
	}
	h, err := adapter(t, req, s).Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Cancel(context.Background()); err == nil {
		t.Fatal("failure accepted")
	}
	res, err := h.Wait(context.Background())
	if err != nil || res.State != harness.StateSucceeded {
		t.Fatalf("terminal observation lost: %+v %v", res, err)
	}
}
