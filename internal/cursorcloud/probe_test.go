package cursorcloud

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

// A single transient status-poll failure (503 or a documented 429) while the
// cloud run is still RUNNING must not make harness.Run cancel the agent: the
// next poll would have observed FINISHED.
func TestProbeTransientPollFailureDoesNotCancelRun(t *testing.T) {
	for _, tc := range []struct {
		name string
		resp Response
	}{
		{"503", Response{503, []byte(`{}`)}},
		{"429", Response{429, fixture(t, "error.rate-limited.429.json")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := request()
			s := newScript(t, req)
			running := []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", "RUNNING"))
			cancelledRun := []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", "CANCELLED"))
			var polls atomic.Int32
			var cancelled atomic.Bool
			s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
				if strings.HasSuffix(path, "/cancel") {
					cancelled.Store(true) // a real cloud run honours the cancel
				}
				if method == "GET" && strings.Contains(path, "/runs/") {
					if cancelled.Load() {
						return Response{200, cancelledRun}, nil
					}
					switch polls.Add(1) {
					case 1:
						return Response{200, running}, nil
					case 2:
						return tc.resp, nil
					}
				}
				return s.defaultResponse(method, path)
			}
			r, err := harness.Run(context.Background(), adapter(t, req, s), &harness.MemoryRecorder{}, nil, req)
			cancels := 0
			for _, c := range s.snapshot() {
				if strings.HasSuffix(c.path, "/cancel") {
					cancels++
				}
			}
			if err != nil || r.State != harness.StateSucceeded || cancels != 0 {
				t.Fatalf("one transient poll failure: state=%s err=%v cancelPOSTs=%d polls=%d", r.State, err, cancels, polls.Load())
			}
		})
	}
}

// A short recovery retry must back off to the configured status cadence when
// failures persist. Use accelerated polling so the fixture reaches that cap.
func TestProbeSustainedRateLimitDoesNotOutpacePollInterval(t *testing.T) {
	for _, failure := range []struct {
		name string
		resp Response
		err  error
	}{
		{"429", Response{429, fixture(t, "error.rate-limited.429.json")}, nil},
		{"503", Response{503, []byte(`{}`)}, nil},
		{"transport", Response{}, errors.New("temporary fixture transport failure")},
	} {
		t.Run(failure.name, func(t *testing.T) {
			req := request()
			s := newScript(t, req)
			running := []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", "RUNNING"))
			var times []time.Time
			s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
				if method == "GET" && strings.Contains(path, "/runs/") {
					times = append(times, time.Now())
					if len(times) == 1 {
						return Response{200, running}, nil
					}
					return failure.resp, failure.err
				}
				return s.defaultResponse(method, path)
			}
			cfg := config(req)
			cfg.PollInterval = 100 * time.Millisecond
			a, err := NewFixtureAdapter(cfg, s.exchange)
			if err != nil {
				t.Fatal(err)
			}
			h, err := a.Start(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 550*time.Millisecond)
			defer cancel()
			res, err := h.Wait(ctx)
			if !errors.Is(err, context.DeadlineExceeded) || res.State.Terminal() {
				t.Fatalf("sustained failure confirmed exit: state=%s err=%v", res.State, err)
			}
			if len(times) < 5 {
				t.Fatalf("fixture did not exercise sustained retries: polls=%d", len(times))
			}
			// The first failed read may recover quickly; consecutive failures
			// double the delay until every retry waits the full poll interval.
			for i := 3; i < len(times); i++ {
				want := cfg.PollInterval
				if i == 3 {
					want = 50 * time.Millisecond
				}
				if got := times[i].Sub(times[i-1]); got < want {
					t.Errorf("retry %d outpaced backoff: delay=%s minimum=%s", i, got, want)
				}
			}
			runPath := "/v1/agents/" + AgentID(req.AttemptID) + "/runs/run-00000000-0000-0000-0000-0000000000b1"
			for _, c := range s.snapshot() {
				if strings.Contains(c.path, "/runs/") && (c.method != "GET" || c.path != runPath) {
					t.Fatalf("retry changed identity or requested stop: %s %s", c.method, c.path)
				}
			}
		})
	}
}

