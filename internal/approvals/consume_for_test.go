package approvals

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestConsumeForExactRetry(t *testing.T) {
	s, clock, path := open(t)
	r := approved(t, s)
	ref := "project/decision/" + r.ID
	first, err := s.ConsumeFor(ctx, r.ID, binding(), ref)
	if err != nil || first.State != Consumed || first.ConsumerRef != ref {
		t.Fatalf("first consumption: %+v, %v", first, err)
	}
	// A replay proves the original operation, even when its approval expired
	// since consumption. It must not refresh its audit timestamps.
	clock.advance(2 * time.Hour)
	reopened, err := Open(path, Options{Now: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, err := reopened.ConsumeFor(ctx, r.ID, binding(), ref)
	if err != nil || got != first {
		t.Fatalf("same operation replay: %+v, %v; want %+v", got, err, first)
	}
	stored, err := reopened.Get(ctx, r.ID)
	if err != nil || stored.ConsumerRef != ref {
		t.Fatalf("durable consumer reference: %+v, %v", stored, err)
	}
	if _, err := reopened.ConsumeFor(ctx, r.ID, binding(), ref+"/different"); !errors.Is(err, ErrAlreadyConsumed) {
		t.Fatalf("different operation: %v", err)
	}
	wrong := binding()
	wrong.PayloadHash = HashPayload([]byte("different action payload"))
	if _, err := reopened.ConsumeFor(ctx, r.ID, wrong, ref); !errors.Is(err, ErrMismatch) {
		t.Fatalf("different binding: %v", err)
	}
	if _, err := reopened.Consume(ctx, r.ID, binding()); !errors.Is(err, ErrAlreadyConsumed) {
		t.Fatalf("legacy Consume replay semantics: %v", err)
	}
}

func TestConsumeForRefusals(t *testing.T) {
	for _, state := range []State{Requested, Denied, Expired} {
		t.Run(string(state), func(t *testing.T) {
			s, clock, _ := open(t)
			r, err := s.Create(ctx, binding(), "pending operation", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			want := ErrNotApproved
			if state == Denied {
				if _, err := s.Decide(ctx, r.ID, false, "operator", ViaLocalUI); err != nil {
					t.Fatal(err)
				}
			} else if state == Expired {
				if _, err := s.Decide(ctx, r.ID, true, "operator", ViaLocalUI); err != nil {
					t.Fatal(err)
				}
				clock.advance(time.Minute)
				want = ErrExpired
			}
			if _, err := s.ConsumeFor(ctx, r.ID, binding(), "operation"); !errors.Is(err, want) {
				t.Fatalf("consume %s: %v, want %v", state, err, want)
			}
			got, err := s.Get(ctx, r.ID)
			if err != nil || got.State != state || !got.ConsumedAt.IsZero() || got.ConsumerRef != "" {
				t.Fatalf("refused consumption changed approval: %+v, %v", got, err)
			}
			var consumers int
			if err := s.db.QueryRow(`SELECT COUNT(*) FROM approval_consumers`).Scan(&consumers); err != nil || consumers != 0 {
				t.Fatalf("refused consumption recorded a consumer: %d, %v", consumers, err)
			}
		})
	}
	s, _, _ := open(t)
	r := approved(t, s)
	for _, ref := range []string{"", strings.Repeat("x", 1025)} {
		if _, err := s.ConsumeFor(ctx, r.ID, binding(), ref); err == nil {
			t.Fatal("invalid consumer reference accepted")
		}
	}
	wrong := binding()
	wrong.Target = "another-target"
	if _, err := s.ConsumeFor(ctx, r.ID, wrong, "operation"); !errors.Is(err, ErrMismatch) {
		t.Fatalf("approved binding mismatch: %v", err)
	}
	got, err := s.Get(ctx, r.ID)
	if err != nil || got.State != Approved {
		t.Fatalf("invalid reference or binding burned approval: %+v, %v", got, err)
	}
}

func TestConsumeForMigrationAndConcurrentReopen(t *testing.T) {
	s, clock, path := open(t)
	pending := approved(t, s)
	legacy := approved(t, s)
	before, err := s.Consume(ctx, legacy.ID, binding())
	if err != nil {
		t.Fatal(err)
	}
	// Recreate the exact pre-ConsumeFor database layout without altering any
	// approval rows. Concurrent Open calls must each tolerate this migration.
	if _, err := s.db.Exec(`DROP TABLE approval_consumers`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	const count = 4
	stores := make([]*Store, count)
	errs := make([]error, count)
	var wg sync.WaitGroup
	for i := range stores {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			stores[i], errs[i] = Open(path, Options{Now: clock.now})
		}(i)
	}
	wg.Wait()
	for i, store := range stores {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		defer store.Close()
		got, err := store.Get(ctx, legacy.ID)
		if err != nil || got != before {
			t.Fatalf("migration changed old consumption: %+v, %v", got, err)
		}
		if _, err := store.ConsumeFor(ctx, legacy.ID, binding(), "new-reference"); !errors.Is(err, ErrAlreadyConsumed) {
			t.Fatalf("legacy Consume cannot gain a replay identity: %v", err)
		}
	}
	// Every matching retry succeeds, but all handles observe one consumption.
	results := make([]Request, count)
	for i, store := range stores {
		wg.Add(1)
		go func(i int, store *Store) {
			defer wg.Done()
			results[i], errs[i] = store.ConsumeFor(ctx, pending.ID, binding(), "same-operation")
		}(i, store)
	}
	wg.Wait()
	for i := range stores {
		if errs[i] != nil || results[i] != results[0] || results[i].ConsumerRef != "same-operation" {
			t.Fatalf("concurrent replay %d: %+v, %v", i, results[i], errs[i])
		}
	}
	var consumers int
	if err := stores[0].db.QueryRow(`SELECT COUNT(*) FROM approval_consumers`).Scan(&consumers); err != nil || consumers != 1 {
		t.Fatalf("consumer migration or retry duplicated rows: %d, %v", consumers, err)
	}
}

func TestConsumeForNativeDecisionReplay(t *testing.T) {
	s, _, _ := open(t)
	r, err := s.CreateNative(ctx, binding(), "native operation", time.Hour, []string{"approve", "approve_session", "deny"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DecideNative(ctx, r.ID, "approve_session", "operator", ViaLocalUI); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		got, err := s.ConsumeFor(ctx, r.ID, binding(), "native-operation")
		if err != nil || got.NativeDecision != "approve_session" {
			t.Fatalf("native consume/replay %d: %+v, %v", i, got, err)
		}
	}
}

func TestConsumeForConcurrentDifferentRefs(t *testing.T) {
	s, _, path := open(t)
	r := approved(t, s)
	other, err := Open(path, Options{Now: s.now})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	start := make(chan struct{})
	results := make(chan error, 2)
	for i, store := range []*Store{s, other} {
		ref := []string{"first-operation", "second-operation"}[i]
		go func(store *Store, ref string) {
			<-start
			_, err := store.ConsumeFor(ctx, r.ID, binding(), ref)
			results <- err
		}(store, ref)
	}
	close(start)
	successes, refused := 0, 0
	for i := 0; i < 2; i++ {
		err := <-results
		if err == nil {
			successes++
		} else if errors.Is(err, ErrAlreadyConsumed) {
			refused++
		} else {
			t.Fatal(err)
		}
	}
	if successes != 1 || refused != 1 {
		t.Fatalf("competing references: successes=%d, refused=%d", successes, refused)
	}
}

func TestConsumeForConsumerWriteFailureRollsBack(t *testing.T) {
	s, _, _ := open(t)
	r := approved(t, s)
	// Force the consumer INSERT to fail after the approval UPDATE. The two
	// writes must commit together, never consume without its retry identity.
	if _, err := s.db.Exec(`CREATE TRIGGER reject_consumer BEFORE INSERT ON approval_consumers BEGIN SELECT RAISE(ABORT, 'injected consumer write failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConsumeFor(ctx, r.ID, binding(), "operation"); err == nil {
		t.Fatal("injected consumer write failure did not fail consumption")
	}
	got, err := s.Get(ctx, r.ID)
	if err != nil || got.State != Approved || got.ConsumerRef != "" || !got.ConsumedAt.IsZero() {
		t.Fatalf("consumer write failure burned approval: %+v, %v", got, err)
	}
	if _, err := s.db.Exec(`DROP TRIGGER reject_consumer`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConsumeFor(ctx, r.ID, binding(), "operation"); err != nil {
		t.Fatalf("retry after failed consumer INSERT: %v", err)
	}
}
