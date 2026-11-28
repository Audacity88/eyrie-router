//go:build darwin || linux

package embedded

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/Audacity88/eyrie-router/internal/gitsafe"
)

// hostPath is where host git ends up when it opens a path named by
// repository metadata or config (resolvePath).
type hostPath struct {
	// path is the resolved path. Inside the workspace it is spelled as the
	// workspace root plus the components below it, whatever spelling (case,
	// alias) the input used, so the sandbox rules name it under the root.
	path   string
	inside bool // the workspace contains it, decided by file identity
	exists bool
}

// pathResolver is the one place that decides where a path named by git
// metadata or config leads and whether the workspace contains it. Every
// protection decision goes through resolve.
type pathResolver struct {
	root   string
	rootID fileID
	// pins are workspace directories some resolution passed through. The
	// command must not rename or replace them: the same spelling would then
	// lead elsewhere (for example ws/sub/../hooks after sub is replaced by
	// a symlink).
	pins         []string
	relaxOutside bool
	// origins are the provenance labels of paths outside the workspace
	// that protection reached (a git directory a pointer names, a symlink
	// target, an enclosing directory), so errors can say how a path was
	// reached without spelling it (name, exec_errors.go).
	origins map[string]label
}

// name is how errors show p: relative to the workspace when it is inside
// (the command can list it anyway), and otherwise by the provenance of
// the nearest recorded path containing it, never spelled.
func (r *pathResolver) name(p string) label {
	if within(r.root, p) {
		return labelf("%s", gitsafe.InWorkspace(r.root, p))
	}
	best := ""
	for q := range r.origins {
		if (q == p || strings.HasPrefix(p, strings.TrimRight(q, "/")+"/")) && len(q) > len(best) {
			best = q
		}
	}
	switch {
	case best == "":
		return "a path outside the workspace"
	case best == p:
		return r.origins[best]
	}
	return labelf("an entry inside (%s)", r.origins[best])
}

// note records how Eyrie reached p, a path outside the workspace, unless
// it already has a label.
func (r *pathResolver) note(p string, l label) {
	if within(r.root, p) {
		return
	}
	if r.origins == nil {
		r.origins = map[string]label{}
	}
	if _, ok := r.origins[p]; !ok {
		r.origins[p] = l
	}
}

// resolveTarget resolves a program or file that git config names (an
// editor, a credential helper, an excludes file), for protection rather
// than for reading. Outside the workspace it accepts a file with more than
// one hard link: the sandbox cannot create a hard link to a file outside
// the workspace (Seatbelt and bwrap both refuse it), and Round 13 refuses
// exec when any file in the workspace has a second link (scanGit), so no
// workspace name can write it. System programs are commonly hard linked
// (macOS /usr/bin/git has dozens of names), so the strict rule used for
// git metadata would refuse every common setup. Inside the workspace the
// strict rule applies.
func (r *pathResolver) resolveTarget(raw string) (hostPath, error) {
	r.relaxOutside = true
	defer func() { r.relaxOutside = false }()
	return r.resolve(raw, nil)
}

// refuseLink applies the hard-link rule to one path resolve meets. The
// path is not shown: it may come from config, metadata or a symlink
// target (exec_errors.go).
func (r *pathResolver) refuseLink(info os.FileInfo, inside bool) error {
	if inside || !r.relaxOutside {
		return refuseHardLink("a file or symlink on a path git uses", info)
	}
	return nil
}

func newPathResolver(root string) (*pathResolver, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return nil, causef(err, "exec refused: cannot inspect the workspace")
	}
	if err := refuseStateOverlap(root); err != nil {
		return nil, err
	}
	return &pathResolver{root: root, rootID: idOf(info)}, nil
}

