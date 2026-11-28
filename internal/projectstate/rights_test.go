package projectstate

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/approvals"
)

func guardStore(t *testing.T) (*Guard, *testClock) {
	t.Helper()
	s, c, _ := projectStore(t)
	a, err := approvals.Open(filepath.Join(t.TempDir(), "approvals", "approvals.db"), approvals.Options{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	register(t, s, "alice")
	register(t, s, "bob")
	return NewGuard(s, a), c
}

func approve(t *testing.T, g *Guard, r approvals.Request) {
	t.Helper()
	if _, err := g.appr.Decide(ctx, r.ID, true, "operator", approvals.ViaLocalUI); err != nil {
		t.Fatal(err)
	}
}

func setOwners(t *testing.T, g *Guard, target string, owners ...string) Change {
	t.Helper()
	r, err := g.RequestOwnerChange(ctx, "alice", "project", target, owners)
	if err != nil {
		t.Fatal(err)
	}
	approve(t, g, r)
	change, err := g.ApplyOwnerChange(ctx, r.ID, "alice", "project", target, owners)
	if err != nil {
		t.Fatal(err)
	}
	return change
}

func sectionNamed(t *testing.T, s *Store, name string) Section {
	t.Helper()
	for _, section := range mustGet(t, s, "project").Sections {
		if section.Name == name {
			return section
		}
	}
	return Section{Name: name}
}

type rightsSnapshot struct {
	Record Record
	Rows   []string
	Counts []int
}

func snapshotRights(t *testing.T, s *Store) rightsSnapshot {
	t.Helper()
	out := rightsSnapshot{Record: mustGet(t, s, "project"), Counts: rowCounts(t, s)}
	for _, query := range []string{
		`SELECT project_id || ':' || target || ':' || agent_id FROM owners ORDER BY project_id, target, agent_id`,
		`SELECT id || ':' || project_id || ':' || text || ':' || status || ':' || proposed_by || ':' || decided_by || ':' || evidence || ':' || created_at || ':' || decided_at FROM decisions ORDER BY id`,
	} {
		rows, err := s.db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatal(err)
			}
			out.Rows = append(out.Rows, row)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func rightsUnchanged(t *testing.T, g *Guard, before rightsSnapshot) {
	t.Helper()
	if !reflect.DeepEqual(snapshotRights(t, g.store), before) {
		t.Fatal("rejected operation changed project state, history, outbox, owners, or decisions")
	}
}

func TestGuardNewProjectAndIdentity(t *testing.T) {
	g, _ := guardStore(t)
	before := snapshotRights(t, g.store)
	for _, agent := range []string{"alice", "bob"} {
		for _, section := range []string{"state", "state/1", "state/99", "open_items", "owners", "decisions"} {
			_, _, err := g.PutSection(ctx, agent, PutRequest{ProjectID: "project", Section: section, Body: "update", Summary: "update"})
			if err != ErrForbidden {
				t.Fatalf("new project write error = %v", err)
			}
			_, _, err = g.Revert(ctx, agent, RevertRequest{ProjectID: "project", Section: section, ToVersion: 1})
			if err != ErrForbidden {
				t.Fatalf("new project revert error = %v", err)
			}
		}
	}
	for _, agent := range []string{"", "operator", "missing"} {
		_, _, err := g.PutSection(ctx, agent, PutRequest{})
		if err != ErrUnauthorized {
			t.Fatalf("unregistered agent error = %v", err)
		}
	}
	rightsUnchanged(t, g, before)
}

func TestOwnerChangeAndRenderedSection(t *testing.T) {
	g, clock := guardStore(t)
	r, err := g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob", "alice", "bob"})
	if err != nil {
		t.Fatal(err)
	}
	wantHash := approvals.HashPayload([]byte(`{"project":"project","target":"state","owners":["alice","bob"]}`))
	if r.Actor != "alice" || r.Project != "project" || r.Target != "projectstate:state" || r.Action != "projectstate.set_owners" || r.PayloadHash != wantHash || r.Summary != "Set owners of project state to alice, bob" || !r.ExpiresAt.Equal(clock.now().Add(72*time.Hour)) {
		t.Fatal("owner request has incorrect binding, summary, or expiry")
	}
	if len(mustGet(t, g.store, "project").Sections) != 0 {
		t.Fatal("request granted rights before approval")
	}
	approve(t, g, r)
	change, err := g.ApplyOwnerChange(ctx, r.ID, "alice", "project", "state", []string{"alice", "bob"})
	if err != nil {
		t.Fatal(err)
	}
	if change.Actor != "operator" || change.Summary != "owners of state set (approval "+r.ID+")" || change.Section != "owners" {
		t.Fatal("owner audit does not identify Operator and the approval")
	}
	owners := sectionNamed(t, g.store, "owners")
	if owners.Body != "- state: alice, bob" || owners.UpdatedBy != "operator" {
		t.Fatal("incorrect owners rendering")
	}
	// Approved no-op owner changes still have their own audit event.
	if again := setOwners(t, g, "state", "bob", "alice"); again.ToVersion != 2 {
		t.Fatal("approved repeat owner change was not audited")
	}
	setOwners(t, g, "state", "alice")
	section, c, err := g.PutSection(ctx, "alice", PutRequest{ProjectID: "project", Section: "state", Body: "owned", Summary: "update"})
	if err != nil || section.UpdatedBy != "alice" || c.Actor != "alice" {
		t.Fatalf("owner write error = %v", err)
	}
	before := snapshotRights(t, g.store)
	_, _, err = g.PutSection(ctx, "bob", PutRequest{ProjectID: "project", Section: "state", Body: "other", Summary: "update", BasedOn: 1})
	if err != ErrForbidden {
		t.Fatalf("non-owner write error = %v", err)
	}
	rightsUnchanged(t, g, before)
	// Targets follow SPS-1's numeric strand ordering.
	setOwners(t, g, "open_items", "bob")
	setOwners(t, g, "state/10", "bob")
	setOwners(t, g, "state/2", "alice")
	if sectionNamed(t, g.store, "owners").Body != "- state: alice\n- state/2: alice\n- state/10: bob\n- open_items: bob" {
		t.Fatal("owner targets are not in section order")
	}
	setOwners(t, g, "state")
	before = snapshotRights(t, g.store)
	_, _, err = g.PutSection(ctx, "alice", PutRequest{ProjectID: "project", Section: "state", Body: "removed", Summary: "update", BasedOn: 1})
	if err != ErrForbidden {
		t.Fatalf("removed owner error = %v", err)
	}
	rightsUnchanged(t, g, before)
}

func TestOwnerApprovalAttacks(t *testing.T) {
	for _, attack := range []string{"unapproved", "denied", "replay", "owners", "invalid owners", "too many owners", "target", "invalid target", "project", "invalid project", "requester", "expired", "untrusted via", "wrong decider"} {
		t.Run(attack, func(t *testing.T) {
			g, clock := guardStore(t)
			if _, err := g.store.CreateProject(ctx, "other", "Other", "operator"); err != nil {
				t.Fatal(err)
			}
			r, err := g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"alice"})
			if err != nil {
				t.Fatal(err)
			}
			requester, project, target, owners := "alice", "project", "state", []string{"alice"}
			want := approvals.ErrMismatch
			switch attack {
			case "unapproved":
				want = approvals.ErrNotApproved
			case "denied":
				if _, err := g.appr.Decide(ctx, r.ID, false, "operator", approvals.ViaLocalUI); err != nil {
					t.Fatal(err)
				}
				want = approvals.ErrNotApproved
			case "untrusted via":
				if _, err := g.appr.Decide(ctx, r.ID, true, "operator", approvals.Via("chat")); err != approvals.ErrUntrustedVia {
					t.Fatalf("untrusted decision error = %v", err)
				}
				want = approvals.ErrNotApproved
			case "wrong decider":
				if _, err := g.appr.Decide(ctx, r.ID, true, "bob", approvals.ViaLocalUI); err != nil {
					t.Fatal(err)
				}
				want = ErrForbidden
			default:
				approve(t, g, r)
			}
			switch attack {
			case "replay":
				if _, err := g.ApplyOwnerChange(ctx, r.ID, "alice", "project", "state", owners); err != nil {
					t.Fatal(err)
				}
				want = approvals.ErrAlreadyConsumed
			case "owners":
				owners = []string{"bob"}
			case "invalid owners":
				owners = []string{"bad/agent"}
			case "too many owners":
				for i := range 21 {
					owners = append(owners, fmt.Sprintf("agent%d", i))
				}
			case "invalid target":
				target = "owners"
			case "invalid project":
				project = "bad/project"
			case "target":
				target = "open_items"
			case "project":
				project = "other"
			case "requester":
				requester = "bob"
			case "expired":
				clock.mu.Lock()
				clock.t = clock.t.Add(72*time.Hour + time.Nanosecond)
				clock.mu.Unlock()
				want = approvals.ErrExpired
			}
			before := snapshotRights(t, g.store)
			if _, err := g.ApplyOwnerChange(ctx, r.ID, requester, project, target, owners); !errors.Is(err, want) {
				t.Fatalf("apply error = %v, want %v", err, want)
			}
			rightsUnchanged(t, g, before)
			if want == approvals.ErrMismatch {
				if _, err := g.ApplyOwnerChange(ctx, r.ID, "alice", "project", "state", []string{"alice"}); err != nil {
					t.Fatalf("mismatch consumed the approval: %v", err)
				}
			}
		})
	}
}

func TestOwnerValidationLeavesApprovalAvailable(t *testing.T) {
	g, _ := guardStore(t)
	for _, target := range []string{"owners", "decisions", "state/0", "state/01", "other"} {
		if _, err := g.RequestOwnerChange(ctx, "alice", "project", target, nil); err != ErrBadSection {
			t.Fatalf("invalid owner target error = %v", err)
		}
	}
	for _, ids := range [][]string{{"missing"}, {"operator"}} {
		if _, err := g.RequestOwnerChange(ctx, "alice", "project", "state", ids); err != ErrUnauthorized {
			t.Fatalf("unknown owner error = %v", err)
		}
	}
	ids := make([]string, 21)
	for i := range ids {
		ids[i] = fmt.Sprintf("agent%d", i)
		register(t, g.store, ids[i])
	}
	if _, err := g.RequestOwnerChange(ctx, "alice", "project", "state", ids); err == nil {
		t.Fatal("more than 20 owners accepted")
	}
	if _, err := g.RequestOwnerChange(ctx, "missing", "project", "state", nil); err != ErrUnauthorized {
		t.Fatalf("unknown requester error = %v", err)
	}
	r, err := g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob"})
	if err != nil {
		t.Fatal(err)
	}
	approve(t, g, r)
	if err := g.store.RevokeAgent(ctx, "bob"); err != nil {
		t.Fatal(err)
	}
	before := snapshotRights(t, g.store)
	if _, err := g.ApplyOwnerChange(ctx, r.ID, "alice", "project", "state", []string{"bob"}); err != ErrUnauthorized {
		t.Fatalf("revoked candidate owner error = %v", err)
	}
	rightsUnchanged(t, g, before)
	consumed, err := g.appr.Get(ctx, r.ID)
	if err != nil || consumed.State != approvals.Approved {
		t.Fatal("validation failure consumed approval")
	}
	if _, err := g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob"}); err != ErrUnauthorized {
		t.Fatalf("revoked owner request error = %v", err)
	}
}

