package projectstate

import (
	"errors"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/approvals"
)

// recoveryChange prepares two approved actions against the same target. The
// second action represents Operator's later decision after the first apply fails.
func recoveryChange(t *testing.T, g *Guard, operation string) (approvals.Request, func() error, func()) {
	t.Helper()
	if operation == "owners" {
		r, err := g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob"})
		if err != nil {
			t.Fatal(err)
		}
		approve(t, g, r)
		return r, func() error {
			_, err := g.ApplyOwnerChange(ctx, r.ID, "alice", "project", "state", []string{"bob"})
			return err
		}, func() { setOwners(t, g, "state", "alice") }
	}
	d := propose(t, g, "alice", "recover only while current")
	r := requestDecision(t, g, "alice", d)
	approve(t, g, r)
	return r, func() error {
			_, err := g.ApplyDecided(ctx, r.ID, "alice", "project", d.ID)
			return err
		}, func() {
			later := requestDecision(t, g, "alice", d)
			approve(t, g, later)
			if _, err := g.ApplyDecided(ctx, later.ID, "alice", "project", d.ID); err != nil {
				t.Fatal(err)
			}
		}
}

func interruptAfterConsume(t *testing.T, g *Guard, r approvals.Request, apply func() error) {
	t.Helper()
	before := snapshotRights(t, g.store)
	g.store.testApplyPhase = func(phase string) error {
		if phase == "after_consume" {
			return errors.New("injected state commit failure")
		}
		return nil
	}
	if err := apply(); err == nil {
		t.Fatal("injected failure was ignored")
	}
	g.store.testApplyPhase = nil
	rightsUnchanged(t, g, before)
	used, err := g.appr.Get(ctx, r.ID)
	if err != nil || used.State != approvals.Consumed {
		t.Fatalf("approval consumption: %s, %v", used.State, err)
	}
}

func TestSingleLineTextErrors(t *testing.T) {
	g, _ := guardStore(t)
	before := snapshotRights(t, g.store)
	for _, separator := range []string{"\n", "\r", "\r\n", "\u2028", "\u2029", "\u0085"} {
		if _, _, err := g.AppendOpenItem(ctx, "alice", "project", "first"+separator+"second"); !errors.Is(err, ErrBadBody) || err.Error() != "projectstate: text must be a single line" {
			t.Fatalf("open item separator %q: %v", separator, err)
		}
		if _, err := g.ProposeDecision(ctx, "alice", "project", "first"+separator+separator+"second"); !errors.Is(err, ErrBadBody) || err.Error() != "projectstate: text must be a single line" {
			t.Fatalf("decision separator %q: %v", separator, err)
		}
	}
	rightsUnchanged(t, g, before)
	// A wrapped decision paragraph remains accepted under the existing rules.
	if _, err := g.ProposeDecision(ctx, "alice", "project", "first\nsecond"); err != nil {
		t.Fatalf("wrapped decision paragraph: %v", err)
	}
}
