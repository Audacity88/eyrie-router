package config

import (
	"path/filepath"
	"testing"
)

func TestHiddenIdentityMigration(t *testing.T) {
	hs := &HiddenStore{path: filepath.Join(t.TempDir(), "hidden.json"), data: map[string][]string{
		"zeroclaw": {"old", "both"}, "discovered-one": {"new", "both"},
	}}
	if err := hs.MigrateAgent("zeroclaw", "discovered-one"); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"old", "new", "both"} {
		if !hs.IsHidden("discovered-one", key) || hs.IsHidden("zeroclaw", key) {
			t.Fatal("migration lost a record or left the legacy key active")
		}
	}
	if err := hs.Unhide("discovered-one", "old"); err != nil {
		t.Fatal(err)
	}
	if err := hs.MigrateAgent("zeroclaw", "discovered-one"); err != nil {
		t.Fatal(err)
	}
	loaded := &HiddenStore{path: hs.path, data: make(map[string][]string)}
	if err := loaded.load(); err != nil {
		t.Fatal(err)
	}
	if loaded.IsHidden("discovered-one", "old") || !loaded.IsHidden("discovered-one", "new") {
		t.Fatal("unhide was undone after repeat migration or reload")
	}
}

func TestHiddenIdentityMigrationSaveFailurePreservesRecords(t *testing.T) {
	hs := &HiddenStore{path: t.TempDir(), data: map[string][]string{"native": {"old"}, "stable": {"new"}}}
	if err := hs.MigrateAgent("native", "stable"); err == nil {
		t.Fatal("expected failure writing over a directory")
	}
	if !hs.IsHidden("native", "old") || !hs.IsHidden("stable", "new") || hs.IsHidden("stable", "old") {
		t.Fatal("failed migration modified in-memory records")
	}
}