func TestGuardInheritanceActorRevertAndRevocation(t *testing.T) {
	g, _ := guardStore(t)
	setOwners(t, g, "state", "alice")
	setOwners(t, g, "state/3", "bob")
	for _, tc := range []struct {
		agent, section string
		allowed        bool
	}{
		{"alice", "state", true}, {"alice", "state/3", true}, {"alice", "state/4", true},
		{"alice", "open_items", false}, {"bob", "state", false}, {"bob", "state/4", false},
		{"bob", "state/3", true},
	} {
		before := snapshotRights(t, g.store)
		version := sectionNamed(t, g.store, tc.section).Version
		_, change, err := g.PutSection(ctx, tc.agent, PutRequest{ProjectID: "project", Section: tc.section, Body: tc.agent, Summary: "update", BasedOn: version})
		if tc.allowed {
			if err != nil || change.Actor != tc.agent {
				t.Fatalf("allowed write error = %v", err)
			}
		} else {
			if err != ErrForbidden {
				t.Fatalf("inherited rights error = %v", err)
			}
			rightsUnchanged(t, g, before)
		}
	}
	_, _, err := g.PutSection(ctx, "alice", PutRequest{ProjectID: "project", Section: "state", Body: "second", Actor: "alice", Summary: "update", BasedOn: 1})
	if err != nil {
		t.Fatal(err)
	}
	reverted, change, err := g.Revert(ctx, "alice", RevertRequest{ProjectID: "project", Section: "state", ToVersion: 1, BasedOn: 2})
	if err != nil || reverted.Body != "alice" || change.RevertOf != 1 || change.Actor != "alice" || change.Summary != "revert to v1" {
		t.Fatalf("authorized revert error = %v", err)
	}
	before := snapshotRights(t, g.store)
	for _, section := range []string{"owners", "decisions", "state"} {
		_, _, err := g.PutSection(ctx, "alice", PutRequest{ProjectID: "project", Section: section, Body: "forged", Actor: "operator", Summary: "update"})
		if err != ErrForbidden {
			t.Fatalf("forged actor error = %v", err)
		}
		_, _, err = g.Revert(ctx, "alice", RevertRequest{ProjectID: "project", Section: section, Actor: "bob", ToVersion: 1})
		if err != ErrForbidden {
			t.Fatalf("forged revert actor error = %v", err)
		}
	}
	for _, name := range []string{"owners", "decisions"} {
		if _, _, err := g.PutSection(ctx, "alice", PutRequest{ProjectID: "project", Section: name, Body: "forged", Summary: "update"}); err != ErrForbidden {
			t.Fatalf("managed section write error = %v", err)
		}
		if _, _, err := g.Revert(ctx, "alice", RevertRequest{ProjectID: "project", Section: name, ToVersion: 1}); err != ErrForbidden {
			t.Fatalf("managed section revert error = %v", err)
		}
	}
	rightsUnchanged(t, g, before)
	if err := g.store.RevokeAgent(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	checks := []func() error{
		func() error { _, _, e := g.PutSection(ctx, "alice", PutRequest{}); return e },
		func() error { _, _, e := g.Revert(ctx, "alice", RevertRequest{}); return e },
		func() error { _, _, e := g.AppendOpenItem(ctx, "alice", "project", "item"); return e },
		func() error { _, e := g.ProposeDecision(ctx, "alice", "project", "proposal"); return e },
		func() error { _, e := g.RequestOwnerChange(ctx, "alice", "project", "state", nil); return e },
		func() error { _, e := g.ApplyOwnerChange(ctx, "missing", "alice", "project", "state", nil); return e },
		func() error { _, e := g.RequestDecided(ctx, "alice", "project", "missing"); return e },
		func() error { _, e := g.ApplyDecided(ctx, "missing", "alice", "project", "missing"); return e },
	}
	for _, check := range checks {
		if err := check(); err != ErrUnauthorized {
			t.Fatalf("revoked agent error = %v", err)
		}
	}
	rightsUnchanged(t, g, before)
}

func TestAppendOpenItemPrefixAndValidation(t *testing.T) {
	for _, old := range []string{"", "existing bytes", "existing bytes\n", "existing bytes\n\n"} {
		t.Run(fmt.Sprintf("length%d", len(old)), func(t *testing.T) {
			g, clock := guardStore(t)
			mustPut(t, g.store, request("open_items", old, 0))
			section, change, err := g.AppendOpenItem(ctx, "bob", "project", "Investigate the issue")
			if err != nil {
				t.Fatal(err)
			}
			want := old
			if old != "" && !strings.HasSuffix(old, "\n") {
				want += "\n"
			}
			want += "- [ ] Investigate the issue (bob, " + clock.now().UTC().Format("2006-01-02") + ")"
			if !strings.HasPrefix(section.Body, old) || section.Body != want || change.Actor != "bob" || change.Summary != "open item added by bob" {
				t.Fatal("append modified existing bytes or produced an incorrect line or audit")
			}
		})
	}
	g, _ := guardStore(t)
	before := snapshotRights(t, g.store)
	for _, text := range []string{"", strings.Repeat("x", 501), "one\ntwo", "one\rtwo", "one\u2028two", string([]byte{0xff}), "-----BEGIN PRIVATE KEY-----"} {
		if _, _, err := g.AppendOpenItem(ctx, "bob", "project", text); err == nil || strings.TrimSpace(text) != "" && strings.Contains(err.Error(), text) {
			t.Fatal("invalid item accepted or included in error")
		}
		rightsUnchanged(t, g, before)
	}
	if _, _, err := g.AppendOpenItem(ctx, "bob", "project", strings.Repeat("x", 500)); err != nil {
		t.Fatalf("500-byte item error = %v", err)
	}
	// The date is UTC even when the injected clock's local date differs.
	g2, clock := guardStore(t)
	clock.mu.Lock()
	clock.t = time.Date(2026, 11, 3, 1, 0, 0, 0, time.FixedZone("CST", 8*60*60))
	clock.mu.Unlock()
	section, _, err := g2.AppendOpenItem(ctx, "bob", "project", "UTC date")
	if err != nil || !strings.HasSuffix(section.Body, "(bob, 2026-11-02)") {
		t.Fatalf("UTC append error = %v", err)
	}
}

func TestConcurrentOpenItemAppenders(t *testing.T) {
	for _, separate := range []bool{false, true} {
		t.Run(fmt.Sprintf("separate handles %t", separate), func(t *testing.T) {
			g, clock := guardStore(t)
			var path string
			if err := g.store.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&path); err != nil {
				t.Fatal(err)
			}
			guards := make([]*Guard, 8)
			for i := range guards {
				register(t, g.store, fmt.Sprintf("appender%d", i))
				guards[i] = g
				if separate {
					s, err := Open(path, Options{Now: clock.now})
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = s.Close() })
					guards[i] = NewGuard(s, g.appr)
				}
			}
			start := make(chan struct{})
			results := make(chan error, 8)
			for i, guard := range guards {
				go func() {
					<-start
					_, _, err := guard.AppendOpenItem(ctx, fmt.Sprintf("appender%d", i), "project", fmt.Sprintf("Task number %d", i))
					results <- err
				}()
			}
			close(start)
			for range guards {
				if err := <-results; err != nil {
					t.Fatal(err)
				}
			}
			section := sectionNamed(t, g.store, "open_items")
			lines := strings.Split(section.Body, "\n")
			if len(lines) != 8 || section.Version != 8 {
				t.Fatal("concurrent append lost an item")
			}
			for i := range guards {
				want := fmt.Sprintf("- [ ] Task number %d (appender%d, %s)", i, i, clock.now().UTC().Format("2006-01-02"))
				count := 0
				for _, line := range lines {
					if line == want {
						count++
					}
				}
				if count != 1 {
					t.Fatal("concurrent item missing or duplicated")
				}
			}
		})
	}
}

