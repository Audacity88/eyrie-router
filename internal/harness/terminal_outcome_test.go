package harness

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A fixture can fail a poll and then report an observed terminal outcome.
type outcomeFixture struct {
	*Fake
	polls atomic.Int32
	wait  func(context.Context, Handle, int) (Result, error)
}

func (f *outcomeFixture) Start(ctx context.Context, req Request) (Handle, error) {
	h, err := f.Fake.Start(ctx, req)
	if err != nil {
		return nil, err
	}
	return &outcomeFixtureHandle{Handle: h, fixture: f}, nil
}

type outcomeFixtureHandle struct {
	Handle
	fixture *outcomeFixture
}

func (h *outcomeFixtureHandle) Wait(ctx context.Context) (Result, error) {
	return h.fixture.wait(ctx, h.Handle, int(h.fixture.polls.Add(1)))
}

func TestObservedTerminalOutcome(t *testing.T) {
	const runtimeText = "synthetic runtime detail withheld"
	cases := []struct {
		name            string
		state           State
		want            State
		finishBefore    bool
		initialPollFail bool
		transientPoll   bool
		unresolved      bool
		cancelErr       bool
		cancelSentinel  bool
	}{
		{name: "finish before cancel", state: StateSucceeded, want: StateSucceeded, finishBefore: true},
		{name: "legacy finish before cancel", want: StateSucceeded, finishBefore: true},
		{name: "failure after cancel", state: StateFailed, want: StateFailed},
		{name: "confirmed cancellation", state: StateCancelled, want: StateCancelled},
		{name: "legacy confirmed cancellation", want: StateCancelled, cancelSentinel: true},
		{name: "cancel error then finish", state: StateSucceeded, want: StateSucceeded, cancelErr: true},
		{name: "poll error then failure", state: StateFailed, want: StateFailed, transientPoll: true},
		{name: "poll error before cancel then finish", state: StateSucceeded, want: StateSucceeded, initialPollFail: true},
		{name: "unresolved grace", state: StateUnknown, want: StateUnknown, unresolved: true},
		{name: "cancel and poll errors exhaust grace", want: StateUnknown, unresolved: true, cancelErr: true},
		{name: "invalid state is withheld", state: State(runtimeText), want: StateUnknown, unresolved: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// Opposite Success values prove explicit State takes precedence.
			result := Result{State: tc.state, Success: tc.state != StateSucceeded,
				Summary: runtimeText, Err: runtimeText, Model: "gpt-5",
				Usage: &Usage{Kind: UsageQuota, InputTokens: 17}}
			fake := &Fake{NameValue: "fake", Caps: fullCaps(), Script: FakeScript{
				Hang: true, IgnoreCancel: true, Result: result,
			}}
			if tc.cancelErr {
				fake.Script.CancelErr = errors.New(runtimeText)
			}
			t.Cleanup(fake.Finish)
			f := &outcomeFixture{Fake: fake}
			f.wait = func(ctx context.Context, h Handle, poll int) (Result, error) {
				if tc.finishBefore {
					return h.Wait(ctx)
				}
				if tc.initialPollFail && poll == 1 {
					return result, errors.New(runtimeText)
				}
				select {
				case <-h.(*fakeHandle).cancelAsked:
				case <-ctx.Done():
					return Result{}, ctx.Err()
				}
				if tc.transientPoll && poll == 1 || tc.unresolved && tc.state == "" {
					return result, errors.New(runtimeText)
				}
				if tc.unresolved {
					return result, nil
				}
				fake.Finish()
				if tc.cancelSentinel {
					return result, errors.Join(ErrCancelled, errors.New(runtimeText))
				}
				return result, nil
			}
			rec := &MemoryRecorder{Fail: func(r Receipt) error {
				if r.State == StateStarted && !tc.initialPollFail {
					if tc.finishBefore {
						fake.Finish()
					}
					cancel() // force Run through cancel_requested before Wait
				}
				return nil
			}}
			req := goodRequest("observed")
			req.Limits.CancelGrace = 100 * time.Millisecond
			began := time.Now()
			r, err := runCtxWithin(t, 3*time.Second, ctx, f, rec, nil, req)
			if err != nil || r.State != tc.want {
				t.Fatalf("state = %v, err = %v; want %v", r.State, err, tc.want)
			}
			wantStates := []State{StateDispatching, StateStarted, StateCancelRequested, tc.want}
			if got := rec.States(req.AttemptID); !slices.Equal(got, wantStates) {
				t.Fatalf("receipts = %v; want %v", got, wantStates)
			}
			if strings.Contains(fmt.Sprintf("%+v", rec.Receipts()), runtimeText) {
				t.Fatal("runtime text leaked into a receipt")
			}
			if tc.unresolved {
				if elapsed := time.Since(began); elapsed < req.Limits.CancelGrace || elapsed > time.Second {
					t.Fatalf("unresolved outcome returned after %v; want bounded grace", elapsed)
				}
				if !strings.Contains(r.Reason, "exit not confirmed within") {
					t.Fatalf("reason = %q; want grace expiry", r.Reason)
				}
			}
			if r.ActualModel != result.Model || r.Usage == nil || *r.Usage != *result.Usage {
				t.Fatalf("observed result metadata lost: %+v", r)
			}
			if (tc.transientPoll || tc.initialPollFail || tc.unresolved) && f.polls.Load() < 2 {
				t.Fatal("unresolved poll was never reconciled")
			}
		})
	}
}