// A pre-cancel outage must not spend the confirmation grace on saturated
// retry delays. Exercise cancellation during a GET and during a retry delay.
func TestProbeSaturatedBackoffCarriesIntoCancelGrace(t *testing.T) {
	for _, failure := range []struct {
		name string
		resp Response
		err  error
	}{
		{"503", Response{503, []byte(`{}`)}, nil},
		{"429", Response{429, fixture(t, "error.rate-limited.429.json")}, nil},
		{"transport", Response{}, errors.New("temporary fixture transport failure")},
	} {
		for _, trigger := range []string{"caller during GET", "timeout during delay"} {
			t.Run(failure.name+"/"+trigger, func(t *testing.T) {
				req := request()
				req.Limits.Timeout = 2 * time.Second
				if trigger == "timeout during delay" {
					req.Limits.Timeout = 450 * time.Millisecond
				}
				req.Limits.CancelGrace = 300 * time.Millisecond
				s := newScript(t, req)
				cancelledRun := []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", "CANCELLED"))
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var beforeCancel, afterCancel, cancels atomic.Int32
				s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
					if strings.HasSuffix(path, "/cancel") {
						cancels.Add(1)
					}
					if method == "GET" && strings.Contains(path, "/runs/") {
						if cancels.Load() == 0 {
							if beforeCancel.Add(1) == 5 && trigger == "caller during GET" {
								cancel()
							}
							return failure.resp, failure.err
						}
						if afterCancel.Add(1) <= 2 {
							return failure.resp, failure.err
						}
						return Response{200, cancelledRun}, nil
					}
					return s.defaultResponse(method, path)
				}
				cfg := config(req)
				cfg.PollInterval = 200 * time.Millisecond
				a, err := NewFixtureAdapter(cfg, s.exchange)
				if err != nil {
					t.Fatal(err)
				}
				rec := &harness.MemoryRecorder{}
				r, err := harness.Run(ctx, a, rec, nil, req)
				if err != nil || r.State != harness.StateCancelled || beforeCancel.Load() < 5 || afterCancel.Load() != 3 || cancels.Load() != 1 {
					t.Fatalf("state=%s err=%v reason=%s pre-cancel=%d post-cancel=%d cancels=%d", r.State, err, r.Reason, beforeCancel.Load(), afterCancel.Load(), cancels.Load())
				}
				states := rec.States(req.AttemptID)
				if len(states) != 4 || states[2] != harness.StateCancelRequested || states[3] != harness.StateCancelled {
					t.Fatalf("terminal GET not recorded: %v", states)
				}
				runPath := "/v1/agents/" + AgentID(req.AttemptID) + "/runs/run-00000000-0000-0000-0000-0000000000b1"
				for _, c := range s.snapshot() {
					if strings.Contains(c.path, "/runs/") && !(c.method == "GET" && c.path == runPath || c.method == "POST" && c.path == runPath+"/cancel") {
						t.Fatalf("changed run identity or operation: %s %s", c.method, c.path)
					}
				}
			})
		}
	}
}

// The normal status delay must also wake before cancel acceptance is known.
// Terminal GET evidence wins even when the cancel RPC fails or never returns.
func TestCancelWakesStatusDelayBeforeRPCCompletes(t *testing.T) {
	for _, outcome := range []string{"200", "409", "transport", "timeout"} {
		t.Run(outcome, func(t *testing.T) {
			req := request()
			req.Limits.CancelGrace = 150 * time.Millisecond
			s := newScript(t, req)
			running := []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", "RUNNING"))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cancelCalled, terminalRead := make(chan struct{}), make(chan struct{})
			var polls, cancels atomic.Int32
			s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
				if strings.HasSuffix(path, "/cancel") {
					cancels.Add(1)
					close(cancelCalled)
					if outcome == "timeout" {
						<-ctx.Done()
						return Response{}, ctx.Err()
					}
					select {
					case <-terminalRead:
					case <-ctx.Done():
						return Response{}, ctx.Err()
					}
					if outcome == "409" {
						return Response{409, fixture(t, "error.run-not-cancellable.409.json")}, nil
					}
					if outcome == "transport" {
						return Response{}, errors.New("temporary fixture transport failure")
					}
				}
				if method == "GET" && strings.Contains(path, "/runs/") {
					if polls.Add(1) == 1 {
						cancel()
						return Response{200, running}, nil
					}
					select {
					case <-cancelCalled:
					case <-ctx.Done():
						return Response{}, ctx.Err()
					}
					close(terminalRead)
				}
				return s.defaultResponse(method, path)
			}
			cfg := config(req)
			cfg.PollInterval = time.Second
			a, err := NewFixtureAdapter(cfg, s.exchange)
			if err != nil {
				t.Fatal(err)
			}
			rec := &harness.MemoryRecorder{}
			r, err := harness.Run(ctx, a, rec, nil, req)
			if err != nil || r.State != harness.StateSucceeded || polls.Load() != 2 || cancels.Load() != 1 {
				t.Fatalf("state=%s err=%v polls=%d cancels=%d", r.State, err, polls.Load(), cancels.Load())
			}
			states := rec.States(req.AttemptID)
			if len(states) != 4 || states[2] != harness.StateCancelRequested || states[3] != harness.StateSucceeded {
				t.Fatalf("terminal GET not recorded: %v", states)
			}
		})
	}
}

