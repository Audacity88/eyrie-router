package server

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/manager"
)

func TestInactiveNonCodexCleanupWithMissingExecutable(t *testing.T) {
	for _, framework := range []string{adapter.FrameworkHermes, adapter.FrameworkPicoClaw} {
		for _, route := range []string{"delete", "reset"} {
			for _, evidence := range []string{"created", "stopped", "running", "live-pid", "pid-file-live", "process-match", "probe-error", "probe-output", "probe-missing", "invalid-pid", "relative-config", "tilde-config", "stop-failed"} {
				t.Run(framework+"/"+route+"/"+evidence, func(t *testing.T) {
					s, inst, path := codexDeleteFixture(t, route)
					// Keep reset's unrelated discovery cycle from rewriting the
					// fixture's lifecycle before the destruction eligibility check.
					s.mux = http.NewServeMux()
					s.mux.HandleFunc("DELETE /api/instances/{id}", s.handleDeleteInstance)
					s.mux.HandleFunc("POST /api/projects/{id}/reset", func(w http.ResponseWriter, r *http.Request) {
						s.resetProject(w, r, func(context.Context) discovery.Result { return discovery.Result{} }, manager.ExecuteWithConfig)
					})
					inst.Framework, inst.Status = framework, instance.StatusStopped
					switch evidence {
					case "created":
						inst.Status = instance.StatusCreated
					case "running":
						inst.Status = instance.StatusRunning
					case "live-pid":
						inst.PID = os.Getpid() // Signal 0 never stops this process.
					case "pid-file-live":
						if err := os.WriteFile(filepath.Join(filepath.Dir(inst.ConfigPath), "gateway.pid"), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
							t.Fatal(err)
						}
					case "invalid-pid":
						if err := os.WriteFile(filepath.Join(filepath.Dir(inst.ConfigPath), "gateway.pid"), []byte("invalid fixture"), 0o600); err != nil {
							t.Fatal(err)
						}
					case "relative-config":
						inst.ConfigPath = "relative-fixture.json"
					case "tilde-config":
						inst.ConfigPath = "~/fixture.json"
					}
					if err := s.instanceStore.Save(inst); err != nil {
						t.Fatal(err)
					}
					// Shadow all real framework executables. An absent interpreter
					// produces ENOENT without invoking a framework or live service.
					binDir := filepath.Join(os.Getenv("HOME"), ".local", "bin")
					if err := os.MkdirAll(binDir, 0o700); err != nil {
						t.Fatal(err)
					}
					binary := "#!" + filepath.Join(binDir, "absent-interpreter") + "\n"
					if evidence == "stop-failed" {
						binary = "#!/bin/sh\nexit 1\n"
					}
					if err := os.WriteFile(filepath.Join(binDir, framework), []byte(binary), 0o700); err != nil {
						t.Fatal(err)
					}
					probe := "#!/bin/sh\nexit 1\n"
					if evidence == "process-match" {
						probe = "#!/bin/sh\nprintf '123\\n'\nexit 0\n"
					} else if evidence == "probe-error" {
						probe = "#!/bin/sh\nexit 2\n"
					} else if evidence == "probe-output" {
						probe = "#!/bin/sh\nprintf 'uncertain\\n'\nexit 1\n"
					}
					if evidence != "probe-missing" {
						if err := os.WriteFile(filepath.Join(binDir, "pgrep"), []byte(probe), 0o700); err != nil {
							t.Fatal(err)
						}
					}
					t.Setenv("PATH", binDir)
					if err := manager.ExecuteWithConfig(t.Context(), framework, inst.ConfigPath, manager.ActionStop); evidence != "stop-failed" && !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("fixture did not produce missing executable: %v", err)
					}
					w := runCodexDeleteRoute(s, path)
					wantCode := http.StatusInternalServerError
					inactive := evidence == "created" || evidence == "stopped"
					if inactive {
						wantCode = http.StatusOK
					}
					if w.Code != wantCode {
						t.Fatalf("cleanup: HTTP %d %s, want %d", w.Code, w.Body.String(), wantCode)
					}
					_, err := s.instanceStore.Get(inst.ID)
					if inactive && !errors.Is(err, instance.ErrNotFound) || !inactive && err != nil {
						t.Fatalf("unexpected metadata removal: %v", err)
					}
					projects, err := s.projectStore.List()
					if err != nil || len(projects) != 1 {
						t.Fatalf("fixture project: %+v %v", projects, err)
					}
					wantRefs := 1
					if inactive {
						wantRefs = 0
					}
					if len(projects[0].RoleAgentIDs) != wantRefs {
						t.Fatalf("unexpected roster cleanup: %+v", projects[0].RoleAgentIDs)
					}
				})
			}
		}
	}
}

func TestCleanupProcessPatternMatchesExactConfig(t *testing.T) {
	pattern, err := regexp.CompilePOSIX(configProcessPattern("/tmp/fixture [a]+/config.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range []string{
		`picoclaw gateway --config /tmp/fixture [a]+/config.json`,
		`hermes gateway start --config '/tmp/fixture [a]+/config.json'`,
		`hermes gateway --config="/tmp/fixture [a]+/config.json"`,
	} {
		if !pattern.MatchString(args) {
			t.Errorf("missed scoped runtime: %s", args)
		}
	}
	for _, args := range []string{
		`picoclaw gateway --config /other/tmp/fixture [a]+/config.json`,
		`picoclaw gateway --config /tmp/fixture [a]+/config.json.sibling`,
		`picoclaw gateway --config /tmp/fixture aaaa/config.json`,
	} {
		if pattern.MatchString(args) {
			t.Errorf("matched another config: %s", args)
		}
	}
}
