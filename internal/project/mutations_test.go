package project

import (
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestProjectFieldUpdateSameFieldConflict(t *testing.T) {
	first, second, progress := "first", "second", 25
	paused := string(PStatusPaused)
	deadline := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		update FieldUpdates
	}{
		{"name", FieldUpdates{Name: &first}},
		{"description", FieldUpdates{Description: &first}},
		{"goal", FieldUpdates{Goal: &first}},
		{"status", FieldUpdates{Status: &paused}},
		{"captain", FieldUpdates{OrchestratorID: &first}},
		{"progress", FieldUpdates{Progress: &progress}},
		{"deadline", FieldUpdates{Deadline: &deadline}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Store{dir: t.TempDir()}
			p, err := s.Create(CreateRequest{Name: "original"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.UpdateFields(*p, tc.update); err != nil {
				t.Fatal(err)
			}
			winner, err := s.Get(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			// Even resubmitting the winner's value conflicts with the stale
			// initial read. No other submitted field may be partially written.
			staleUpdate := tc.update
			if tc.name == "name" {
				staleUpdate.Goal = &second
			} else {
				staleUpdate.Name = &second
			}
			// A separate store must compare against the winner on disk too.
			staleStore := &Store{dir: s.dir}
			if _, err := staleStore.UpdateFields(*p, staleUpdate); !errors.Is(err, ErrConflict) {
				t.Fatalf("stale %s update: %v", tc.name, err)
			}
			got, err := s.Get(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, winner) {
				t.Fatalf("rejected update changed the winner: %+v", got)
			}
		})
	}
}

func TestProjectDefaultRespondentFieldUpdate(t *testing.T) {
	s := &Store{dir: t.TempDir()}
	p, err := s.Create(CreateRequest{Name: "routing"})
	if err != nil {
		t.Fatal(err)
	}
	p.OrchestratorID, p.RoleAgentIDs = "captain", []string{"worker"}
	if err := s.Save(*p); err != nil {
		t.Fatal(err)
	}
	p, err = s.Get(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	worker := "worker"
	selected, err := s.UpdateFields(*p, FieldUpdates{DefaultRespondentID: &worker})
	if err != nil || selected.DefaultRespondentID != worker {
		t.Fatalf("select worker: %+v, %v", selected, err)
	}
	captain := "captain"
	if _, err := s.UpdateFields(*p, FieldUpdates{DefaultRespondentID: &captain}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale selection overwrote the winner: %v", err)
	}
	// A roster change after the handler's read must be checked under the write lock.
	if _, err := s.RemoveAgents(p.ID, []string{worker}); err != nil {
		t.Fatal(err)
	}
	name := "must not persist"
	if _, err := s.UpdateFields(*selected, FieldUpdates{Name: &name, DefaultRespondentID: &worker}); !errors.Is(err, ErrConflict) {
		t.Fatalf("removed worker selected from stale read: %v", err)
	}
	fresh, err := s.Get(p.ID)
	if err != nil || fresh.Name != "routing" || fresh.DefaultRespondentID != "" {
		t.Fatalf("rejected update changed project: %+v, %v", fresh, err)
	}
	// The default itself can be unchanged while the requested member disappeared.
	stale := *fresh
	stale.RoleAgentIDs = []string{worker}
	if _, err := s.UpdateFields(stale, FieldUpdates{Name: &name, DefaultRespondentID: &worker}); !errors.Is(err, ErrConflict) {
		t.Fatalf("removed member with unchanged default accepted: %v", err)
	}
	newCaptain := "new-captain"
	selected, err = s.UpdateFields(*fresh, FieldUpdates{OrchestratorID: &newCaptain, DefaultRespondentID: &newCaptain})
	if err != nil || selected.OrchestratorID != newCaptain || selected.DefaultRespondentID != newCaptain {
		t.Fatalf("atomic captain and selection update: %+v, %v", selected, err)
	}
	replacement := "replacement"
	selected, err = s.UpdateFields(*selected, FieldUpdates{OrchestratorID: &replacement})
	if err != nil || selected.DefaultRespondentID != "" {
		t.Fatalf("captain replacement retained removed default: %+v, %v", selected, err)
	}
}

func TestProjectFieldUpdateConcurrentNameAndBindings(t *testing.T) {
	for _, order := range []string{"name-first", "bindings-first", "concurrent"} {
		t.Run(order, func(t *testing.T) {
			s := &Store{dir: t.TempDir()}
			p, err := s.Create(CreateRequest{Name: "original"})
			if err != nil {
				t.Fatal(err)
			}
			name := "edited"
			b := targetFixture()
			b.ProjectID = p.ID
			editName := func() error {
				_, err := s.UpdateFields(*p, FieldUpdates{Name: &name})
				return err
			}
			// Separate stores share EY-P5's directory-wide write lock.
			bindingStore := &Store{dir: s.dir}
			editBindings := func(revision uint64) error {
				_, err := bindingStore.SetTargetBindings(p.ID, revision, []TargetBinding{b}, nil)
				return err
			}
			var nameErr, bindingErr error
			switch order {
			case "name-first":
				nameErr, bindingErr = editName(), editBindings(p.Revision)
			case "bindings-first":
				bindingErr, nameErr = editBindings(p.Revision), editName()
			case "concurrent":
				start := make(chan struct{})
				named, bound := make(chan error, 1), make(chan error, 1)
				go func() { <-start; named <- editName() }()
				go func() { <-start; bound <- editBindings(p.Revision) }()
				close(start)
				nameErr, bindingErr = <-named, <-bound
			}
			if order == "name-first" && !errors.Is(bindingErr, ErrConflict) {
				t.Fatalf("stale binding writer did not conflict: %v", bindingErr)
			}
			if errors.Is(bindingErr, ErrConflict) {
				fresh, err := bindingStore.Get(p.ID)
				if err != nil {
					t.Fatal(err)
				}
				// This fixture intentionally reapplies its map after reviewing
				// the intervening name edit. Production callers must also review.
				bindingErr = editBindings(fresh.Revision)
			}
			if nameErr != nil || bindingErr != nil {
				t.Fatalf("name: %v, bindings: %v", nameErr, bindingErr)
			}
			got, err := s.Get(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			b.OfferingID, b.ModelMapping = MapConfigModel(b.Runtime, b.ConfigModel, b.OfferingID, nil)
			if got.Name != name || got.Revision != p.Revision+2 ||
				!reflect.DeepEqual(got.TargetBindings, []TargetBinding{b}) ||
				!reflect.DeepEqual(got.UnmappedConfigModels, []string{b.ConfigModel}) {
				t.Fatalf("lost concurrent changes: %+v", got)
			}
		})
	}
}

func TestLinkCaptainConcurrentCreation(t *testing.T) {
	s := &Store{dir: t.TempDir()}
	p, err := s.Create(CreateRequest{Name: "captain race"})
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, id := range []string{"first", "second"} {
		wg.Go(func() {
			<-start
			results <- s.LinkCaptain(p.ID, "", id)
		})
	}
	close(start)
	wg.Wait()
	close(results)
	successes, conflicts := 0, 0
	for err := range results {
		if err == nil {
			successes++
		} else if errors.Is(err, ErrConflict) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	got, err := s.Get(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if successes != 1 || conflicts != 1 || got.Revision != p.Revision+1 ||
		(got.OrchestratorID != "first" && got.OrchestratorID != "second") {
		t.Fatalf("captain race: successes %d, conflicts %d, project %+v", successes, conflicts, got)
	}
	if err := s.Save(*p); !errors.Is(err, ErrConflict) {
		t.Fatalf("captain link did not invalidate snapshot: %v", err)
	}
	if err := s.LinkCaptain(p.ID, got.OrchestratorID, got.OrchestratorID); err != nil {
		t.Fatal(err)
	}
	after, err := s.Get(p.ID)
	if err != nil || !reflect.DeepEqual(got, after) {
		t.Fatalf("repeated link changed project: %+v, %v", after, err)
	}
}

func TestProjectFieldCleanupInvalidatesSnapshots(t *testing.T) {
	for _, mode := range []string{"reset", "delete"} {
		t.Run(mode, func(t *testing.T) {
			s := &Store{dir: t.TempDir()}
			p, err := s.Create(CreateRequest{Name: "cleanup"})
			if err != nil {
				t.Fatal(err)
			}
			p.OrchestratorID, p.RoleAgentIDs = "removed", []string{"removed", "concurrent-worker"}
			if err := s.Save(*p); err != nil {
				t.Fatal(err)
			}
			stale, err := s.Get(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			cleanup := func() error {
				if mode == "delete" {
					return s.ClearInstanceReferences(p.ID, "removed")
				}
				_, err := s.RemoveAgents(p.ID, []string{"removed"})
				return err
			}
			if err := cleanup(); err != nil {
				t.Fatal(err)
			}
			if err := s.Save(*stale); !errors.Is(err, ErrConflict) {
				t.Fatalf("stale snapshot could restore cleared references: %v", err)
			}
			got, err := s.Get(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantCaptain := "removed"
			if mode == "delete" {
				wantCaptain = ""
			}
			if got.OrchestratorID != wantCaptain || got.Revision != stale.Revision+1 ||
				!reflect.DeepEqual(got.RoleAgentIDs, []string{"concurrent-worker"}) {
				t.Fatalf("cleanup fields: %+v", got)
			}
			if err := cleanup(); err != nil {
				t.Fatal(err)
			}
			afterNoop, err := s.Get(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, afterNoop) {
				t.Fatal("repeated cleanup changed the project")
			}
		})
	}
}

func TestDefaultRespondentFollowsMembershipMutations(t *testing.T) {
	for _, tc := range []struct {
		name, selected, want string
		keepOldCaptain       bool
		mutate               func(*Store, *Project) error
	}{
		{"reset worker", "worker", "", false, func(s *Store, p *Project) error {
			_, err := s.RemoveAgents(p.ID, []string{"worker"})
			return err
		}},
		{"remove worker", "worker", "", false, func(s *Store, p *Project) error {
			return s.RemoveAgent(p.ID, "worker")
		}},
		{"delete worker", "worker", "", false, func(s *Store, p *Project) error {
			return s.ClearInstanceReferences(p.ID, "worker")
		}},
		{"delete captain", "captain", "", false, func(s *Store, p *Project) error {
			return s.ClearInstanceReferences(p.ID, "captain")
		}},
		{"link captain", "captain", "", false, func(s *Store, p *Project) error {
			return s.LinkCaptain(p.ID, "captain", "new-captain")
		}},
		{"save captain", "captain", "", false, func(s *Store, p *Project) error {
			p.OrchestratorID = "new-captain"
			return s.Save(*p)
		}},
		{"preserve worker on captain replacement", "worker", "worker", false, func(s *Store, p *Project) error {
			return s.LinkCaptain(p.ID, "captain", "new-captain")
		}},
		{"preserve former captain still in roster", "captain", "captain", true, func(s *Store, p *Project) error {
			return s.LinkCaptain(p.ID, "captain", "new-captain")
		}},
		{"preserve captain during reset", "captain", "captain", true, func(s *Store, p *Project) error {
			_, err := s.RemoveAgents(p.ID, []string{"captain", "worker"})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Store{dir: t.TempDir()}
			p, err := s.Create(CreateRequest{Name: "respondent cleanup"})
			if err != nil {
				t.Fatal(err)
			}
			p.OrchestratorID, p.RoleAgentIDs, p.DefaultRespondentID = "captain", []string{"worker"}, tc.selected
			if tc.keepOldCaptain {
				p.RoleAgentIDs = append(p.RoleAgentIDs, "captain")
			}
			if err := s.Save(*p); err != nil {
				t.Fatal(err)
			}
			p, err = s.Get(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			stale := *p
			if err := tc.mutate(s, p); err != nil {
				t.Fatal(err)
			}
			got, err := s.Get(p.ID)
			if err != nil || got.DefaultRespondentID != tc.want {
				t.Fatalf("respondent after mutation: %+v, %v; want %q", got, err, tc.want)
			}
			if err := s.Save(stale); !errors.Is(err, ErrConflict) {
				t.Fatalf("stale save could restore removed respondent: %v", err)
			}
		})
	}
}

func TestDefaultRespondentCleanupConcurrentSave(t *testing.T) {
	s := &Store{dir: t.TempDir()}
	other := &Store{dir: s.dir}
	p, err := s.Create(CreateRequest{Name: "respondent race"})
	if err != nil {
		t.Fatal(err)
	}
	p.OrchestratorID, p.RoleAgentIDs, p.DefaultRespondentID = "captain", []string{"worker"}, "worker"
	if err := s.Save(*p); err != nil {
		t.Fatal(err)
	}
	p, err = s.Get(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Go(func() {
		<-start
		_, err := other.RemoveAgents(p.ID, []string{"worker"})
		results <- err
	})
	wg.Go(func() {
		<-start
		snapshot := *p
		snapshot.Name = "concurrent rename"
		results <- s.Save(snapshot)
	})
	close(start)
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil && !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
	}
	got, err := s.Get(p.ID)
	if err != nil || len(got.RoleAgentIDs) != 0 || got.DefaultRespondentID != "" || got.OrchestratorID != "captain" {
		t.Fatalf("concurrent save restored removed respondent: %+v, %v", got, err)
	}
}