// A cancel-start wake can observe RUNNING before the POST lands. Completing
// that RPC must wake another GET rather than spend grace on a full poll delay.
func TestProbeCancelWakeSpendsInGracePollBeforeCancelLands(t *testing.T) {
	req := request()
	req.Limits.CancelGrace = 220 * time.Millisecond
	s := newScript(t, req)
	running := []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", "RUNNING"))
	cancelled := []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", "CANCELLED"))
	firstRead, earlyRead := make(chan struct{}), make(chan struct{})
	var polls, cancels atomic.Int32
	var landed atomic.Bool
	s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
		if strings.HasSuffix(path, "/cancel") {
			cancels.Add(1)
			select {
			case <-earlyRead:
			case <-ctx.Done():
				return Response{}, ctx.Err()
			}
			// Keep the pre-acceptance GET ahead of the POST response.
			timer := time.NewTimer(10 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				return Response{}, ctx.Err()
			}
			landed.Store(true)
		}
		if method == "GET" && strings.Contains(path, "/runs/") {
			if polls.Add(1) == 1 {
				close(firstRead)
			} else if !landed.Load() {
				close(earlyRead)
			}
			if landed.Load() {
				return Response{200, cancelled}, nil
			}
			return Response{200, running}, nil
		}
		return s.defaultResponse(method, path)
	}
	cfg := config(req)
	cfg.PollInterval = 400 * time.Millisecond
	a, err := NewFixtureAdapter(cfg, s.exchange)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-firstRead:
		case <-ctx.Done():
			return
		}
		// Cancel late in the original poll interval. Without the early wake,
		// the next scheduled poll would still fit inside confirmation grace.
		timer := time.NewTimer(300 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancel()
		case <-ctx.Done():
		}
	}()
	rec := &harness.MemoryRecorder{}
	r, err := harness.Run(ctx, a, rec, nil, req)
	if err != nil || r.State != harness.StateCancelled || polls.Load() != 3 || cancels.Load() != 1 || !landed.Load() {
		t.Fatalf("state=%s err=%v reason=%s polls=%d cancels=%d landed=%v", r.State, err, r.Reason, polls.Load(), cancels.Load(), landed.Load())
	}
	states := rec.States(req.AttemptID)
	if len(states) != 4 || states[2] != harness.StateCancelRequested || states[3] != harness.StateCancelled {
		t.Fatalf("terminal GET not recorded: %v", states)
	}
	runPath := "/v1/agents/" + AgentID(req.AttemptID) + "/runs/run-00000000-0000-0000-0000-0000000000b1"
	for _, c := range s.snapshot() {
		if strings.Contains(c.path, "/runs/") && !(c.method == "GET" && c.path == runPath || c.method == "POST" && c.path == runPath+"/cancel") {
			t.Fatalf("changed run identity or operation: %s %s", c.method, c.path)
		}
	}
}

