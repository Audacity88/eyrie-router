package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveZeroClawBinary(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "fixture-binary")
	if err := os.WriteFile(good, []byte("#!/bin/sh\nexit 99\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "current")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv(ZeroClawBinaryEnv, link)
	got, err := ResolveZeroClawBinary()
	want, resolveErr := filepath.EvalSymlinks(good)
	if err != nil || resolveErr != nil || got != want {
		t.Fatal("explicit binary symlink not resolved")
	}
	for _, bad := range []string{"relative-fixture-binary", filepath.Join(dir, "missing"), dir} {
		t.Setenv(ZeroClawBinaryEnv, bad)
		if _, err := ResolveZeroClawBinary(); err == nil {
			t.Fatal("invalid override fell back")
		}
	}
	if err := os.Chmod(good, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(ZeroClawBinaryEnv, good)
	if _, err := ResolveZeroClawBinary(); err == nil {
		t.Fatal("nonexecutable binary accepted")
	}
}
