package harness

import (
	"context"
	"testing"
)

func TestContainmentFailureIsFinalAndBlocksSuccess(t *testing.T) {
	for _, state := range []State{StateUnknown, StateSucceeded, StateFailed, StateCancelled} {
		t.Run(string(state), func(t *testing.T) {
			req := goodRequest("containment")
			f := &Fake{NameValue: "fake", Caps: fullCaps(), Script: FakeScript{Result: Result{State: state, Containment: "escape suspected"}}}
			defer f.Finish()
			rec := &MemoryRecorder{}
			receipt, err := Run(context.Background(), f, rec, nil, req)
			if err != nil || receipt.State != StateUnknown || receipt.Containment != "escape suspected" || f.Cancelled() {
				t.Fatalf("receipt=%+v err=%v cancelled=%t", receipt, err, f.Cancelled())
			}
			states := rec.States(req.AttemptID)
			if len(states) != 3 || states[2] != StateUnknown {
				t.Fatalf("states=%v", states)
			}
		})
	}
}

func TestContainmentReceiptAcceptsOnlyKnownValues(t *testing.T) {
	for _, containment := range []string{"contained", "untrusted runtime text"} {
		req := goodRequest("contained")
		rec := &MemoryRecorder{}
		receipt, err := finishResult(context.Background(), rec, Receipt{}, req, Result{State: StateSucceeded, Containment: containment}, nil, "")
		if err != nil || receipt.State != StateSucceeded {
			t.Fatalf("receipt=%+v err=%v", receipt, err)
		}
		if containment == "contained" && receipt.Containment != "contained" {
			t.Fatal("lost containment proof")
		}
		if containment != "contained" && receipt.Containment != "" {
			t.Fatal("stored untrusted containment text")
		}
	}
	if _, confirmed := observedState(Result{State: StateUnknown, Containment: "untrusted runtime text"}, nil); confirmed {
		t.Fatal("untrusted unknown became final")
	}
}
