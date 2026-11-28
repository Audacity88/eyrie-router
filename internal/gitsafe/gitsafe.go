// Package gitsafe runs host git so that the repository it opens cannot make
// it run programs. A repository's own config can name programs git runs
// (core.fsmonitor, hooks, core.pager, credential helpers), and git treats a
// directory holding HEAD, objects and refs as a bare repository wherever it
// finds one. Anything that can write a workspace, such as a sandboxed command,
// could plant either. Every git process Eyrie starts on the host goes through
// this package.
package gitsafe

import (
	"context"
	"os"
	"os/exec"
	"strings"
)

// Flags override what a repository's own config could set. Command-line
// config wins over repository config.
//   - safe.bareRepository=explicit: never treat a directory as a bare
//     repository unless --git-dir or GIT_DIR names it.
//   - core.fsmonitor=false: never run a configured fsmonitor program.
//   - core.hooksPath=/dev/null: never run hooks.
//   - core.pager=cat: never run a configured pager.
//   - credential.helper= (empty): clears every configured helper.
//   - protocol.ext.allow=never: never run ext:: transport commands.
//
// Attribute-keyed drivers (filter.<name>.*, diff.<name>.textconv) cannot be
// cleared generically; Eyrie never runs checkout, diff or status on the host.
var Flags = []string{
	"-c", "safe.bareRepository=explicit",
	"-c", "core.fsmonitor=false",
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.pager=cat",
	"-c", "credential.helper=",
	"-c", "protocol.ext.allow=never",
}

// strippedEnv names inherited variables that would point git at another
// repository or index than the one the caller names, or name programs git
// runs. strippedEnvPrefixes drops whole families: GIT_CONFIG_COUNT with
// GIT_CONFIG_KEY_<n>/GIT_CONFIG_VALUE_<n>, GIT_CONFIG_PARAMETERS (what
// "git -c" exports to child git processes), GIT_CONFIG_GLOBAL and
// GIT_CONFIG_SYSTEM can each inject or swap config. The -c flags above win
// over them for the keys they set; dropping them also covers every other key.
var strippedEnv = []string{
	"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE",
	"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE",
	"GIT_CONFIG", "GIT_EXEC_PATH", "GIT_EXTERNAL_DIFF", "GIT_ASKPASS", "GIT_EDITOR",
	"GIT_SEQUENCE_EDITOR", "GIT_SSH", "GIT_SSH_COMMAND", "GIT_PROXY_COMMAND",
}

var strippedEnvPrefixes = []string{"GIT_CONFIG_"}

// Args returns args prefixed with the hardening flags.
func Args(args ...string) []string {
	return append(append([]string{}, Flags...), args...)
}

// Env returns base without repository-redirecting variables, plus settings
// that keep git non-interactive.
func Env(base []string) []string {
	out := make([]string, 0, len(base)+4)
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		drop := false
		for _, s := range strippedEnv {
			if name == s {
				drop = true
				break
			}
		}
		for _, p := range strippedEnvPrefixes {
			if strings.HasPrefix(name, p) {
				drop = true
			}
		}
		if !drop {
			out = append(out, kv)
		}
	}
	return append(out, "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "GIT_PAGER=cat")
}

// Command returns a hardened "git -C dir args..." for the host.
func Command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, "git", Args(append([]string{"-C", dir}, args...)...)...)
	c.Env = Env(os.Environ())
	return c
}

// Shell returns "git" plus the hardening flags, quoted for a POSIX shell,
// for scripts that run git on another machine.
func Shell() string {
	var b strings.Builder
	b.WriteString("git")
	for _, f := range Flags {
		b.WriteString(" '" + strings.ReplaceAll(f, "'", `'\''`) + "'")
	}
	return b.String()
}
