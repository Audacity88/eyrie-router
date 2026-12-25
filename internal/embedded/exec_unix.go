//go:build darwin || linux

package embedded

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/Audacity88/eyrie-router/internal/gitsafe"
)

// Resource ceilings for one approved command. On macOS RLIMIT_NPROC counts
// every process of the user, so the ceiling is the user's current count plus
// execMaxProcs (the tracker also enforces execMaxProcs directly). Variables,
// not constants, so tests can lower them.
var (
	execMaxProcs      = 256
	execMaxFileBlocks = 2 * 1024 * 1024 // 512-byte blocks: 1 GiB per file
	execMaxCPUSeconds = 60
)

// execTrackPoll is how often the tracker enforces the process cap while the
// command runs. execDrainLimit bounds the wait for output EOF after cleanup.
const (
	execTrackPoll  = 10 * time.Millisecond
	execDrainLimit = 5 * time.Second
)

// execMaxGitWalk bounds the workspace scan for .git entries; past it exec
// refuses rather than run with an unprotected repository.
var execMaxGitWalk = 200000

var errExecProcLimit = errorf("exec stopped: process limit exceeded")

// limitedShell returns argv that applies hard rlimits before running command
// with /bin/sh -c. The command is passed as $1, never spliced into the script.
func limitedShell(command string) ([]string, error) {
	procs, err := userProcessCount()
	if err != nil {
		return nil, causef(err, "exec process limit")
	}
	nproc := uint64(procs + execMaxProcs)
	var lim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NPROC, &lim); err == nil && lim.Max < nproc {
		nproc = lim.Max
	}
	script := "ulimit -t " + strconv.Itoa(execMaxCPUSeconds) +
		" && ulimit -f " + strconv.Itoa(execMaxFileBlocks) +
		" && " + ulimitProcs(strconv.FormatUint(nproc, 10)) +
		ulimitMemory +
		` || { echo "eyrie: cannot apply exec resource limits" >&2; exit 125; }` +
		"\nexec /bin/sh -c \"$1\""
	return []string{"/bin/sh", "-c", script, "sh", command}, nil
}

func runSandbox(ctx context.Context, cmd *exec.Cmd, mark *execMark) (string, error) {
	// A new session makes the launcher the leader of a fresh session and
	// process group; descendants that start their own group (set -m) stay in
	// the session and are found by the tracker.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = time.Second
	// Our own pipe, so Wait returns when the shell exits rather than when the
	// last background job closes its copy of stdout.
	r, w, err := os.Pipe()
	if err != nil {
		return "", causef(err, "exec output pipe")
	}
	defer r.Close()
	cmd.Stdout, cmd.Stderr = w, w
	output := new(execOutput)
	if err := cmd.Start(); err != nil {
		w.Close()
		return "", causef(err, "exec sandbox start refused")
	}
	w.Close()
	copied := make(chan struct{})
	go func() {
		io.Copy(output, r)
		close(copied)
	}()
	tracker := newProcTracker(cmd.Process.Pid, mark)
	limitHit := make(chan struct{})
	stopTrack := make(chan struct{})
	tracked := make(chan struct{})
	go func() {
		defer close(tracked)
		tracker.watch(stopTrack, limitHit)
	}()
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	var limitErr error
	select {
	case err = <-waited:
	case <-limitHit:
		limitErr = errExecProcLimit
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		err = <-waited
	}
	close(stopTrack)
	<-tracked
	// Nothing the command started may outlive the call: background jobs,
	// set -m groups and reparented orphans are stopped and killed here.
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	killErr := tracker.killAll()
	// Once every sandboxed process is gone, nothing holds the pipe's write
	// end, so EOF follows at once. Waiting longer means something survived
	// that the tracker could not see: report it instead of returning as if
	// the command had finished.
	drained := true
	select {
	case <-copied:
	case <-time.After(execDrainLimit):
		drained = false
		r.Close()
		<-copied
	}
	result := output.String()
	if killErr != nil {
		return result, killErr
	}
	if !drained {
		return result, errorf("exec: output still held open after the sandboxed processes were killed; a descendant may have survived")
	}
	if limitErr != nil {
		return result, limitErr
	}
	if ctx.Err() != nil {
		return result, causef(ctx.Err(), "exec cancelled")
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && !sandboxLauncherRefused(exitErr.ExitCode(), result) {
		// The approved command ran and failed. Return its capped stdout/stderr
		// together with the exit status, as the pre-sandbox tool did; an error
		// here would make the agent loop discard the diagnostics.
		return result + "\nexit status: " + exitStatus(exitErr), nil
	}
	if err != nil {
		return result, causef(err, "sandboxed exec failed")
	}
	return result, nil
}

// exitStatus renders a numeric code, or the signal for a signalled child.
func exitStatus(e *exec.ExitError) string {
	if ws, ok := e.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return "signal " + ws.Signal().String()
	}
	return strconv.Itoa(e.ExitCode())
}

// Host tools run git in the workspace, and git runs hooks, core.fsmonitor,
// core.pager and similar settings from the repository it finds. The sandbox
// therefore must not change any repository host git could use: .git entries
// (directory, gitdir file or symlink), the gitdir and commondir targets they
// name, and bare repositories inside the workspace. It must not rename the
// directories leading to them either, since moving one and recreating the
// path would hand host git a planted repository.
type gitProtection struct {
	root    string
	trees   []string // read-only subtrees: git dirs, .git files, targets
	links   []string // .git symlinks and every symlink hop they traverse
	anchors []string // directories whose entry must not be renamed or removed
	seen    gitSeen  // .git entries and bare repositories, for the post-run check
	// missing are workspace paths a repository's config delegates to
	// (include.path, core.hooksPath) that do not exist yet. The command
	// must not create them: macOS denies it by path; Linux cannot mount
	// over a missing path and refuses the call.
	missing []string
	// walked and metaWalked bound walkLinks: directories already listed,
	// and the entries listed in all.
	walked     map[fileID]bool
	metaWalked int
	// foundRepos and foundEntries are what walkLinks discovered in the
	// trees it walked: directories that look like repositories and .git
	// entries. protectGit adds each to the git directories it evaluates.
	foundRepos, foundEntries []string
}

// gitSeen identifies each repository-like path by its file identity, so a
// replaced entry is detected even when the path is unchanged.
type gitSeen map[string]fileID

type fileID struct{ dev, ino uint64 }

func idOf(info os.FileInfo) fileID {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return fileID{uint64(st.Dev), uint64(st.Ino)}
	}
	return fileID{}
}

// within is lexical: use it only for paths spelled from the same root (the
// workspace walk and pathResolver results). Whether the workspace contains a
// path named by git metadata or config is decided by pathResolver.resolve.
func within(root, path string) bool {
	return path == root || strings.HasPrefix(path, root+string(filepath.Separator))
}

// isGitName matches .git case-insensitively: APFS and HFS+ are
// case-insensitive by default, so host git opens .GIT as .git.
func isGitName(name string) bool { return strings.EqualFold(name, ".git") }

// isRepoName matches the names that make a directory a repository to git.
// It folds case: APFS and HFS+ are case-insensitive by default, and Linux can
// have case-folding directories too.
func isRepoName(name, want string) bool { return strings.EqualFold(name, want) }