func TestObservedCancellationWithoutRequest(t *testing.T) {
	for _, waitErr := range []error{nil, ErrCancelled} {
		f := &Fake{NameValue: "fake", Caps: fullCaps(), Script: FakeScript{
			Result: Result{State: StateCancelled, Success: true}, WaitErr: waitErr,
		}}
		rec := &MemoryRecorder{}
		r, err := Run(context.Background(), f, rec, nil, goodRequest("cancelled"))
		if err != nil || r.State != StateCancelled {
			t.Fatalf("state = %v, err = %v; want observed cancellation", r.State, err)
		}
		if got := rec.States("cancelled"); !slices.Equal(got, []State{StateDispatching, StateStarted, StateCancelled}) {
			t.Fatalf("receipts = %v; cancellation request was not needed", got)
		}
	}
}

func TestObservedTerminalAfterQueuedPollError(t *testing.T) {
	for _, state := range []State{StateSucceeded, StateFailed, StateCancelled} {
		t.Run(string(state), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fake := &Fake{NameValue: "fake", Caps: fullCaps(), Script: FakeScript{
				Hang: true, IgnoreCancel: true,
			}}
			t.Cleanup(fake.Finish)
			const runtimeText = "synthetic queued poll detail withheld"
			observed := make(chan time.Time, 1)
			f := &outcomeFixture{Fake: fake}
			f.wait = func(ctx context.Context, h Handle, poll int) (Result, error) {
				select {
				case <-h.(*fakeHandle).cancelAsked:
				case <-ctx.Done():
					return Result{}, ctx.Err()
				}
				if poll < 3 {
					if poll == 2 {
						// The first error still fills the unresolved-poll slot.
						// Coalescing this poll must retain its observed usage.
						return Result{Model: "gpt-5", Usage: &Usage{Kind: UsageQuota,
							InputTokens: 17, Provider: "fixture", Model: "gpt-5"}}, errors.New(runtimeText)
					}
					return Result{}, errors.New(runtimeText)
				}
				fake.Finish()
				observed <- time.Now()
				return Result{State: state, Summary: runtimeText, Err: runtimeText}, nil
			}
			req := goodRequest("queued")
			req.Limits.CancelGrace = 200 * time.Millisecond
			req.Limits.ReceiptTimeout = time.Second
			rec := &MemoryRecorder{Fail: func(r Receipt) error {
				switch r.State {
				case StateStarted:
					cancel()
				case StateCancelRequested:
					began := time.Now()
					select {
					case at := <-observed:
						if at.Sub(began) >= req.Limits.CancelGrace {
							return errors.New("fixture observed the outcome too late")
						}
					case <-time.After(req.Limits.CancelGrace):
						return errors.New("fixture never observed a terminal outcome")
					}
					// Hold the write past grace, with the poll error still queued
					// and the next Wait already returning its terminal result.
					time.Sleep(req.Limits.CancelGrace + 25*time.Millisecond)
				}
				return nil
			}}
			r, err := runCtxWithin(t, 3*time.Second, ctx, f, rec, nil, req)
			if err != nil || r.State != state {
				t.Fatalf("state = %v, err = %v; want observed %v", r.State, err, state)
			}
			if r.ActualModel != "gpt-5" || r.Usage == nil || r.Usage.Kind != UsageQuota ||
				r.Usage.InputTokens != 17 || r.Usage.CostUSD != nil || r.Usage.Provider != "fixture" || r.Usage.Model != "gpt-5" {
				t.Fatalf("coalesced poll metadata lost: %+v", r)
			}
			if got := rec.States(req.AttemptID); !slices.Equal(got, []State{StateDispatching, StateStarted, StateCancelRequested, state}) {
				t.Fatalf("receipts = %v; terminal observation lost", got)
			}
			if strings.Contains(fmt.Sprintf("%+v", rec.Receipts()), runtimeText) {
				t.Fatal("runtime text leaked into a receipt")
			}
		})
	}
}
