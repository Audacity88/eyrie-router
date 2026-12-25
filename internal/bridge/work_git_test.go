package bridge

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/projectstate"
)

func TestWorkGitVerifier(t *testing.T) {
	dir := t.TempDir()
	git := filepath.Join(dir, "git")
	commit, tip, head := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	// A controlled executable asserts that only object IDs and the configured
	// repository reach git, with replacement and inherited repository controls off.
	script := "#!/bin/sh\n" +
		"[ \"$1\" = --no-replace-objects ] && [ \"$2\" = -C ] && [ \"$3\" = /trusted/repository ] && [ \"$4\" = cat-file ] && [ \"$5\" = commit ] && [ \"$6\" = " + commit + " ] || exit 1\n" +
		"[ -z \"$GIT_DIR\" ] && [ \"$GIT_NO_REPLACE_OBJECTS\" = 1 ] || exit 1\n" +
		"printf 'tree " + commit + "\\nparent " + tip + "\\nparent " + head + "\\nauthor test\\n\\nmessage\\n'\n"
	if err := os.WriteFile(git, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("GIT_DIR", "/attacker")
	repos := map[string]string{"project": "/trusted/repository"}
	verify := workGitVerifier(repos)
	repos["project"] = "/changed/after/attach"
	if err := verify(context.Background(), "project", commit, tip, head); err != nil {
		t.Fatal(err)
	}
	if err := verify(context.Background(), "project", commit, head, tip); !errors.Is(err, projectstate.ErrStaleHead) {
		t.Fatalf("swapped parents: %v", err)
	}
	if err := verify(context.Background(), "unknown", commit, tip, head); !errors.Is(err, projectstate.ErrForbidden) {
		t.Fatalf("unmapped project: %v", err)
	}
	if err := verify(context.Background(), "project", "--help", tip, head); !errors.Is(err, projectstate.ErrBadBody) {
		t.Fatalf("option injection: %v", err)
	}
	// An octopus merge cannot stand in for the required two-parent merge.
	script = "#!/bin/sh\nprintf 'tree " + commit + "\\nparent " + tip + "\\nparent " + head + "\\nparent " + commit + "\\n\\nmessage\\n'\n"
	if err := os.WriteFile(git, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := verify(context.Background(), "project", commit, tip, head); !errors.Is(err, projectstate.ErrStaleHead) {
		t.Fatalf("extra parent: %v", err)
	}
	script = "#!/bin/sh\nprintf 'tree " + commit + "\\nauthor test\\nparent " + tip + "\\nparent " + head + "\\n\\nmessage\\n'\n"
	if err := os.WriteFile(git, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := verify(context.Background(), "project", commit, tip, head); !errors.Is(err, projectstate.ErrStaleHead) {
		t.Fatalf("metadata parent forgery: %v", err)
	}
}

func TestWorkGitOutputBound(t *testing.T) {
	var output workGitOutput
	if _, err := output.Write(make([]byte, 1<<20)); err != nil {
		t.Fatal(err)
	}
	if _, err := output.Write([]byte("x")); err == nil || output.Len() != 1<<20 {
		t.Fatal("commit output cap was bypassed")
	}
}

func TestWorkRepositoriesConfig(t *testing.T) {
	for _, repo := range []map[string]string{{"project": "relative/path"}, {"../invalid": "/repo"}} {
		c := Config{BridgeTokenSHA256: strings.Repeat("0", 64), WorkRepositories: repo}
		if c.Validate() == nil {
			t.Fatal("invalid work repository mapping accepted")
		}
	}
	c := Config{BridgeTokenSHA256: strings.Repeat("0", 64), WorkRepositories: map[string]string{"project": "/trusted/repo"}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}
