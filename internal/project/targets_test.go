package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
)

func TestCodexBindingIdentityFrozenByBothWritePaths(t *testing.T) {
	for _, writer := range []string{"Save", "SetTargetBindings"} {
		for _, legacy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/legacy=%v", writer, legacy), func(t *testing.T) {
				dir := t.TempDir()
				s := &Store{dir: dir}
				p, err := s.Create(CreateRequest{Name: "frozen-runtime"})
				if err != nil {
					t.Fatal(err)
				}
				home, cwd := filepath.Join(dir, "home"), filepath.Join(dir, "cwd")
				for _, path := range []string{home, cwd} {
					if err := os.Mkdir(path, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				path := filepath.Join(dir, "config.fixture")
				writeConfig := func(home string) {
					t.Helper()
					data, _ := json.Marshal(map[string]string{"codex_home": home, "cwd": cwd})
					if err := os.WriteFile(path, data, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				writeConfig(home)
				identity, err := adapter.CodexRuntimeIdentity(path)
				if err != nil {
					t.Fatal(err)
				}
				b := targetFixture()
				b.ProjectID, b.ConfigPath = p.ID, path
				b.CodexRuntimeIdentity = "caller-forged"
				if legacy {
					p.TargetBindings = []TargetBinding{b}
					p.TargetBindings[0].CodexRuntimeIdentity = ""
					data, _ := json.Marshal(p)
					if err := os.WriteFile(s.path(p.ID), data, 0o600); err != nil {
						t.Fatal(err)
					}
					identity = "" // Legacy identity cannot be recovered from current contents.
				}
				write := func(b TargetBinding) {
					t.Helper()
					var err error
					if writer == "Save" {
						p, err = s.Get(p.ID)
						if err == nil {
							p.TargetBindings = []TargetBinding{b}
							err = s.Save(*p)
							if p.TargetBindings[0].CodexRuntimeIdentity != b.CodexRuntimeIdentity {
								t.Fatal("Save mutated the caller's binding")
							}
						}
					} else {
						p, err = s.SetTargetBindings(p.ID, p.Revision, []TargetBinding{b}, []CatalogOffering{{ID: b.OfferingID, Runtime: b.Runtime, Model: b.ModelMapping.Model, ConfigAliases: []string{b.ConfigModel}}})
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				write(b)
				replacement := filepath.Join(dir, "replacement-home")
				if err := os.Mkdir(replacement, 0o700); err != nil {
					t.Fatal(err)
				}
				writeConfig(replacement)
				b.RuntimeInstanceID, b.RuntimeAlias = "replacement", "replacement"
				b.CodexRuntimeIdentity, err = adapter.CodexRuntimeIdentity(path)
				if err != nil {
					t.Fatal(err)
				}
				write(b)
				// Reload through a fresh store, with no in-memory protection cache.
				s = &Store{dir: dir}
				got, err := s.Get(p.ID)
				if err != nil || got.TargetBindings[0].CodexRuntimeIdentity != identity {
					t.Fatalf("frozen identity lost across rewrite/restart: %v", err)
				}
				// Repointing the path must not refresh the identity either.
				b.ConfigPath = filepath.Join(dir, "repointed.fixture")
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(b.ConfigPath, data, 0o600); err != nil {
					t.Fatal(err)
				}
				write(b)
				got, err = s.Get(p.ID)
				if err != nil || got.TargetBindings[0].CodexRuntimeIdentity != identity {
					t.Fatalf("repointed path refreshed frozen identity: %v", err)
				}
			})
		}
	}
}

func targetFixture() TargetBinding {
	return TargetBinding{
		AgentID: "agent-1", DisplayName: "Captain", MachineID: "machine-a",
		Runtime: "codex", RuntimeInstanceID: "runtime-1", RuntimeAlias: "native-agent",
		NativeSessionID: "project-session", NativeThreadID: "thread-1",
		ProjectID: "project-1", Role: "captain", Origin: "managed",
		AuthorAliases: []string{"registry-captain", "guest-captain"},
		OfferingID:    "offering-1", ConfigModel: "local-model",
		ModelMapping: ModelMapping{State: "mapped", Model: "exact-model"},
	}
}

func TestExternalTargetValidationAndExecution(t *testing.T) {
	b := targetFixture()
	b.Runtime, b.Origin = "external", "track-only"
	b.OfferingID, b.ModelMapping = "", ModelMapping{State: "unmapped"}
	for _, path := range []string{"", "/tmp/external/config.json"} {
		b.ConfigPath = path
		if err := b.Validate(b.ProjectID); err != nil {
			t.Fatalf("config_path %q: %v", path, err)
		}
		for _, launch := range []bool{false, true} {
			if err := b.CheckExecution(b.MachineID, launch); !errors.Is(err, ErrTargetBlocked) {
				t.Fatalf("external execution allowed: %v", err)
			}
		}
	}
	for _, origin := range []string{"managed", "discovered"} {
		b.Origin = origin
		if err := b.Validate(b.ProjectID); err == nil {
			t.Fatalf("external origin %q allowed", origin)
		}
	}
	b.Origin, b.ConfigPath = "track-only", "relative/config.json"
	if err := b.Validate(b.ProjectID); err == nil {
		t.Fatal("relative external config_path allowed")
	}
	b.Runtime, b.ConfigPath = "codex", ""
	if err := b.Validate(b.ProjectID); err == nil {
		t.Fatal("adapter target without config_path allowed")
	}
}

func TestTargetRoutingRequiresStableIDOrApprovedAlias(t *testing.T) {
	b := targetFixture()
	other := b
	other.AgentID, other.RuntimeInstanceID = "agent-2", "runtime-2"
	other.AuthorAliases = []string{"other-captain"}
	p := Project{ID: b.ProjectID, TargetBindings: []TargetBinding{b, other}}
	for _, ref := range []string{b.AgentID, "registry-captain", "GUEST-CAPTAIN"} {
		got, err := p.ResolveTarget(ref)
		if err != nil || got.AgentID != b.AgentID {
			t.Fatalf("%s: got %+v, %v", ref, got, err)
		}
	}
	for _, ref := range []string{b.DisplayName, b.RuntimeAlias, "missing", ""} {
		if _, err := p.ResolveTarget(ref); !errors.Is(err, ErrTargetMissing) {
			t.Fatalf("%s: %v", ref, err)
		}
	}
	p.TargetBindings[1].AuthorAliases = append(other.AuthorAliases, "guest-captain", b.AgentID)
	for _, ref := range []string{"guest-captain", b.AgentID} {
		if _, err := p.ResolveTarget(ref); !errors.Is(err, ErrTargetAmbiguous) {
			t.Fatalf("%s: %v", ref, err)
		}
	}
}

func TestTargetExecutionBlocksIncompleteOrUnlaunchableBindings(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(*TargetBinding)
		machine string
		launch  bool
	}{
		{"track-only wake", func(b *TargetBinding) { b.Origin = "track-only"; b.ConfigPath = "/tmp/runtime/config.json" }, "machine-a", false},
		{"track-only launch", func(b *TargetBinding) { b.Origin = "track-only"; b.ConfigPath = "/tmp/runtime/config.json" }, "machine-a", true},
		{"discovered launch", func(b *TargetBinding) { b.Origin = "discovered"; b.ConfigPath = "/tmp/runtime/config.json" }, "machine-a", true},
		{"other machine", func(*TargetBinding) {}, "machine-b", false},
		{"unmapped", func(b *TargetBinding) { b.ModelMapping = ModelMapping{State: "unmapped"} }, "machine-a", false},
		{"ambiguous model", func(b *TargetBinding) { b.ModelMapping = ModelMapping{State: "ambiguous"} }, "machine-a", false},
		{"missing session", func(b *TargetBinding) { b.NativeSessionID = "" }, "machine-a", false},
		{"missing runtime ID", func(b *TargetBinding) { b.RuntimeInstanceID = "" }, "machine-a", false},
		{"missing offering", func(b *TargetBinding) { b.OfferingID = "" }, "machine-a", false},
		{"unknown runtime", func(b *TargetBinding) { b.Runtime = "unknown" }, "machine-a", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := targetFixture()
			tc.change(&b)
			if err := b.CheckExecution(tc.machine, tc.launch); !errors.Is(err, ErrTargetBlocked) {
				t.Fatalf("execution allowed: %v", err)
			}
		})
	}
	for _, launch := range []bool{false, true} {
		if err := targetFixture().CheckExecution("machine-a", launch); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTargetModelsUseOnlyCatalogIDsAndExactAliases(t *testing.T) {
	offerings := []CatalogOffering{
		{ID: "offering-1", Runtime: "codex", Model: "exact-model", ConfigAliases: []string{"local-model"}},
		{ID: "offering-other-runtime", Runtime: "zeroclaw", Model: "exact-model", ConfigAliases: []string{"local-model"}},
	}
	for _, model := range []string{"exact-model", "local-model"} {
		id, got := MapConfigModel("codex", model, "", offerings)
		if id != "offering-1" || got.State != "mapped" || got.Model != "exact-model" {
			t.Fatalf("%s: %s %+v", model, id, got)
		}
	}
	for _, model := range []string{"exact", "LOCAL-MODEL", "new-model"} {
		_, got := MapConfigModel("codex", model, "", offerings)
		if got.State != "unmapped" || got.Model != "" {
			t.Fatalf("guessed model for %s: %+v", model, got)
		}
	}
	_, got := MapConfigModel("codex", "local-model", "missing-offering", offerings)
	if got.State != "unmapped" {
		t.Fatal("fell back from explicit offering ID")
	}
	offerings = append(offerings, CatalogOffering{ID: "offering-2", Runtime: "codex", Model: "exact-model", ConfigAliases: []string{"local-model"}})
	_, got = MapConfigModel("codex", "local-model", "", offerings)
	if got.State != "ambiguous" {
		t.Fatal("picked first of two offerings")
	}
	id, got := MapConfigModel("codex", "local-model", "offering-2", offerings)
	if id != "offering-2" || got.State != "mapped" {
		t.Fatal("explicit offering did not disambiguate")
	}
}

func TestTargetBindingsSurviveRestartAndRosterWrites(t *testing.T) {
	s := &Store{dir: t.TempDir()}
	p, err := s.Create(CreateRequest{Name: "routing-project"})
	if err != nil {
		t.Fatal(err)
	}
	b := targetFixture()
	b.ProjectID = p.ID
	u := b
	u.AgentID = "unmapped-agent"
	u.ConfigModel = "unknown-model"
	u.Role = "worker"
	bindings := []TargetBinding{b, u}
	offerings := []CatalogOffering{{ID: b.OfferingID, Runtime: b.Runtime, Model: b.ModelMapping.Model, ConfigAliases: []string{b.ConfigModel}}}
	if _, err := s.SetTargetBindings(p.ID, p.Revision, bindings, offerings); err != nil {
		t.Fatal(err)
	}
	// A new Store represents a backend restart, with no in-memory identity cache.
	restarted := &Store{dir: s.dir}
	got, err := restarted.Get(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.TargetBindings[0], b) || !reflect.DeepEqual(got.UnmappedConfigModels, []string{"unknown-model"}) {
		t.Fatalf("binding did not survive: %+v", got)
	}
	if got.OrchestratorID != "" || len(got.RoleAgentIDs) != 0 {
		t.Fatal("binding inferred a roster assignment")
	}
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := restarted.AddAgent(p.ID, "worker-runtime"); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			for {
				fresh, err := restarted.Get(p.ID)
				if err != nil {
					t.Error(err)
					return
				}
				// These fixtures intentionally replace the same map. Roster
				// writes may advance the revision between the read and write.
				_, err = restarted.SetTargetBindings(p.ID, fresh.Revision, bindings, offerings)
				if errors.Is(err, ErrConflict) {
					continue
				}
				if err != nil {
					t.Error(err)
				}
				return
			}
		}()
	}
	wg.Wait()
	got, err = restarted.Get(p.ID)
	if err != nil || len(got.TargetBindings) != 2 || len(got.RoleAgentIDs) != 1 {
		t.Fatalf("concurrent metadata lost: %+v %v", got, err)
	}
	if _, err := restarted.SetTargetBindings(p.ID, got.Revision, append(bindings, b), offerings); !errors.Is(err, ErrTargetAmbiguous) {
		t.Fatalf("duplicate stable ID: %v", err)
	}
}