// looksLikeRepo reports a directory git might accept as a repository on its
// own (bare repository or worktree administrative directory). It is broader
// than git's own test on purpose: HEAD of any type (git accepts a symlinked
// HEAD) plus any objects, refs or commondir entry, symlinks included (git
// follows them).
func looksLikeRepo(names []string) bool {
	head, other := false, false
	for _, n := range names {
		switch {
		case isRepoName(n, "HEAD"):
			head = true
		case isRepoName(n, "objects"), isRepoName(n, "refs"), isRepoName(n, "commondir"):
			other = true
		}
	}
	return head && other
}

// hasHead reports a HEAD entry of any type, in any letter case: the one
// name git requires of every git directory.
func hasHead(names []string) bool {
	for _, n := range names {
		if isRepoName(n, "HEAD") {
			return true
		}
	}
	return false
}

// gitScan is what one workspace walk found. seen identifies each path by
// file identity, so a replaced entry is detected even when the path is
// unchanged.
type gitScan struct {
	entries []string // .git entries of any type, in any letter case
	bare    []string // directories that look like repositories on their own
	blind   []string // directories the walk could not list or look inside
	// seeds are directories holding a HEAD entry (any type, any letter
	// case) that do not look like repositories yet. Adding objects and
	// refs, or a commondir, would complete one; the caller keeps them
	// read-only. They are not in seen: one completed after the scan is
	// a new repository to the post-run check.
	seeds []string
	seen  gitSeen
	// aliased are workspace entries (outside git directories, which
	// refuseHardLinks checks) that are not directories and either have
	// more than one hard link or are special files: device nodes,
	// sockets and FIFOs. Round 13 (Astra e9109a9 #1) refuses exec when
	// there is any (protectGit, guarantee (a)): the sandbox protects
	// paths, so a second name for a file anywhere in the writable
	// workspace could alias one outside it, or one Eyrie protects, and a
	// device node or socket reaches outside the workspace by itself.
	// Only the first few are kept, for the message.
	aliased      []string
	aliasedKinds []label
}

// execMaxAliasedShown bounds the aliased entries a refusal names.
const execMaxAliasedShown = 3

var errGitWalkLimit = errorf("exec refused: workspace too large to protect its git repositories")

// scanGit walks root without following symlinks. It does not descend into
// .git entries or repository directories. A directory it cannot list or
// whose entries it cannot inspect is reported as blind, never skipped
// silently: the command could have written a repository there and then
// removed its own access. limit bounds the number of entries visited.
func scanGit(root string, limit int) (*gitScan, error) {
	s := &gitScan{seen: gitSeen{}}
	record := func(list *[]string, path string) {
		*list = append(*list, path)
		if info, err := os.Lstat(path); err == nil {
			s.seen[path] = idOf(info)
		} else {
			s.seen[path] = fileID{}
		}
	}
	// count bounds the entries inspected (lstat) and the directories
	// descended. A directory whose entries would exceed it is still checked
	// by name, for .git entries and repository shape, but not descended;
	// read bounds the names read in all. Either one exceeded makes the scan
	// partial: it returns what it found with errGitWalkLimit, so the caller
	// can neutralize that before failing.
	count, read, partial := 0, 0, false
	stack := []string{root}
	for len(stack) > 0 {
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if read > 4*limit {
			return s, errGitWalkLimit
		}
		names, err := readNames(dir)
		if err != nil {
			if dir == root {
				return nil, err
			}
			record(&s.blind, dir)
			continue
		}
		read += len(names)
		if looksLikeRepo(names) {
			record(&s.bare, dir)
			continue
		}
		if hasHead(names) {
			s.seeds = append(s.seeds, dir)
		}
		if count+len(names) > limit {
			partial = true
			for _, name := range names {
				if isGitName(name) {
					record(&s.entries, filepath.Join(dir, name))
				}
			}
			continue
		}
		count += len(names)
		var subdirs []string
		blind := false
		for _, name := range names {
			path := filepath.Join(dir, name)
			if isGitName(name) {
				record(&s.entries, path)
				continue
			}
			info, err := os.Lstat(path)
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					blind = true // listable but not searchable
				}
				continue
			}
			if info.IsDir() {
				subdirs = append(subdirs, path)
			} else if kind := aliasKind(info); kind != "" {
				if len(s.aliased) < execMaxAliasedShown {
					s.aliased = append(s.aliased, path)
					s.aliasedKinds = append(s.aliasedKinds, kind)
				} else {
					s.aliased = append(s.aliased, "")
				}
			}
		}
		if blind {
			record(&s.blind, dir)
			continue
		}
		sort.Sort(sort.Reverse(sort.StringSlice(subdirs)))
		stack = append(stack, subdirs...)
	}
	if partial {
		return s, errGitWalkLimit
	}
	return s, nil
}

// aliasKind is why a workspace entry that is not a directory could name
// something outside the path the sandbox protects: a second hard link
// (regular file or symlink), or a special file. "" for an ordinary file
// or symlink.
func aliasKind(info os.FileInfo) label {
	m := info.Mode()
	switch {
	case m.IsDir():
		return "" // a directory's link count is its subdirectories
	case m&os.ModeDevice != 0:
		return "is a device node"
	case m&os.ModeSocket != 0:
		return "is a socket"
	case m&os.ModeNamedPipe != 0:
		return "is a FIFO"
	case m&os.ModeIrregular != 0:
		return "is a special file"
	case nlinkOf(info) > 1:
		return labelf("has %d hard links", count(nlinkOf(info)))
	}
	return ""
}

// refuseAliased is the Round 13 rule for hard links and special files in
// the writable workspace (gitScan.aliased).
func refuseAliased(root string, s *gitScan) error {
	if len(s.aliased) == 0 {
		return nil
	}
	var names []gitsafe.Arg
	shown := ""
	for i, p := range s.aliased {
		if p == "" || i >= execMaxAliasedShown {
			continue
		}
		if shown != "" {
			shown += "; "
		}
		shown += "%s %s"
		names = append(names, gitsafe.InWorkspace(root, p), s.aliasedKinds[i])
	}
	list := labelf(shown, names...)
	return errorf("exec refused: %d workspace entries could name a file outside the paths the sandbox protects (%s). The sandbox protects paths, not files: a second hard link in the workspace writes the same file as its other name (which may be outside the workspace, or git metadata), and a device node, socket or FIFO reaches outside the workspace by itself. Replace each hard link with a copy (cp -p it to a new name and mv that back), and move special files out of the workspace. Hard-linked trees (pnpm stores, cp -al copies, node_modules installed with hard links, git clones of a local repository) refuse exec for the same reason; see the threat model", count(len(s.aliased)), list)
}

func readNames(dir string) ([]string, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdirnames(-1)
}

// readPointer reads a .git gitfile (prefix gitdirPrefix), a commondir file
// or a worktrees/<id>/gitdir file (prefix ""). A missing file is not a
// pointer; any other read error is returned, never taken as "no pointer".
// It reads through readGitFile, so a pointer with a second hard link
// refuses exec, and parses with parseGitPointer, which reads the file the
// way git does or refuses.
//
// what names the file in errors (exec_errors.go): never its path when
// that is outside the workspace or derived from file contents.
func readPointer(path string, what label, prefix string) (string, bool, error) {
	data, exists, err := readGitFile(path, labelf("git pointer file %s", what))
	if err != nil || !exists {
		return "", false, err
	}
	return parseGitPointer(what, data, prefix)
}

