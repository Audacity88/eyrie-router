//go:build darwin || linux

package embedded

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
)

// gitConfigEntry is one key from a git config file. Section and key names
// are lowercased, as git compares them; a quoted subsection keeps its case.
// hasValue is false for a bare key ("key" with no "="), which git reads as
// true.
type gitConfigEntry struct {
	section, subsection, key, value string
	hasValue                        bool
	inSection                       bool // false before the first header
}

func (e gitConfigEntry) is(section, key string) bool {
	return e.section == section && e.key == key
}

// errGitConfigSyntax (exec_errors.go) reports config text the parser
// cannot read the way git does. Callers fail closed on it: a section or key
// the parser skipped could be the one that points host git at a workspace
// file.

// parseGitConfig reads git config syntax with the grammar of git's own
// parser (config.c git_parse_source): an optional UTF-8 byte order mark at
// the start, CRLF line ends, [section], [section "sub"] and the legacy
// [section.sub], "key = value" or a bare key, # and ; comments, double quotes
// with \" \\ \n \t \b escapes and backslash-newline continuation. Anything git
// would reject, and anything this parser cannot read with certainty, is an
// error rather than skipped. TestGitConfigParserMatchesGit compares it with
// git, including on random input.
func parseGitConfig(data []byte) ([]gitConfigEntry, error) {
	// git reads values as C strings: a NUL would cut a value short for git
	// but not here.
	if i := strings.IndexByte(string(data), 0); i >= 0 {
		return nil, &errGitConfigSyntax{1 + strings.Count(string(data[:i]), "\n"), "NUL byte"}
	}
	s := strings.TrimPrefix(string(data), "\xef\xbb\xbf")
	// git's get_next_char turns CRLF into LF before anything else sees it.
	s = strings.ReplaceAll(s, "\r\n", "\n")
	var out []gitConfigEntry
	section, sub, inSection := "", "", false
	line := 1
	i := 0
	fail := func(what label) ([]gitConfigEntry, error) {
		return nil, &errGitConfigSyntax{line, what}
	}
	for i < len(s) {
		c := s[i]
		switch {
		case c == '\n':
			line++
			i++
		case c == ' ' || c == '\t' || c == '\r':
			i++
		case c == '#' || c == ';':
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case c == '[':
			i++
			start := i
			for i < len(s) && (isConfigKeyByte(s[i]) || s[i] == '.') {
				i++
			}
			name := strings.ToLower(s[start:i])
			if i >= len(s) {
				return fail("unterminated section header")
			}
			switch {
			case s[i] == ']':
				i++
				section, sub = name, ""
				if dot := strings.IndexByte(name, '.'); dot >= 0 {
					section, sub = name[:dot], name[dot+1:]
				}
			case s[i] == ' ' || s[i] == '\t' || s[i] == '\r':
				for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r') {
					i++
				}
				if i >= len(s) || s[i] != '"' {
					return fail("bad section header")
				}
				i++
				var b strings.Builder
				for {
					if i >= len(s) || s[i] == '\n' {
						return fail("unterminated subsection")
					}
					if s[i] == '"' {
						i++
						break
					}
					if s[i] == '\\' {
						i++
						if i >= len(s) || s[i] == '\n' {
							return fail("bad escape in subsection")
						}
					}
					b.WriteByte(s[i])
					i++
				}
				if i >= len(s) || s[i] != ']' {
					return fail("bad section header")
				}
				i++
				section, sub = name, b.String()
			default:
				return fail("bad section header")
			}
			inSection = true
		case isConfigAlpha(c):
			start := i
			for i < len(s) && isConfigKeyByte(s[i]) {
				i++
			}
			key := strings.ToLower(s[start:i])
			// git reads a key before any section header as a top-level
			// name (inSection false); nothing that delegates to files can
			// be there.
			for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
				i++
			}
			e := gitConfigEntry{section: section, subsection: sub, key: key, inSection: inSection}
			if i < len(s) && s[i] != '\n' {
				if s[i] != '=' {
					return fail("bad key")
				}
				i++
				value, next, lines, ok := parseConfigValue(s, i)
				if !ok {
					return fail("bad value")
				}
				e.value, e.hasValue, i = value, true, next
				line += lines
			}
			out = append(out, e)
		default:
			return fail("unexpected byte")
		}
	}
	return out, nil
}

