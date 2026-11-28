package manager

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func legacyProcessIdentity(pid int) (legacyZeroClawProcessInfo, error) {
	data, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return legacyZeroClawProcessInfo{}, err
	}
	return legacyDarwinIdentity(data)
}

// KERN_PROCARGS2 contains argc, the executable path, padding, then NUL-delimited
// argv. Stop at argc so environment entries never become ownership arguments.
func legacyDarwinArgv(data []byte) ([]string, error) {
	info, err := legacyDarwinIdentity(data)
	return info.argv, err
}

func legacyDarwinIdentity(data []byte) (legacyZeroClawProcessInfo, error) {
	var info legacyZeroClawProcessInfo
	if len(data) < 4 {
		return info, fmt.Errorf("missing process argc")
	}
	argc := int(binary.NativeEndian.Uint32(data[:4]))
	data = data[4:]
	end := bytes.IndexByte(data, 0)
	if end < 0 || argc <= 0 || argc > len(data) {
		return info, fmt.Errorf("invalid process argv")
	}
	info.exe = string(data[:end])
	data = bytes.TrimLeft(data[end+1:], "\x00")
	argv := make([]string, 0, argc)
	for range argc {
		end = bytes.IndexByte(data, 0)
		if end < 0 {
			return info, fmt.Errorf("truncated process argv")
		}
		argv = append(argv, string(data[:end]))
		data = data[end+1:]
	}
	info.argv = argv
	info.readSelectors(data)
	return info, nil
}

// Mirror ZeroClaw's macOS Homebrew default resolution using the kernel's
// executable path, not argv[0], which may just be "zeroclaw". Explicit CLI and
// environment selectors are resolved before this fallback.
func (p legacyZeroClawProcessInfo) defaultConfigDir() (string, error) {
	if !filepath.IsAbs(p.exe) || filepath.Base(p.exe) != "zeroclaw" {
		return "", fmt.Errorf("legacy zeroclaw executable ownership is unavailable")
	}
	bin := filepath.Dir(p.exe)
	if filepath.Base(bin) != "bin" {
		return p.homeConfigDir()
	}
	parent := filepath.Dir(bin)
	formula := filepath.Dir(parent)
	if filepath.Base(formula) == "zeroclaw" && filepath.Base(filepath.Dir(formula)) == "Cellar" {
		return filepath.Join(filepath.Dir(filepath.Dir(formula)), "var", "zeroclaw"), nil
	}
	prefix := parent
	if filepath.Base(parent) == "zeroclaw" && filepath.Base(formula) == "opt" {
		prefix = filepath.Dir(formula)
	}
	marker, err := os.Stat(filepath.Join(prefix, "Cellar"))
	if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("legacy zeroclaw Homebrew ownership inspection failed: %w", err)
	}
	if err == nil && marker.IsDir() {
		return filepath.Join(prefix, "var", "zeroclaw"), nil
	}
	return p.homeConfigDir()
}
