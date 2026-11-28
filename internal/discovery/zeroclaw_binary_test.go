package discovery

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/instance"
)

func TestZeroClawDiscoveryBinaryOverride(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAW_PATH", "")
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	override := filepath.Join(binDir, "reviewed-instance-build")
	if err := os.WriteFile(override, []byte("fixture executable; must not be invoked\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.ZeroClawBinaryEnv, override)
	if _, err := exec.LookPath("zeroclaw"); err == nil {
		t.Fatal("override-only fixture unexpectedly has zeroclaw on PATH")
	}

	store, err := instance.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(home, "config.toml")
	if err := os.WriteFile(configPath, []byte("[gateway]\nhost = \"127.0.0.1\"\nport = 42617\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inst := instance.Instance{
		ID: "override-instance", Name: "fixture-instance", Framework: adapter.FrameworkZeroClaw,
		ConfigPath: configPath, Status: instance.StatusStopped,
	}
	if err := store.Save(inst); err != nil {
		t.Fatal(err)
	}

	assertDiscovered := func(t *testing.T, want bool) {
		t.Helper()
		if got := frameworkBinaryExists(adapter.FrameworkZeroClaw); got != want {
			t.Fatalf("framework availability = %v, want %v", got, want)
		}
		legacy := scanConfigFiles([]string{configPath})
		provisioned := scanInstances()
		if !want {
			if len(legacy) != 0 || len(provisioned) != 0 {
				t.Fatalf("invalid override exposed legacy=%d provisioned=%d agents", len(legacy), len(provisioned))
			}
			return
		}
		if len(legacy) != 1 || legacy[0].Framework != adapter.FrameworkZeroClaw {
			t.Fatalf("override-only legacy config was not discovered: %v", legacy)
		}
		if len(provisioned) != 1 || provisioned[0].InstanceID != inst.ID || provisioned[0].Name != inst.Name {
			t.Fatalf("override-only provisioned instance was not discovered: %v", provisioned)
		}
	}
	assertDiscovered(t, true)

	// A PATH installation must not hide an invalid explicit build selection.
	if err := os.WriteFile(filepath.Join(binDir, "zeroclaw"), []byte("fixture executable; must not be invoked\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("zeroclaw"); err != nil {
		t.Fatalf("PATH fallback fixture is unavailable: %v", err)
	}
	nonExecutable := filepath.Join(binDir, "not-executable")
	if err := os.WriteFile(nonExecutable, []byte("fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"missing":        filepath.Join(binDir, "missing"),
		"relative":       "reviewed-instance-build",
		"non-executable": nonExecutable,
		"directory":      binDir,
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(config.ZeroClawBinaryEnv, path)
			assertDiscovered(t, false)
		})
	}
}