func TestCancelCompletionWakesStatusAndRetryDelays(t *testing.T) {
	for _, tc := range []struct {
		name       string
		read       Response
		readErr    error
		reads      int32
		cancelCode int
		cancelErr  error
		retry      bool
		duringGET  bool
		status     string
		want       harness.State
	}{
		{"running/200", Response{}, nil, 1, 200, nil, false, false, "CANCELLED", harness.StateCancelled},
		{"running/retry409", Response{}, nil, 1, 409, nil, true, false, "FINISHED", harness.StateSucceeded},
		{"running/completionDuringGET", Response{}, nil, 1, 200, nil, false, true, "CANCELLED", harness.StateCancelled},
		{"503/transport", Response{503, []byte(`{}`)}, nil, 5, 0, errors.New("fixture cancel failure"), false, false, "CANCELLED", harness.StateCancelled},
		{"429/retry200", Response{429, fixture(t, "error.rate-limited.429.json")}, nil, 5, 200, nil, true, false, "CANCELLED", harness.StateCancelled},
		{"transport/200", Response{}, errors.New("fixture read failure"), 5, 200, nil, false, false, "CANCELLED", harness.StateCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := request()
			s := newScript(t, req)
			running := []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", "RUNNING"))
			terminal := []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", tc.status))
			earlyRead, cancelCalled := make(chan struct{}), make(chan struct{})
			rpcReturned := make(chan struct{})
			var polls, cancels atomic.Int32
			var landed atomic.Bool
			s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
				if strings.HasSuffix(path, "/cancel") {
					if cancels.Add(1) == 1 && tc.retry {
						return Response{}, errors.New("fixture first cancel failure")
					}
					close(cancelCalled)
					select {
					case <-earlyRead:
					case <-ctx.Done():
						return Response{}, ctx.Err()
					}
					timer := time.NewTimer(10 * time.Millisecond)
					defer timer.Stop()
					select {
					case <-timer.C:
					case <-ctx.Done():
						return Response{}, ctx.Err()
					}
					landed.Store(true)
					return Response{tc.cancelCode, s.cancel}, tc.cancelErr
				}
				if method == "GET" && strings.Contains(path, "/runs/") {
					if polls.Add(1) == tc.reads {
						close(earlyRead)
						if tc.duringGET {
							// Complete the RPC while this stale GET is in flight.
							select {
							case <-rpcReturned:
							case <-ctx.Done():
								return Response{}, ctx.Err()
							}
							return Response{200, running}, nil
						}
					}
					if landed.Load() {
						return Response{200, terminal}, nil
					}
					if tc.reads == 1 {
						return Response{200, running}, nil
					}
					return tc.read, tc.readErr
				}
				return s.defaultResponse(method, path)
			}
			cfg := config(req)
			cfg.PollInterval = 300 * time.Millisecond
			a, err := NewFixtureAdapter(cfg, s.exchange)
			if err != nil {
				t.Fatal(err)
			}
			h, err := a.Start(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if tc.retry && h.Cancel(context.Background()) == nil {
				t.Fatal("first fixture cancel must fail")
			}
			timeout := 600 * time.Millisecond
			if tc.reads == 1 {
				timeout = 150 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			cancelDone := make(chan error, 1)
			go func() {
				cancelDone <- h.Cancel(ctx)
				close(rpcReturned)
			}()
			select {
			case <-cancelCalled:
			case <-ctx.Done():
				t.Fatal("cancel RPC did not start")
			}
			res, err := h.Wait(ctx)
			if err != nil || res.State != tc.want || polls.Load() != tc.reads+1 || res.NativeSession != AgentID(req.AttemptID) {
				t.Fatalf("state=%s err=%v polls=%d identity=%s", res.State, err, polls.Load(), res.NativeSession)
			}
			select {
			case err := <-cancelDone:
				if (err != nil) != (tc.cancelErr != nil || tc.cancelCode != 200) {
					t.Fatalf("cancel outcome: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("cancel RPC did not return")
			}
			wantCancels := int32(1)
			if tc.retry {
				wantCancels++
			}
			if cancels.Load() != wantCancels {
				t.Fatalf("cancel POSTs=%d, want %d", cancels.Load(), wantCancels)
			}
		})
	}
}

// Explicit retries of failed cancel RPCs must not turn a persistent read
// outage into GET polling at the harness's 25ms cancellation retry cadence.
func TestProbe1cdeFailedCancelRetriesKeep429Backoff(t *testing.T) {
	for _, failure := range []struct {
		name string
		resp Response
		err  error
	}{
		{"429", Response{429, fixture(t, "error.rate-limited.429.json")}, nil},
		{"503", Response{503, []byte(`{}`)}, nil},
		{"transport", Response{}, errors.New("fixture read failure")},
	} {
		t.Run(failure.name, func(t *testing.T) {
			req := request()
			s := newScript(t, req)
			var polls, cancels atomic.Int32
			s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
				if strings.HasSuffix(path, "/cancel") {
					cancels.Add(1)
					return Response{}, errors.New("fixture cancel failure")
				}
				if method == "GET" && strings.Contains(path, "/runs/") {
					polls.Add(1)
					return failure.resp, failure.err
				}
				return s.defaultResponse(method, path)
			}
			cfg := config(req)
			cfg.PollInterval = 100 * time.Millisecond
			a, err := NewFixtureAdapter(cfg, s.exchange)
			if err != nil {
				t.Fatal(err)
			}
			h, err := a.Start(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if h.Cancel(context.Background()) == nil {
				t.Fatal("fixture cancel must fail")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			retriesDone := make(chan struct{})
			go func() {
				defer close(retriesDone)
				ticker := time.NewTicker(25 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-ticker.C:
						_ = h.Cancel(ctx)
					}
				}
			}()
			res, err := h.Wait(ctx)
			<-retriesDone
			if !errors.Is(err, context.DeadlineExceeded) || res.State.Terminal() {
				t.Fatalf("outage confirmed exit: state=%s err=%v", res.State, err)
			}
			// Exponential backoff permits six GETs, plus one bounded
			// cancellation-completion wake to preserve terminal reconciliation.
			if polls.Load() < 5 || polls.Load() > 7 || cancels.Load() < 10 {
				t.Fatalf("failed cancel retries bypassed backoff: GETs=%d cancelPOSTs=%d", polls.Load(), cancels.Load())
			}
			runPath := "/v1/agents/" + AgentID(req.AttemptID) + "/runs/run-00000000-0000-0000-0000-0000000000b1"
			for _, c := range s.snapshot() {
				if strings.Contains(c.path, "/runs/") && !(c.method == "GET" && c.path == runPath || c.method == "POST" && c.path == runPath+"/cancel") {
					t.Fatalf("changed cancellation identity: %s %s", c.method, c.path)
				}
			}
		})
	}
}

// Alternating transient failures and validated RUNNING reads must not renew
// the cancellation wake budget or let failed RPC retries bypass polling.
func TestProbeEda8FlappingRateLimitFailedCancelRetries(t *testing.T) {
	for _, failure := range []struct {
		name        string
		resp        Response
		err         error
		statusFirst bool
		healthy     bool
	}{
		{"429", Response{429, fixture(t, "error.rate-limited.429.json")}, nil, false, false},
		{"429/statusFirst", Response{429, fixture(t, "error.rate-limited.429.json")}, nil, true, false},
		{"503", Response{503, []byte(`{}`)}, nil, false, false},
		{"503/statusFirst", Response{503, []byte(`{}`)}, nil, true, false},
		{"transport", Response{}, errors.New("fixture read failure"), false, false},
		{"transport/statusFirst", Response{}, errors.New("fixture read failure"), true, false},
		{"healthy", Response{}, nil, false, true},
	} {
		t.Run(failure.name, func(t *testing.T) {
			req := request()
			s := newScript(t, req)
			running := []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", "RUNNING"))
			var polls, cancels atomic.Int32
			s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
				if strings.HasSuffix(path, "/cancel") {
					cancels.Add(1)
					return Response{}, errors.New("fixture cancel failure")
				}
				if method == "GET" && strings.Contains(path, "/runs/") {
					n := polls.Add(1)
					if failure.healthy || (n%2 == 0) != failure.statusFirst {
						return Response{200, running}, nil
					}
					return failure.resp, failure.err
				}
				return s.defaultResponse(method, path)
			}
			cfg := config(req)
			cfg.PollInterval = 100 * time.Millisecond
			a, err := NewFixtureAdapter(cfg, s.exchange)
			if err != nil {
				t.Fatal(err)
			}
			h, err := a.Start(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if h.Cancel(context.Background()) == nil {
				t.Fatal("fixture cancel must fail")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			retriesDone := make(chan struct{})
			go func() {
				defer close(retriesDone)
				ticker := time.NewTicker(25 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-ticker.C:
						_ = h.Cancel(ctx)
					}
				}
			}()
			res, err := h.Wait(ctx)
			<-retriesDone
			if !errors.Is(err, context.DeadlineExceeded) || res.State.Terminal() {
				t.Fatalf("outage confirmed exit: state=%s err=%v", res.State, err)
			}
			// Healthy reads must not replenish the bounded confirmation
			// wakes. Keep the same seven-GET budget as a continuous outage.
			if polls.Load() < 5 || polls.Load() > 7 || cancels.Load() < 10 {
				t.Fatalf("failed cancel retries bypassed backoff: GETs=%d cancelPOSTs=%d", polls.Load(), cancels.Load())
			}
			runPath := "/v1/agents/" + AgentID(req.AttemptID) + "/runs/run-00000000-0000-0000-0000-0000000000b1"
			for _, c := range s.snapshot() {
				if strings.Contains(c.path, "/runs/") && !(c.method == "GET" && c.path == runPath || c.method == "POST" && c.path == runPath+"/cancel") {
					t.Fatalf("changed cancellation identity: %s %s", c.method, c.path)
				}
			}
		})
	}
}

// Spending the failed-completion wake must not hide a later accepted retry.
// Acceptance is idempotent, so its single wake cannot sustain failed-RPC churn.
func TestAcceptedCancelRetryWakesAfterFailedCompletionBudget(t *testing.T) {
	req := request()
	s := newScript(t, req)
	running := []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", "RUNNING"))
	cancelled := []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", "CANCELLED"))
	firstRead, secondRead, thirdRead := make(chan struct{}), make(chan struct{}), make(chan struct{})
	rpcStarted, accepted := make(chan struct{}), make(chan struct{})
	var polls, cancels atomic.Int32
	s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
		if strings.HasSuffix(path, "/cancel") {
			if cancels.Add(1) == 1 {
				close(rpcStarted)
				select {
				case <-firstRead:
				case <-ctx.Done():
					return Response{}, ctx.Err()
				}
				return Response{}, errors.New("fixture first cancel failure")
			}
			select {
			case <-thirdRead:
			case <-ctx.Done():
				return Response{}, ctx.Err()
			}
			close(accepted)
			return Response{200, s.cancel}, nil
		}
		if method == "GET" && strings.Contains(path, "/runs/") {
			switch polls.Add(1) {
			case 1:
				close(firstRead)
			case 2:
				close(secondRead)
			case 3:
				close(thirdRead)
				// The accepted POST completes during this stale GET.
				select {
				case <-accepted:
				case <-ctx.Done():
					return Response{}, ctx.Err()
				}
			default:
				return Response{200, cancelled}, nil
			}
			return Response{200, running}, nil
		}
		return s.defaultResponse(method, path)
	}
	cfg := config(req)
	cfg.PollInterval = 300 * time.Millisecond
	a, err := NewFixtureAdapter(cfg, s.exchange)
	if err != nil {
		t.Fatal(err)
	}
	h, err := a.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 450*time.Millisecond)
	defer cancel()
	cancelDone := make(chan error, 1)
	go func() {
		if err := h.Cancel(ctx); err == nil {
			cancelDone <- errors.New("first fixture cancel must fail")
			return
		}
		select {
		case <-secondRead:
		case <-ctx.Done():
			cancelDone <- ctx.Err()
			return
		}
		cancelDone <- h.Cancel(ctx)
	}()
	select {
	case <-rpcStarted:
	case <-ctx.Done():
		t.Fatal("cancel RPC did not start")
	}
	res, err := h.Wait(ctx)
	if cancelErr := <-cancelDone; cancelErr != nil {
		t.Fatal(cancelErr)
	}
	if err != nil || res.State != harness.StateCancelled || polls.Load() != 4 || cancels.Load() != 2 || res.NativeSession != AgentID(req.AttemptID) {
		t.Fatalf("state=%s err=%v GETs=%d cancelPOSTs=%d identity=%s", res.State, err, polls.Load(), cancels.Load(), res.NativeSession)
	}
}