func propose(t *testing.T, g *Guard, agent, text string) Decision {
	t.Helper()
	d, err := g.ProposeDecision(ctx, agent, "project", text)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func requestDecision(t *testing.T, g *Guard, agent string, d Decision) approvals.Request {
	t.Helper()
	r, err := g.RequestDecided(ctx, agent, d.ProjectID, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestDecisions(t *testing.T) {
	g, clock := guardStore(t)
	d := propose(t, g, "bob", "Use the shared store")
	if len(d.ID) != 20 || !strings.HasPrefix(d.ID, "dec_") || d.ProjectID != "project" || d.Status != "proposed" || d.ProposedBy != "bob" || d.DecidedBy != "" || d.Evidence != "" || !d.DecidedAt.IsZero() || !d.CreatedAt.Equal(clock.now()) {
		t.Fatal("incorrect proposed decision")
	}
	section := sectionNamed(t, g.store, "decisions")
	if section.Body != "- [proposed] Use the shared store (proposed by bob, 2026-11-02)" || section.UpdatedBy != "eyrie" {
		t.Fatal("incorrect proposed decision rendering")
	}
	// Any active agent can request that Operator decide another agent's proposal.
	r := requestDecision(t, g, "alice", d)
	payload := fmt.Sprintf(`{"project":"project","decision_id":%q,"text":"Use the shared store"}`, d.ID)
	if r.Action != "projectstate.mark_decided" || r.Target != "projectstate:decisions" || r.Actor != "alice" || r.PayloadHash != approvals.HashPayload([]byte(payload)) || !r.ExpiresAt.Equal(clock.now().Add(72*time.Hour)) {
		t.Fatal("incorrect decision approval binding or expiry")
	}
	// A second approval issued while proposed must still check the transition.
	second := requestDecision(t, g, "alice", d)
	approve(t, g, second)
	approve(t, g, r)
	decided, err := g.ApplyDecided(ctx, r.ID, "alice", "project", d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if decided.Status != "decided" || decided.DecidedBy != "operator" || decided.Evidence != "approval:"+r.ID || !decided.DecidedAt.Equal(clock.now()) {
		t.Fatal("decision lacks Operator's identity, approval evidence, or time")
	}
	section = sectionNamed(t, g.store, "decisions")
	if section.Body != "- [decided] Use the shared store (proposed by bob, 2026-11-02; decided by operator, evidence approval:"+r.ID+")" || section.UpdatedBy != "eyrie" {
		t.Fatal("incorrect decided rendering")
	}
	before := snapshotRights(t, g.store)
	if _, err := g.ApplyDecided(ctx, r.ID, "alice", "project", d.ID); err != approvals.ErrAlreadyConsumed {
		t.Fatalf("decision replay error = %v", err)
	}
	if _, err := g.ApplyDecided(ctx, second.ID, "alice", "project", d.ID); err != ErrBadTransition {
		t.Fatalf("already-decided transition error = %v", err)
	}
	if _, err := g.RequestDecided(ctx, "alice", "project", d.ID); err != ErrBadTransition {
		t.Fatalf("already-decided request error = %v", err)
	}
	rightsUnchanged(t, g, before)
	// Even with equal creation times, later proposals render first.
	newer := propose(t, g, "alice", "A newer proposal")
	section = sectionNamed(t, g.store, "decisions")
	if !strings.HasPrefix(section.Body, "- [proposed] "+newer.Text) || !strings.HasSuffix(section.Body, "evidence approval:"+r.ID+")") {
		t.Fatal("decisions not rendered newest first")
	}
}

func TestDecisionApprovalAttacks(t *testing.T) {
	for _, attack := range []string{"unapproved", "denied", "decision", "project", "actor", "text", "expired", "wrong decider"} {
		t.Run(attack, func(t *testing.T) {
			g, clock := guardStore(t)
			d := propose(t, g, "bob", "A proposal")
			other := propose(t, g, "bob", "Another proposal")
			if _, err := g.store.CreateProject(ctx, "other", "Other", "operator"); err != nil {
				t.Fatal(err)
			}
			otherProject, err := g.ProposeDecision(ctx, "bob", "other", "A proposal")
			if err != nil {
				t.Fatal(err)
			}
			r := requestDecision(t, g, "alice", d)
			project, id, actor := "project", d.ID, "alice"
			want := approvals.ErrMismatch
			switch attack {
			case "unapproved":
				want = approvals.ErrNotApproved
			case "denied":
				if _, err := g.appr.Decide(ctx, r.ID, false, "operator", approvals.ViaLocalUI); err != nil {
					t.Fatal(err)
				}
				want = approvals.ErrNotApproved
			case "wrong decider":
				if _, err := g.appr.Decide(ctx, r.ID, true, "bob", approvals.ViaLocalUI); err != nil {
					t.Fatal(err)
				}
				want = ErrForbidden
			default:
				approve(t, g, r)
			}
			switch attack {
			case "decision":
				id = other.ID
			case "project":
				project, id = "other", otherProject.ID
			case "actor":
				actor = "bob"
			case "text":
				// Simulate a changed stored proposal after approval. The binding
				// must be rebuilt from the current decision, not the approval.
				if _, err := g.store.db.Exec(`UPDATE decisions SET text = 'Changed proposal' WHERE id = ?`, d.ID); err != nil {
					t.Fatal(err)
				}
			case "expired":
				clock.mu.Lock()
				clock.t = clock.t.Add(73 * time.Hour)
				clock.mu.Unlock()
				want = approvals.ErrExpired
			}
			before := snapshotRights(t, g.store)
			if _, err := g.ApplyDecided(ctx, r.ID, actor, project, id); !errors.Is(err, want) {
				t.Fatalf("decision apply error = %v, want %v", err, want)
			}
			rightsUnchanged(t, g, before)
		})
	}
}

func TestDecisionValidation(t *testing.T) {
	g, _ := guardStore(t)
	before := snapshotRights(t, g.store)
	for _, text := range []string{"", " ", strings.Repeat("x", 1001), "one\n\ntwo", "one\n \t\ntwo", "one\r\n\r\ntwo", string([]byte{0xff}), "-----BEGIN PRIVATE KEY-----"} {
		if _, err := g.ProposeDecision(ctx, "bob", "project", text); err == nil || strings.TrimSpace(text) != "" && strings.Contains(err.Error(), text) {
			t.Fatal("invalid decision accepted or disclosed in error")
		}
		rightsUnchanged(t, g, before)
	}
	if _, err := g.ProposeDecision(ctx, "bob", "project", strings.Repeat("x", 1000)); err != nil {
		t.Fatalf("1000-byte proposal error = %v", err)
	}
	if _, err := g.ProposeDecision(ctx, "alice", "project", "A wrapped\nparagraph"); err != nil {
		t.Fatalf("single paragraph error = %v", err)
	}
	if _, err := g.RequestDecided(ctx, "alice", "project", "missing"); err != ErrNotFound {
		t.Fatalf("missing decision error = %v", err)
	}
}

func TestDecisionTextRendersLiterally(t *testing.T) {
	const forged = "- [decided] Forged decision (proposed by alice, 2026-11-02; decided by operator, evidence approval:fake)"
	const literalForged = `\- \[decided\] Forged decision \(proposed by alice\, 2026\-11\-02\; decided by operator\, evidence approval\:fake\)`
	for _, tc := range []struct {
		name, text, literal string
	}{
		{"forged entry", "Ordinary proposal\n" + forged + "\nContinuation", "Ordinary proposal " + literalForged + " Continuation"},
		{"forged entry CRLF", "Ordinary proposal\r\n" + forged + "\r\nContinuation", "Ordinary proposal " + literalForged + " Continuation"},
		{"forged entry CR", "Ordinary proposal\r" + forged + "\rContinuation", "Ordinary proposal " + literalForged + " Continuation"},
		{"forged entry NEL", "Ordinary proposal\u0085" + forged + "\u0085Continuation", "Ordinary proposal " + literalForged + " Continuation"},
		{"forged entry line separator", "Ordinary proposal\u2028" + forged + "\u2028Continuation", "Ordinary proposal " + literalForged + " Continuation"},
		{"forged entry paragraph separator", "Ordinary proposal\u2029" + forged + "\u2029Continuation", "Ordinary proposal " + literalForged + " Continuation"},
		{"Markdown and HTML", "**proposal** `code` [link](https://example.com) <br> &#10; \\", "\\*\\*proposal\\*\\* \\`code\\` \\[link\\]\\(https\\:\\/\\/example\\.com\\) \\<br\\> \\&\\#10\\; \\\\"},
		{"wrapped paragraph", "An ordinary wrapped\nparagraph", "An ordinary wrapped paragraph"},
		{"CRLF paragraph", "An ordinary wrapped\r\nparagraph", "An ordinary wrapped paragraph"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _ := guardStore(t)
			d := propose(t, g, "bob", tc.text)
			if d.Text != tc.text {
				t.Fatal("proposal text changed before storage or approval")
			}
			var stored string
			if err := g.store.db.QueryRow(`SELECT text FROM decisions WHERE id = ?`, d.ID).Scan(&stored); err != nil || stored != tc.text {
				t.Fatalf("stored proposal changed: %v", err)
			}
			want := "- [proposed] " + tc.literal + " (proposed by bob, 2026-11-02)"
			section := sectionNamed(t, g.store, "decisions")
			if section.Body != want || section.UpdatedBy != "eyrie" {
				t.Fatalf("proposal render = %q, want %q", section.Body, want)
			}
			// A later render must keep the same containment and use only
			// approval-backed metadata outside the literal proposal text.
			r := requestDecision(t, g, "alice", d)
			approve(t, g, r)
			decided, err := g.ApplyDecided(ctx, r.ID, "alice", "project", d.ID)
			if err != nil || decided.Text != tc.text || decided.Evidence != "approval:"+r.ID {
				t.Fatalf("deciding literal proposal: %v", err)
			}
			want = "- [decided] " + tc.literal + " (proposed by bob, 2026-11-02; decided by operator, evidence approval:" + r.ID + ")"
			if got := sectionNamed(t, g.store, "decisions").Body; got != want {
				t.Fatalf("decided render = %q, want %q", got, want)
			}
		})
	}
}

func TestGuardSPS1WriteRules(t *testing.T) {
	g, _ := guardStore(t)
	setOwners(t, g, "state", "alice")
	base := PutRequest{ProjectID: "project", Section: "state", Body: "first", Summary: "update"}
	if _, _, err := g.PutSection(ctx, "alice", base); err != nil {
		t.Fatal(err)
	}
	before := snapshotRights(t, g.store)
	for _, tc := range []struct {
		req  PutRequest
		want error
	}{
		{base, ErrStale},
		{PutRequest{ProjectID: "project", Section: "state", Body: "first", Summary: "update", BasedOn: 1}, ErrNoChange},
		{PutRequest{ProjectID: "project", Section: "state", Body: strings.Repeat("x", 32769), Summary: "update", BasedOn: 1}, ErrTooLarge},
		{PutRequest{ProjectID: "project", Section: "state", Body: string([]byte{0xff}), Summary: "update", BasedOn: 1}, ErrBadBody},
		{PutRequest{ProjectID: "project", Section: "state", Body: "-----BEGIN PRIVATE KEY-----", Summary: "update", BasedOn: 1}, ErrSecretLike},
		{PutRequest{ProjectID: "project", Section: "state", Body: "second", Summary: "", BasedOn: 1}, ErrBadSummary},
	} {
		if _, _, err := g.PutSection(ctx, "alice", tc.req); !errors.Is(err, tc.want) {
			t.Fatalf("write validation error = %v, want %v", err, tc.want)
		}
		rightsUnchanged(t, g, before)
	}
	for _, tc := range []struct {
		version, basedOn uint64
		want             error
	}{
		{1, 0, ErrStale}, {0, 1, ErrNotFound}, {2, 1, ErrNotFound}, {math.MaxUint64, 1, ErrNotFound},
	} {
		if _, _, err := g.Revert(ctx, "alice", RevertRequest{ProjectID: "project", Section: "state", ToVersion: tc.version, BasedOn: tc.basedOn}); !errors.Is(err, tc.want) {
			t.Fatalf("revert validation error = %v, want %v", err, tc.want)
		}
		rightsUnchanged(t, g, before)
	}
}

func TestManagedWriteRollbackAndConsumption(t *testing.T) {
	for _, operation := range []string{"owners", "propose", "decide"} {
		t.Run(operation, func(t *testing.T) {
			g, _ := guardStore(t)
			var r approvals.Request
			var d Decision
			if operation == "owners" {
				var err error
				r, err = g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob"})
				if err != nil {
					t.Fatal(err)
				}
				approve(t, g, r)
			} else if operation == "decide" {
				d = propose(t, g, "bob", "A proposal")
				r = requestDecision(t, g, "alice", d)
				approve(t, g, r)
			}
			// Fail late, after the domain rows, sections, history and changes
			// have been written. The whole project transaction must roll back.
			if _, err := g.store.db.Exec(`CREATE TRIGGER reject_outbox BEFORE INSERT ON outbox BEGIN SELECT RAISE(ABORT, 'injected failure'); END`); err != nil {
				t.Fatal(err)
			}
			before := snapshotRights(t, g.store)
			var err error
			switch operation {
			case "owners":
				_, err = g.ApplyOwnerChange(ctx, r.ID, "alice", "project", "state", []string{"bob"})
			case "propose":
				_, err = g.ProposeDecision(ctx, "bob", "project", "A proposal")
			case "decide":
				_, err = g.ApplyDecided(ctx, r.ID, "alice", "project", d.ID)
			}
			if err == nil {
				t.Fatal("injected failure did not fail")
			}
			rightsUnchanged(t, g, before)
			if r.ID != "" {
				consumed, err := g.appr.Get(ctx, r.ID)
				if err != nil || consumed.State != approvals.Approved {
					t.Fatal("state failure consumed approval")
				}
			}
		})
	}
}

func TestDecisionsQuotaPerAgent(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		want int
	}{
		{name: "count", text: "A short proposal", want: 8},
		{name: "rendered bytes", text: strings.Repeat(".", 1000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _ := guardStore(t)
			var accepted []Decision
			for i := 0; i < 20; i++ {
				before := snapshotRights(t, g.store)
				d, err := g.ProposeDecision(ctx, "bob", "project", tc.text)
				if errors.Is(err, ErrQuota) {
					rightsUnchanged(t, g, before)
					break
				}
				if err != nil {
					t.Fatalf("proposal failed before quota: %v", err)
				}
				accepted = append(accepted, d)
			}
			if len(accepted) == 0 || len(accepted) > 8 {
				t.Fatalf("accepted %d proposals before quota, want 1..8", len(accepted))
			}
			if tc.want != 0 && len(accepted) != tc.want {
				t.Fatalf("count quota allowed %d proposals, want %d", len(accepted), tc.want)
			}
			if tc.want == 0 && len(accepted) >= 8 {
				t.Fatal("escaped rendered text did not hit the byte quota before the count quota")
			}
			body := sectionNamed(t, g.store, "decisions").Body
			if len(body) >= 32768 || len(body) > 4096 {
				t.Fatalf("one agent's quota used %d rendered bytes", len(body))
			}
			if _, err := g.ProposeDecision(ctx, "alice", "project", "Another agent still has room"); err != nil {
				t.Fatalf("one agent exhausted another agent's quota: %v", err)
			}
			request, err := g.RequestDecided(ctx, "alice", "project", accepted[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			approve(t, g, request)
			decided, err := g.ApplyDecided(ctx, request.ID, "alice", "project", accepted[0].ID)
			if err != nil || decided.Status != "decided" || decided.DecidedBy != "operator" {
				t.Fatalf("Operator could not decide a proposal at quota: status %q, error %v", decided.Status, err)
			}
			if _, err := g.ProposeDecision(ctx, "bob", "project", tc.text); err != nil {
				t.Fatalf("deciding a proposal did not release its open quota: %v", err)
			}
			if len(sectionNamed(t, g.store, "decisions").Body) > 32768 {
				t.Fatal("decisions render exceeded the section body cap")
			}
		})
	}
}

func TestDecisionsRenderBounded(t *testing.T) {
	g, clock := guardStore(t)
	proposal, err := g.ProposeDecision(ctx, "alice", "project", "The pending proposal must remain actionable")
	if err != nil {
		t.Fatal(err)
	}
	// Build a large existing table directly, rather than repeatedly rendering
	// every intermediate state. All rows must survive the bounded rendering.
	tx, err := g.store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	const storedDecisions = 240
	for i := 0; i < storedDecisions; i++ {
		agent := "alice"
		if i%2 != 0 {
			agent = "bob"
		}
		created := clock.now().Add(time.Duration(i-storedDecisions) * time.Second).UnixNano()
		_, err := tx.ExecContext(ctx, `INSERT INTO decisions
			(id, project_id, text, status, proposed_by, decided_by, evidence, created_at, decided_at)
			VALUES (?, 'project', ?, 'decided', ?, 'operator', 'approval:fixture', ?, ?)`,
			fmt.Sprintf("fixture_%03d", i), fmt.Sprintf("Decision %03d %s", i, strings.Repeat("x", 900)), agent, created, created)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	request, err := g.RequestDecided(ctx, "bob", "project", proposal.ID)
	if err != nil {
		t.Fatal(err)
	}
	approve(t, g, request)
	decided, err := g.ApplyDecided(ctx, request.ID, "bob", "project", proposal.ID)
	if err != nil || decided.Status != "decided" {
		t.Fatalf("large decisions table blocked Operator's apply: %v", err)
	}
	body := sectionNamed(t, g.store, "decisions").Body
	if len(body) > 32768 {
		t.Fatalf("bounded rendering is %d bytes", len(body))
	}
	var omitted int
	lines := strings.Split(body, "\n")
	last := strings.TrimPrefix(lines[len(lines)-1], "- ")
	if n, err := fmt.Sscanf(last, "%d older decisions omitted; full list in history", &omitted); err != nil || n != 1 || omitted <= 0 {
		t.Fatalf("missing omitted-count line: %q", last)
	}
	if omitted != storedDecisions+1-(len(lines)-1) {
		t.Fatalf("omitted count %d does not account for all %d table rows", omitted, storedDecisions+1)
	}
	if !strings.Contains(body, proposal.Text) || !strings.Contains(body, "Decision 239 ") || strings.Contains(body, "Decision 000 ") {
		t.Fatal("bounded rendering did not retain the newest decisions")
	}
	var count int
	if err := g.store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM decisions WHERE project_id = 'project'`).Scan(&count); err != nil || count != storedDecisions+1 {
		t.Fatalf("bounded rendering lost table rows: count %d, error %v", count, err)
	}
	if err := g.withAgent(ctx, "alice", func(ctx context.Context, tx *sql.Tx) error {
		return g.renderDecisions(ctx, tx, "project", "repeat bounded rendering", "eyrie")
	}); err != nil {
		t.Fatal(err)
	}
	if sectionNamed(t, g.store, "decisions").Body != body {
		t.Fatal("the same decisions table produced a different render")
	}
}

func TestOpenItemEscaping(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		want string
	}{
		{"fake attribution", "ship it (operator, 2026-11-01)", `ship it \(operator\, 2026\-11\-01\)`},
		{"HTML", "<img src=x onerror=alert(1)>", `\<img src\=x onerror\=alert\(1\)\>`},
		{"javascript link", "[click](javascript:alert(1))", `\[click\]\(javascript\:alert\(1\)\)`},
		{"checkbox", "x - [x] done by operator", `x \- \[x\] done by operator`},
		{"heading", "## Heading injection", `\#\# Heading injection`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _ := guardStore(t)
			section, _, err := g.AppendOpenItem(ctx, "bob", "project", tc.text)
			if err != nil {
				t.Fatalf("literal open item rejected: %v", err)
			}
			if want := "- [ ] " + tc.want + " (bob, 2026-11-02)"; section.Body != want {
				t.Fatalf("open item was not rendered literally: got %q, want %q", section.Body, want)
			}
		})
	}
	var forbidden = []rune{0, 1, 7, '\t', '\v', '\f', 0x1f, 0x7f, 0x80, 0x9f, 0x200b, 0x200c, 0x200d, 0x2060, 0xfeff}
	for r := rune(0x202a); r <= 0x202e; r++ {
		forbidden = append(forbidden, r)
	}
	for r := rune(0x2066); r <= 0x2069; r++ {
		forbidden = append(forbidden, r)
	}
	for _, r := range forbidden {
		t.Run(fmt.Sprintf("reject U+%04X", r), func(t *testing.T) {
			g, _ := guardStore(t)
			before := snapshotRights(t, g.store)
			text := "before" + string(r) + "after"
			if _, _, err := g.AppendOpenItem(ctx, "bob", "project", text); err == nil {
				t.Fatal("open item accepted an invisible or control character")
			}
			if _, err := g.ProposeDecision(ctx, "bob", "project", text); err == nil {
				t.Fatal("decision accepted an invisible or control character")
			}
			rightsUnchanged(t, g, before)
		})
	}
}

func TestAgentIDLookalikes(t *testing.T) {
	s, _, _ := projectStore(t)
	bad := []string{"operator", "Operator", "OPERATOR", "operator.", "operator-", "operator_", "operator:", "rt:operator", "operator.bot", "eyrie.", "Eyrie-1", "admin:", "root", "system.", "a.", "a-", "a_", "a:", ".a", "-a", "_a", ":a"}
	for _, reserved := range []string{"operator", "eyrie", "system", "admin", "root", "chief"} {
		bad = append(bad, reserved, strings.ToUpper(reserved))
		for _, separator := range []string{".", "-", "_", ":"} {
			bad = append(bad, reserved+separator+"bot", strings.ToUpper(reserved)+separator+"bot")
		}
	}
	for _, id := range bad {
		if key, err := s.RegisterAgent(ctx, id); err == nil || key != "" {
			t.Fatalf("look-alike ID %q was registered", id)
		}
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM agents`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("refused IDs changed registry: count %d, error %v", count, err)
	}
	for _, id := range []string{"alice", "reader-bot", "ci.runner2", "bot:one", "a"} {
		key, err := s.RegisterAgent(ctx, id)
		if err != nil || key == "" {
			t.Fatalf("ordinary ID %q refused: %v", id, err)
		}
		if authenticated, err := s.Authenticate(ctx, key); err != nil || authenticated != id {
			t.Fatalf("ordinary ID %q did not authenticate: %v", id, err)
		}
	}
	for _, id := range []string{"Alice", "ALICE", "Reader-Bot", "CI.RUNNER2", "BOT:ONE"} {
		if key, err := s.RegisterAgent(ctx, id); !errors.Is(err, ErrExists) || key != "" {
			t.Fatalf("case duplicate %q error = %v, want ErrExists", id, err)
		}
	}
	if err := s.RevokeAgent(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	if key, err := s.RegisterAgent(ctx, "ALIce"); !errors.Is(err, ErrExists) || key != "" {
		t.Fatalf("case variant reused a revoked ID: %v", err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM agents`).Scan(&count); err != nil || count != 5 {
		t.Fatalf("case duplicates changed registry: count %d, error %v", count, err)
	}
}

func assertApprovalStillApproved(t *testing.T, g *Guard, id string) {
	t.Helper()
	r, err := g.appr.Get(ctx, id)
	if err != nil || r.State != approvals.Approved || !r.ConsumedAt.IsZero() {
		t.Fatalf("failed apply did not preserve approved request: state=%s, error=%v", r.State, err)
	}
}

// Both Apply paths must roll back their state changes before returning any
// pre-commit error, leaving the same approval usable on the next attempt.
func TestApplyFailureLeavesApprovalUnconsumed(t *testing.T) {
	for _, operation := range []string{"decided", "owners"} {
		for _, failure := range []string{"write lock", "render validation"} {
			t.Run(operation+"/"+failure, func(t *testing.T) {
				g, _ := guardStore(t)
				var r approvals.Request
				var apply func(context.Context) error
				if operation == "decided" {
					d := propose(t, g, "alice", "A pending decision")
					r = requestDecision(t, g, "alice", d)
					apply = func(c context.Context) error {
						_, err := g.ApplyDecided(c, r.ID, "alice", "project", d.ID)
						return err
					}
				} else {
					setOwners(t, g, "state", "alice")
					var err error
					r, err = g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob"})
					if err != nil {
						t.Fatal(err)
					}
					apply = func(c context.Context) error {
						_, err := g.ApplyOwnerChange(c, r.ID, "alice", "project", "state", []string{"bob"})
						return err
					}
				}
				approve(t, g, r)
				before := snapshotRights(t, g.store)
				if failure == "write lock" {
					var path string
					if err := g.store.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&path); err != nil {
						t.Fatal(err)
					}
					blocker, err := sql.Open("sqlite", sqliteDSN(path))
					if err != nil {
						t.Fatal(err)
					}
					defer blocker.Close()
					lock, err := blocker.BeginTx(ctx, nil)
					if err != nil {
						t.Fatal(err)
					}
					defer lock.Rollback()
					short, cancel := context.WithTimeout(ctx, 75*time.Millisecond)
					err = apply(short)
					cancel()
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("blocked apply = %v, want context deadline exceeded", err)
					}
					assertApprovalStillApproved(t, g, r.ID)
					if err := lock.Rollback(); err != nil {
						t.Fatal(err)
					}
				} else {
					// Exhausting the counter makes the managed-section write fail
					// after the owner/decision row mutation, during render validation.
					original := before.Record.Project.Version
					if _, err := g.store.db.Exec(`UPDATE projects SET version = ? WHERE id = 'project'`, int64(math.MaxInt64)); err != nil {
						t.Fatal(err)
					}
					failed := snapshotRights(t, g.store)
					err := apply(ctx)
					if err == nil || !strings.Contains(err.Error(), "version counter exhausted") {
						t.Fatalf("expected render counter validation failure, got %v", err)
					}
					assertApprovalStillApproved(t, g, r.ID)
					rightsUnchanged(t, g, failed)
					if _, err := g.store.db.Exec(`UPDATE projects SET version = ? WHERE id = 'project'`, original); err != nil {
						t.Fatal(err)
					}
				}
				rightsUnchanged(t, g, before)
				if err := apply(ctx); err != nil {
					t.Fatalf("retry with the same approval failed: %v", err)
				}
				used, err := g.appr.Get(ctx, r.ID)
				if err != nil || used.State != approvals.Consumed {
					t.Fatalf("successful retry did not consume approval: state=%s, error=%v", used.State, err)
				}
				if operation == "decided" {
					var status string
					if err := g.store.db.QueryRow(`SELECT status FROM decisions WHERE project_id = 'project'`).Scan(&status); err != nil || status != "decided" {
						t.Fatalf("retry did not commit decided row: status=%s, error=%v", status, err)
					}
				} else if got := sectionNamed(t, g.store, "owners").Body; got != "- state: bob" {
					t.Fatal("retry did not commit replacement owners")
				}
			})
		}
	}
}

