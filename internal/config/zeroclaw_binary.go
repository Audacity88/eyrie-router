package config

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const ZeroClawBinaryEnv = "EYRIE_ZEROCLAW_BINARY"

// ResolveZeroClawBinary selects one executable for an instance operation.
// An explicit override must be absolute and executable; never fall back to
// another build when the override is invalid. Resolve symlinks before use.
func ResolveZeroClawBinary() (string, error) {
	path := strings.TrimSpace(os.Getenv(ZeroClawBinaryEnv))
	if path != "" {
		path = ExpandHome(path)
		if !filepath.IsAbs(path) {
			return "", errors.New("EYRIE_ZEROCLAW_BINARY must be an absolute executable path")
		}
	} else {
		var err error
		path, err = exec.LookPath(LookPathEnriched("zeroclaw"))
		if err != nil {
			return "", errors.New("ZeroClaw executable not found")
		}
	}
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", errors.New("cannot resolve ZeroClaw executable")
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", errors.New("cannot resolve ZeroClaw executable")
	}
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
		return "", errors.New("ZeroClaw binary is not an executable file")
	}
	return path, nil
}
