package cli

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/manager"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

type lifecycleTransport func(*http.Request) (*http.Response, error)

func (f lifecycleTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func cliCodexFixture(t *testing.T) (*instance.Store, instance.Instance) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAW_PATH", home)
	bin := filepath.Join(home, "codex-fixture")
	if err := os.WriteFile(bin, []byte("fixture binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EYRIE_CODEX_BINARY", bin)
	store, err := instance.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	inst := instance.Instance{ID: uuid.NewString(), Name: "cli-fixture", Framework: adapter.FrameworkCodex,
		Status: instance.StatusRunning, CreatedBy: "fixture-owner", ConfigPath: filepath.Join(home, "config.json")}
	if err := os.WriteFile(inst.ConfigPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(inst); err != nil {
		t.Fatal(err)
	}
	return store, inst
}

func TestProbeEYD1CLIStopCodexReportsSuccessWithoutStopping(t *testing.T) {
	store, inst := cliCodexFixture(t)
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	calls := 0
	http.DefaultTransport = lifecycleTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != http.MethodPost || r.URL.Path != "/api/instances/"+inst.ID+"/stop" {
			t.Fatalf("wrong lifecycle owner/key: %s %s", r.Method, r.URL)
		}
		// Model the dashboard's existing instance lifecycle route without a
		// socket. The owning process must both close admission and persist.
		a := discovery.NewAgent(adapter.DiscoveredAgent{InstanceID: inst.ID, Name: inst.Name,
			Framework: inst.Framework, ConfigPath: inst.ConfigPath})
		if err := a.Stop(r.Context()); err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateStatus(inst.ID, instance.StatusStopped); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"status":"stopped"}`)), Header: http.Header{}}, nil
	})
	if err := makeLifecycleRunner(manager.ActionStop)(&cobra.Command{}, []string{inst.Name}); err != nil {
		t.Fatal(err)
	}
	store, err := instance.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		got, err := store.Get(inst.ID)
		if err != nil || got.Status != instance.StatusStopped || got.CreatedBy != inst.CreatedBy {
			t.Fatalf("CLI reported success without persisting Stop: %+v %v", got, err)
		}
		result := discovery.Run(t.Context(), config.DefaultConfig())
		if len(result.Agents) != 1 || result.Agents[0].Alive {
			t.Fatalf("stopped fixture still admitting: %+v", result)
		}
	}
	if calls != 1 {
		t.Fatalf("dashboard dispatches = %d, want 1", calls)
	}
}

func TestCLIAdapterLifecycleUsesOwnerAndProvisionedID(t *testing.T) {
	for _, framework := range []string{adapter.FrameworkCodex, adapter.FrameworkEmbedded} {
		for _, action := range []manager.LifecycleAction{manager.ActionStart, manager.ActionRestart, manager.ActionStop} {
			t.Run(framework+"/"+string(action), func(t *testing.T) {
				store, inst := cliCodexFixture(t)
				inst.Framework = framework
				inst.Status = instance.StatusStopped
				if err := store.Save(inst); err != nil {
					t.Fatal(err)
				}
				// Stop must reach the owner even when discovery omits this binary.
				if action == manager.ActionStop {
					if err := os.Remove(os.Getenv("EYRIE_CODEX_BINARY")); err != nil {
						t.Fatal(err)
					}
				}
				old := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = old })
				calls := 0
				http.DefaultTransport = lifecycleTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					if r.Method != http.MethodPost || r.URL.Path != "/api/instances/"+inst.ID+"/"+string(action) {
						t.Fatalf("wrong lifecycle owner/key: %s %s", r.Method, r.URL)
					}
					// A concurrent rename must not redirect lifecycle to a reused name.
					if _, err := store.UpdateNames(inst.ID, "renamed-fixture", ""); err != nil {
						t.Fatal(err)
					}
					status := instance.StatusRunning
					if action == manager.ActionStop {
						status = instance.StatusStopped
					}
					if err := store.UpdateStatus(inst.ID, status); err != nil {
						t.Fatal(err)
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"status":"` + string(status) + `"}`)), Header: http.Header{}}, nil
				})
				var output bytes.Buffer
				cmd := &cobra.Command{}
				cmd.SetOut(&output)
				if err := makeLifecycleRunner(action)(cmd, []string{inst.Name}); err != nil {
					t.Fatal(err)
				}
				if calls != 1 || !strings.Contains(output.String(), "successfully") {
					t.Fatalf("missing single owner receipt: calls=%d output=%s", calls, output.String())
				}
			})
		}
	}
}

func TestCLIAdapterLifecycleRefusesUnconfirmedState(t *testing.T) {
	for _, failure := range []string{"offline", "persist-failed", "accepted", "redirect", "malformed", "wrong-state", "oversized", "remote-host", "bad-port"} {
		t.Run(failure, func(t *testing.T) {
			store, inst := cliCodexFixture(t)
			cfg := config.DefaultConfig()
			if failure == "remote-host" {
				cfg.Dashboard.Host = "192.0.2.1"
			} else if failure == "bad-port" {
				cfg.Dashboard.Port = 0
			}
			if err := config.Save(cfg); err != nil {
				t.Fatal(err)
			}
			old := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = old })
			calls := 0
			http.DefaultTransport = lifecycleTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls > 1 {
					t.Fatal("followed redirect or retried uncertain action")
				}
				code, body := http.StatusOK, `{"status":"stopped"}`
				switch failure {
				case "offline":
					return nil, errors.New("fixture offline")
				case "persist-failed":
					code = http.StatusInternalServerError
				case "accepted":
					code = http.StatusAccepted
				case "redirect":
					code = http.StatusTemporaryRedirect
				case "malformed":
					body = "not a lifecycle receipt"
				case "wrong-state":
					body = `{"status":"running"}`
				case "oversized":
					body += strings.Repeat(" ", 4096)
				}
				return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Location": []string{"http://127.0.0.1:7200/other-owner"}}}, nil
			})
			var output bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&output)
			if err := makeLifecycleRunner(manager.ActionStop)(cmd, []string{inst.Name}); err == nil || strings.Contains(output.String(), "successfully") {
				t.Fatalf("unconfirmed Stop reported success: %v output=%s", err, output.String())
			}
			if (failure == "remote-host" || failure == "bad-port") && calls != 0 {
				t.Fatal("invalid owner address dispatched a request")
			}
			got, err := store.Get(inst.ID)
			if err != nil || got.Status != instance.StatusRunning {
				t.Fatalf("CLI locally rewrote owner state: %+v %v", got, err)
			}
		})
	}
}