func TestPostCancelOutageRetainsBackoff(t *testing.T) {
	req := request()
	s := newScript(t, req)
	var h harness.Handle
	var times []time.Time
	s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
		if method == "GET" && strings.Contains(path, "/runs/") {
			times = append(times, time.Now())
			// Repeated idempotent cancel calls must not restart short retries.
			if err := h.Cancel(ctx); err != nil {
				t.Fatal(err)
			}
			return Response{503, []byte(`{}`)}, nil
		}
		return s.defaultResponse(method, path)
	}
	cfg := config(req)
	cfg.PollInterval = 100 * time.Millisecond
	a, err := NewFixtureAdapter(cfg, s.exchange)
	if err != nil {
		t.Fatal(err)
	}
	h, err = a.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 450*time.Millisecond)
	defer cancel()
	res, err := h.Wait(ctx)
	if !errors.Is(err, context.DeadlineExceeded) || res.State.Terminal() || len(times) < 5 {
		t.Fatalf("post-cancel outage: state=%s err=%v polls=%d", res.State, err, len(times))
	}
	for i := 2; i < len(times); i++ {
		want := cfg.PollInterval
		if i == 2 {
			want = 50 * time.Millisecond
		}
		if got := times[i].Sub(times[i-1]); got < want {
			t.Errorf("retry %d outpaced backoff: delay=%s minimum=%s", i, got, want)
		}
	}
	cancels := 0
	for _, c := range s.snapshot() {
		if strings.HasSuffix(c.path, "/cancel") {
			cancels++
		}
	}
	if cancels != 1 {
		t.Fatalf("idempotent cancel POSTs=%d", cancels)
	}
}