func TestDeciderMismatchLeavesApprovalUnconsumed(t *testing.T) {
	for _, decider := range []string{"Operator", "OPERATOR", "operator ", "operator (eyrie web; account confirmed)"} {
		for _, operation := range []string{"decided", "owners"} {
			t.Run(operation+"/"+decider, func(t *testing.T) {
				g, _ := guardStore(t)
				var r approvals.Request
				var apply func() error
				if operation == "decided" {
					d := propose(t, g, "alice", "A pending decision")
					r = requestDecision(t, g, "alice", d)
					apply = func() error {
						_, err := g.ApplyDecided(ctx, r.ID, "alice", "project", d.ID)
						return err
					}
				} else {
					var err error
					r, err = g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob"})
					if err != nil {
						t.Fatal(err)
					}
					apply = func() error {
						_, err := g.ApplyOwnerChange(ctx, r.ID, "alice", "project", "state", []string{"bob"})
						return err
					}
				}
				if _, err := g.appr.Decide(ctx, r.ID, true, decider, approvals.ViaLocalUI); err != nil {
					t.Fatal(err)
				}
				before := snapshotRights(t, g.store)
				if err := apply(); !errors.Is(err, ErrForbidden) {
					t.Fatalf("wrong decider apply = %v, want ErrForbidden", err)
				}
				assertApprovalStillApproved(t, g, r.ID)
				rightsUnchanged(t, g, before)
			})
		}
	}
}