// unusualPathText reports text that, used as a path, could be read
// differently by git and by Eyrie or a person: control characters
// (CR, LF, NUL, ...), invalid UTF-8, or whitespace at either end.
func unusualPathText(s string) bool {
	if s == "" {
		return false
	}
	if !utf8.ValidString(s) {
		return true
	}
	for _, c := range s {
		if c < 0x20 || c == 0x7f || unicode.IsControl(c) {
			return true
		}
	}
	first, _ := utf8.DecodeRuneInString(s)
	last, _ := utf8.DecodeLastRuneInString(s)
	return unicode.IsSpace(first) || unicode.IsSpace(last)
}

// gitdirPrefix is the exact prefix git requires of a gitfile
// (read_gitfile_gently: starts_with(buf, "gitdir: ")), one space included.
const gitdirPrefix = "gitdir: "

// execMaxPointerSize is git's limit on a gitfile (1 MiB); git refuses a
// larger one.
const execMaxPointerSize = 1 << 20

// parseGitPointer reads a pointer file as git does, and refuses exec on
// anything where Eyrie and some git could read a different path.
//
// Git (setup.c read_gitfile_gently and get_common_dir_noenv) strips only
// trailing CR and LF bytes, then uses every remaining byte as the path:
// "gitdir: /x \n" names "/x ", a different directory from "/x". The
// worktrees/<id>/gitdir file is read with strbuf_rtrim instead, which
// strips all trailing whitespace. Rather than mirror each reader and each
// git version, the value must be unambiguous: after the trailing CR/LF
// git strips, no whitespace or control byte may remain at either end, and
// no NUL (git stops at it), CR, LF or other control byte may appear
// anywhere. Any of these refuses exec.
//
// With a prefix (a .git gitfile), a file not starting with exactly
// "gitdir: " is not a pointer to git: git dies on it (invalid gitfile)
// and uses no directory, and the file itself stays protected. A file that
// is almost a pointer (another letter case, other whitespace, a missing
// space, a byte order mark, leading blanks) refuses exec rather than being
// judged "not a pointer", in case some git reads it differently.
func parseGitPointer(what label, data []byte, prefix string) (string, bool, error) {
	form := label(`"gitdir: " followed by the path`)
	if prefix == "" {
		form = "just the path"
	}
	refuse := func(why label) (string, bool, error) {
		return "", false, errorf("exec refused: git pointer file %s %s; git could read it as a different path than the sandbox protects. Rewrite it as one line (%s) with no extra spaces", what, why, form)
	}
	if len(data) > execMaxPointerSize {
		return refuse("is larger than git's 1 MiB limit")
	}
	s := string(data)
	if strings.IndexByte(s, 0) >= 0 {
		return refuse("contains a NUL byte")
	}
	s = strings.TrimRight(s, "\r\n")
	if prefix != "" {
		value, ok := strings.CutPrefix(s, prefix)
		if !ok {
			loose := strings.ToLower(strings.TrimLeft(strings.TrimPrefix(s, "\xef\xbb\xbf"), " \t\r\n\v\f"))
			if strings.HasPrefix(loose, strings.TrimSpace(prefix)) {
				return refuse(`is almost but not exactly a "gitdir: " pointer`)
			}
			return "", false, nil
		}
		s = value
	}
	if s == "" {
		return refuse("names no path")
	}
	if unusualPathText(s) {
		return refuse("has a control character, invalid UTF-8, or whitespace before or after the path")
	}
	return s, true, nil
}

// gitDirSet collects git directories once each, by file identity, so a
// directory reached under two spellings is inspected once. It also records
// which directories share configuration (a linked worktree's admin
// directory and the repository its commondir names), so protection can be
// computed per group once discovery is complete.
type gitDirSet struct {
	dirs      []hostPath
	labels    map[string]label // key -> how it was reached, for errors
	worktrees map[string][]string
	ids       map[fileID]string
	parent    map[string]string // union-find over keys: directories sharing config
}

// add records dir and the worktrees it serves, and returns its key (the
// spelling it was first added under).
func (s *gitDirSet) add(dir hostPath, what label, worktrees ...string) (string, error) {
	key := dir.path
	if info, err := os.Lstat(dir.path); err == nil {
		if k, ok := s.ids[idOf(info)]; ok {
			key = k
		} else {
			s.ids[idOf(info)] = key
		}
	}
	if _, ok := s.worktrees[key]; !ok {
		if len(s.dirs) >= execMaxGitDirs {
			return "", errorf("exec refused: this workspace reaches more than %d git directories; the sandbox cannot check them all", count(execMaxGitDirs))
		}
		s.dirs = append(s.dirs, dir)
		if s.labels == nil {
			s.labels = map[string]label{}
		}
		s.labels[key] = what
		s.worktrees[key] = nil
	}
	s.worktrees[key] = append(s.worktrees[key], worktrees...)
	return key, nil
}

func (s *gitDirSet) find(key string) string {
	for {
		p, ok := s.parent[key]
		if !ok || p == key {
			return key
		}
		key = p
	}
}

// share records that a and b use each other's configuration.
func (s *gitDirSet) share(a, b string) {
	if ra, rb := s.find(a), s.find(b); ra != rb {
		s.parent[ra] = rb
	}
}

// groups returns the directories that share configuration, each with the
// union of the worktrees any of them serves, in discovery order.
func (s *gitDirSet) groups() []gitRepoGroup {
	index := map[string]int{}
	var out []gitRepoGroup
	for _, d := range s.dirs {
		root := s.find(d.path)
		i, ok := index[root]
		if !ok {
			i = len(out)
			index[root] = i
			out = append(out, gitRepoGroup{})
		}
		out[i].dirs = append(out[i].dirs, d.path)
		out[i].labels = append(out[i].labels, s.labels[d.path])
		out[i].worktrees = append(out[i].worktrees, s.worktrees[d.path]...)
	}
	return out
}

// gitDirAt resolves a gitdir:, commondir or .git symlink target. A target in
// the workspace must exist as a directory, or the command could create it.
// ok is false for a target outside the workspace that does not exist: host
// git cannot open it and the command cannot create it.
//
// from names where raw came from (a pointer file, a .git entry, a listed
// directory) for errors; raw itself may be file contents and is not shown
// (exec_errors.go).
func gitDirAt(r *pathResolver, raw string, from label, onLink func(string)) (hostPath, bool, error) {
	hp, err := r.resolve(raw, onLink)
	if err != nil {
		return hp, false, wrapf(err, " (the git directory named by %s)", from)
	}
	if !hp.exists {
		if hp.inside {
			return hp, false, errorf("exec refused: the git directory named by %s is missing inside the workspace; the command could create it", from)
		}
		return hp, false, nil
	}
	if info, err := os.Stat(hp.path); err != nil || !info.IsDir() {
		if hp.inside {
			return hp, false, errorf("exec refused: the git directory named by %s is not a directory; the command could replace it", from)
		}
		return hp, false, nil
	}
	r.note(hp.path, labelf("the git directory named by %s", from))
	return hp, true, nil
}

