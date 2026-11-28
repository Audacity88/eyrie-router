package manager

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/config"
)

func TestZeroClawLifecycleUsesRepairBinary(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "fixture-binary")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 99\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.ZeroClawBinaryEnv, binary)
	want, err := config.ResolveZeroClawBinary()
	if err != nil {
		t.Fatal(err)
	}
	got, err := lifecycleBinary("zeroclaw")
	if err != nil || got != want {
		t.Fatal("lifecycle and repair selected different builds")
	}
	t.Setenv(config.ZeroClawBinaryEnv, "relative-fixture-binary")
	if _, err := lifecycleBinary("zeroclaw"); err == nil {
		t.Fatal("invalid lifecycle override fell back")
	}
}

func TestInstanceDaemonPatternMatchesOverriddenBinary(t *testing.T) {
	dir := "/scratch/fixture instances/id.with-dot"
	re := regexp.MustCompile(instanceDaemonPattern(dir))
	for _, argv := range []string{
		`/scratch/bin/zeroclaw daemon --config-dir ` + dir,
		`/scratch/bin/zeroclaw-0.8.5 daemon --config-dir="` + dir + `"`,
		`/scratch/bin/fixture-binary daemon --config-dir '` + dir + `' --port 43000`,
	} {
		if !re.MatchString(argv) {
			t.Fatal("overridden instance daemon was not matched")
		}
	}
	for _, argv := range []string{
		`/scratch/bin/fixture-binary daemon --config-dir ` + dir + `-other`,
		`/scratch/bin/fixture-binary agent --config-dir ` + dir,
		`/scratch/bin/fixture-binary daemon --config-dir /scratch/other`,
	} {
		if re.MatchString(argv) {
			t.Fatal("unrelated process matched")
		}
	}
}