// A successful RUNNING read uses normal polling. Failed reads must recover
// within cancel grace instead of spending another full interval per failure.
func TestProbeTransientReadsAfterCancelStillConfirmExit(t *testing.T) {
	for _, failure := range []struct {
		name string
		resp Response
		err  error
	}{
		{"503", Response{503, []byte(`{}`)}, nil},
		{"429", Response{429, fixture(t, "error.rate-limited.429.json")}, nil},
		{"transport", Response{}, errors.New("temporary fixture transport failure")},
	} {
		for _, failures := range []int32{1, 2} {
			name := "one failure, grace 1.5x poll"
			grace := 300 * time.Millisecond
			if failures == 2 {
				name, grace = "two failures, grace 2x poll", 400*time.Millisecond
			}
			t.Run(failure.name+"/"+name, func(t *testing.T) {
				req := request()
				req.Limits.CancelGrace = grace
				s := newScript(t, req)
				running := []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", "RUNNING"))
				cancelledRun := []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", "CANCELLED"))
				cancelAccepted := make(chan struct{})
				var polls atomic.Int32
				var cancels atomic.Int32
				s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
					if strings.HasSuffix(path, "/cancel") {
						if cancels.Add(1) == 1 {
							close(cancelAccepted)
						}
					}
					if method == "GET" && strings.Contains(path, "/runs/") {
						select {
						case <-cancelAccepted:
						case <-ctx.Done():
							return Response{}, ctx.Err()
						}
						poll := polls.Add(1)
						if poll == 1 {
							return Response{200, running}, nil
						}
						if poll <= failures+1 {
							return failure.resp, failure.err
						}
						return Response{200, cancelledRun}, nil
					}
					return s.defaultResponse(method, path)
				}
				cfg := config(req)
				cfg.PollInterval = 200 * time.Millisecond
				a, err := NewFixtureAdapter(cfg, s.exchange)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				rec := &harness.MemoryRecorder{Fail: func(r harness.Receipt) error {
					if r.State == harness.StateStarted {
						cancel()
					}
					return nil
				}}
				r, err := harness.Run(ctx, a, rec, nil, req)
				if err != nil || r.State != harness.StateCancelled || polls.Load() != failures+2 || cancels.Load() != 1 {
					t.Fatalf("state=%s err=%v polls=%d cancelPOSTs=%d", r.State, err, polls.Load(), cancels.Load())
				}
				states := rec.States(req.AttemptID)
				if len(states) != 4 || states[2] != harness.StateCancelRequested || states[3] != harness.StateCancelled {
					t.Fatalf("terminal GET not recorded: %v", states)
				}
				runPath := "/v1/agents/" + AgentID(req.AttemptID) + "/runs/run-00000000-0000-0000-0000-0000000000b1"
				for _, c := range s.snapshot() {
					if strings.Contains(c.path, "/runs/") && !(c.method == "GET" && c.path == runPath || c.method == "POST" && c.path == runPath+"/cancel") {
						t.Fatalf("changed run identity or operation: %s %s", c.method, c.path)
					}
				}
			})
		}
	}
}

func TestTransientReadRecoversBeforeNextStatusPoll(t *testing.T) {
	req := request()
	s := newScript(t, req)
	var polls atomic.Int32
	s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
		if method == "GET" && strings.Contains(path, "/runs/") && polls.Add(1) == 1 {
			return Response{503, []byte(`{}`)}, nil
		}
		return s.defaultResponse(method, path)
	}
	cfg := config(req)
	cfg.PollInterval = time.Second
	a, err := NewFixtureAdapter(cfg, s.exchange)
	if err != nil {
		t.Fatal(err)
	}
	h, err := a.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	r, err := h.Wait(ctx)
	if err != nil || r.State != harness.StateSucceeded || polls.Load() != 2 {
		t.Fatalf("state=%s err=%v polls=%d", r.State, err, polls.Load())
	}
}