// refuseStateOverlap refuses a workspace that holds one of Eyrie's state
// directories (gitsafe.ExecStateDirs: the exec taint directory and
// ~/.eyrie), or that lies inside the taint directory. A command run there
// could delete or forge taint records (ZeroClaw TS-1: workspace = HOME
// removed other workspaces' marks, which then stopped refusing after a
// restart) or rewrite Eyrie's keys and config.
//
// It compares file identities, never spellings: each directory's real
// location is resolved and the workspace root's device and inode are
// looked for on its chain of ancestors (and, for "inside", the taint
// directory's on the workspace's chain), so symlinks, bind mounts and
// letter case cannot hide the overlap. A state directory that does not
// exist yet is checked at its nearest existing ancestor: the command could
// create it. Anything that cannot be resolved refuses. execWorkspace calls
// this before the approval and again after it; newPathResolver calls it
// for every protection pass.
func refuseStateOverlap(root string) error {
	dirs, err := gitsafe.ExecStateDirs()
	if err != nil {
		return wrapf(err, " (exec refused: cannot locate Eyrie's state directories)")
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return causef(err, "exec refused: cannot inspect the workspace")
	}
	rootInfo, err := os.Stat(real)
	if err != nil {
		return causef(err, "exec refused: cannot inspect the workspace")
	}
	for _, d := range dirs {
		at, exact, err := stateDirLocation(d.Path)
		if err != nil {
			return wrapf(err, " (exec refused: cannot resolve %s)", d.What)
		}
		holds, err := gitsafe.ChainHolds(rootInfo, at)
		if err != nil {
			return wrapf(err, " (exec refused: cannot check whether the workspace contains %s)", d.What)
		}
		if holds {
			return errorf("exec refused: the workspace contains %s, so a command run there could change Eyrie's own "+
				"records (the exec taint marks that refuse unsafe workspaces). Choose a project directory instead "+
				"(not your home folder or a folder above it)", d.What)
		}
		if !d.RefuseInside || !exact {
			continue
		}
		dInfo, err := os.Stat(at)
		if err != nil {
			return causef(err, "exec refused: cannot inspect %s", d.What)
		}
		inside, err := gitsafe.ChainHolds(dInfo, real)
		if err != nil {
			return wrapf(err, " (exec refused: cannot check whether the workspace is inside %s)", d.What)
		}
		if inside {
			return errorf("exec refused: the workspace is inside %s", d.What)
		}
	}
	return nil
}

// stateDirLocation resolves p (an absolute path that may not exist yet) to
// the real path of p, exact, or of its nearest existing ancestor. A path
// component that exists but cannot be resolved (a dangling or looping
// symlink, no permission) is an error: the directory's real location
// would be unknown.
func stateDirLocation(p string) (at string, exact bool, err error) {
	for q := filepath.Clean(p); ; q = filepath.Dir(q) {
		if _, lerr := os.Lstat(q); lerr != nil {
			if !errors.Is(lerr, fs.ErrNotExist) && !errors.Is(lerr, syscall.ENOTDIR) {
				return "", false, causef(lerr, "cannot inspect a state directory path")
			}
			if filepath.Dir(q) == q {
				return "", false, causef(lerr, "cannot inspect a state directory path")
			}
			continue
		}
		real, rerr := filepath.EvalSymlinks(q)
		if rerr != nil {
			return "", false, causef(rerr, "cannot resolve a state directory path")
		}
		return real, q == filepath.Clean(p), nil
	}
}

// execMaxSymlinkHops matches the kernel's limit (Linux 40, macOS 32 is
// lower, so anything resolvable on either host fits).
const execMaxSymlinkHops = 40

