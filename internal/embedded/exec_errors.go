package embedded

import (
	"github.com/Audacity88/eyrie-router/internal/gitsafe"
)

// Error policy for exec refusals. Every refusal is logged by AgentLoop and
// returned to the model as the tool result, so its text must not carry
// anything a secret could be in:
//
//   - never a git config value, or a path or word taken from one (a
//     credential helper, a URL, an expanded "~" path);
//   - never text read from a file (gitdir:, commondir and alternates
//     entries, config lines), or a path built from it;
//   - never an environment value (PATH entries, HOME, GIT_CONFIG_GLOBAL);
//   - never a symlink's target text, or a path resolved through config,
//     metadata or a symlink;
//   - never an OS error's text, which repeats the path it failed on: only
//     its errno class ("permission denied").
//
// A refusal names instead the config key (with a subsection only when it
// is a plain name; see gitConfigEntry.safeName), the config file it is in
// (by role: "the global git config", "the config of the workspace
// repository", "a file included from ..."), the reason, and paths only when
// they are inside the workspace, relative to it (gitsafe.InWorkspace). A
// path outside the workspace is named by how Eyrie reached it (its
// provenance label: "the git directory workspace path \"sub/.git\" names",
// "an entry inside it"), never spelled.
//
// Round 13 makes this structural. Every error in the exec code of this
// package and in internal/gitsafe is built by the constructors below
// (gitsafe.Errorf, Causef, Wrapf), whose arguments can only be a
// gitsafe.Label (fixed text), a Count or a WorkspacePath; an OS error is
// kept only as its class (gitsafe.Class). errlint_test.go fails on
// fmt.Errorf, errors.New, errors.Join, "%w" or "%v", a raw .Error() call or
// a Label conversion of anything but a constant outside this file and
// gitsafe/safeerr.go. Every boundary where an exec error leaves the
// package (the exec tool's Execute) applies gitsafe.Sanitize, so an error
// built any other way would show only its class.

// Short names for the constructors, so call sites read like fmt.Errorf.
type label = gitsafe.Label

var (
	errorf = gitsafe.Errorf
	causef = gitsafe.Causef
	wrapf  = gitsafe.Wrapf
	labelf = gitsafe.Labelf
)

// count is a number shown in an error.
func count[T ~int | ~int64 | ~uint64 | ~uint32 | ~uint16](n T) gitsafe.Count {
	return gitsafe.Count(int(n))
}

// configRefusal is why configEntryRefs refuses an entry, worded without
// the value; delegatedGitPaths adds the key and the file.
type configRefusal struct{ why label }

func (c *configRefusal) Error() string { return string(c.why) }

// errGitConfigSyntax reports config text the parser cannot read the way git
// does. what is a fixed description.
type errGitConfigSyntax struct {
	line int
	what label
}

func (e *errGitConfigSyntax) Error() string {
	return string(labelf("line %d: %s", count(e.line), e.what))
}