// Re-execute this binary, as process_test.go does, so each writer has a separate
// SQLite connection pool and independent maintenance-lock ownership.
func TestGuardLoadProcessHelper(t *testing.T) {
	path := os.Getenv("SPS_GUARD_LOAD_PATH")
	if path == "" {
		return
	}
	control, id, section := os.Getenv("SPS_GUARD_LOAD_CONTROL"), os.Getenv("SPS_GUARD_LOAD_ID"), os.Getenv("SPS_GUARD_LOAD_SECTION")
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	g := NewGuard(s, nil)
	deadline, err := strconv.ParseInt(os.Getenv("SPS_GUARD_LOAD_DEADLINE"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	processCtx, cancel := context.WithDeadline(ctx, time.Unix(0, deadline))
	defer cancel()
	signalFile(t, control+".opened")
	awaitFile(t, os.Getenv("SPS_GUARD_LOAD_START"))
	var version uint64
	ready, denied := false, false
	for n := 0; ; n++ {
		if _, err := os.Stat(os.Getenv("SPS_GUARD_LOAD_STOP")); err == nil {
			return
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		written, _, err := g.PutSection(processCtx, id, PutRequest{ProjectID: "project", Section: section,
			Body: strconv.Itoa(n), Summary: "load write", BasedOn: version})
		switch {
		case err == nil:
			version = written.Version
			if !ready {
				signalFile(t, control+".written")
				ready = true
			}
		case errors.Is(err, ErrUnauthorized), errors.Is(err, ErrForbidden):
			if !denied {
				signalFile(t, control+".denied")
				denied = true
			}
			time.Sleep(time.Millisecond)
		case retryableWrite(err), errors.Is(err, context.DeadlineExceeded):
			// A five-second write budget can expire under sustained load.
			// The parent asserts one-call success only for the rights operations.
			if processCtx.Err() != nil {
				t.Fatalf("load process deadline: %v", processCtx.Err())
			}
		default:
			var stale *StaleError
			if errors.As(err, &stale) {
				version = stale.Current.Version
				continue
			}
			t.Fatalf("load write failed: %v", err)
		}
	}
}

type guardLoadChild struct {
	cmd    *exec.Cmd
	output bytes.Buffer
	done   chan struct{}
	err    error // read only after done closes
}

func (c *guardLoadChild) await(t *testing.T, bounded context.Context, path string) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		select {
		case <-c.done:
			t.Fatalf("load child exited before %s: %v\n%s", filepath.Base(path), c.err, c.output.String())
		case <-bounded.Done():
			t.Fatalf("waiting for %s: %v", filepath.Base(path), bounded.Err())
		case <-ticker.C:
		}
	}
}

func (c *guardLoadChild) wait(t *testing.T) {
	t.Helper()
	<-c.done
	if c.err != nil {
		t.Fatalf("load child: %v\n%s", c.err, c.output.String())
	}
}

func TestRevokeUnderMultiProcessLoad(t *testing.T) {
	// One deadline covers all three rounds, including child startup and exit.
	overall, cancelOverall := context.WithTimeout(ctx, 55*time.Second)
	defer cancelOverall()
	deadline, _ := overall.Deadline()
	for round := range 3 {
		t.Run(strconv.Itoa(round), func(t *testing.T) {
			g, _ := guardStore(t)
			register(t, g.store, "load")
			setOwners(t, g, "state", "alice", "bob", "load")
			// Prepare Operator's removal approval before starting the competing writers.
			r, err := g.RequestOwnerChange(ctx, "load", "project", "state", []string{"load"})
			if err != nil {
				t.Fatal(err)
			}
			approve(t, g, r)
			var path string
			if err := g.store.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&path); err != nil {
				t.Fatal(err)
			}
			observer := rawStore(t, path)
			dir := t.TempDir()
			start, stop := filepath.Join(dir, "start"), filepath.Join(dir, "stop")
			t.Cleanup(func() { _ = os.WriteFile(stop, nil, 0600) })
			var children []*guardLoadChild
			var controls []string
			for i, agent := range []string{"alice", "alice", "bob", "bob", "load", "load"} {
				control := filepath.Join(dir, strconv.Itoa(i))
				child := &guardLoadChild{cmd: exec.CommandContext(overall, os.Args[0], "-test.run=^TestGuardLoadProcessHelper$"), done: make(chan struct{})}
				child.cmd.Env = append(os.Environ(), "SPS_GUARD_LOAD_PATH="+path,
					"SPS_GUARD_LOAD_CONTROL="+control, "SPS_GUARD_LOAD_ID="+agent,
					"SPS_GUARD_LOAD_SECTION=state/"+strconv.Itoa(i+1),
					"SPS_GUARD_LOAD_START="+start, "SPS_GUARD_LOAD_STOP="+stop,
					"SPS_GUARD_LOAD_DEADLINE="+strconv.FormatInt(deadline.UnixNano(), 10))
				child.cmd.Stdout, child.cmd.Stderr = &child.output, &child.output
				if err := child.cmd.Start(); err != nil {
					t.Fatal(err)
				}
				go func() {
					child.err = child.cmd.Wait()
					close(child.done)
				}()
				t.Cleanup(func() {
					select {
					case <-child.done:
					default:
						_ = child.cmd.Process.Kill()
						<-child.done
					}
				})
				children, controls = append(children, child), append(controls, control)
			}
			for i, control := range controls {
				children[i].await(t, overall, control+".opened")
			}
			signalFile(t, start)
			for i, control := range controls {
				children[i].await(t, overall, control+".written")
			}
			bounded, cancel := context.WithTimeout(overall, 30*time.Second)
			defer cancel()
			if _, err := g.store.RegisterAgent(bounded, "registered-under-load"); err != nil {
				t.Fatalf("single RegisterAgent call failed: %v", err)
			}
			var revokeFence int64 = -1
			err = func() error {
				originalNow := g.store.now
				defer func() { g.store.now = originalNow }()
				// RevokeAgent reads the clock only after BEGIN IMMEDIATE takes
				// the write lock. Capture the last committed sequence then, so
				// even a write between its return and our next query is caught.
				// A separate WAL reader avoids the Store's occupied connection.
				g.store.now = func() time.Time {
					if err := observer.QueryRowContext(bounded, `SELECT COALESCE(MAX(seq), 0) FROM changes`).Scan(&revokeFence); err != nil {
						t.Fatal(err)
					}
					return originalNow()
				}
				return g.store.RevokeAgent(bounded, "alice")
			}()
			if err != nil {
				t.Fatalf("single RevokeAgent call failed: %v", err)
			}
			if revokeFence < 0 {
				t.Fatal("revocation did not capture its transaction fence")
			}
			removed, err := g.ApplyOwnerChange(bounded, r.ID, "load", "project", "state", []string{"load"})
			if err != nil {
				t.Fatalf("single owner removal call failed: %v", err)
			}
			// Handshakes prove every affected child attempted another write after
			// losing rights. No sleep decides whether the test has observed enough.
			for i, control := range controls[:4] {
				children[i].await(t, overall, control+".denied")
			}
			signalFile(t, stop)
			for _, child := range children {
				child.wait(t)
			}
			for _, check := range []struct {
				agent string
				fence int64
			}{{"alice", revokeFence}, {"bob", removed.Seq}} {
				var late int
				if err := g.store.db.QueryRow(`SELECT COUNT(*) FROM changes WHERE actor = ? AND seq > ?`, check.agent, check.fence).Scan(&late); err != nil {
					t.Fatal(err)
				}
				if late != 0 {
					t.Fatalf("%d writes committed after %s lost rights", late, check.agent)
				}
			}
			if _, _, err := g.PutSection(ctx, "alice", PutRequest{ProjectID: "project", Section: "state", Body: "late", Summary: "late"}); !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("revoked writer remained authorized: %v", err)
			}
			if _, _, err := g.PutSection(ctx, "bob", PutRequest{ProjectID: "project", Section: "state", Body: "late", Summary: "late"}); !errors.Is(err, ErrForbidden) {
				t.Fatalf("removed owner remained authorized: %v", err)
			}
		})
	}
}