// resolve follows raw, an absolute path exactly as git hands it to the
// kernel, the way the kernel does: component by component, following each
// symlink where it is met and applying ".." to the directory actually
// reached, never to the spelling (raw is not cleaned first, so
// /outside/link/../hooks leads to the parent of link's target).
//
// The workspace contains a path when the root directory's file identity is
// one of the directories it passes through to its end, so a different
// letter case on a case-insensitive volume, a bind mount or an outside alias
// cannot make a workspace path look outside.
//
// A symlink located in the workspace is refused: the command could
// retarget it after the check. onLink, when set, accepts such a link
// instead (macOS pins .git symlink chains entry by entry) and receives its
// path. A workspace component that is missing, or that is not a directory
// but has components after it, is reported missing or refused: the command
// could create or replace it. Outside the workspace the same cases simply
// mean nothing there can be reached.
func (r *pathResolver) resolve(raw string, onLink func(link string)) (hostPath, error) {
	if !strings.HasPrefix(raw, "/") {
		return hostPath{}, errorf("exec refused: a path git uses is not absolute")
	}
	type elem struct {
		name   string
		inside bool
		root   bool
	}
	slash, err := os.Lstat("/")
	if err != nil {
		return hostPath{}, causef(err, "exec refused: cannot inspect /")
	}
	slashIsRoot := idOf(slash) == r.rootID
	var stack []elem
	inside := func() bool {
		if len(stack) == 0 {
			return slashIsRoot
		}
		return stack[len(stack)-1].inside
	}
	spell := func(extra ...string) string {
		// Inside: the root plus what follows the deepest root component.
		start, prefix := 0, ""
		if inside() {
			prefix = r.root
			for i := len(stack) - 1; i >= 0; i-- {
				if stack[i].root {
					start = i + 1
					break
				}
			}
		}
		parts := []string{}
		for _, e := range stack[start:] {
			parts = append(parts, e.name)
		}
		parts = append(parts, extra...)
		if prefix == "" {
			return "/" + strings.Join(parts, "/")
		}
		if len(parts) == 0 {
			return prefix
		}
		return prefix + "/" + strings.Join(parts, "/")
	}
	var pins []string
	rest := rawComponents(raw)
	for hops := 0; len(rest) > 0; {
		c := rest[0]
		rest = rest[1:]
		if c == ".." {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			continue
		}
		parentInside := inside()
		next := spell(c)
		info, err := os.Lstat(next)
		switch {
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
			if !parentInside {
				return hostPath{path: next}, nil
			}
			for _, x := range rest {
				if x == ".." {
					return hostPath{}, errorf("exec refused: a path git uses goes through a workspace directory that does not exist, and then \"..\"; the sandbox cannot tell where it would lead")
				}
			}
			r.pins = append(r.pins, pins...)
			return hostPath{path: spell(append([]string{c}, rest...)...), inside: true}, nil
		case err != nil:
			return hostPath{}, causef(err, "exec refused: cannot inspect a path git uses for this workspace")
		case info.Mode()&os.ModeSymlink != 0:
			// Every hop is checked for hard links like the file it ends at:
			// nothing the protection logic follows may have a second name.
			if err := r.refuseLink(info, parentInside); err != nil {
				return hostPath{}, err
			}
			if parentInside {
				if onLink == nil {
					return hostPath{}, errorf("exec refused: a path git uses goes through a symlink inside the workspace (%s); the sandbox cannot keep its target fixed", r.name(next))
				}
				onLink(next)
			}
			if hops++; hops > execMaxSymlinkHops {
				return hostPath{}, errorf("exec refused: too many symlinks resolving a path git uses")
			}
			link, err := os.Readlink(next)
			if err != nil {
				return hostPath{}, causef(err, "exec refused: cannot read a symlink on a path git uses")
			}
			if strings.HasPrefix(link, "/") {
				stack = stack[:0]
			}
			rest = append(rawComponents(link), rest...)
		case !info.IsDir() && len(rest) > 0:
			if parentInside {
				return hostPath{}, errorf("exec refused: a path git uses goes through a workspace entry that is not a directory (%s); the sandbox cannot protect it", r.name(next))
			}
			return hostPath{path: next}, nil
		default:
			// The path ends here (a directory may be followed further). A
			// regular file it names is one git reads, wherever it is.
			if err := r.refuseLink(info, parentInside); err != nil {
				return hostPath{}, err
			}
			isRoot := idOf(info) == r.rootID
			stack = append(stack, elem{name: c, inside: parentInside || isRoot, root: isRoot})
			if parentInside && !isRoot && info.IsDir() && len(rest) > 0 {
				pins = append(pins, spell())
			}
		}
	}
	r.pins = append(r.pins, pins...)
	return hostPath{path: spell(), inside: inside(), exists: true}, nil
}

// Limits on what protectGit inspects. Reaching one refuses exec; nothing
// stops early and runs with part of the metadata unchecked. Variables so
// tests can lower them.
var (
	execMaxGitDirs     = 4096      // git directories (repositories, admin dirs, commondirs)
	execMaxGitMetaWalk = 1_000_000 // entries listed in git directories and what they reach
	execMaxAltDepth    = 16        // objects/info/alternates nesting (git stops at 5)
)

// protectReachable protects one path that git metadata or config reaches:
// inside the workspace it becomes read-only (or is recorded missing), and,
// wherever it is, every symlink under it is followed the same way, since git
// follows them too.
// protectTarget protects a program or file git config names (see
// resolveTarget): inside the workspace it becomes read-only, or is
// recorded missing so the command cannot create it. Outside, nothing the
// command can write leads to it; it is not walked, since what a program
// does with other files is that program's behavior, not git's.
func (g *gitProtection) protectTarget(r *pathResolver, raw string) error {
	hp, err := r.resolveTarget(raw)
	if err != nil {
		return err
	}
	if !hp.inside {
		return nil
	}
	return g.protectResolved(r, hp)
}

