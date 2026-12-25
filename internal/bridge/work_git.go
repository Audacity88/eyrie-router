package bridge

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Audacity88/eyrie-router/internal/projectstate"
)

// Raw commit objects, rather than revision walks or request-supplied parent
// fields, prove the exact two-parent merge. Replacements are disabled.
func workGitVerifier(repositories map[string]string) projectstate.WorkMergeVerifier {
	trusted := make(map[string]string, len(repositories))
	for project, path := range repositories {
		trusted[project] = path
	}
	return func(ctx context.Context, project, commit, targetTip, head string) error {
		repo, ok := trusted[project]
		if !ok {
			return projectstate.ErrForbidden
		}
		for _, sha := range []string{commit, targetTip, head} {
			if !workGitSHA(sha) {
				return projectstate.ErrBadBody
			}
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", "--no-replace-objects", "-C", repo, "cat-file", "commit", commit)
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(entry, "GIT_") {
				cmd.Env = append(cmd.Env, entry)
			}
		}
		cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_NO_REPLACE_OBJECTS=1", "GIT_TERMINAL_PROMPT=0")
		var output workGitOutput
		cmd.Stdout = &output
		// Git diagnostics may contain paths or repository content. Never return them.
		if cmd.Run() != nil {
			return projectstate.ErrBadBody
		}
		header, _, ok := strings.Cut(output.String(), "\n\n")
		if !ok {
			return projectstate.ErrBadBody
		}
		lines := strings.Split(header, "\n")
		// Git reads parent headers contiguously immediately after the tree.
		// A parent-looking line embedded later in malformed metadata is not a
		// parent and must never prove a reservation's ancestry.
		if len(lines) < 3 || !strings.HasPrefix(lines[0], "tree ") || !workGitSHA(strings.TrimPrefix(lines[0], "tree ")) ||
			lines[1] != "parent "+targetTip || lines[2] != "parent "+head {
			return projectstate.ErrStaleHead
		}
		for _, line := range lines[3:] {
			if strings.HasPrefix(line, "parent ") {
				return projectstate.ErrStaleHead
			}
		}
		return nil
	}
}

type workGitOutput struct{ bytes.Buffer }

func (b *workGitOutput) Write(p []byte) (int, error) {
	if len(p) > (1<<20)-b.Len() {
		return 0, errors.New("commit object exceeds limit")
	}
	return b.Buffer.Write(p)
}
func workGitSHA(sha string) bool {
	if len(sha) != 40 {
		return false
	}
	for _, c := range sha {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
