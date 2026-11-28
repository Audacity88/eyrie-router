package discovery

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/config"
)

func TestDiscoveredConfigIDsStableAndDistinct(t *testing.T) {
	dir := t.TempDir()
	paths := []string{filepath.Join(dir, "legacy-a", "config.toml"), filepath.Join(dir, "legacy-b", "config.toml")}
	for _, path := range paths {
		if err := os.MkdirAll(filepath.Join(filepath.Dir(path), "workspace"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("[gateway]\nport = 42617\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(path), "workspace", "IDENTITY.md"), []byte("Name: Same Name\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A harmless stub satisfies the installed-binary filter without executing it.
	if err := os.WriteFile(filepath.Join(dir, "zeroclaw"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("HOME", dir)
	first, again := scanConfigFiles(paths), scanConfigFiles([]string{paths[1], paths[0]})
	if len(first) != 2 || len(again) != 2 {
		t.Fatalf("scan counts: %d, %d", len(first), len(again))
	}
	if first[0].InstanceID == "" || first[0].InstanceID == first[1].InstanceID {
		t.Fatal("distinct legacy locations did not receive distinct IDs")
	}
	for i, d := range first {
		if d.InstanceID != again[1-i].InstanceID || d.Name != "zeroclaw" || d.DisplayName != "Same Name" || ManagedInstance(d) {
			t.Fatal("scan order changed identity or discovery changed a native/display name")
		}
		if NewAgent(d).ID() != d.InstanceID {
			t.Fatal("adapter discarded the instance identity")
		}
	}
	// Use identity strings as inert token fixtures. Cancellation prevents any
	// health request from reaching a daemon while exercising the full lookup.
	store, err := config.NewTokenStore()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range first {
		if err := store.Set(d.InstanceID, d.InstanceID); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Set("zeroclaw", "legacy-name-fixture"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cfg := config.Config{Discovery: config.DiscoveryConfig{ConfigPaths: paths}}
	observed := Observe(ctx, cfg)
	if len(observed.Agents) != 2 {
		t.Fatal("token lookup lost a discovered config")
	}
	for _, ar := range observed.Agents {
		if ar.Agent.Token != ar.Agent.InstanceID {
			t.Fatal("same-name configs shared a token or discarded their stable token key")
		}
	}
	if err := store.Set(first[1].InstanceID, ""); err != nil {
		t.Fatal(err)
	}
	missing := Observe(ctx, cfg)
	if len(missing.Agents) != 2 || missing.Agents[1].Agent.Token != "" {
		t.Fatal("missing stable token inherited an ambiguous legacy name token")
	}
	if err := WriteIdentityName(paths[0], "Renamed"); err != nil {
		t.Fatal(err)
	}
	if renamed := scanConfigFiles(paths); renamed[0].InstanceID != first[0].InstanceID || renamed[0].DisplayName != "Renamed" {
		t.Fatal("display rename changed identity")
	}
	link := filepath.Join(dir, "alias.toml")
	if err := os.Symlink(paths[0], link); err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(cwd, paths[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, relative, filepath.Dir(paths[0]) + "/../legacy-a/config.toml"} {
		if ConfigInstanceID(path) != first[0].InstanceID {
			t.Fatal("equivalent config spelling changed identity")
		}
	}
	if got := scanConfigFiles([]string{link, paths[0], relative}); len(got) != 1 || got[0].InstanceID != first[0].InstanceID {
		t.Fatal("one config was discovered multiple times through aliases")
	}
}

func TestDiscoveredLookupRejectsDuplicateNames(t *testing.T) {
	r := Result{Agents: []AgentResult{
		{Agent: adapter.DiscoveredAgent{Name: "zeroclaw", DisplayName: "Same Name", InstanceID: "one"}, Alive: false},
		{Agent: adapter.DiscoveredAgent{Name: "zeroclaw", DisplayName: "Same Name", InstanceID: "two"}, Alive: true},
	}}
	if _, err := r.Find("zeroclaw"); !errors.Is(err, ErrAgentAmbiguous) {
		t.Fatalf("duplicate name routed: %v", err)
	}
	for _, id := range []string{"one", "two"} {
		got, err := r.Find(id)
		if err != nil || got.Agent.InstanceID != id {
			t.Fatalf("instance lookup failed: %v", err)
		}
	}
	if _, err := r.Find("Same Name"); !errors.Is(err, ErrAgentNotFound) {
		t.Fatal("display name became a routing alias")
	}
	r.Agents[0].Agent.Name = "two"
	if _, err := r.Find("two"); !errors.Is(err, ErrAgentAmbiguous) {
		t.Fatal("ID/name collision silently preferred a row")
	}
}

func TestDiscoveredAdaptersRetainIdentity(t *testing.T) {
	for _, framework := range []string{adapter.FrameworkZeroClaw, adapter.FrameworkOpenClaw, adapter.FrameworkPicoClaw, adapter.FrameworkHermes, adapter.FrameworkCodex, adapter.FrameworkEmbedded} {
		t.Run(framework, func(t *testing.T) {
			d := adapter.DiscoveredAgent{Name: "same-name", Framework: framework, InstanceID: "managed-one", ConfigPath: filepath.Join(t.TempDir(), "config.json")}
			first := NewAgent(d)
			d.InstanceID = "managed-two"
			if NewAgent(d).ID() == first.ID() {
				t.Fatal("duplicate names share adapter identity")
			}
			d.InstanceID, d.Name = "managed-one", "renamed"
			if NewAgent(d).ID() != first.ID() || !ManagedInstance(d) {
				t.Fatal("managed ID changed after rename")
			}
		})
	}
}
