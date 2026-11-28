package projectstate

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestWritePreflightUnderWriteLock(t *testing.T) {
	g, _ := guardStore(t)
	setOwners(t, g, "state", "alice")
	register(t, g.store, "revoked")
	if err := g.store.RevokeAgent(ctx, "revoked"); err != nil {
		t.Fatal(err)
	}
	other := rawStore(t, filepath.Join(g.store.maintenance.dir.Name(), "state.db"))
	execRaw(t, other, `BEGIN IMMEDIATE`)
	defer execRaw(t, other, `ROLLBACK`)
	// A queued writer's mutex must not delay the read-only eligibility check.
	g.store.mu.Lock()
	defer g.store.mu.Unlock()
	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	for _, tc := range []struct {
		agent, target, actor string
		want                 error
	}{
		{"alice", "state", "", nil},
		{"alice", "state/1", "", nil},
		{"bob", "state", "", ErrForbidden},
		{"bob", "state/1", "", ErrForbidden},
		{"alice", "owners", "", ErrForbidden},
		{"alice", "decisions", "", ErrForbidden},
		{"alice", "state", "bob", ErrForbidden},
		{"revoked", "state", "", ErrUnauthorized},
		{"missing", "state", "", ErrUnauthorized},
	} {
		if err := g.CheckWrite(readCtx, tc.agent, "project", tc.target, tc.actor); !errors.Is(err, tc.want) {
			t.Fatalf("preflight %q %q %q = %v, want %v", tc.agent, tc.target, tc.actor, err, tc.want)
		}
	}
}

func TestWritePreflightDoesNotGrantLaterWrite(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		t.Run(map[bool]string{false: "ownership changed", true: "agent revoked"}[revoke], func(t *testing.T) {
			g, _ := guardStore(t)
			setOwners(t, g, "state", "bob")
			if err := g.CheckWrite(ctx, "bob", "project", "state", ""); err != nil {
				t.Fatal(err)
			}
			want := ErrForbidden
			if revoke {
				if err := g.store.RevokeAgent(ctx, "bob"); err != nil {
					t.Fatal(err)
				}
				want = ErrUnauthorized
			} else {
				setOwners(t, g, "state", "alice")
			}
			before := snapshotRights(t, g.store)
			if _, _, err := g.PutSection(ctx, "bob", PutRequest{ProjectID: "project", Section: "state", Body: "stale grant", Summary: "update"}); !errors.Is(err, want) {
				t.Fatalf("put after preflight = %v, want %v", err, want)
			}
			if _, _, err := g.Revert(ctx, "bob", RevertRequest{ProjectID: "project", Section: "state", ToVersion: 1}); !errors.Is(err, want) {
				t.Fatalf("revert after preflight = %v, want %v", err, want)
			}
			rightsUnchanged(t, g, before)
		})
	}
}