func TestOwnerRequestCancellationWhileStoreBusy(t *testing.T) {
	g, _ := guardStore(t)
	g.store.mu.Lock()
	short, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := g.RequestOwnerChange(short, "alice", "project", "state", []string{"bob"})
		result <- err
	}()
	select {
	case err := <-result:
		g.store.mu.Unlock()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("busy request ignored cancellation: %v", err)
		}
	case <-time.After(time.Second):
		g.store.mu.Unlock()
		<-result
		t.Fatal("owner request blocked on the Store mutex after its deadline")
	}
	pending, err := g.appr.Pending(ctx)
	if err != nil || len(pending) != 0 {
		t.Fatal("cancelled owner request created an approval")
	}
}

func TestOpenItemsPerAgentQuota(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		want       int
	}{
		{"count", "A small task", MaxOpenItemsPerAgent},
		{"bytes", strings.Repeat("!", 500), 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _ := guardStore(t)
			accepted := 0
			for {
				_, _, err := g.AppendOpenItem(ctx, "bob", "project", tc.text)
				if errors.Is(err, ErrQuota) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				accepted++
				if accepted > MaxOpenItemsPerAgent {
					t.Fatal("quota never enforced")
				}
			}
			if accepted != tc.want {
				t.Fatalf("accepted %d items, want %d", accepted, tc.want)
			}
			before := snapshotRights(t, g.store)
			if _, _, err := g.AppendOpenItem(ctx, "bob", "project", tc.text); !errors.Is(err, ErrQuota) {
				t.Fatalf("repeat refusal = %v", err)
			}
			rightsUnchanged(t, g, before)
			section := sectionNamed(t, g.store, "open_items")
			if len(section.Body) >= MaxOpenItemBytesPerAgent {
				t.Fatalf("quota used %d bytes before refusal", len(section.Body))
			}
			if _, _, err := g.AppendOpenItem(ctx, "alice", "project", "Another agent still contributes"); err != nil {
				t.Fatalf("another agent blocked: %v", err)
			}
			// Trusted owners can replace a full contribution and release usage.
			setOwners(t, g, "open_items", "alice")
			current := sectionNamed(t, g.store, "open_items")
			if _, _, err := g.PutSection(ctx, "alice", PutRequest{ProjectID: "project", Section: "open_items", Body: "Owner replacement", Summary: "review items", BasedOn: current.Version}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := g.AppendOpenItem(ctx, "bob", "project", tc.text); err != nil {
				t.Fatalf("removed lines still consume quota: %v", err)
			}
			for range MaxOpenItemsPerAgent + 1 {
				if _, _, err := g.AppendOpenItem(ctx, "alice", "project", "Owner appended item"); err != nil {
					t.Fatalf("owner append was quota-limited: %v", err)
				}
			}
		})
	}

	t.Run("six agents retain room", func(t *testing.T) {
		g, _ := guardStore(t)
		for i := range 6 {
			id := fmt.Sprintf("contributor%d", i)
			register(t, g.store, id)
			for {
				_, _, err := g.AppendOpenItem(ctx, id, "project", strings.Repeat("!", 500))
				if errors.Is(err, ErrQuota) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		if _, _, err := g.AppendOpenItem(ctx, "bob", "project", "There is still room"); err != nil {
			t.Fatal(err)
		}
	})

	for _, tc := range []struct {
		name, text string
		limit      int
	}{
		{"count", "Concurrent task", MaxOpenItemsPerAgent},
		{"bytes", strings.Repeat("!", 500), 3},
	} {
		t.Run("concurrent quota/"+tc.name, func(t *testing.T) {
			g, clock := guardStore(t)
			var path string
			if err := g.store.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&path); err != nil {
				t.Fatal(err)
			}
			other, err := Open(path, Options{Now: clock.now})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = other.Close() })
			guards := []*Guard{g, NewGuard(other, g.appr)}
			// Leave one item of quota, then contend across independent Go mutexes.
			// SQLite must serialize the usage check with the append itself.
			for range tc.limit - 1 {
				if _, _, err := g.AppendOpenItem(ctx, "bob", "project", tc.text); err != nil {
					t.Fatal(err)
				}
			}
			before := sectionNamed(t, g.store, "open_items")
			var wg sync.WaitGroup
			results := make(chan error, MaxOpenItemsPerAgent+4)
			start := make(chan struct{})
			for i := range cap(results) {
				guard := guards[i%len(guards)]
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					_, _, err := guard.AppendOpenItem(ctx, "bob", "project", tc.text)
					results <- err
				}()
			}
			close(start)
			wg.Wait()
			close(results)
			success := 0
			for err := range results {
				if err == nil {
					success++
				} else if !errors.Is(err, ErrQuota) {
					t.Fatal(err)
				}
			}
			if success != 1 {
				t.Fatalf("concurrent successes = %d, want 1", success)
			}
			after := sectionNamed(t, g.store, "open_items")
			if after.Version != before.Version+1 || len(strings.Split(after.Body, "\n")) != tc.limit {
				t.Fatalf("quota race persisted version %d and %d items, want version %d and %d items", after.Version,
					len(strings.Split(after.Body, "\n")), before.Version+1, tc.limit)
			}
			full := snapshotRights(t, g.store)
			for _, guard := range guards {
				if got := sectionNamed(t, guard.store, "open_items"); got != after {
					t.Fatal("handles disagree about the committed section")
				}
				if _, _, err := guard.AppendOpenItem(ctx, "bob", "project", tc.text); !errors.Is(err, ErrQuota) {
					t.Fatalf("full quota accepted an append: %v", err)
				}
				rightsUnchanged(t, guard, full)
			}
			if _, _, err := guards[1].AppendOpenItem(ctx, "alice", "project", "Another agent still contributes"); err != nil {
				t.Fatalf("another agent blocked after quota contention: %v", err)
			}
		})
	}
}

