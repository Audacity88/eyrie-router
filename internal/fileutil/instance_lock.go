package fileutil

import (
	"context"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// LockInstance orders config repair and all Eyrie instance lifecycle commands.
// Resolve the parent so relative, absolute and symlink aliases share one lock.
func LockInstance(ctx context.Context, configPath string) (func(), error) {
	configPath, err := InstanceConfigPath(configPath)
	if err != nil {
		return nil, err
	}
	return LockFile(ctx, filepath.Join(filepath.Dir(configPath), ".instance.lock"))
}

// InstanceConfigPath gives locking, daemon detection and launch the same directory.
func InstanceConfigPath(configPath string) (string, error) {
	dir, err := filepath.EvalSymlinks(filepath.Dir(configPath))
	if err != nil {
		return "", err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, filepath.Base(configPath)), nil
}

// InstanceDirPattern matches the canonical directory and macOS mount aliases
// used by older daemon launches. The result works with Go and POSIX regexes.
func InstanceDirPattern(dir string) string {
	pattern := regexp.QuoteMeta(dir)
	if runtime.GOOS == "darwin" && (strings.HasPrefix(dir, "/private/var/") || strings.HasPrefix(dir, "/private/tmp/")) {
		pattern = `(/private)?` + regexp.QuoteMeta(strings.TrimPrefix(dir, "/private"))
	}
	return pattern
}