// refuseInside refuses exec when a program host git runs, or a file it
// reads or writes, that git config names resolves into the workspace,
// existing or not: the command could write it (or create it) and host git
// would run or trust it outside the sandbox. Round 12 refuses instead of
// keeping it read-only: a program's behavior depends on more than its own
// file (an interpreter loads code from beside its script), which no
// read-only rule can bound. Outside, nothing the command can write leads
// to it (resolveTarget refuses a hard link into the workspace). The error
// names ref.label, never the path (exec_errors.go).
func (g *gitProtection) refuseInside(r *pathResolver, ref labeledPath, what label) error {
	hp, err := r.resolveTarget(ref.path)
	if err != nil {
		return wrapf(err, " (%s)", ref.label)
	}
	if hp.inside {
		return errorf("exec refused: %s names a %s inside this workspace (or one the command could create there); host git runs or reads it outside the sandbox, so the command could change what it does. Point it outside the workspace or unset it", ref.label, what)
	}
	if what == "program" && hp.exists {
		// Round 13: the program's own name passed checkProgram, but
		// what it resolves to (a symlink /usr/local/bin/pager ->
		// /bin/sh) is what host git runs; the same kind ban applies.
		// Round 15: the same allowlist (programAllowed), for every role
		// a setting runs it in; and when a setting passes it flags, which
		// were checked for the name it gives, the file must be that
		// program (sameProgram: exact base name).
		if !programAllowed(hp.path, ref.roles) {
			return errorf("exec refused: %s names a program that resolves to a shell, interpreter, program wrapper or project tool, or to a program Eyrie does not accept for this setting (text editors and diff/merge tools only as an editor or tool), which host git would run outside the sandbox. %s", ref.label, label(commandRuleHint)) // safe-label: a constant
		}
		if ref.flagged && !sameProgram(hp.path, ref.path) {
			return errorf("exec refused: %s passes flags to a program that resolves to a different program; Eyrie checks flags for the program a setting names. Name the program the link points to", ref.label)
		}
	}
	return nil
}

// from labels raw in errors; the resolved path is recorded under it
// (pathResolver.note).
func (g *gitProtection) protectReachable(r *pathResolver, raw string, from label) error {
	hp, err := r.resolve(raw, nil)
	if err != nil {
		return wrapf(err, " (%s)", from)
	}
	r.note(hp.path, from)
	return g.protectResolved(r, hp)
}

func (g *gitProtection) protectResolved(r *pathResolver, hp hostPath) error {
	switch {
	case !hp.exists && hp.inside:
		g.missing = append(g.missing, hp.path)
		return nil
	case !hp.exists:
		return nil
	case hp.inside:
		g.trees = append(g.trees, hp.path)
	}
	// resolve has refused a hard-linked file or symlink hop on the way.
	return g.walkLinks(r, hp.path)
}

// readGitFile is the one reader for every file the protection logic reads:
// .git pointer files (in the workspace, enclosing it, or nested in a git
// directory), commondir and gitdir files, config, config.worktree, include
// files and objects/info/alternates. A file it reads, and each symlink on
// the way to it, must have exactly one link: the sandbox keeps a path
// read-only, not every other name of the same file, so a second link
// anywhere in the workspace could rewrite what git reads (and what this
// decided to protect) while the command runs. label names the file in
// errors, which never show path itself: path may come from file contents
// (exec_errors.go). The link count is taken from
// the file actually opened (fstat), so no spelling or symlink can bypass it.
// exists is false for a missing file or one under a non-directory; any
// other error is returned, never taken as "no file".
func readGitFile(path string, what label) (data []byte, exists bool, err error) {
	missing := func(err error) bool {
		return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
	}
	// Symlink hops at the end of path (git opens the path and the kernel
	// follows them); directories on the way cannot be hard links.
	var final os.FileInfo
	cur := path
	for hops := 0; ; hops++ {
		info, err := os.Lstat(cur)
		if missing(err) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, causef(err, "exec refused: cannot inspect %s, which git uses for this workspace", what)
		}
		at := what
		if cur != path {
			at = labelf("a symlink target of %s", what)
		}
		if err := refuseHardLink(at, info); err != nil {
			return nil, false, err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			final = info
			break
		}
		if hops >= execMaxSymlinkHops {
			return nil, false, errorf("exec refused: too many symlinks reading %s", what)
		}
		link, err := os.Readlink(cur)
		if err != nil {
			return nil, false, causef(err, "exec refused: cannot read a symlink on the way to %s", what)
		}
		cur = joinRaw(dirRaw(cur), link)
	}
	// Round 13: opening a FIFO blocks until a writer appears, and a socket
	// or other special file is nothing git reads as config; refuse them
	// before opening. A character device is allowed (/dev/null).
	if m := final.Mode(); !m.IsRegular() && !m.IsDir() && m&os.ModeCharDevice == 0 {
		return nil, false, errorf("exec refused: %s, which git reads for this workspace, is not a regular file", what)
	}
	f, err := os.Open(path)
	if missing(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, causef(err, "exec refused: cannot read %s, which host git may use for this workspace", what)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, false, causef(err, "exec refused: cannot inspect %s, which git uses for this workspace", what)
	}
	if info.Mode()&os.ModeCharDevice != 0 && info.Mode()&os.ModeDevice != 0 {
		// /dev/null, as in GIT_CONFIG_GLOBAL=/dev/null. A device node's
		// contents are not a file a second link could rewrite.
		return nil, true, nil
	}
	if !info.Mode().IsRegular() {
		return nil, false, errorf("exec refused: %s, which git reads for this workspace, is not a regular file", what)
	}
	if err := refuseHardLink(what, info); err != nil {
		return nil, false, err
	}
	data, err = io.ReadAll(f)
	if err != nil {
		return nil, false, causef(err, "exec refused: cannot read %s, which host git may use for this workspace", what)
	}
	return data, true, nil
}

