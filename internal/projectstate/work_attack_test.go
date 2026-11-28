package projectstate

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type workAttackFixture struct {
	t        *testing.T
	g        *Guard
	clock    atomic.Int64
	requests atomic.Int64
}

func newWorkAttack(t *testing.T) *workAttackFixture {
	t.Helper()
	g, _ := workSchemaFixture(t)
	f := &workAttackFixture{t: t, g: g}
	f.clock.Store(g.store.now().UnixMilli())
	g.store.now = func() time.Time { return time.UnixMilli(f.clock.Load()) }
	return f
}
func (f *workAttackFixture) item() WorkItem {
	f.t.Helper()
	r, e := f.g.store.GetWork(ctx, "project", "schema-item")
	if e != nil {
		f.t.Fatal(e)
	}
	return r.Item
}
func (f *workAttackFixture) call(actor, action, gate string, r WorkRequest) (WorkItem, error) {
	if r.RequestID == "" {
		r.RequestID = fmt.Sprintf("attack-%d", f.requests.Add(1))
	}
	if r.Version == 0 {
		r.Version = f.item().Version
	}
	return f.g.Work(ctx, actor, "project", "schema-item", action, gate, r)
}
func (f *workAttackFixture) must(actor, action, gate string, r WorkRequest) WorkItem {
	f.t.Helper()
	w, e := f.call(actor, action, gate, r)
	if e != nil {
		f.t.Fatalf("%s: %v", action, e)
	}
	return w
}
func (f *workAttackFixture) claim() (WorkItem, string) {
	token := workSchemaToken(f.t)
	return f.must("alice", "claim", "", WorkRequest{LeaseToken: token}), token
}
func (f *workAttackFixture) submit() WorkItem {
	w, token := f.claim()
	return f.must("alice", "submit", "", WorkRequest{Epoch: w.Epoch, LeaseToken: token, Head: strings.Repeat("a", 40), Branch: "work/schema-item"})
}
func workWantError(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error=%v want %v", got, want)
	}
}
func workAssertReplay(t *testing.T, s *Store) {
	t.Helper()
	tx, e := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	if e := validateWorkContents(tx); e != nil {
		t.Fatal(e)
	}
}