func TestTerminalGETWinsContextCancellation(t *testing.T) {
	for _, tc := range []struct {
		status string
		want   harness.State
	}{
		{"FINISHED", harness.StateSucceeded},
		{"CANCELLED", harness.StateCancelled},
		{"ERROR", harness.StateFailed},
		{"EXPIRED", harness.StateFailed},
	} {
		t.Run(tc.status, func(t *testing.T) {
			req := request()
			s := newScript(t, req)
			s.observedRun = []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", tc.status))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var polls atomic.Int32
			s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
				if method == "GET" && strings.Contains(path, "/runs/") {
					polls.Add(1)
					cancel() // The GET completed as the caller cancelled.
				}
				return s.defaultResponse(method, path)
			}
			h, err := adapter(t, req, s).Start(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			r, err := h.Wait(ctx)
			if err != nil || r.State != tc.want {
				t.Fatalf("terminal GET dropped: state=%s err=%v", r.State, err)
			}
			cached, err := h.Wait(context.Background())
			if err != nil || cached.State != tc.want || polls.Load() != 1 {
				t.Fatalf("terminal GET not cached: state=%s err=%v polls=%d", cached.State, err, polls.Load())
			}
		})
	}
}

func TestUnconfirmedGETHonoursContextCancellation(t *testing.T) {
	req := request()
	terminal := newScript(t, req).observedRun
	for _, tc := range []struct {
		name string
		body []byte
		err  error
	}{
		{"running", []byte(strings.ReplaceAll(string(terminal), "FINISHED", "RUNNING")), nil},
		{"foreign agent", []byte(strings.ReplaceAll(string(terminal), AgentID(req.AttemptID), AgentID("other-attempt"))), nil},
		{"foreign run", []byte(strings.ReplaceAll(string(terminal), "0000000000b1", "0000000000b2")), nil},
		{"unsupported status", []byte(strings.ReplaceAll(string(terminal), "FINISHED", "DONE")), nil},
		{"malformed", []byte(`{`), nil},
		{"oversized", append(append([]byte(nil), terminal...), make([]byte, MaxResponseBytes)...), nil},
		{"transport error", terminal, errors.New("temporary fixture transport failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newScript(t, req)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var polls atomic.Int32
			s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
				if method == "GET" && strings.Contains(path, "/runs/") {
					polls.Add(1)
					cancel()
					return Response{200, tc.body}, tc.err
				}
				return s.defaultResponse(method, path)
			}
			h, err := adapter(t, req, s).Start(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			r, err := h.Wait(ctx)
			if !errors.Is(err, context.Canceled) || r.State.Terminal() || polls.Load() != 1 || h.(*Handle).terminal != nil {
				t.Fatalf("unconfirmed GET accepted or retried: state=%s err=%v polls=%d", r.State, err, polls.Load())
			}
		})
	}
}

func TestRepeatedTransientPollFailuresRecover(t *testing.T) {
	for _, tc := range []struct {
		name string
		resp Response
		err  error
	}{
		{"transport", Response{}, errors.New("temporary fixture transport failure")},
		{"RPC timeout", Response{}, context.DeadlineExceeded},
		{"500", Response{500, []byte(`{}`)}, nil},
		{"502", Response{502, []byte(`{}`)}, nil},
		{"503", Response{503, []byte(`{}`)}, nil},
		{"504", Response{504, []byte(`{}`)}, nil},
		{"429", Response{429, fixture(t, "error.rate-limited.429.json")}, nil},
	} {
		for _, terminal := range []struct {
			status string
			want   harness.State
		}{
			{"FINISHED", harness.StateSucceeded},
			{"ERROR", harness.StateFailed},
			{"CANCELLED", harness.StateCancelled},
		} {
			t.Run(tc.name+"/"+terminal.status, func(t *testing.T) {
				req := request()
				s := newScript(t, req)
				creating := []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", "CREATING"))
				s.observedRun = []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", terminal.status))
				var polls atomic.Int32
				s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
					if method == "GET" && strings.Contains(path, "/runs/") {
						switch polls.Add(1) {
						case 1, 3, 4: // Includes a failure before the first valid status.
							return tc.resp, tc.err
						case 2:
							return Response{200, creating}, nil
						}
					}
					return s.defaultResponse(method, path)
				}
				rec := &harness.MemoryRecorder{}
				r, err := harness.Run(context.Background(), adapter(t, req, s), rec, nil, req)
				if err != nil || r.State != terminal.want || polls.Load() != 5 {
					t.Fatalf("recovery: state=%s err=%v polls=%d", r.State, err, polls.Load())
				}
				if got := rec.States(req.AttemptID); len(got) != 3 || got[1] != harness.StateStarted || got[2] != terminal.want {
					t.Fatalf("unexpected stop receipt: %v", got)
				}
				runPath := "/v1/agents/" + AgentID(req.AttemptID) + "/runs/run-00000000-0000-0000-0000-0000000000b1"
				for _, c := range s.snapshot() {
					if strings.Contains(c.path, "/runs/") && (c.method != "GET" || c.path != runPath) {
						t.Fatalf("recovery changed identity or dispatched stop: %s %s", c.method, c.path)
					}
				}
			})
		}
	}
}