// protectGit computes what the sandbox must keep read-only. Every path that
// repository metadata or config names is resolved by one function
// (pathResolver.resolve), and every git directory, in the workspace or
// outside it, is protected the same way: its whole tree is walked and each
// symlink in it followed. Layouts it cannot protect, and any limit reached,
// refuse exec.
func protectGit(root string) (*gitProtection, error) {
	scan, err := scanGit(root, execMaxGitWalk)
	if err != nil {
		return nil, err
	}
	r, err := newPathResolver(root)
	if err != nil {
		return nil, err
	}
	g := &gitProtection{root: root, seen: scan.seen}
	if err := refuseAliased(root, scan); err != nil {
		return nil, err
	}
	// A directory the walk cannot look inside may hold a repository, or a
	// hard link to a file git reads, which no read-only mount or path rule
	// covers. Refuse rather than run beside it.
	if len(scan.blind) > 0 {
		return nil, errorf("exec refused: the sandbox cannot list or inspect %s, so it cannot check it for git metadata or hard links to files git reads; restore read and search access (chmod u+rx) or remove it", r.name(scan.blind[0]))
	}
	set := &gitDirSet{worktrees: map[string][]string{}, ids: map[fileID]string{}, parent: map[string]string{}}
	addAt := func(raw string, from label, onLink func(string), worktrees ...string) (string, bool, error) {
		dir, ok, err := gitDirAt(r, raw, from, onLink)
		if err != nil || !ok {
			return "", false, err
		}
		key, err := set.add(dir, labelf("the git directory named by %s", from), worktrees...)
		return key, err == nil, err
	}
	for _, path := range scan.entries {
		info, err := os.Lstat(path)
		if err != nil {
			continue
		}
		worktree := filepath.Dir(path)
		name := r.name(path)
		switch {
		case info.IsDir():
			_, err = set.add(hostPath{path: path, inside: true, exists: true}, labelf("the git directory %s", name), worktree)
		case info.Mode().IsRegular():
			g.trees = append(g.trees, path)
			var dir string
			var ok bool
			if dir, ok, err = readPointer(path, name, gitdirPrefix); err == nil && ok {
				_, _, err = addAt(joinRaw(worktree, dir), name, nil, worktree)
			}
		case info.Mode()&os.ModeSymlink != 0:
			// macOS keeps a .git symlink chain usable by pinning each
			// link; Linux refuses links (exec_linux.go).
			var dir hostPath
			var ok bool
			dir, ok, err = gitDirAt(r, path, name, func(link string) { g.links = append(g.links, link) })
			if err == nil && (!ok || !dir.inside) {
				err = errorf("exec refused: .git symlink %s points outside the workspace or nowhere", name)
			}
			if err == nil {
				_, err = set.add(dir, labelf("the git directory named by %s", name), worktree)
			}
		default:
			g.trees = append(g.trees, path)
		}
		if err != nil {
			return nil, err
		}
	}
	for _, dir := range scan.bare {
		if _, err := set.add(hostPath{path: dir, inside: true, exists: true}, labelf("the bare repository %s", r.name(dir))); err != nil {
			return nil, err
		}
	}
	// A directory that already holds HEAD is one step from a repository:
	// the command could add objects and refs (or a commondir) and leave
	// host git a repository whose config and hooks it wrote. Keep each
	// read-only so no repository can be completed inside the sandbox. The
	// cost: a directory with an entry named HEAD (in any case) is
	// read-only to the command. The workspace root itself would make the
	// whole workspace read-only, so that refuses exec with a clear reason.
	for _, dir := range scan.seeds {
		if dir == root {
			return nil, errorf("exec refused: the workspace root %s has an entry named HEAD, so the command could turn the workspace itself into a git repository by adding objects and refs; rename or move it", gitsafe.WorkspaceRoot(root))
		}
		g.trees = append(g.trees, dir)
	}
	// Repositories above the workspace: host git run anywhere inside it
	// opens the nearest one.
	if err := enclosingRepos(g, r, set); err != nil {
		return nil, err
	}
	globals := hostGitConfigFiles()
	// Discovery and evaluation repeat until no new git directory appears:
	// evaluating config walks what it reaches, and a repository found
	// there must be evaluated too.
	for next := 0; ; {
		// Phase 1, discovery, to a fixed point. For each git directory (the
		// loop runs until no new one appears): the repository its
		// commondir names and the admin directories under worktrees/ are
		// added, joined with the directories they share config with; and
		// its whole tree is walked (walkLinks), wherever it is, following
		// every symlink. Every directory in that walk that looks like a
		// repository, and every .git entry in it, is a git directory too:
		// a bare repository nested in a bare repository, a submodule's git
		// directory, a repository inside objects/ or worktrees/, in the
		// workspace or in an enclosing repository's git directory.
		// Nothing is evaluated yet, so a repository found early still sees
		// the worktrees found later.
		for ; next < len(set.dirs); next++ {
			dir := set.dirs[next]
			key := set.find(dir.path)
			dirName := r.name(dir.path)
			// A linked worktree's admin directory names the shared
			// repository, whose config and hooks git also uses.
			commondir := labelf("commondir in %s", dirName)
			if common, ok, err := readPointer(dir.path+"/commondir", commondir, ""); err != nil {
				return nil, err
			} else if ok {
				ck, found, err := addAt(joinRaw(dir.path, common), commondir, nil)
				if err != nil {
					return nil, err
				}
				if found {
					set.share(key, ck)
				}
			}
			// Linked worktrees of this repository have admin directories
			// here even when the worktree itself is elsewhere; each has
			// its own config.worktree. An admin directory joins its
			// repository through its own commondir file, which is how git
			// finds the shared config.
			if err := addLinkedWorktrees(r, dir.path, func(admin string, worktrees ...string) error {
				_, _, err := addAt(admin, labelf("the worktrees/ entry %s", r.name(admin)), nil, worktrees...)
				return err
			}); err != nil {
				return nil, err
			}
			// The whole git directory, wherever it is: objects/, refs/,
			// config, hooks/, info/ and anything else may be a symlink git
			// follows, and anything in it may be a repository.
			if err := g.walkLinks(r, dir.path); err != nil {
				return nil, err
			}
			if err := g.protectAlternates(r, dir.path+"/objects"); err != nil {
				return nil, err
			}
			if err := g.addFound(r, set); err != nil {
				return nil, err
			}
		}
		// Phase 2, evaluation: the config of every directory in a group is
		// evaluated against every worktree of the group; the union is
		// protected. It is idempotent, so a rerun after more discovery
		// only adds.
		// The empty group evaluates the global and system config alone,
		// which host git uses even outside any repository.
		// Git itself, and the programs git runs from PATH when config
		// names none (DEFAULT_PAGER, DEFAULT_EDITOR, ssh, gpg).
		names := map[string]labeledPath{}
		for n, role := range map[string]programRole{"git": roleGit, "less": rolePager, "vi": roleEditor,
			"ssh": roleSSH, "gpg": roleSigner, "gpgsm": roleSigner, "ssh-keygen": roleSigner} {
			names[n] = labeledPath{path: n, label: labelf("a program host git runs by default (%s)", label(n)), roles: role} // safe-label: a constant above
		}
		for _, group := range append(set.groups(), gitRepoGroup{}) {
			refs, err := delegatedGitPaths(group, globals)
			if err != nil {
				return nil, err
			}
			for _, p := range refs.paths {
				if err := g.protectReachable(r, p.path, p.label); err != nil {
					return nil, err
				}
			}
			for _, p := range refs.targets {
				if err := g.protectTarget(r, p.path); err != nil {
					return nil, wrapf(err, " (%s)", p.label)
				}
			}
			// Round 12: a program host git runs, or a file it reads or
			// writes, that resolves into the workspace refuses exec
			// rather than being kept read-only.
			for _, p := range refs.programs {
				if err := g.refuseInside(r, p, "program"); err != nil {
					return nil, err
				}
			}
			for _, p := range refs.files {
				if err := g.refuseInside(r, p, "file"); err != nil {
					return nil, err
				}
			}
			for _, n := range refs.names {
				if old, ok := names[n.path]; !ok {
					names[n.path] = n
				} else {
					// Named by several settings: allowed for every
					// role, and judged as flagged if any passes flags.
					old.roles |= n.roles
					old.flagged = old.flagged || n.flagged
					names[n.path] = old
				}
			}
			for _, p := range refs.repos {
				if err := g.findLocalRepo(r, p.path); err != nil {
					return nil, wrapf(err, " (%s)", p.label)
				}
			}
		}
		// A program config names without a path, and git itself, are
		// found on PATH. Host git's PATH is the host tool's; Eyrie checks
		// its own (see protectSearchPath).
		if err := g.protectSearchPath(r, os.Getenv("PATH"), names); err != nil {
			return nil, err
		}
		// Config files host git reads for every repository, when the
		// workspace contains them (a workspace at or above the home
		// directory).
		for _, p := range globals {
			if err := g.protectReachable(r, p.path, p.label); err != nil {
				return nil, err
			}
		}
		if err := g.addFound(r, set); err != nil {
			return nil, err
		}
		if next == len(set.dirs) {
			break
		}
	}
	for _, dir := range set.dirs {
		if dir.inside {
			g.trees = append(g.trees, dir.path)
		}
	}
	g.trees = dedupeTrees(g.trees)
	// A read-only mount (Linux) or path rule (macOS) protects a path, not
	// the file behind it: a hard link elsewhere in the workspace would still
	// write it. Refuse when any protected file has more than one link.
	if err := g.refuseHardLinks(); err != nil {
		return nil, err
	}
	// A missing path inside a protected tree cannot be created anyway.
	var missing []string
	for _, p := range dedupeTrees(g.missing) {
		covered := false
		for _, t := range g.trees {
			covered = covered || within(t, p)
		}
		if !covered {
			missing = append(missing, p)
		}
	}
	g.missing = missing
	g.anchors = anchorsFor(root, append(append([]string{}, g.trees...), g.missing...), g.links, r.pins)
	return g, nil
}