func isConfigAlpha(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

func isConfigKeyByte(c byte) bool {
	return isConfigAlpha(c) || c >= '0' && c <= '9' || c == '-'
}

// parseConfigValue reads a value starting at i, as git's parse_value does,
// and returns it with the index of the line end and the continuation lines
// consumed. ok is false where git rejects the value: a quote left open at the
// line end, or an unknown escape.
func parseConfigValue(s string, i int) (value string, next, lines int, ok bool) {
	var b strings.Builder
	space := 0 // unquoted blanks not yet known to be inside the value
	quoted, comment := false, false
	for {
		if i >= len(s) || s[i] == '\n' {
			if quoted {
				return "", i, lines, false
			}
			return b.String(), i, lines, true
		}
		c := s[i]
		i++
		if comment {
			continue
		}
		if !quoted && (c == ' ' || c == '\t' || c == '\r') {
			if b.Len() > 0 {
				space++
			}
			continue
		}
		if !quoted && (c == '#' || c == ';') {
			comment = true
			continue
		}
		b.WriteString(strings.Repeat(" ", space))
		space = 0
		switch c {
		case '\\':
			if i >= len(s) { // git reads EOF as a newline: a continuation
				continue
			}
			e := s[i]
			i++
			switch e {
			case '\n':
				lines++
				continue
			case 't':
				e = '\t'
			case 'b':
				e = '\b'
			case 'n':
				e = '\n'
			case '\\', '"':
			default:
				return "", i, lines, false
			}
			b.WriteByte(e)
		case '"':
			quoted = !quoted
		default:
			b.WriteByte(c)
		}
	}
}

// execMaxIncludeDepth is git's MAX_INCLUDE_DEPTH: git dies on a deeper
// include chain, and Eyrie refuses exec rather than stop following it.
var execMaxIncludeDepth = 10

// gitRepoGroup is a set of git directories that share configuration: a
// repository and the admin directories of its linked worktrees (joined by
// commondir), with every worktree root any of them serves (none for a bare
// repository). Each config file in the group is evaluated against every
// worktree in it, so the result does not depend on the order the
// directories were found in.
type gitRepoGroup struct {
	dirs      []string
	worktrees []string
	// labels name each of dirs in errors (its provenance; never its path
	// when it is outside the workspace, see exec_errors.go). Missing
	// labels read "a git directory".
	labels []label
}

func (g gitRepoGroup) label(i int) label {
	if i < len(g.labels) && g.labels[i] != "" {
		return g.labels[i]
	}
	return "a git directory"
}

// hostGitConfigFiles are the global and system config files host git
// reads, each labelled by its role: the paths come from the environment
// and the home directory, which errors do not show (exec_errors.go).
func hostGitConfigFiles() []labeledPath {
	var files []labeledPath
	if v := os.Getenv("GIT_CONFIG_GLOBAL"); v != "" {
		files = append(files, labeledPath{path: v, label: "the global git config (GIT_CONFIG_GLOBAL)"})
	}
	if v := os.Getenv("GIT_CONFIG_SYSTEM"); v != "" {
		files = append(files, labeledPath{path: v, label: "the system git config (GIT_CONFIG_SYSTEM)"})
	}
	if home, err := os.UserHomeDir(); err == nil {
		files = append(files, labeledPath{path: filepath.Join(home, ".gitconfig"), label: "the global git config (~/.gitconfig)"})
		xdg := os.Getenv("XDG_CONFIG_HOME")
		if xdg == "" {
			xdg = filepath.Join(home, ".config")
		}
		files = append(files, labeledPath{path: filepath.Join(xdg, "git", "config"), label: "the global git config (XDG git/config)"})
	}
	return append(files,
		labeledPath{path: "/etc/gitconfig", label: "the system git config (/etc/gitconfig)"},
		labeledPath{path: "/opt/homebrew/etc/gitconfig", label: "the system git config (/opt/homebrew/etc/gitconfig)"},
		labeledPath{path: "/usr/local/etc/gitconfig", label: "the system git config (/usr/local/etc/gitconfig)"})
}

// expandConfigPath expands a path-valued config entry the way git does
// (interpolate_path): "~" and "~/" are the home directory, "~user" is that
// user's home, and a relative path is joined to base by string, unresolved
// and uncleaned, as git hands it to the kernel. It returns every path the
// value may name: "~" is $HOME for host git, which can differ from the
// account's home, so both are returned. A "~user" that cannot be looked up
// is an error: host git may resolve it where Eyrie cannot.
//
// "%(prefix)/" is an error too. Git replaces it with its runtime prefix,
// the installation directory of whichever git binary reads the config
// (computed from the executable's own location in RUNTIME_PREFIX builds,
// such as Git for macOS and Homebrew's), and keeps the rest, ".." included,
// so "%(prefix)/../../ws/hooks" can reach the workspace. Host tools may run
// any of several git installations, so Eyrie cannot know the prefix with
// certainty and refuses exec instead of guessing.
func expandConfigPath(value, base string) ([]string, error) {
	if value == "" {
		return nil, nil
	}
	if strings.HasPrefix(value, "%(prefix)/") {
		return nil, &configRefusal{"is a path starting with %(prefix)/, which git expands to the installation directory of whichever git runs; the sandbox cannot tell where it leads, so it cannot protect it. Use an absolute path instead"}
	}
	if !strings.HasPrefix(value, "~") {
		return []string{joinRaw(base, value)}, nil
	}
	name, rest, _ := strings.Cut(value[1:], "/")
	if rest != "" || strings.HasSuffix(value, "/") {
		rest = "/" + rest
	}
	var homes []string
	if name == "" {
		if home := os.Getenv("HOME"); home != "" {
			homes = append(homes, home)
		}
		if u, err := user.Current(); err == nil && u.HomeDir != "" && (len(homes) == 0 || homes[0] != u.HomeDir) {
			homes = append(homes, u.HomeDir)
		}
	} else if u, err := user.Lookup(name); err == nil && u.HomeDir != "" {
		homes = append(homes, u.HomeDir)
	}
	if len(homes) == 0 {
		return nil, &configRefusal{"starts with a \"~user\" whose home directory Eyrie cannot look up, so it cannot tell where it leads"}
	}
	var out []string
	for _, home := range homes {
		out = append(out, strings.TrimRight(home, "/")+rest)
	}
	return out, nil
}

// joinRaw joins a relative path to base by string, the way git does, so
// that ".." is applied by the kernel to the directory reached.
func joinRaw(base, p string) string {
	if strings.HasPrefix(p, "/") {
		return p
	}
	return strings.TrimRight(base, "/") + "/" + p
}

// dirRaw is everything before the last "/" of p, as git takes the directory
// of an including config file: no symlink resolution, no cleaning.
func dirRaw(p string) string {
	i := strings.LastIndex(p, "/")
	if i <= 0 {
		return "/"
	}
	return p[:i]
}

// delegatedGitPaths reads the config git may use for any directory in
// group (global and system files, and each directory's config and
// config.worktree) and returns what it hands git outside the git
// directories: included config files, hooks directories, and every program
// and file a config entry makes git run or read (configEntryRefs). With an
// empty group it evaluates the global and system files alone: host git
// reads them, and runs aliases, editors, pagers and credential helpers,
// even where it finds no repository.
//
// Relative values: a relative core.hooksPath is relative to where git
// runs hooks (the worktree root, or the git directory of a bare
// repository), so it is expanded against every git directory and every
// worktree of the group; a hooks path set once in a shared config is
// protected in each linked worktree. So are relative repository paths in
// remote URLs. A relative program or file refuses exec wherever it is set
// (configEntryRefs). Paths are raw (see expandConfigPath); the caller
// resolves them.
//
// config.worktree is read whether or not extensions.worktreeConfig is set:
// the command cannot change the config that sets it (it is protected), but
// deciding by a git boolean would be one more thing to parse exactly as
// git does, and protecting a file git ignores only refuses writes. Every
// includeIf is followed whatever its condition, for the same reason.
//
// It fails closed: a config file that exists but cannot be read, that the
// parser cannot read the way git does, an include chain deeper than git
// allows, or a value configEntryRefs cannot analyze, is an error, never
// skipped. Every error and label names the key and the config file, never
// the value (exec_errors.go).
type delegatedRefs struct {
	paths   []labeledPath // raw included config files and hooks directories: protected
	targets []labeledPath // raw paths in values of keys Eyrie does not know: protected
	repos   []labeledPath // raw local repository paths remote URLs name
	names   []labeledPath // programs host git finds on PATH (path is the name)
	// programs and files are raw absolute paths config names as programs
	// host git runs and files it reads or writes. One that resolves into
	// the workspace refuses exec (gitProtection.refuseInside).
	programs []labeledPath
	files    []labeledPath
}

// labeledPath is a raw path with what to call it in errors: the config
// key and file it came from, since the path itself may be a secret.
type labeledPath struct {
	path  string
	label label
	// roles: what the settings naming this program run it for
	// (settingRole); the file it resolves to must be allowed for each
	// (programAllowed). flagged: a setting passes it flags, which were
	// checked for its name, so the file it resolves to must be the same
	// program (sameProgram).
	roles   programRole
	flagged bool
}

func programLabeled(paths []string, l label, refs configRefs) []labeledPath {
	out := labeled(paths, l)
	for i := range out {
		out[i].roles, out[i].flagged = refs.role, refs.flagged()
	}
	return out
}

func labeled(paths []string, l label) []labeledPath {
	out := make([]labeledPath, len(paths))
	for i, p := range paths {
		out[i] = labeledPath{path: p, label: l}
	}
	return out
}

// safeName is the entry's name for messages: section, key, and the
// subsection only when it is a plain name (alias.<name>, filter.<driver>).
// A subsection can be a URL (credential.<url>, url.<base>, http.<url>)
// holding a user name or token, so anything else is replaced.
func (e gitConfigEntry) safeName() label {
	if e.subsection == "" {
		return label(e.section + "." + e.key) // safe-label: section and key names are [A-Za-z0-9-] (parseGitConfig)
	}
	sub := e.subsection
	if !plainProgramName(sub) || len(sub) > 64 {
		sub = "<subsection>"
	}
	return label(e.section + "." + sub + "." + e.key) // safe-label: a plain-name subsection only
}

func delegatedGitPaths(group gitRepoGroup, globals []labeledPath) (delegatedRefs, error) {
	var out delegatedRefs
	seen := map[string]bool{}
	type item struct {
		file   string // config file
		label  label  // the file in messages: its role, or how it was included
		dir    string // git directory a relative core.worktree is joined to
		depth  int
		global bool // a global or system file, or one it includes
	}
	var queue []item
	for i, dir := range group.dirs {
		for _, f := range globals {
			queue = append(queue, item{f.path, f.label, dir, 0, true})
		}
		queue = append(queue,
			item{dir + "/config", labelf("the config of %s", group.label(i)), dir, 0, false},
			item{dir + "/config.worktree", labelf("the config.worktree of %s", group.label(i)), dir, 0, false})
	}
	if len(group.dirs) == 0 {
		for _, f := range globals {
			queue = append(queue, item{f.path, f.label, "", 0, true})
		}
	}
	var hooks, relRepos []labeledPath
	var worktrees []string
	// GPG key IDs in user.signingKey, refused below if any config of the
	// group selects ssh signing, which reads them as relative paths.
	var keyIDs []label
	sshSigning := false
	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		if seen[it.file+"\x00"+it.dir] {
			continue
		}
		seen[it.file+"\x00"+it.dir] = true
		fileLabel := it.label
		if it.depth == 0 {
			fileLabel = labelf("git config file %s", it.label)
		}
		data, exists, err := readGitFile(it.file, fileLabel)
		if err != nil {
			return out, err
		}
		if !exists {
			continue
		}
		entries, err := parseGitConfig(data)
		if err != nil {
			var syn *errGitConfigSyntax
			why := label("it is not git config syntax")
			if errors.As(err, &syn) {
				why = labelf("line %d: %s", count(syn.line), syn.what)
			}
			return out, errorf("exec refused: cannot parse git config %s with certainty (%s); fix or remove the file", it.label, why)
		}
		base := dirRaw(it.file)
		for _, e := range entries {
			label := labelf("git config %s in %s", e.safeName(), it.label)
			refused := func(err error) error {
				var c *configRefusal
				if errors.As(err, &c) {
					return errorf("exec refused: %s %s; host git runs or reads it outside the sandbox", label, c.why)
				}
				return wrapf(err, " (%s)", label)
			}
			switch {
			case e.is("include", "path") || e.is("includeif", "path"):
				ps, err := expandConfigPath(e.value, base)
				if err != nil {
					return out, refused(err)
				}
				if len(ps) > 0 && it.depth >= execMaxIncludeDepth {
					return out, errorf("exec refused: git config includes nest more than %d deep from %s", count(execMaxIncludeDepth), it.label)
				}
				inc := labelf("the file named by %s in %s", e.safeName(), it.label)
				if it.depth > 0 {
					inc = labelf("a file included from %s", it.label)
				}
				for _, p := range ps {
					out.paths = append(out.paths, labeledPath{path: p, label: inc})
					queue = append(queue, item{p, inc, it.dir, it.depth + 1, it.global})
				}
				continue
			case e.is("core", "hookspath"):
				// Validated now, expanded below against every base.
				if _, err := expandConfigPath(e.value, "/"); err != nil {
					return out, refused(err)
				}
				hooks = append(hooks, labeledPath{path: e.value, label: label})
				continue
			case e.is("core", "worktree"):
				if it.dir == "" {
					break
				}
				ps, err := expandConfigPath(e.value, it.dir)
				if err != nil {
					return out, refused(err)
				}
				worktrees = append(worktrees, ps...)
				continue
			case e.is("gpg", "format"):
				sshSigning = sshSigning || strings.EqualFold(e.value, "ssh")
			case e.is("user", "signingkey") && signingKeyID.MatchString(e.value):
				keyIDs = append(keyIDs, label)
			}
			refs, err := configEntryRefs(e)
			if err != nil {
				return out, refused(err)
			}
			out.programs = append(out.programs, programLabeled(refs.progPaths, label, refs)...)
			out.files = append(out.files, labeled(refs.files, label)...)
			out.targets = append(out.targets, labeled(refs.abs, label)...)
			out.names = append(out.names, programLabeled(refs.progNames, label, refs)...)
			for _, p := range refs.repos {
				if strings.HasPrefix(p, "/") {
					out.repos = append(out.repos, labeledPath{path: p, label: label})
				} else {
					relRepos = append(relRepos, labeledPath{path: p, label: label})
				}
			}
		}
	}
	if sshSigning && len(keyIDs) > 0 {
		return out, errorf("exec refused: %s is a GPG key ID, but this repository's config sets gpg.format=ssh, which makes git read user.signingKey as a path relative to wherever it runs, possibly inside this workspace; use an absolute path outside the workspace or a \"key::\" literal", keyIDs[0])
	}
	// A relative core.hooksPath is relative to where hooks run: the
	// worktree root, or the git directory of a bare repository. So is a
	// relative repository path. Expand each against every git directory
	// and every worktree in the group. The default hooks directory is
	// inside the git directory, which the caller protects whole.
	bases := append(append(append([]string{}, group.dirs...), group.worktrees...), worktrees...)
	done := map[string]bool{}
	expand := func(values []labeledPath, husky bool, into *[]labeledPath) error {
		for _, h := range values {
			for _, base := range bases {
				ps, err := expandConfigPath(h.path, base)
				if err != nil {
					var c *configRefusal
					why := label("cannot be expanded")
					if errors.As(err, &c) {
						why = c.why
					}
					return errorf("exec refused: %s %s", h.label, why)
				}
				for _, p := range ps {
					if done[p] {
						continue
					}
					done[p] = true
					*into = append(*into, labeledPath{path: p, label: h.label})
					// husky v9 sets core.hooksPath=.husky/_, whose stub
					// hooks run the user's scripts in the parent .husky
					// directory.
					if c := rawComponents(p); husky && len(c) > 0 && c[len(c)-1] == "_" {
						*into = append(*into, labeledPath{path: p + "/..", label: h.label})
					}
				}
			}
		}
		return nil
	}
	if err := expand(hooks, true, &out.paths); err != nil {
		return out, err
	}
	done = map[string]bool{}
	if err := expand(relRepos, false, &out.repos); err != nil {
		return out, err
	}
	return out, nil
}

// rawComponents splits a path on "/" without cleaning it: empty and "."
// components are dropped (the kernel ignores them), ".." is kept.
func rawComponents(p string) []string {
	var out []string
	for _, c := range strings.Split(p, "/") {
		if c != "" && c != "." {
			out = append(out, c)
		}
	}
	return out
}