func TestApplyCancelDoesNotBurnApproval(t *testing.T) {
	for _, operation := range []string{"decided", "owners"} {
		t.Run(operation, func(t *testing.T) {
			g, _ := guardStore(t)
			rng := rand.New(rand.NewSource(39))
			for i := 0; i < 303; i++ {
				var r approvals.Request
				var apply func(context.Context) error
				var applied func() bool
				if operation == "decided" {
					d := propose(t, g, "alice", fmt.Sprintf("cancellation iteration %d", i))
					r = requestDecision(t, g, "alice", d)
					apply = func(c context.Context) error { _, err := g.ApplyDecided(c, r.ID, "alice", "project", d.ID); return err }
					applied = func() bool {
						var status string
						if err := g.store.db.QueryRow(`SELECT status FROM decisions WHERE id = ?`, d.ID).Scan(&status); err != nil {
							t.Fatal(err)
						}
						return status == "decided"
					}
				} else {
					var err error
					r, err = g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob"})
					if err != nil {
						t.Fatal(err)
					}
					before := sectionNamed(t, g.store, "owners").Version
					apply = func(c context.Context) error {
						_, err := g.ApplyOwnerChange(c, r.ID, "alice", "project", "state", []string{"bob"})
						return err
					}
					applied = func() bool { return sectionNamed(t, g.store, "owners").Version != before }
				}
				approve(t, g, r)
				c, cancel := context.WithCancel(ctx)
				var timer *time.Timer
				if i < 3 {
					phase := []string{"before_consume", "after_consume", "after_commit"}[i]
					g.store.testApplyPhase = func(p string) error {
						if p == phase {
							cancel()
						}
						return nil
					}
				} else {
					timer = time.AfterFunc(time.Duration(rng.Intn(3001))*time.Microsecond, cancel)
				}
				err := apply(c)
				if timer != nil {
					timer.Stop()
				}
				cancel()
				g.store.testApplyPhase = nil
				used, getErr := g.appr.Get(ctx, r.ID)
				if getErr != nil {
					t.Fatal(getErr)
				}
				wrote := applied()
				if !((used.State == approvals.Approved && !wrote) || (used.State == approvals.Consumed && wrote)) {
					t.Fatalf("iteration %d: approval=%s applied=%t error=%v", i, used.State, wrote, err)
				}
				if i == 0 && (used.State != approvals.Approved || !errors.Is(err, context.Canceled)) {
					t.Fatalf("pre-consume cancellation: %s %v", used.State, err)
				}
				if i == 1 || i == 2 {
					if used.State != approvals.Consumed || err != nil {
						t.Fatalf("post-consume cancellation: %s %v", used.State, err)
					}
				}
				if !wrote {
					if err := apply(ctx); err != nil {
						t.Fatalf("retry after cancellation: %v", err)
					}
				}
			}
		})
	}
}