// nlinkOf is the number of hard links to the file info describes.
func nlinkOf(info os.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Nlink)
	}
	return 0
}

// refuseHardLink refuses a protected regular file with more than one hard
// link. The sandbox protects paths (bwrap read-only mounts, Seatbelt path
// rules), not files: another link to the same file elsewhere in the
// workspace stays writable and changes what git reads. Eyrie does not look
// for the other links; any file with more than one refuses exec.
//
// Symlinks count too: a symlink cannot be rewritten in place, but one the
// protection logic follows must be a single name like every file it reads,
// so the rule has no exceptions to reason about. what names the file in
// the error (exec_errors.go).
func refuseHardLink(what label, info os.FileInfo) error {
	if (info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) && nlinkOf(info) != 1 {
		return errorf("exec refused: %s has %d hard links. Git reads it (repository metadata, or a file git config points to), and the sandbox can keep a path read-only but not every other name of the same file, so a link elsewhere could change it. Replace it with a single copy (for example cp -p it to a new name and mv that back over it), then retry", what, count(nlinkOf(info)))
	}
	return nil
}

// refuseHardLinks checks every file in the workspace trees the sandbox keeps
// read-only (g.trees). Anything in them it cannot inspect refuses exec too:
// it might be a second link to a protected file.
func (g *gitProtection) refuseHardLinks() error {
	seen := 0
	for _, tree := range g.trees {
		stack := []string{tree}
		for len(stack) > 0 {
			path := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen++; seen > execMaxGitMetaWalk {
				return errorf("exec refused: protected git metadata in this workspace has more than %d entries; the sandbox cannot check them all for hard links", count(execMaxGitMetaWalk))
			}
			name := labelf("%s", gitsafe.InWorkspace(g.root, path))
			info, err := os.Lstat(path)
			if err != nil {
				return causef(err, "exec refused: cannot inspect %s, which the sandbox must keep read-only, to check it for hard links", name)
			}
			if err := refuseHardLink(name, info); err != nil {
				return err
			}
			if kind := aliasKind(info); kind != "" && !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
				// Round 13: a special file in protected metadata.
				return errorf("exec refused: %s, which the sandbox keeps read-only, %s; move it out of the workspace", name, kind)
			}
			if !info.IsDir() {
				continue
			}
			names, err := readNames(path)
			if err != nil {
				return causef(err, "exec refused: cannot list %s, which the sandbox must keep read-only, to check it for hard links", name)
			}
			for _, name := range names {
				stack = append(stack, path+"/"+name)
			}
		}
	}
	return nil
}

// addLinkedWorktrees calls add for each admin directory under
// dir/worktrees, with the worktree its gitdir file names.
func addLinkedWorktrees(r *pathResolver, dir string, add func(admin string, worktrees ...string) error) error {
	entries, err := os.ReadDir(dir + "/worktrees")
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return causef(err, "exec refused: cannot list worktrees/ in %s", r.name(dir))
	}
	for _, e := range entries {
		admin := dir + "/worktrees/" + e.Name()
		var worktrees []string
		if gitFile, ok, err := readPointer(admin+"/gitdir", labelf("gitdir in %s", r.name(admin)), ""); err != nil {
			return err
		} else if ok {
			worktrees = append(worktrees, dirRaw(joinRaw(admin, gitFile)))
		}
		if err := add(admin, worktrees...); err != nil {
			return err
		}
	}
	return nil
}

// protectAlternates protects the object directories objects/info/alternates
// names (git reads objects from them), nested as git nests them.
func (g *gitProtection) protectAlternates(r *pathResolver, objects string) error {
	queue := []string{objects}
	for depth := 0; len(queue) > 0; depth++ {
		if depth > execMaxAltDepth {
			return errorf("exec refused: objects/info/alternates nested more than %d deep under %s", count(execMaxAltDepth), r.name(objects))
		}
		var next []string
		for _, dir := range queue {
			// A nested file's path comes from an alternates entry, which
			// is file contents and is not shown (exec_errors.go).
			file := labelf("objects/info/alternates in %s", r.name(dirRaw(objects)))
			if depth > 0 {
				file = labelf("an alternates file nested under objects/info/alternates in %s", r.name(dirRaw(objects)))
			}
			data, exists, err := readGitFile(dir+"/info/alternates", labelf("git alternates file %s", file))
			if err != nil {
				return err
			}
			if !exists {
				continue
			}
			// git (object-file.c link_alt_odb_entries) splits on LF only,
			// skips empty lines and lines starting with '#', unquotes a
			// line starting with '"', and keeps every other byte, CR and
			// blanks included; a NUL ends the whole file for git. Refuse
			// what git and Eyrie could read differently.
			if bytes.IndexByte(data, 0) >= 0 {
				return errorf("exec refused: %s contains a NUL byte; git stops reading there, so the sandbox cannot tell which object directories git uses", file)
			}
			for _, line := range strings.Split(string(data), "\n") {
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				if strings.HasPrefix(line, "\"") {
					return errorf("exec refused: %s has a quoted entry the sandbox does not parse", file)
				}
				if unusualPathText(line) {
					return errorf("exec refused: %s has an entry with a control character or leading or trailing whitespace; git would use those bytes as part of the path. Rewrite the entry as a plain path", file)
				}
				raw := joinRaw(dir, line)
				if err := g.protectReachable(r, raw, labelf("an entry in %s", file)); err != nil {
					return err
				}
				next = append(next, raw)
			}
		}
		queue = next
	}
	return nil
}

