package project

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"testing"
)

func TestProjectSaveRejectsSnapshotBeforeTargetWrite(t *testing.T) {
	s := &Store{dir: t.TempDir()}
	p, err := s.Create(CreateRequest{Name: "original"})
	if err != nil {
		t.Fatal(err)
	}
	stale, err := s.Get(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	b := targetFixture()
	b.ProjectID = p.ID
	if _, err := s.SetTargetBindings(p.ID, p.Revision, []TargetBinding{b}, nil); err != nil {
		t.Fatal(err)
	}
	before, err := s.Get(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	stale.Name = "edited"
	stale.TargetBindings = []TargetBinding{b}
	stale.TargetBindings[0].NativeThreadID = "stale-thread"
	// The revision must survive a restart, not depend on an in-memory cache.
	restarted := &Store{dir: s.dir}
	if err := restarted.Save(*stale); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale Save after target write: %v", err)
	}
	after, err := restarted.Get(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatal("rejected Save changed the stored project")
	}
}

func TestProjectConcurrentNameAndTargetWrites(t *testing.T) {
	for _, order := range []string{"name-first", "targets-first", "concurrent"} {
		t.Run(order, func(t *testing.T) {
			s := &Store{dir: t.TempDir()}
			p, err := s.Create(CreateRequest{Name: "original"})
			if err != nil {
				t.Fatal(err)
			}
			p.Name = "edited"
			b := targetFixture()
			b.ProjectID = p.ID
			targetStore := &Store{dir: s.dir}
			setTargets := func(revision uint64) error {
				_, err := targetStore.SetTargetBindings(p.ID, revision, []TargetBinding{b}, nil)
				return err
			}
			var saveErr, targetErr error
			switch order {
			case "name-first":
				saveErr = s.Save(*p)
				targetErr = setTargets(p.Revision)
			case "targets-first":
				targetErr = setTargets(p.Revision)
				saveErr = s.Save(*p)
			case "concurrent":
				start := make(chan struct{})
				saved, targeted := make(chan error, 1), make(chan error, 1)
				go func() { <-start; saved <- s.Save(*p) }()
				go func() { <-start; targeted <- setTargets(p.Revision) }()
				close(start)
				saveErr, targetErr = <-saved, <-targeted
			}
			if order == "name-first" && !errors.Is(targetErr, ErrConflict) {
				t.Fatalf("stale target writer did not conflict: %v", targetErr)
			}
			if order == "targets-first" && !errors.Is(saveErr, ErrConflict) {
				t.Fatalf("stale writer did not conflict: %v", saveErr)
			}
			if errors.Is(saveErr, ErrConflict) {
				fresh, err := s.Get(p.ID)
				if err != nil {
					t.Fatal(err)
				}
				fresh.Name = p.Name
				saveErr = s.Save(*fresh)
			}
			if errors.Is(targetErr, ErrConflict) {
				fresh, err := s.Get(p.ID)
				if err != nil {
					t.Fatal(err)
				}
				targetErr = setTargets(fresh.Revision)
			}
			if targetErr != nil {
				t.Fatal(targetErr)
			}
			if saveErr != nil {
				t.Fatal(saveErr)
			}
			got, err := s.Get(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			// The catalog is absent, so both the binding and derived unmapped
			// model list must survive the unrelated name edit.
			b.OfferingID, b.ModelMapping = MapConfigModel(b.Runtime, b.ConfigModel, b.OfferingID, nil)
			if got.Name != p.Name || got.Revision != 3 ||
				!reflect.DeepEqual(got.TargetBindings, []TargetBinding{b}) ||
				!reflect.DeepEqual(got.UnmappedConfigModels, []string{b.ConfigModel}) {
				t.Fatalf("unrelated edits lost: %+v", got)
			}
		})
	}
}

func TestProjectSaveSameFieldConflictOnLegacyRevision(t *testing.T) {
	s := &Store{dir: t.TempDir()}
	// A pre-revision project file decodes as revision zero.
	legacy := Project{ID: "legacy", Name: "original", Status: PStatusActive}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "revision")
	data, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path(legacy.ID), data, 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := s.Get(legacy.ID)
	if err != nil {
		t.Fatal(err)
	}
	listed, err := s.List()
	if err != nil || len(listed) != 1 {
		t.Fatalf("List: %v, %v", listed, err)
	}
	second := listed[0]
	first.Name, second.Name = "first", "second"
	if err := s.Save(*first); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(second); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale same-field write: %v", err)
	}
	got, err := s.Get(legacy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "first" || got.Revision != 1 {
		t.Fatalf("same-field conflict changed the winner: %+v", got)
	}
}

func TestProjectRosterWritesInvalidateSave(t *testing.T) {
	s := &Store{dir: t.TempDir()}
	p, err := s.Create(CreateRequest{Name: "roster"})
	if err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(string, string) error{s.AddAgent, s.RemoveAgent} {
		stale, err := s.Get(p.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := mutate(p.ID, "worker"); err != nil {
			t.Fatal(err)
		}
		if err := s.Save(*stale); !errors.Is(err, ErrConflict) {
			t.Fatalf("stale Save after roster write: %v", err)
		}
	}
}