// Open a real second Store, with its own mutex and SQLite pools, on the same WAL.
func workPeerGuard(t *testing.T, g *Guard) *Guard {
	t.Helper()
	s, err := Open(mustWorkPath(t, g.store), Options{Now: g.store.now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return NewGuard(s, g.appr)
}

func TestWorkA1_ExpiryBoundary(t *testing.T) {
	for _, delta := range []int64{-1, 0, 1} {
		t.Run(fmt.Sprint(delta), func(t *testing.T) {
			f := newWorkAttack(t)
			w, token := f.claim()
			f.clock.Store(w.LeaseExpiresAt + delta)
			_, e := f.call("alice", "renew", "", WorkRequest{Epoch: w.Epoch, LeaseToken: token})
			if delta < 0 {
				if e != nil {
					t.Fatal(e)
				}
			} else {
				workWantError(t, e, ErrLeaseLost)
			}
			workAssertReplay(t, f.g.store)
		})
	}
}
func TestWorkA2_OldHolderAfterTakeover(t *testing.T) {
	f := newWorkAttack(t)
	old, token := f.claim()
	register(t, f.g.store, "bob")
	execRaw(t, f.g.store.db, `INSERT INTO owners VALUES ('project','work','bob')`)
	f.clock.Store(old.LeaseExpiresAt)
	fresh := workSchemaToken(t)
	f.must("bob", "claim", "", WorkRequest{LeaseToken: fresh})
	before := f.item()
	for _, action := range []string{"renew", "submit"} {
		_, e := f.call("alice", action, "", WorkRequest{Epoch: old.Epoch, LeaseToken: token, Head: strings.Repeat("b", 40), Branch: "work/schema-item"})
		workWantError(t, e, ErrLeaseLost)
		if !reflect.DeepEqual(before, f.item()) {
			t.Fatal("old holder changed reclaimed item")
		}
	}
}
func TestWorkA3_TokenEpochFencing(t *testing.T) {
	f := newWorkAttack(t)
	old, token := f.claim()
	f.must("alice", "release", "", WorkRequest{Epoch: old.Epoch, LeaseToken: token})
	fresh, newToken := f.claim()
	for _, r := range []WorkRequest{{Epoch: fresh.Epoch, LeaseToken: token}, {Epoch: old.Epoch, LeaseToken: newToken}} {
		_, e := f.call("alice", "renew", "", r)
		workWantError(t, e, ErrLeaseLost)
	}
	f.must("alice", "release", "", WorkRequest{Epoch: fresh.Epoch, LeaseToken: newToken})
	_, e := f.call("alice", "claim", "", WorkRequest{LeaseToken: token})
	workWantError(t, e, ErrLeaseLost)
}
func TestWorkA4_SubmitExpiredWithoutTakeover(t *testing.T) {
	f := newWorkAttack(t)
	w, token := f.claim()
	f.clock.Store(w.LeaseExpiresAt)
	_, e := f.call("alice", "submit", "", WorkRequest{Epoch: w.Epoch, LeaseToken: token, Head: strings.Repeat("a", 40), Branch: "work/schema-item"})
	workWantError(t, e, ErrLeaseLost)
	if f.item().Submission != 0 {
		t.Fatal("expired submission recorded")
	}
	workAssertReplay(t, f.g.store)
}
func TestWorkA5_ClaimantCannotGate(t *testing.T) {
	f := newWorkAttack(t)
	w := f.submit()
	execRaw(t, f.g.store.db, `INSERT INTO owners VALUES ('project','gate:tests','alice')`)
	_, e := f.call("alice", "gate", "tests", WorkRequest{Submission: w.Submission, Head: w.Head, Result: "pass"})
	workWantError(t, e, ErrForbidden)
	if _, e := f.g.store.RegisterAgent(ctx, "alice"); e == nil {
		t.Fatal("second key for the same agent identity registered")
	}
	if len(mustWorkRecord(t, f.g.store).Gates) != 0 {
		t.Fatal("claimant gate persisted")
	}
}
func TestWorkA6_OldHeadRejected(t *testing.T) {
	f := newWorkAttack(t)
	old := f.submit()
	f.must("reviewer", "gate", "tests", WorkRequest{Submission: old.Submission, Head: old.Head, Result: "fail"})
	w, token := f.claim()
	fresh := f.must("alice", "submit", "", WorkRequest{Epoch: w.Epoch, LeaseToken: token, Head: strings.Repeat("b", 40), Branch: "work/schema-item"})
	_, e := f.call("reviewer", "gate", "tests", WorkRequest{Submission: old.Submission, Head: old.Head, Result: "pass"})
	workWantError(t, e, ErrStaleHead)
	if f.item().Status != "in_review" || fresh.Submission != old.Submission+1 {
		t.Fatal("stale gate approved new submission")
	}
}
func mustWorkRecord(t *testing.T, s *Store) WorkRecord {
	t.Helper()
	r, e := s.GetWork(ctx, "project", "schema-item")
	if e != nil {
		t.Fatal(e)
	}
	return r
}

func TestWorkA9_PerAgentQuotas(t *testing.T) {
	for _, kind := range []string{"hour", "active", "leases"} {
		t.Run(kind, func(t *testing.T) {
			f := newWorkAttack(t)
			f.submit()
			register(t, f.g.store, "bob")
			execRaw(t, f.g.store.db, `INSERT INTO owners VALUES ('project','work','bob'),('project','merge','reviewer')`)
			create := func(actor, id string) (WorkItem, error) {
				return f.g.Work(ctx, actor, "project", "", "create", "", WorkRequest{RequestID: id, ID: id, Kind: "code", Title: "Quota item", TargetBranch: "main"})
			}
			limit := 30
			if kind == "active" {
				limit = 200
			}
			if kind == "leases" {
				limit = 7
			}
			for i := 1; i < limit; i++ {
				if kind == "active" {
					f.clock.Add(int64(time.Hour/time.Millisecond) + 1)
				}
				if _, e := create("alice", fmt.Sprintf("quota-%d", i)); e != nil {
					t.Fatal(e)
				}
			}
			if kind == "leases" {
				for i := 1; i <= 5; i++ {
					_, e := f.g.Work(ctx, "alice", "project", fmt.Sprintf("quota-%d", i), "claim", "", WorkRequest{RequestID: fmt.Sprintf("lease-%d", i), LeaseToken: workSchemaToken(t)})
					if e != nil {
						t.Fatal(e)
					}
				}
				_, e := f.g.Work(ctx, "alice", "project", "quota-6", "claim", "", WorkRequest{RequestID: "sixth-lease", LeaseToken: workSchemaToken(t)})
				workWantError(t, e, ErrQuota)
			} else {
				_, e := create("alice", "over-quota")
				workWantError(t, e, ErrQuota)
			}
			if _, e := create("bob", "other-agent"); e != nil {
				t.Fatalf("one agent's quota blocked another: %v", e)
			}
			_, e := f.g.Work(ctx, "bob", "project", "other-agent", "claim", "", WorkRequest{RequestID: "bob-claim", LeaseToken: workSchemaToken(t)})
			if e != nil {
				t.Fatal(e)
			}
			for _, gate := range []string{"tests", "dow", "astra", "merge_yes"} {
				w := f.item()
				f.must("reviewer", "gate", gate, WorkRequest{Submission: w.Submission, Head: w.Head, TargetBranch: w.TargetBranch, Result: "pass"})
			}
			w := f.item()
			reserved := f.must("reviewer", "merge/begin", "", WorkRequest{Submission: w.Submission, Head: w.Head, TargetBranch: w.TargetBranch, TargetTip: strings.Repeat("c", 40)})
			if reserved.Status != "merging" {
				t.Fatal("creator or lease quota blocked merge reservation")
			}
			workAssertReplay(t, f.g.store)
		})
	}
}
func TestWorkA10_RequestFingerprint(t *testing.T) {
	f := newWorkAttack(t)
	r := WorkRequest{RequestID: "same-request", LeaseToken: workSchemaToken(t)}
	f.must("alice", "claim", "", r)
	r.LeaseToken = workSchemaToken(t)
	_, e := f.call("alice", "claim", "", r)
	workWantError(t, e, ErrRequestIDReused)
}
func TestWorkA12_AgentImpersonation(t *testing.T) {
	f := newWorkAttack(t)
	for _, id := range []string{"Operator", "chief", "reviewer\n", "reviewer\u202e", "reviewer\x00", "Reviewer"} {
		if _, e := f.g.store.RegisterAgent(ctx, id); e == nil {
			t.Fatalf("lookalike/control identity %q accepted", id)
		}
	}
}
func TestWorkA14_LeaseBounds(t *testing.T) {
	f := newWorkAttack(t)
	w, token := f.claim()
	for _, seconds := range []int64{-1, math.MaxInt64, 7201} {
		w = f.must("alice", "renew", "", WorkRequest{Epoch: w.Epoch, LeaseToken: token, LeaseS: seconds})
		if w.LeaseExpiresAt <= f.clock.Load() || w.LeaseExpiresAt-f.clock.Load() > int64(2*time.Hour/time.Millisecond) {
			t.Fatal("lease overflow or cap exceeded")
		}
	}
	for i := 1; i <= 11; i++ {
		f.clock.Store(w.ClaimedAt + int64(time.Duration(i)*time.Hour/time.Millisecond))
		w = f.must("alice", "renew", "", WorkRequest{Epoch: w.Epoch, LeaseToken: token, LeaseS: 7200})
	}
	f.clock.Store(w.ClaimedAt + int64(12*time.Hour/time.Millisecond) - 1)
	w = f.must("alice", "renew", "", WorkRequest{Epoch: w.Epoch, LeaseToken: token, LeaseS: math.MaxInt64})
	if w.LeaseExpiresAt != w.ClaimedAt+int64(12*time.Hour/time.Millisecond) {
		t.Fatal("total hold exceeded 12h")
	}
	f.clock.Add(1)
	_, e := f.call("alice", "renew", "", WorkRequest{Epoch: w.Epoch, LeaseToken: token})
	workWantError(t, e, ErrLeaseLost)
}
func TestWorkA15_NextEligibility(t *testing.T) {
	f := newWorkAttack(t)
	f.must("alice", "edit", "", WorkRequest{SkillTags: []string{"lane-a"}})
	for _, id := range []string{"dependent", "gated"} {
		r := WorkRequest{RequestID: "create-" + id, ID: id, Kind: "code", Title: id, TargetBranch: "main", SkillTags: []string{"lane-a"}}
		if id == "dependent" {
			r.DependsOn = []string{"schema-item"}
		} else {
			v := true
			r.Risky = &v
		}
		if _, e := f.g.Work(ctx, "alice", "project", "", "create", "", r); e != nil {
			t.Fatal(e)
		}
	}
	execRaw(t, f.g.store.db, `INSERT INTO owners VALUES ('project','gate:probe','alice')`)
	w, e := f.g.Work(ctx, "alice", "project", "", "claim", "", WorkRequest{RequestID: "next", SkillTags: []string{"lane-a"}, LeaseToken: workSchemaToken(t)})
	if e != nil || w.ID != "schema-item" {
		t.Fatalf("next selected ineligible item %s: %v", w.ID, e)
	}
}
func TestWorkA16_ReadFloodDoesNotHoldWriterLock(t *testing.T) {
	f := newWorkAttack(t)
	f.g.store.mu.Lock()
	read := make(chan error, 1)
	go func() { _, e := f.g.store.GetWork(ctx, "project", "schema-item"); read <- e }()
	select {
	case e := <-read:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(time.Second):
		f.g.store.mu.Unlock()
		t.Fatal("read waited for writer mutex")
	}
	f.g.store.mu.Unlock()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, e := f.g.store.GetWork(ctx, "project", "schema-item"); e != nil {
					t.Error(e)
					return
				}
			}
		}()
	}
	start := time.Now()
	f.claim()
	close(stop)
	wg.Wait()
	if time.Since(start) > 3*time.Second {
		t.Fatal("read flood starved claim")
	}
	workAssertReplay(t, f.g.store)
}