// enclosingRepos adds repositories above the workspace that host git would
// discover from inside it: a .git entry (directory, gitdir: file or symlink)
// or a bare repository at any ancestor, up to the filesystem root. Git stops
// at the nearest valid one; this keeps going, because a nearer one git
// rejects makes git look further. It ignores GIT_CEILING_DIRECTORIES and the
// filesystem boundary on purpose: they live in the environment of whatever
// host tool runs git later, not Eyrie's, and protecting a repository git
// would not open only costs a refused write.
func enclosingRepos(g *gitProtection, r *pathResolver, set *gitDirSet) error {
	level := 0
	for dir := filepath.Dir(r.root); ; dir = filepath.Dir(dir) {
		level++
		dirName := labelf("the directory %d level(s) above the workspace", count(level))
		r.note(dir, dirName)
		entry := joinRaw(dir, ".git")
		info, err := os.Lstat(entry)
		switch {
		case err == nil:
			hp, ok, err := g.gitEntryDir(r, entry, info)
			if err != nil {
				return err
			}
			if ok {
				if _, err := set.add(hp, labelf("the git directory named by .git in %s", dirName), dir); err != nil {
					return err
				}
			}
		case !errors.Is(err, fs.ErrNotExist):
			return causef(err, "exec refused: cannot check .git in %s for an enclosing git repository", dirName)
		}
		if bareRepoAt(dir) {
			if _, err := set.add(hostPath{path: dir, exists: true}, dirName); err != nil {
				return err
			}
		}
		if filepath.Dir(dir) == dir {
			return nil
		}
	}
}

// gitEntryDir finds the git directory a .git entry outside the workspace
// scan names (an enclosing repository's, or one nested in a git directory),
// the way git opens it: stat follows symlinks, a directory is the git
// directory, and a regular file is a "gitdir:" pointer whose relative path
// is joined to the directory holding the entry, not to the symlink's
// target. Every file and symlink on the way is read or followed through
// readGitFile or pathResolver.resolve, so a second hard link to any of them
// refuses exec. A pointer file reached in the workspace through a symlink
// is kept read-only. ok is false when the entry leads to nothing git opens.
func (g *gitProtection) gitEntryDir(r *pathResolver, entry string, info os.FileInfo) (hostPath, bool, error) {
	parent := filepath.Dir(entry)
	pointer := entry
	name := r.name(entry)
	pointerName := name
	switch {
	case info.IsDir():
		return gitDirAt(r, entry, labelf("the .git directory %s", name), nil)
	case info.Mode()&os.ModeSymlink != 0:
		if err := refuseHardLink(name, info); err != nil {
			return hostPath{}, false, err
		}
		link, err := os.Readlink(entry)
		if err != nil {
			return hostPath{}, false, causef(err, "exec refused: cannot read symlink %s", name)
		}
		hp, err := r.resolve(joinRaw(parent, link), nil)
		if err != nil {
			return hostPath{}, false, wrapf(err, " (symlink %s)", name)
		}
		if !hp.exists {
			if hp.inside {
				return hostPath{}, false, errorf("exec refused: .git symlink %s points to a missing path inside the workspace; the command could create it", name)
			}
			return hostPath{}, false, nil
		}
		r.note(hp.path, labelf("the target of .git symlink %s", name))
		target, err := os.Lstat(hp.path)
		if err != nil {
			return hostPath{}, false, causef(err, "exec refused: cannot inspect what .git symlink %s points to", name)
		}
		if target.IsDir() {
			return hp, true, nil
		}
		if !target.Mode().IsRegular() {
			return hostPath{}, false, nil
		}
		if hp.inside {
			g.trees = append(g.trees, hp.path)
		}
		pointer = hp.path
		pointerName = labelf("the target of .git symlink %s", name)
	case !info.Mode().IsRegular():
		return hostPath{}, false, nil
	}
	target, ok, err := readPointer(pointer, pointerName, gitdirPrefix)
	if err != nil || !ok {
		return hostPath{}, false, err
	}
	return gitDirAt(r, joinRaw(parent, target), pointerName, nil)
}

// findLocalRepo queues the repository a local remote URL names for
// discovery: git opens path, path.git, path/.git or path.git/.git
// (path.c enter_repo), so each that looks like a git directory, or holds a
// .git entry, is added like a repository found in a git directory walk. Its
// config and hooks run when host git fetches or pushes there.
func (g *gitProtection) findLocalRepo(r *pathResolver, raw string) error {
	for _, c := range []string{raw, raw + ".git"} {
		hp, err := r.resolve(c, nil)
		if err != nil {
			return wrapf(err, " (a repository git config names as a remote)")
		}
		if !hp.exists {
			continue
		}
		r.note(hp.path, "a repository git config names as a remote")
		info, err := os.Stat(hp.path)
		if err == nil && info.Mode().IsRegular() {
			// A gitfile ("gitdir: ..."): enter_repo follows it, so it
			// stays as it is.
			if hp.inside {
				g.trees = append(g.trees, hp.path)
			}
			g.foundEntries = append(g.foundEntries, hp.path)
			continue
		}
		if err != nil || !info.IsDir() {
			continue
		}
		names, err := readNames(hp.path)
		if err != nil {
			return causef(err, "exec refused: cannot list a repository git config names as a remote")
		}
		if looksLikeRepo(names) {
			g.foundRepos = append(g.foundRepos, hp.path)
		}
		for _, n := range names {
			if isGitName(n) {
				g.foundEntries = append(g.foundEntries, hp.path+"/"+n)
			}
		}
	}
	return nil
}

// protectSearchPath checks Eyrie's PATH, which stands in for host git's.
// A relative or empty entry is the directory git runs in, and an entry
// inside the workspace is a directory the command could add programs to
// (any program git or a script it runs looks up, under any name), so
// either refuses exec. Outside the workspace, a name host git would look
// up (git itself, the programs git runs by default and each program
// config names without a path) can still lead into the workspace through
// a symlink, which refuses exec like a program config names by path (see
// refuseInside). names maps each name to its label for errors. Entries
// are named by position: PATH is an environment value (exec_errors.go).
func (g *gitProtection) protectSearchPath(r *pathResolver, search string, names map[string]labeledPath) error {
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	for i, dir := range filepath.SplitList(search) {
		if !strings.HasPrefix(dir, "/") {
			return errorf("exec refused: PATH entry %d is relative; host git runs programs its config names (editor, pager, credential helper, filters) from PATH, and a relative entry is whatever directory git runs in, possibly inside this workspace. Remove it from Eyrie's PATH", count(i+1))
		}
		hp, err := r.resolveTarget(dir)
		if err != nil {
			return wrapf(err, " (PATH entry %d)", count(i+1))
		}
		if hp.inside {
			return errorf("exec refused: PATH entry %d is inside this workspace; the command could put programs there that host git (or anything it runs) would find and run outside the sandbox. Remove it from Eyrie's PATH", count(i+1))
		}
		for _, n := range sorted {
			if err := g.refuseInside(r, labeledPath{path: joinRaw(dir, n), label: labelf("%s, found through PATH entry %d,", names[n].label, count(i+1)), roles: names[n].roles, flagged: names[n].flagged}, "program"); err != nil {
				return err
			}
		}
	}
	return nil
}

