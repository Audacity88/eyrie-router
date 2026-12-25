package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func frunPrivacyHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("EYRIE_DEVELOPMENT_MESH_DIR", "")
	t.Setenv("EYRIE_AGENT_MESH_DIR", "")
	t.Chdir(home)
	return home
}

func frunPrivacyRoom(t *testing.T) commandRoomResponse {
	t.Helper()
	rec := httptest.NewRecorder()
	(&Server{}).handleCommandRoom(rec, httptest.NewRequest(http.MethodGet, "/api/command-room", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var room commandRoomResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &room); err != nil {
		t.Fatal(err)
	}
	return room
}

func frunPrivacyRoot(t *testing.T, want string) {
	t.Helper()
	got, err := locateCommandRoomDevelopmentMeshRoot()
	if err != nil || got != want {
		t.Fatalf("root = %q, %v; want %q", got, err, want)
	}
}

func frunPrivacySeed(t *testing.T, root string) {
	t.Helper()
	writeTestFile(t, filepath.Join(root, "inboxes", "worker.yaml"), `notices:
  - id: pr-6398-eyrie
    title: Eyrie PR 6398
    status: open
`)
}

func TestFRUNPrivacyDefaultRootAndEmptyAPI(t *testing.T) {
	home := frunPrivacyHome(t)
	// CLAW_PATH affects framework installations, never Eyrie's mesh default.
	t.Setenv("CLAW_PATH", filepath.Join(home, "frameworks"))
	root := filepath.Join(home, ".eyrie", "agent-mesh")
	frunPrivacyRoot(t, root)
	room := frunPrivacyRoom(t)
	if room.DevelopmentMesh != nil || room.Mesh.Available || room.Board != nil || len(room.RuntimeRegistry) != 0 {
		t.Fatalf("fresh install loaded data: %#v", room)
	}
	if !hasCommandRoomDataSource(room.DataSources, "development mesh", root, "missing") {
		t.Fatalf("missing root not reported: %#v", room.DataSources)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	room = frunPrivacyRoom(t)
	dev := room.DevelopmentMesh
	if dev == nil || dev.Root != root || dev.Status != "available-empty" || len(dev.Assignments)+len(dev.WorkItems)+len(dev.RuntimeSmokes)+len(dev.ProjectControls) != 0 {
		t.Fatalf("empty directory = %#v", dev)
	}
	// Resolution is independent of presence; only the selected root is read.
	frunPrivacySeed(t, root)
	room = frunPrivacyRoom(t)
	if room.DevelopmentMesh == nil || len(room.DevelopmentMesh.Assignments) != 1 {
		t.Fatalf("default root data = %#v", room.DevelopmentMesh)
	}
}

func TestFRUNPrivacyEnvOverrideWins(t *testing.T) {
	home := frunPrivacyHome(t)
	writeTestFile(t, filepath.Join(home, ".eyrie", "config.toml"), "[command_room]\nmesh_dir = '~/configured'\n")
	frunPrivacySeed(t, filepath.Join(home, "configured"))
	root := filepath.Join(home, "override")
	frunPrivacySeed(t, root)
	t.Setenv("EYRIE_DEVELOPMENT_MESH_DIR", "  ~/override/../override  ")
	frunPrivacyRoot(t, root)
	dev := frunPrivacyRoom(t).DevelopmentMesh
	if dev == nil || dev.Root != root || len(dev.Assignments) != 1 || dev.Assignments[0].SourcePath != filepath.Join(root, "inboxes", "worker.yaml") {
		t.Fatalf("override mesh = %#v", dev)
	}
}

func TestFRUNPrivacyConfigRoot(t *testing.T) {
	for _, setting := range []string{"~/configured", "~", ""} {
		t.Run(setting, func(t *testing.T) {
			home := frunPrivacyHome(t)
			t.Setenv("CLAW_PATH", filepath.Join(home, "frameworks"))
			root := filepath.Join(home, "configured")
			if setting == "~" {
				root = home
			} else if setting == "" {
				root = filepath.Join(home, ".eyrie", "agent-mesh")
			}
			writeTestFile(t, filepath.Join(home, ".eyrie", "config.toml"), "[command_room]\nmesh_dir = '"+setting+"'\n")
			frunPrivacySeed(t, root)
			frunPrivacyRoot(t, root)
			dev := frunPrivacyRoom(t).DevelopmentMesh
			if dev == nil || dev.Root != root || len(dev.Assignments) != 1 {
				t.Fatalf("configured mesh = %#v", dev)
			}
		})
	}
}

func TestFRUNPrivacyNoImplicitDevelopmentDiscovery(t *testing.T) {
	home := frunPrivacyHome(t)
	legacyRoot := filepath.Join(home, "Development", "Codex", "agent-mesh")
	frunPrivacySeed(t, legacyRoot)
	cwd := filepath.Join(legacyRoot, "nested")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	// The sole default candidate is under this HOME, even when absent. No
	// existence-based candidates, including another user's home, are consulted.
	frunPrivacyRoot(t, filepath.Join(home, ".eyrie", "agent-mesh"))
	if dev := frunPrivacyRoom(t).DevelopmentMesh; dev != nil {
		t.Fatalf("implicitly discovered mesh: %#v", dev)
	}
}

func TestFRUNPrivacyNoImplicitManifestDiscovery(t *testing.T) {
	for _, layout := range []string{"Development/Codex/agent-mesh", "project/docs/agent-mesh"} {
		t.Run(layout, func(t *testing.T) {
			home := frunPrivacyHome(t)
			root := filepath.Join(home, filepath.FromSlash(layout))
			inbox := filepath.Join(root, "inboxes", "worker.yaml")
			registry := filepath.Join(projectMeshOwnerRoot(root), "docs", "runtime-registry")
			frunPrivacySeed(t, root)
			writeTestFile(t, filepath.Join(root, "manifest.yaml"), `project: private-ancestor-data
owner: private-ancestor-data
channels:
  parent_inbox: "`+inbox+`"
  runtime_registry: "`+registry+`"
`)
			writeTestFile(t, filepath.Join(projectMeshOwnerRoot(root), "status", "eyrie-command-board.json"), `{"items":[{"id":"private-ancestor-data"}]}`)
			writeTestFile(t, filepath.Join(registry, "worker.yaml"), "runtime_id: private-ancestor-data\n")
			cwd := filepath.Join(root, "nested")
			if layout == "project/docs/agent-mesh" {
				cwd = filepath.Join(home, "project", "nested")
			}
			if err := os.MkdirAll(cwd, 0o755); err != nil {
				t.Fatal(err)
			}
			t.Chdir(cwd)
			frunPrivacyRoot(t, filepath.Join(home, ".eyrie", "agent-mesh"))
			room := frunPrivacyRoom(t)
			if room.Mesh.Available || room.Mesh.Root != "" || room.Board != nil || len(room.RuntimeRegistry) != 0 || room.DevelopmentMesh != nil || len(room.ZeroClawAgents) != 0 {
				t.Fatalf("implicitly discovered ancestor data: %#v", room)
			}
			body, err := json.Marshal(room)
			if err != nil || strings.Contains(string(body), root) || strings.Contains(string(body), "private-ancestor-data") {
				t.Fatalf("ancestor data leaked in command room response: %s, %v", body, err)
			}
			for _, source := range room.DataSources {
				if source.Status != "missing" || strings.HasPrefix(source.Path, root) {
					t.Fatalf("ancestor data source: %#v", source)
				}
			}
			rec := httptest.NewRecorder()
			(&Server{}).handleMeshStatus(rec, httptest.NewRequest(http.MethodGet, "/api/mesh/status", nil))
			var mesh meshStatusResponse
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &mesh) != nil || mesh.Available || mesh.Root != "" || strings.Contains(rec.Body.String(), "private-ancestor-data") {
				t.Fatalf("mesh status discovered ancestor: %d %s", rec.Code, rec.Body.String())
			}
			// Prove the fixture is readable when explicitly selected, including
			// the board and runtime data that must stay absent above.
			t.Setenv("EYRIE_AGENT_MESH_DIR", root)
			room = frunPrivacyRoom(t)
			if !room.Mesh.Available || len(room.Mesh.Inboxes) != 1 || room.Board == nil || len(room.Board.Items) != 1 || len(room.RuntimeRegistry) != 1 {
				t.Fatalf("explicit ancestor mesh not loaded: %#v", room)
			}
		})
	}
}

func TestFRUNPrivacyMissingExplicitRootNeverFallsBack(t *testing.T) {
	for _, source := range []string{"config", "env"} {
		t.Run(source, func(t *testing.T) {
			home := frunPrivacyHome(t)
			frunPrivacySeed(t, filepath.Join(home, ".eyrie", "agent-mesh"))
			frunPrivacySeed(t, filepath.Join(home, "Development", "Codex", "agent-mesh"))
			missing := filepath.Join(home, "missing")
			if source == "config" {
				writeTestFile(t, filepath.Join(home, ".eyrie", "config.toml"), "[command_room]\nmesh_dir = '~/missing'\n")
			} else {
				t.Setenv("EYRIE_DEVELOPMENT_MESH_DIR", missing)
			}
			frunPrivacyRoot(t, missing)
			room := frunPrivacyRoom(t)
			if room.DevelopmentMesh != nil || !hasCommandRoomDataSource(room.DataSources, "development mesh", missing, "missing") {
				t.Fatalf("missing explicit root fell back: %#v", room)
			}
		})
	}
}

func TestFRUNPrivacyInvalidConfigDoesNotSelectAnotherRoot(t *testing.T) {
	home := frunPrivacyHome(t)
	writeTestFile(t, filepath.Join(home, ".eyrie", "config.toml"), "[command_room\n")
	if root, err := locateCommandRoomDevelopmentMeshRoot(); err == nil || root != "" {
		t.Fatalf("invalid config resolved to %q, %v", root, err)
	}
	// An explicit environment path does not need a readable TOML config.
	root := filepath.Join(home, "override")
	t.Setenv("EYRIE_DEVELOPMENT_MESH_DIR", root)
	frunPrivacyRoot(t, root)
}