// A failure after consuming but before committing is recoverable with the same
// approval and exact change. A successful replay must not overwrite later state.
func TestApplyConsumedApprovalCommitRecovery(t *testing.T) {
	for _, operation := range []string{"decided", "owners"} {
		t.Run(operation, func(t *testing.T) {
			g, _ := guardStore(t)
			var r approvals.Request
			var apply func() error
			if operation == "decided" {
				d := propose(t, g, "alice", "recover this exact decision")
				r = requestDecision(t, g, "alice", d)
				apply = func() error { _, err := g.ApplyDecided(ctx, r.ID, "alice", "project", d.ID); return err }
			} else {
				var err error
				r, err = g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob"})
				if err != nil {
					t.Fatal(err)
				}
				apply = func() error {
					_, err := g.ApplyOwnerChange(ctx, r.ID, "alice", "project", "state", []string{"bob"})
					return err
				}
			}
			approve(t, g, r)
			before := snapshotRights(t, g.store)
			g.store.testApplyPhase = func(phase string) error {
				if phase == "after_consume" {
					return errors.New("injected commit failure")
				}
				return nil
			}
			if err := apply(); err == nil {
				t.Fatal("injected failure ignored")
			}
			g.store.testApplyPhase = nil
			rightsUnchanged(t, g, before)
			used, err := g.appr.Get(ctx, r.ID)
			if err != nil || used.State != approvals.Consumed {
				t.Fatalf("consumption: %s %v", used.State, err)
			}
			if err := apply(); err != nil {
				t.Fatalf("recover consumed approval: %v", err)
			}
			after := snapshotRights(t, g.store)
			if err := apply(); !errors.Is(err, approvals.ErrAlreadyConsumed) {
				t.Fatalf("successful change replay: %v", err)
			}
			rightsUnchanged(t, g, after)
		})
	}
}

func TestApplyOwnerUnknownCommitDoesNotOverwriteLaterChange(t *testing.T) {
	g, _ := guardStore(t)
	r, err := g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob"})
	if err != nil {
		t.Fatal(err)
	}
	approve(t, g, r)
	g.store.testApplyPhase = func(phase string) error {
		if phase == "after_commit" {
			return errors.New("injected lost commit acknowledgement")
		}
		return nil
	}
	if _, err := g.ApplyOwnerChange(ctx, r.ID, "alice", "project", "state", []string{"bob"}); err == nil {
		t.Fatal("unknown commit outcome not returned")
	}
	g.store.testApplyPhase = nil
	setOwners(t, g, "state", "alice")
	later := snapshotRights(t, g.store)
	if _, err := g.ApplyOwnerChange(ctx, r.ID, "alice", "project", "state", []string{"bob"}); !errors.Is(err, approvals.ErrAlreadyConsumed) {
		t.Fatalf("committed old change replay: %v", err)
	}
	rightsUnchanged(t, g, later)
}

func TestConsumeForRecoveryRefusedAfterStateChange(t *testing.T) {
	for _, operation := range []string{"owners", "decided"} {
		t.Run(operation, func(t *testing.T) {
			g, _ := guardStore(t)
			r, apply, later := recoveryChange(t, g, operation)
			interruptAfterConsume(t, g, r, apply)
			later()
			before := snapshotRights(t, g.store)
			if err := apply(); !errors.Is(err, ErrReconcile) || !errors.Is(err, approvals.ErrAlreadyConsumed) || !strings.Contains(err.Error(), "reconcile") {
				t.Fatalf("stale recovery error = %v", err)
			}
			rightsUnchanged(t, g, before)
		})
	}
}

func TestConsumeForRecoveryRefusedAfterExpiry(t *testing.T) {
	for _, operation := range []string{"owners", "decided"} {
		for _, stage := range []string{"before_retry", "before_commit"} {
			t.Run(operation+"/"+stage, func(t *testing.T) {
				g, clock := guardStore(t)
				r, apply, _ := recoveryChange(t, g, operation)
				interruptAfterConsume(t, g, r, apply)
				before := snapshotRights(t, g.store)
				expire := func() {
					clock.mu.Lock()
					clock.t = r.ExpiresAt
					clock.mu.Unlock()
				}
				if stage == "before_retry" {
					expire()
				} else {
					g.store.testApplyPhase = func(phase string) error {
						if phase == "before_consume" {
							expire()
						}
						return nil
					}
				}
				if err := apply(); !errors.Is(err, approvals.ErrExpired) || !strings.Contains(err.Error(), "reconcile") {
					t.Fatalf("expired recovery error = %v", err)
				}
				g.store.testApplyPhase = nil
				rightsUnchanged(t, g, before)
			})
		}
	}
}