func TestWorkC1(t *testing.T) {
	f := newWorkAttack(t)
	guards := []*Guard{f.g, workPeerGuard(t, f.g)}
	var wins, loses atomic.Int64
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		token := workSchemaToken(t)
		go func(i int) {
			defer wg.Done()
			<-start
			w, e := guards[i%len(guards)].Work(ctx, "alice", "project", "schema-item", "claim", "", WorkRequest{RequestID: fmt.Sprintf("race-%d", i), LeaseToken: token})
			if e == nil {
				wins.Add(1)
				if w.Epoch != 1 {
					t.Errorf("winner epoch %d", w.Epoch)
				}
			} else if errors.Is(e, ErrAlreadyClaimed) {
				loses.Add(1)
			} else {
				t.Errorf("claim: %v", e)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 || loses.Load() != 49 {
		t.Fatalf("wins=%d loses=%d", wins.Load(), loses.Load())
	}
	for _, g := range guards {
		workAssertReplay(t, g.store)
	}
}
func TestWorkC4(t *testing.T) {
	f := newWorkAttack(t)
	r := WorkRequest{RequestID: "lost-response", LeaseToken: workSchemaToken(t)}
	w, e := f.g.Work(ctx, "alice", "project", "schema-item", "claim", "", r)
	if e != nil {
		t.Fatal(e)
	}
	again, e := f.g.Work(ctx, "alice", "project", "schema-item", "claim", "", r)
	if e != nil || !reflect.DeepEqual(w, again) {
		t.Fatalf("lost-response replay differs: %v", e)
	}
	f.must("alice", "renew", "", WorkRequest{Epoch: w.Epoch, LeaseToken: r.LeaseToken})
	record := mustWorkRecord(t, f.g.store)
	n := 0
	for _, event := range record.Events {
		if event.Action == "claim" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("claim committed %d times", n)
	}
}
func TestWorkC5(t *testing.T) {
	f := newWorkAttack(t)
	guards := []*Guard{f.g, workPeerGuard(t, f.g)}
	w, _ := f.claim()
	f.clock.Store(w.LeaseExpiresAt)
	var wins, loses atomic.Int64
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		token := workSchemaToken(t)
		go func(i int) {
			defer wg.Done()
			<-start
			_, e := guards[i].Work(ctx, "alice", "project", "schema-item", "claim", "", WorkRequest{RequestID: fmt.Sprintf("takeover-%d", i), LeaseToken: token})
			if e == nil {
				wins.Add(1)
			} else if errors.Is(e, ErrAlreadyClaimed) {
				loses.Add(1)
			} else {
				t.Error(e)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 || loses.Load() != 1 {
		t.Fatalf("takeover winners=%d losers=%d", wins.Load(), loses.Load())
	}
	record := mustWorkRecord(t, f.g.store)
	expires, claims := 0, 0
	for _, e := range record.Events {
		if e.Action == "expire" {
			expires++
			if e.Actor != "eyrie" || e.RequestID != "expire:schema-item:1" {
				t.Fatalf("bad system expiry %+v", e)
			}
		}
		if e.Action == "claim" {
			claims++
		}
	}
	if expires != 1 || claims != 2 || record.Item.Epoch != 2 {
		t.Fatalf("expire=%d claims=%d epoch=%d", expires, claims, record.Item.Epoch)
	}
	for _, g := range guards {
		workAssertReplay(t, g.store)
	}
}

func TestWorkC2(t *testing.T) {
	duration := 2 * time.Second
	if value := os.Getenv("WORK_STRESS_DURATION"); value != "" {
		var e error
		duration, e = time.ParseDuration(value)
		if e != nil || duration <= 0 {
			t.Fatalf("WORK_STRESS_DURATION: %v", e)
		}
	}
	f := newWorkAttack(t)
	for i := range 20 {
		actor := fmt.Sprintf("runner-%d", i)
		register(t, f.g.store, actor)
		if _, e := f.g.store.db.Exec(`INSERT INTO owners VALUES ('project','work',?)`, actor); e != nil {
			t.Fatal(e)
		}
	}
	for i := range 10 {
		_, e := f.g.Work(ctx, "alice", "project", "", "create", "", WorkRequest{RequestID: fmt.Sprintf("stress-create-%d", i), ID: fmt.Sprintf("stress-%d", i), Kind: "code", Title: "Stress item", TargetBranch: "main", MaxAttempts: 1000000})
		if e != nil {
			t.Fatal(e)
		}
	}
	guards := []*Guard{f.g, workPeerGuard(t, f.g)}
	raw := rawStore(t, mustWorkPath(t, f.g.store))
	defer raw.Close()
	held, e := raw.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	if _, e := held.Exec(`UPDATE work_items SET title=title WHERE id='stress-0'`); e != nil {
		t.Fatal(e)
	}
	defer held.Rollback()
	// Prove both independent connections encounter SQLite contention, rather
	// than only contending on one Store's Go mutex.
	for _, g := range guards {
		if _, e := g.store.db.Exec(`PRAGMA busy_timeout(1)`); e != nil {
			t.Fatal(e)
		}
		tx, e := g.store.db.BeginTx(ctx, nil)
		if e == nil {
			tx.Rollback()
			t.Fatal("external write lock did not force SQLITE_BUSY")
		}
		if !retryableWrite(e) {
			t.Fatalf("forced contention returned a non-retryable error: %v", e)
		}
	}
	unlocked := make(chan struct{})
	go func() { time.Sleep(150 * time.Millisecond); _ = held.Rollback(); close(unlocked) }()
	deadline := time.Now().Add(duration)
	var wg sync.WaitGroup
	var successes atomic.Int64
	var actions [5]atomic.Int64
	for i := range 20 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			g := guards[i/10]
			actor, id := fmt.Sprintf("runner-%d", i), fmt.Sprintf("stress-%d", i%10)
			token := workSchemaToken(t)
			cycle, leaseStep := 0, 0
			for n := 0; time.Now().Before(deadline); n++ {
				record, e := g.store.GetWork(ctx, "project", id)
				if e != nil {
					t.Error(e)
					return
				}
				w := record.Item
				action := "claim"
				if w.Status == "claimed" && w.Claimant == actor {
					action = "renew"
					if leaseStep > 0 {
						if cycle%2 == 0 {
							action = "release"
						} else {
							action = "submit"
						}
					}
				}
				if w.Status == "in_review" || w.Status == "approved" {
					action = "gate"
				}
				r := WorkRequest{RequestID: fmt.Sprintf("stress-%d-%d", i, n), Version: w.Version, Epoch: w.Epoch, LeaseToken: token, Head: strings.Repeat("a", 40), Branch: "work/" + id, Submission: w.Submission, Result: "pass"}
				by, gate := actor, ""
				if action == "claim" {
					token = workSchemaToken(t)
					r.LeaseToken = token
				}
				if action == "gate" {
					by = "reviewer"
					gate = "tests"
					if n%3 == 0 {
						r.Result = "fail"
					}
				}
				_, e = g.Work(ctx, by, "project", id, action, gate, r)
				if e == nil {
					successes.Add(1)
					if action == "claim" {
						cycle++
						leaseStep = 0
					}
					if action == "renew" {
						leaseStep++
					}
					for index, name := range []string{"claim", "renew", "release", "submit", "gate"} {
						if action == name {
							actions[index].Add(1)
						}
					}
				} else if !errors.Is(e, ErrAlreadyClaimed) && !errors.Is(e, ErrLeaseLost) && !errors.Is(e, ErrWorkStaleVersion) && !errors.Is(e, ErrBadTransition) && !errors.Is(e, ErrBusy) {
					t.Errorf("unexpected stress failure %s: %v", action, e)
					return
				}
				workAssertReplay(t, g.store)
			}
		}(i)
	}
	wg.Wait()
	<-unlocked
	if successes.Load() == 0 {
		t.Fatal("stress made no progress after forced SQLITE_BUSY")
	}
	for i, name := range []string{"claim", "renew", "release", "submit", "gate"} {
		if actions[i].Load() == 0 {
			t.Errorf("no successful %s during stress", name)
		}
	}
	for _, g := range guards {
		workAssertReplay(t, g.store)
	}
}
func mustWorkPath(t *testing.T, s *Store) string {
	t.Helper()
	var seq int
	var name, path string
	if e := s.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &path); e != nil {
		t.Fatal(e)
	}
	return path
}

func TestWorkBlockOwnerHolderRequiresLeaseFence(t *testing.T) {
	f := newWorkAttack(t)
	w, token := f.claim()
	before := mustWorkRecord(t, f.g.store)
	_, err := f.g.Work(ctx, "alice", "project", "schema-item", "block", "", WorkRequest{RequestID: "bad-owner-token", Epoch: w.Epoch, LeaseToken: workSchemaToken(t), Reason: "holder block"})
	workWantError(t, err, ErrLeaseLost)
	if !reflect.DeepEqual(before, mustWorkRecord(t, f.g.store)) {
		t.Fatal("invalid holder token bypassed owner's version guard")
	}
	_, err = f.g.Work(ctx, "alice", "project", "schema-item", "block", "", WorkRequest{RequestID: "owner-no-version", Reason: "owner block"})
	workWantError(t, err, ErrWorkStaleVersion)
	blocked, err := f.g.Work(ctx, "alice", "project", "schema-item", "block", "", WorkRequest{RequestID: "valid-owner-token", Epoch: w.Epoch, LeaseToken: token, Reason: "holder block"})
	if err != nil || blocked.Status != "blocked" {
		t.Fatalf("valid holder block refused: %+v %v", blocked, err)
	}
	workAssertReplay(t, f.g.store)
}