// walkLinks lists everything under start (a resolved, existing path) and
// follows each symlink found there through the resolver, protecting
// workspace targets and walking them in turn. The links themselves need no
// pinning: they sit in a protected tree, or outside the workspace.
func (g *gitProtection) walkLinks(r *pathResolver, start string) error {
	info, err := os.Lstat(start)
	if err != nil {
		return causef(err, "exec refused: cannot inspect %s, which git uses for this workspace", r.name(start))
	}
	if !info.IsDir() {
		return nil
	}
	if g.walked == nil {
		g.walked = map[fileID]bool{}
	}
	stack := []string{start}
	for len(stack) > 0 {
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		dinfo, err := os.Lstat(dir)
		if err != nil {
			return causef(err, "exec refused: cannot inspect %s, which git uses for this workspace", r.name(dir))
		}
		if err := refuseHardLink(r.name(dir), dinfo); err != nil {
			return err
		}
		if id := idOf(dinfo); g.walked[id] || !dinfo.IsDir() {
			continue
		} else {
			g.walked[id] = true
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return causef(err, "exec refused: cannot list %s, which git uses for this workspace", r.name(dir))
		}
		// Discovery: a directory in here that git could open as a
		// repository (a bare repository nested in a git directory, a
		// submodule's git directory, an admin directory), or a .git entry
		// in here, is reported to protectGit, which evaluates its config
		// like any other repository's.
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		if looksLikeRepo(names) {
			g.foundRepos = append(g.foundRepos, dir)
		}
		for _, e := range entries {
			if g.metaWalked++; g.metaWalked > execMaxGitMetaWalk {
				return errorf("exec refused: git metadata for this workspace has more than %d entries; the sandbox cannot check them all", count(execMaxGitMetaWalk))
			}
			p := dir + "/" + e.Name()
			if isGitName(e.Name()) {
				g.foundEntries = append(g.foundEntries, p)
			}
			mode := e.Type() // os.ReadDir lstats entries whose d_type is unknown
			// Every file and symlink in a git directory, in the workspace or
			// outside it: a hard link to it in the workspace would be
			// writable.
			if mode.IsRegular() || mode&os.ModeType == 0 || mode&os.ModeSymlink != 0 {
				info, err := e.Info()
				if err != nil {
					return causef(err, "exec refused: cannot inspect %s, which git uses for this workspace", r.name(p))
				}
				if err := refuseHardLink(r.name(p), info); err != nil {
					return err
				}
			}
			switch {
			case mode.IsDir():
				stack = append(stack, p)
			case mode&os.ModeSymlink != 0:
				link, err := os.Readlink(p)
				if err != nil {
					return causef(err, "exec refused: cannot read symlink %s", r.name(p))
				}
				hp, err := r.resolve(joinRaw(dir, link), nil)
				if err != nil {
					return wrapf(err, " (symlink %s)", r.name(p))
				}
				r.note(hp.path, labelf("the target of symlink %s", r.name(p)))
				switch {
				case !hp.exists && hp.inside:
					g.missing = append(g.missing, hp.path)
				case !hp.exists:
				default:
					if hp.inside {
						g.trees = append(g.trees, hp.path)
					}
					stack = append(stack, hp.path)
				}
			}
		}
	}
	return nil
}