func TestTransientPollFailuresStillAllowStopAndReconciliation(t *testing.T) {
	for _, trigger := range []string{"caller", "timeout"} {
		for _, confirmExit := range []bool{false, true} {
			name := "unconfirmed"
			if confirmExit {
				name = "confirmed"
			}
			t.Run(trigger+"/"+name, func(t *testing.T) {
				req := request()
				req.Limits.Timeout = 50 * time.Millisecond
				req.Limits.CancelGrace = 40 * time.Millisecond
				s := newScript(t, req)
				cancelledRun := []byte(strings.ReplaceAll(string(s.observedRun), "FINISHED", "CANCELLED"))
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var polls atomic.Int32
				var cancelSeen atomic.Bool
				s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
					if strings.HasSuffix(path, "/cancel") {
						cancelSeen.Store(true)
					}
					if method == "GET" && strings.Contains(path, "/runs/") {
						if polls.Add(1) == 2 && trigger == "caller" {
							cancel()
						}
						if cancelSeen.Load() && confirmExit {
							return Response{200, cancelledRun}, nil
						}
						return Response{503, []byte(`{}`)}, nil
					}
					return s.defaultResponse(method, path)
				}
				started := time.Now()
				r, err := harness.Run(ctx, adapter(t, req, s), &harness.MemoryRecorder{}, nil, req)
				want := harness.StateUnknown
				if confirmExit {
					want = harness.StateCancelled
				}
				if err != nil || r.State != want || !cancelSeen.Load() || polls.Load() < 2 {
					t.Fatalf("stop: state=%s err=%v cancel=%v polls=%d", r.State, err, cancelSeen.Load(), polls.Load())
				}
				if !confirmExit && time.Since(started) < req.Limits.CancelGrace {
					t.Fatal("POST acceptance confirmed exit without a terminal GET")
				}
				if trigger == "timeout" && !strings.Contains(r.Reason, "timeout after") {
					t.Fatalf("poll failure caused premature stop: %s", r.Reason)
				}
				if trigger == "caller" && !strings.Contains(r.Reason, "cancelled by caller") {
					t.Fatalf("poll failure caused premature stop: %s", r.Reason)
				}
				cancels := 0
				for _, c := range s.snapshot() {
					if strings.HasSuffix(c.path, "/cancel") {
						cancels++
					}
				}
				if cancels != 1 {
					t.Fatalf("stop POSTs=%d", cancels)
				}
			})
		}
	}
}

func TestTransientPollingWaitHonoursContext(t *testing.T) {
	for _, inFlight := range []bool{false, true} {
		t.Run(map[bool]string{false: "retry delay", true: "in-flight GET"}[inFlight], func(t *testing.T) {
			req := request()
			s := newScript(t, req)
			var polls atomic.Int32
			s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
				if method == "GET" && strings.Contains(path, "/runs/") {
					polls.Add(1)
					if inFlight {
						<-ctx.Done()
						return Response{}, ctx.Err()
					}
					return Response{503, []byte(`{}`)}, nil
				}
				return s.defaultResponse(method, path)
			}
			cfg := config(req)
			cfg.PollInterval = time.Hour
			a, err := NewFixtureAdapter(cfg, s.exchange)
			if err != nil {
				t.Fatal(err)
			}
			h, err := a.Start(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
			defer cancel()
			if _, err := h.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Wait did not stop on context: %v", err)
			}
			if polls.Load() != 1 {
				t.Fatalf("retry was not paced: polls=%d", polls.Load())
			}
		})
	}
}

func TestPollFailuresDoNotRetryInvalidOutput(t *testing.T) {
	for _, tc := range []struct {
		name string
		resp Response
		err  error
	}{
		{"malformed run", Response{200, []byte(`{`)}, nil},
		{"unauthorized", Response{401, []byte(`{}`)}, nil},
		{"missing run", Response{404, []byte(`{}`)}, nil},
		{"unknown 429", Response{429, []byte(`{"error":{"code":"unsupported"}}`)}, nil},
		{"malformed 429", Response{429, []byte(`{`)}, nil},
		{"oversized 503", Response{503, make([]byte, MaxResponseBytes+1)}, nil},
		{"oversized transport failure", Response{503, make([]byte, MaxResponseBytes+1)}, errors.New("fixture transport failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := request()
			s := newScript(t, req)
			var polls atomic.Int32
			s.fn = func(ctx context.Context, method, path string, body []byte) (Response, error) {
				if method == "GET" && strings.Contains(path, "/runs/") {
					polls.Add(1)
					return tc.resp, tc.err
				}
				return s.defaultResponse(method, path)
			}
			h, err := adapter(t, req, s).Start(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			res, err := h.Wait(ctx)
			if err == nil || errors.Is(err, context.DeadlineExceeded) || polls.Load() != 1 || res.State.Terminal() {
				t.Fatalf("invalid output treated as transient or terminal: state=%s err=%v polls=%d", res.State, err, polls.Load())
			}
		})
	}
}
