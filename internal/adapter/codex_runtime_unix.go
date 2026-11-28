//go:build unix

package adapter

import (
	"crypto/sha256"
	"fmt"
	"os"
	"syscall"
)

// RuntimeIdentity freezes physical home/workspace identity independently of
// mutable config files and directory aliases. It exposes no config contents.
func (a *CodexExec) RuntimeIdentity() (string, error) {
	home, err := os.Stat(a.cfg.CodexHome)
	if err != nil || !home.IsDir() {
		return "", execUnsupported("runtime home identity unavailable")
	}
	cwd, err := os.Stat(a.cfg.CWD)
	if err != nil || !cwd.IsDir() {
		return "", execUnsupported("runtime workspace identity unavailable")
	}
	h, hok := home.Sys().(*syscall.Stat_t)
	c, cok := cwd.Sys().(*syscall.Stat_t)
	if !hok || !cok {
		return "", execUnsupported("physical runtime identity unavailable")
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("codex-runtime-v1:%d:%d:%d:%d", h.Dev, h.Ino, c.Dev, c.Ino)))), nil
}