// addFound adds what walkLinks discovered since the last call to set:
// directories that look like repositories, and the git directories .git
// entries lead to (serving the directory that holds the entry).
func (g *gitProtection) addFound(r *pathResolver, set *gitDirSet) error {
	for len(g.foundRepos) > 0 || len(g.foundEntries) > 0 {
		repos, entries := g.foundRepos, g.foundEntries
		g.foundRepos, g.foundEntries = nil, nil
		for _, dir := range repos {
			name := labelf("the repository-like directory %s", r.name(dir))
			hp, ok, err := gitDirAt(r, dir, name, nil)
			if err != nil {
				return err
			}
			if ok {
				if _, err := set.add(hp, name); err != nil {
					return err
				}
			}
		}
		for _, entry := range entries {
			info, err := os.Lstat(entry)
			if err != nil {
				return causef(err, "exec refused: cannot inspect %s, which git uses for this workspace", r.name(entry))
			}
			hp, ok, err := g.gitEntryDir(r, entry, info)
			if err != nil {
				return err
			}
			if ok {
				if _, err := set.add(hp, labelf("the git directory named by %s", r.name(entry)), filepath.Dir(entry)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// bareRepoAt reports whether dir has what git requires of a git directory
// (HEAD, plus objects and refs or a commondir), checked by name only.
func bareRepoAt(dir string) bool {
	exists := func(name string) bool {
		_, err := os.Lstat(filepath.Join(dir, name))
		return err == nil
	}
	return exists("HEAD") && (exists("objects") && exists("refs") || exists("commondir"))
}

// dedupeTrees drops paths inside another protected tree; parents first.
func dedupeTrees(paths []string) []string {
	sort.Strings(paths)
	var out []string
	for _, p := range paths {
		if len(out) > 0 && within(out[len(out)-1], p) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// anchorsFor lists directories strictly between root and each protected path
// or link, plus each pinned directory (one a resolution passed through) and
// the directories leading to it, shallowest first, excluding any inside a
// protected tree. Paths here are all spelled from root, so the lexical
// within is exact.
func anchorsFor(root string, trees, links, pins []string) []string {
	set := map[string]bool{}
	for _, p := range append(append([]string{}, trees...), links...) {
		for dir := filepath.Dir(p); dir != root && within(root, dir); dir = filepath.Dir(dir) {
			set[dir] = true
		}
	}
	for _, p := range pins {
		for dir := p; dir != root && within(root, dir); dir = filepath.Dir(dir) {
			set[dir] = true
		}
	}
	var out []string
	for dir := range set {
		inside := false
		for _, t := range trees {
			if within(t, dir) {
				inside = true
				break
			}
		}
		if !inside {
			out = append(out, dir)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		di, dj := strings.Count(out[i], "/"), strings.Count(out[j], "/")
		if di != dj {
			return di < dj
		}
		return out[i] < out[j]
	})
	return out
}

// execMaxGitWalkAfter bounds the post-run walk. It is larger than the
// pre-run bound: the command may have added entries, and stopping early here
// would leave them unchecked (the call then fails closed).
var execMaxGitWalkAfter = 10 * execMaxGitWalk

// gitChanges checks the workspace after a run for .git entries and
// repository directories that appeared or were replaced, and for
// directories that can no longer be inspected.
//
// On every platform a finding fails the call with an error the user sees,
// and each finding is neutralized without deleting anything. On Linux this
// check is the control (bwrap cannot refuse creating the metadata). On
// macOS the profile refuses creating .git and HEAD and protectGit keeps
// every directory already holding HEAD read-only, so a finding there was
// made outside the sandbox (a concurrent clone, or a path the profile
// failed to cover); it is handled the same way, never only reported,
// because Eyrie cannot tell a concurrent clone from a sandbox escape. A .git entry is renamed aside and the HEAD inside a repository
// directory is renamed, so git no longer recognizes either; a directory the
// command made unreadable gets owner access back so it can be inspected.
// Nothing is removed, so a concurrent clone caught here can be renamed back.
func gitChanges(root string, before gitSeen) (string, error) {
	var actions []label
	handled := map[string]bool{}
	tag, err := quarantineTag()
	if err != nil {
		return "", failGitCheck(root, actions, causef(err, "cannot make a quarantine name"))
	}
	var limitErr error
	// Neutralizing a repository directory or restoring access exposes what
	// was beneath it, so rescan until nothing new is found.
	for round := 0; ; round++ {
		after, err := scanGit(root, execMaxGitWalkAfter)
		if err != nil && !errors.Is(err, errGitWalkLimit) {
			// The command may have removed access to the workspace root.
			changed, rerr := restoreOwnerAccess(root, root)
			if rerr != nil {
				return "", failGitCheck(root, actions, causef(rerr, "cannot list the workspace (%s); restoring owner access to it failed", gitsafe.Reason(err)))
			}
			if changed != "" {
				actions = append(actions, labelf("restored owner access to the workspace%s", changed))
			}
			after, err = scanGit(root, execMaxGitWalkAfter)
		}
		if errors.Is(err, errGitWalkLimit) {
			// Neutralize everything found so far, then fail: the rest of
			// the workspace was not checked.
			limitErr = err
		} else if err != nil {
			return "", failGitCheck(root, actions, causef(err, "cannot list the workspace"))
		}
		var found []gitFinding
		add := func(kind string, paths []string) {
			for _, p := range paths {
				if old, ok := before[p]; (!ok || old != after.seen[p]) && !handled[p] {
					found = append(found, gitFinding{kind, p})
				}
			}
		}
		add("entry", after.entries)
		add("repo", after.bare)
		add("blind", after.blind)
		if len(found) == 0 {
			break
		}
		if round >= 32 {
			return "", failGitCheck(root, actions, errorf("git metadata nested too deeply to neutralize"))
		}
		// Deepest first, so a rename never moves a path still to be handled.
		// Keep going past a failure so everything else is still neutralized.
		sort.Slice(found, func(i, j int) bool { return len(found[i].path) > len(found[j].path) })
		var failed []label
		for _, f := range found {
			action, err := neutralizeGit(root, f, tag, handled)
			if err != nil {
				failed = append(failed, gitsafe.Reason(err))
				handled[f.path] = true
				continue
			}
			actions = append(actions, action)
		}
		if len(failed) > 0 {
			return "", failGitCheck(root, actions, errorf("%s", boundedList(failed)))
		}
	}
	if limitErr != nil {
		return "", failGitCheck(root, actions, errorf("the workspace grew past %d entries during the command, so part of it was not checked", count(execMaxGitWalkAfter)))
	}
	if len(actions) == 0 {
		return "", nil
	}
	list := boundedList(actions)
	slog.Error("exec: the sandboxed command created git metadata in the workspace; the call failed and the metadata was neutralized",
		"workspace", root, "count", len(actions), "actions", string(list))
	return "", errorf("exec blocked: the command created git metadata that host git would trust "+
		"(hooks and core.fsmonitor run outside the sandbox). Eyrie neutralized it and deleted nothing: %s"+
		". Review these paths before renaming anything back; the command's output was withheld.", list)
}

type gitFinding struct{ kind, path string }

// failGitCheck is the fail-closed end of gitChanges: the workspace may hold
// git metadata Eyrie could not neutralize. It is marked tainted in Eyrie's
// state directory, outside the workspace, so later exec and branch sharing
// there are refused until the user reviews it and clears the mark. err is
// shown only through gitsafe.SafeText.
func failGitCheck(root string, actions []label, err error) error {
	why := gitsafe.Reason(err)
	reason := labelf("could not check or neutralize git metadata after a sandboxed command: %s", why)
	file, terr := gitsafe.MarkTainted(root, reason)
	slog.Error("exec: could not check the workspace for git metadata after a sandboxed command; workspace marked unsafe",
		"workspace", root, "err", gitsafe.SafeText(err), "taint_recorded", terr == nil, "taint_err", gitsafe.SafeText(terr))
	_ = file
	msg := labelf("exec blocked: could not check or neutralize git metadata after the command (%s)", why)
	if len(actions) > 0 {
		msg = labelf("%s. Neutralized, deleting nothing: %s", msg, boundedList(actions))
	}
	msg = labelf("%s. Do not run git in this workspace until it has been reviewed. ", msg)
	if terr != nil {
		msg = labelf("%sEyrie could not record the workspace as unsafe (%s); it is refused for the rest of this session only.", msg, gitsafe.Reason(terr))
	} else {
		msg = labelf("%sEyrie marked it unsafe in its exec taint records and refuses exec and branch sharing there until "+
			"you clear it with: eyrie exec-taint clear %s", msg, gitsafe.WorkspaceRoot(root))
	}
	return errorf("%s", msg)
}

func quarantineTag() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return ".eyrie-quarantine-" + hex.EncodeToString(b[:]), nil
}

// neutralizeGit makes one finding unusable to git without deleting it.
// Errors and actions name workspace paths relative to root only.
func neutralizeGit(root string, f gitFinding, tag string, handled map[string]bool) (label, error) {
	rel := func(p string) gitsafe.RelName { return gitsafe.InWorkspaceRel(root, p) }
	switch f.kind {
	case "entry":
		moved := f.path + tag
		changed, err := renameRestoring(root, f.path, moved)
		if err != nil {
			return "", causef(err, "move aside %s", rel(f.path))
		}
		handled[moved] = true
		// The moved directory would still be a repository to git run
		// inside it.
		if info, err := os.Lstat(moved); err == nil && info.IsDir() {
			more, err := renameHeads(root, moved, tag)
			if err != nil {
				return "", causef(err, "disable %s", rel(moved))
			}
			changed += more
		}
		return labelf("renamed %s to %s%s", rel(f.path), rel(moved), changed), nil
	case "repo":
		changed, err := renameHeads(root, f.path, tag)
		if err != nil {
			return "", causef(err, "disable %s", rel(f.path))
		}
		name := rel(filepath.Join(f.path, "HEAD"))
		return labelf("renamed %s to %s%s%s", name, name, label(tag), changed), nil // safe-label: tag is quarantineTag's fixed prefix and hex
	default: // blind
		changed, err := restoreOwnerAccess(root, f.path)
		if err == nil {
			return labelf("restored owner access to %s%s", rel(f.path), changed), nil
		}
		moved := f.path + tag
		more, rerr := renameRestoring(root, f.path, moved)
		if rerr != nil {
			return "", causef(rerr, "cannot inspect %s (%s) or move it aside", rel(f.path), gitsafe.Reason(err))
		}
		handled[moved] = true
		return labelf("could not inspect %s; renamed it to %s%s (do not run git inside it)", rel(f.path), rel(moved), more), nil
	}
}

// renameRestoring renames like renameNew. When permission is denied (the
// command removed write access from the parent or an ancestor, the
// workspace root included), it restores owner access from the root down to
// the parent and retries once. It reports the modes it changed.
func renameRestoring(root, from, to string) (label, error) {
	err := renameNew(from, to)
	if err == nil || !isPermission(err) {
		return "", err
	}
	changed, rerr := restoreOwnerAccess(root, filepath.Dir(from))
	if rerr != nil {
		return "", causef(rerr, "%s; restoring owner access failed", gitsafe.Reason(err))
	}
	if err := renameNew(from, to); err != nil {
		return "", err
	}
	return changed, nil
}

func isPermission(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM)
}

// renameNew renames without replacing an existing destination.
func renameNew(from, to string) error {
	if _, err := os.Lstat(to); err == nil {
		return errorf("the quarantine name already exists")
	}
	return execRename(from, to)
}

// execRename is os.Rename; tests replace it to force a quarantine failure.
var execRename = os.Rename

// renameHeads renames every HEAD entry (any letter case) in dir, restoring
// owner access to dir and its ancestors up to root when that is denied.
func renameHeads(root, dir, tag string) (label, error) {
	var changed label
	names, err := readNames(dir)
	if err != nil && isPermission(err) {
		if changed, err = restoreOwnerAccess(root, dir); err == nil {
			names, err = readNames(dir)
		}
	}
	if err != nil {
		return changed, err
	}
	for _, n := range names {
		if isRepoName(n, "HEAD") {
			more, err := renameRestoring(root, filepath.Join(dir, n), filepath.Join(dir, n+tag))
			changed += more
			if err != nil {
				return changed, err
			}
		}
	}
	return changed, nil
}

// restoreOwnerAccess gives the owner read, write and search permission on
// root, dir and each directory between them, and reports the old modes.
func restoreOwnerAccess(root, dir string) (label, error) {
	var chain []string
	for p := dir; within(root, p); p = filepath.Dir(p) {
		chain = append([]string{p}, chain...)
		if p == root {
			break
		}
	}
	var notes label
	for _, p := range chain {
		info, err := os.Lstat(p)
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", errorf("%s is not a directory", gitsafe.InWorkspaceRel(root, p))
		}
		if mode := info.Mode().Perm(); mode&0o700 != 0o700 {
			if err := os.Chmod(p, mode|0o700); err != nil {
				return "", err
			}
			if notes != "" {
				notes += ", "
			}
			notes += labelf("%s was %s", gitsafe.InWorkspaceRel(root, p), gitsafe.Mode(mode))
		}
	}
	if notes == "" {
		return "", nil
	}
	return " (" + notes + ")", nil
}

// boundedList joins at most execMaxGitPaths items within execMaxGitWarning
// bytes, plus a total count when anything was left out.
func boundedList(items []label) label {
	total := len(items)
	if total > execMaxGitPaths {
		items = items[:execMaxGitPaths]
	}
	var joined label
	for i, it := range items {
		if i > 0 {
			joined += "; "
		}
		joined += it
	}
	capped, cut := escapeControlsCapped(string(joined), "", execMaxGitWarning)
	list := label(capped) // safe-label: the items are labels; capping only shortens them
	if total > len(items) || cut {
		list += labelf(" ... (%d in total)", count(total))
	}
	return list
}
