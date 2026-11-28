package manager

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestZeroClawProcessCommandsIncludeAncestors(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "args")
	// Fake controls record their arguments and never inspect or signal processes.
	for _, command := range []string{"pgrep", "pkill"} {
		if err := os.WriteFile(filepath.Join(dir, command), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$EY_PROCESS_ARGS\"\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "zeroclaw"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("EY_PROCESS_ARGS", log)
	owner := legacyZeroClawOwnership("/tmp/ancestor-config/config.toml", false)
	pattern := instanceDaemonPattern("/tmp/ancestor-config")
	for _, tc := range []struct {
		name string
		run  func() error
		want []string
	}{
		{"discovered lookup", func() error { _, err := legacyZeroClawProcess(context.Background(), false, owner); return err }, []string{"-a", "-x", "zeroclaw"}},
		{"discovered signal", func() error { _, err := legacyZeroClawProcess(context.Background(), true, owner); return err }, []string{"-a", "-x", "zeroclaw"}},
		{"config lookup", func() error { _, err := processExistsByConfigDir("/tmp/ancestor-config"); return err }, []string{"-a", "-f", pattern}},
		{"config signal", func() error { _, err := killByConfigDir("/tmp/ancestor-config"); return err }, []string{"-a", "-f", pattern}},
		{"generic stop", func() error { return executeZeroClaw(context.Background(), ActionStop) }, []string{"-a", "-f", "zeroclaw daemon"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.run(); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("process arguments=%q, want %q", got, tc.want)
			}
		})
	}
}
