package gitsafe

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A workspace is tainted when a sandboxed command left git metadata in it
// that Eyrie could not neutralize: host git run there may execute programs
// the command planted. The mark lives in Eyrie's own state directory, outside
// every workspace. Exec and branch sharing refuse a tainted workspace, and
// any path inside it or containing it, until the user clears the mark
// ("eyrie exec-taint clear").
//
// Nothing a sandboxed command does can remove or forge a mark because exec
// refuses every workspace whose tree holds the taint directory or Eyrie's
// state directory, and every workspace inside the taint directory
// (ExecStateDirs; embedded refuseStateOverlap compares file identities, so
// symlinks, bind mounts and letter case cannot hide the overlap). Round 15
// (ZeroClaw TS-1): before that, a workspace of HOME could delete other
// workspaces' records.
//
// Records are written atomically (a synced temporary file renamed into
// place, then the directory synced). A record Eyrie cannot read or parse
// fails closed for its own workspace only: its file name is a digest of the
// workspace path (taintFile), so the workspace whose path, or an ancestor's
// path, has that digest stays refused. A file in the directory with a name
// Eyrie never writes names no workspace and is ignored by the refusal (the
// list command still shows it). Only an unreadable directory refuses
// everything, because then no record can be checked.

// Taint is one recorded workspace.
type Taint struct {
	Workspace string    `json:"workspace"`
	Reason    string    `json:"reason"`
	Time      time.Time `json:"time"`
	File      string    `json:"-"`
	// Unreadable marks a record Eyrie could not read or parse. Workspace is
	// then empty and Digest (its file name without .json) is all that is
	// known: the digest of the tainted workspace's path.
	Unreadable bool   `json:"-"`
	Digest     string `json:"-"`
}

// unreadableReason is shown for a workspace refused by a record Eyrie
// cannot read.
const unreadableReason = "its exec taint record is unreadable (corrupt or not readable); review the workspace, then clear the mark"

var (
	taintMu   sync.Mutex
	taintDir  = defaultTaintDir
	stateRoot = defaultStateRoot
	// memTaint keeps marks this process could not write to disk, so a
	// failed write still refuses later calls here.
	memTaint = map[string]Taint{}
)

func defaultTaintDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", Causef(err, "cannot determine the home directory for the exec taint records")
	}
	return filepath.Join(home, ".eyrie", "exec-taint"), nil
}

func defaultStateRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", Causef(err, "cannot determine the home directory for Eyrie's state directory")
	}
	return filepath.Join(home, ".eyrie"), nil
}

// StateDir is one of Eyrie's own state directories, which a sandboxed
// command must not be able to write.
type StateDir struct {
	// Path is the absolute configured location; it may not exist yet.
	Path string
	// What names it in refusals (fixed text, never the path).
	What Label
	// RefuseInside also refuses a workspace inside it. Eyrie's state
	// directory holds instance workspaces (~/.eyrie/instances/*/workspace),
	// so only the taint directory sets it.
	RefuseInside bool
}

// ExecStateDirs lists the directories exec must keep out of every
// workspace: the exec taint directory wherever it is configured (the
// registry's live location, so a test or a future setting moves the guard
// with it), Eyrie's state directory (~/.eyrie: keys, tokens, config) and
// the macOS exec marker directory inside it (ExecMarkDir).
func ExecStateDirs() ([]StateDir, error) {
	taintMu.Lock()
	td, sr := taintDir, stateRoot
	taintMu.Unlock()
	t, err := td()
	if err != nil {
		return nil, err
	}
	s, err := sr()
	if err != nil {
		return nil, err
	}
	out := []StateDir{
		{Path: t, What: "Eyrie's exec taint directory", RefuseInside: true},
		{Path: s, What: "Eyrie's state directory (~/.eyrie)"},
		{Path: filepath.Join(s, execMarkDirName), What: "Eyrie's exec marker directory", RefuseInside: true},
	}
	for i := range out {
		abs, err := filepath.Abs(out[i].Path)
		if err != nil {
			return nil, Causef(err, "cannot locate %s", out[i].What)
		}
		out[i].Path = abs
	}
	return out, nil
}

const execMarkDirName = "exec-marks"

// ExecMarkDir returns the private directory (0700, owned by this user, not
// a link) that holds each macOS exec call's marker pair. It lives in
// Eyrie's state directory, never under TMPDIR, and ExecStateDirs refuses
// any workspace that contains it or lies inside it, so no workspace grant
// can cover a marker.
func ExecMarkDir() (string, error) {
	taintMu.Lock()
	sr := stateRoot
	taintMu.Unlock()
	s, err := sr()
	if err != nil {
		return "", err
	}
	dir, err := filepath.Abs(filepath.Join(s, execMarkDirName))
	if err != nil {
		return "", Causef(err, "cannot locate %s", Label("Eyrie's exec marker directory"))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", Causef(err, "cannot create %s", Label("Eyrie's exec marker directory"))
	}
	if err := privateDir(dir); err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	return dir, nil
}

// privateDir requires dir to be a real directory (not a link) owned by
// this user, and makes it 0700.
func privateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return Causef(err, "cannot inspect %s", Label("Eyrie's exec marker directory"))
	}
	if !fi.IsDir() || !ownedByMe(fi) {
		return Errorf("exec refused: %s is not a private directory owned by this user", Label("Eyrie's exec marker directory"))
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return Causef(err, "cannot make %s private", Label("Eyrie's exec marker directory"))
	}
	return nil
}

// SetStateRootForTesting points Eyrie's state directory at dir for
// ExecStateDirs and returns a function that restores it. Tests only.
func SetStateRootForTesting(dir string) (restore func()) {
	taintMu.Lock()
	defer taintMu.Unlock()
	prev := stateRoot
	stateRoot = func() (string, error) { return dir, nil }
	return func() {
		taintMu.Lock()
		defer taintMu.Unlock()
		stateRoot = prev
	}
}

// SetTaintDirForTesting points the registry at dir and returns a function
// that restores the previous location. Tests only.
func SetTaintDirForTesting(dir string) (restore func()) {
	taintMu.Lock()
	defer taintMu.Unlock()
	prev, prevMem := taintDir, memTaint
	taintDir = func() (string, error) { return dir, nil }
	memTaint = map[string]Taint{}
	return func() {
		taintMu.Lock()
		defer taintMu.Unlock()
		taintDir, memTaint = prev, prevMem
	}
}

func canonical(path string) string {
	path = filepath.Clean(path)
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	return path
}

func taintDigest(workspace string) string {
	sum := sha256.Sum256([]byte(workspace))
	return hex.EncodeToString(sum[:12])
}

func taintFile(dir, workspace string) string {
	return filepath.Join(dir, taintDigest(workspace)+".json")
}

// MarkTainted records workspace as tainted. The mark is kept in memory even
// when writing it fails, and the error says so. reason is a Label: it is
// shown in every later refusal (TaintedError), so it holds no path, value
// or OS error text.
func MarkTainted(workspace string, reason Label) (string, error) {
	file, err := markTainted(workspace, string(reason))
	if err != nil {
		return "", Causef(err, "cannot write the exec taint record")
	}
	return file, nil
}

func markTainted(workspace, reason string) (string, error) {
	workspace = canonical(workspace)
	t := Taint{Workspace: workspace, Reason: reason, Time: time.Now().UTC()}
	taintMu.Lock()
	defer taintMu.Unlock()
	memTaint[workspace] = t
	dir, err := taintDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// Only Eyrie's user may list or change the records.
	if info, err := os.Stat(dir); err == nil && info.Mode().Perm()&0o077 != 0 {
		_ = os.Chmod(dir, 0o700)
	}
	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return "", err
	}
	file := taintFile(dir, workspace)
	// Atomic: the record is complete on disk before it replaces the old
	// one, and the rename is synced, so a crash leaves the old record or
	// the new one, never a torn file.
	tmp, err := os.CreateTemp(dir, ".taint-*")
	if err != nil {
		return "", err
	}
	_, werr := tmp.Write(append(data, '\n'))
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), file)
	}
	if werr != nil {
		os.Remove(tmp.Name())
		return "", werr
	}
	if d, err := os.Open(dir); err == nil {
		werr = d.Sync()
		d.Close()
		if werr != nil {
			return "", werr
		}
	}
	return file, nil
}

// Taints lists every recorded workspace, oldest first. An unreadable
// registry is an error: callers must refuse rather than assume it is empty.
func Taints() ([]Taint, error) {
	taintMu.Lock()
	defer taintMu.Unlock()
	return taintsLocked()
}

func taintsLocked() ([]Taint, error) {
	byWS := map[string]Taint{}
	for ws, t := range memTaint {
		byWS[ws] = t
	}
	dir, err := taintDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, Causef(err, "cannot read the exec taint records")
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		file := filepath.Join(dir, e.Name())
		digest, ours := recordDigest(e.Name())
		var t Taint
		data, rerr := os.ReadFile(file)
		if rerr != nil || json.Unmarshal(data, &t) != nil || t.Workspace == "" {
			// Fail closed for this record's workspace only (see the package
			// comment); a name Eyrie never writes names no workspace.
			t = Taint{Reason: unreadableReason, File: file, Unreadable: true, Digest: digest}
			if info, err := os.Lstat(file); err == nil {
				t.Time = info.ModTime().UTC()
			}
			if !ours {
				t.Digest = ""
			}
			byWS["\x00record:"+e.Name()] = t
			continue
		}
		t.File = file
		byWS[t.Workspace] = t
	}
	out := make([]Taint, 0, len(byWS))
	for _, t := range byWS {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out, nil
}

// recordDigest returns the digest a record file name holds when it is a
// name Eyrie writes (taintFile: 24 hex digits and .json).
func recordDigest(name string) (string, bool) {
	hexPart := strings.TrimSuffix(name, ".json")
	if len(hexPart) != 24 || strings.Trim(hexPart, "0123456789abcdef") != "" {
		return "", false
	}
	return hexPart, true
}

func within(root, path string) bool {
	return path == root || strings.HasPrefix(path, root+string(filepath.Separator)) || root == string(filepath.Separator)
}

// ChainHolds reports whether dir is real or one of real's ancestors, by
// file identity (device and inode), so a different spelling of the same
// directory (another letter case on a case-insensitive volume, a bind
// mount, a symlinked parent) still matches. real must be a resolved path
// (filepath.EvalSymlinks): its lexical parents are then its real parents.
// An ancestor that cannot be inspected is reported in err.
func ChainHolds(dir os.FileInfo, real string) (bool, error) {
	for p := real; ; p = filepath.Dir(p) {
		info, err := os.Stat(p)
		if err != nil {
			return false, Causef(err, "cannot inspect a directory on the path")
		}
		if os.SameFile(dir, info) {
			return true, nil
		}
		if filepath.Dir(p) == p {
			return false, nil
		}
	}
}

// related reports whether a tainted workspace and path overlap: one is the
// other or contains it, by spelling or by file identity.
func related(ws, path string) bool {
	if within(ws, path) || within(path, ws) {
		return true
	}
	wsInfo, werr := os.Stat(ws)
	pInfo, perr := os.Stat(path)
	if werr != nil || perr != nil {
		return false
	}
	if in, _ := ChainHolds(wsInfo, path); in {
		return true
	}
	if real, err := filepath.EvalSymlinks(ws); err == nil {
		if in, _ := ChainHolds(pInfo, real); in {
			return true
		}
	}
	return false
}

// digestMatch returns the path among path and its ancestors whose digest is
// digest (an unreadable record's file name), if any.
func digestMatch(digest, path string) (string, bool) {
	for p := path; ; p = filepath.Dir(p) {
		if taintDigest(p) == digest {
			return p, true
		}
		if filepath.Dir(p) == p {
			return "", false
		}
	}
}

// CheckTainted returns an error when path is a tainted workspace, lies
// inside one or contains one, or when the registry cannot be read. A
// record Eyrie cannot read refuses its own workspace and the paths inside
// it (digestMatch).
func CheckTainted(path string) error {
	path = canonical(path)
	taints, err := Taints()
	if err != nil {
		return Wrapf(err, " (refused: cannot check whether %s is marked unsafe)", WorkspaceRoot(path))
	}
	for _, t := range taints {
		if t.Unreadable {
			if t.Digest == "" {
				continue
			}
			if ws, ok := digestMatch(t.Digest, path); ok {
				t.Workspace = ws
				return &TaintedError{Path: path, Taint: t}
			}
			continue
		}
		if related(t.Workspace, path) {
			return &TaintedError{Path: path, Taint: t}
		}
	}
	return nil
}

// TaintedError reports a refusal because of a recorded taint.
//
// Error is what exec, branch sharing and their logs show: it describes the
// marked folder only relative to Path (the workspace that was refused) and
// never spells a path outside it (Round 15, Astra on d250df1): a record
// also refuses a workspace inside the marked folder or an alias of it.
// Detail is the full text for the operator CLI.
type TaintedError struct {
	Path  string
	Taint Taint
}

func (e *TaintedError) Error() string {
	return fmt.Sprintf("refused: %s is marked unsafe since %s: %s. "+
		"A sandboxed command left git metadata there that Eyrie could not neutralize, so plain git run there "+
		"(shell, IDE, other agents) may execute programs it planted. Review it first: look for new .git entries, "+
		"HEAD/objects/refs directories, hooks and config, and do not run git there until then. "+
		"Then find the marked folder with \"eyrie exec-taint list\" and clear the mark with: eyrie exec-taint clear <that folder>",
		e.where(), e.Taint.Time.Format(time.RFC3339), e.shownReason())
}

// Detail is the refusal with the marked folder's path, for the operator
// (eyrie exec-taint); it is never shown to a sandboxed command or a model.
func (e *TaintedError) Detail() string {
	return fmt.Sprintf("workspace %s is marked unsafe since %s: %s. Clear the mark with: eyrie exec-taint clear %s",
		strconv.Quote(e.Taint.Workspace), e.Taint.Time.Format(time.RFC3339), e.Taint.Reason, strconv.Quote(e.Taint.Workspace))
}

// where names the marked folder relative to the refused path: the path
// itself, a folder inside it (workspace-relative), or a folder holding it.
func (e *TaintedError) where() string {
	ws, path := e.Taint.Workspace, e.Path
	switch {
	case ws == path:
		return "this workspace"
	case within(path, ws):
		if rel, err := filepath.Rel(path, ws); err == nil && rel != "" && !strings.HasPrefix(rel, "..") && shownText(rel) {
			return "the folder " + strconv.Quote(rel) + " inside this workspace"
		}
		return "a folder inside this workspace"
	case within(ws, path):
		return "a folder that contains this workspace"
	}
	// Matched by file identity: another spelling of this workspace, of a
	// folder inside it, or of one holding it.
	return "this workspace (or a folder it contains or is inside, reached by another path)"
}

// shownReason is a record's reason as a refusal of path shows it. Eyrie
// writes only Labels (no outside path, value or OS error text), and their
// workspace-relative paths are relative to the marked folder; a record on
// disk is not trusted to hold one. So the reason is shown only for this
// workspace's own record, and withheld when it holds what could spell a
// path outside it ("/" at the start of a word, "~", "..", "\\"), control
// characters, or unusual length.
func (e *TaintedError) shownReason() string {
	r := e.Taint.Reason
	if e.Taint.Unreadable || e.Taint.Workspace == e.Path && reasonShowable(r) {
		return r
	}
	return "(the record's reason is not shown here; see eyrie exec-taint list)"
}

func reasonShowable(r string) bool {
	if len(r) > 400 || !shownText(r) || strings.ContainsAny(r, "~\\") || strings.Contains(r, "..") {
		return false
	}
	for i := 0; i < len(r); i++ {
		if r[i] != '/' {
			continue
		}
		if i == 0 {
			return false
		}
		c := r[i-1]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

func shownText(s string) bool {
	for _, c := range s {
		if c < 0x20 || c == 0x7f || c == 0x2028 || c == 0x2029 {
			return false
		}
	}
	return true
}

// ClearTaint removes the mark for workspace (exactly that path). It is the
// explicit user action that re-enables exec there.
func ClearTaint(workspace string) (bool, error) {
	workspace = canonical(workspace)
	taintMu.Lock()
	defer taintMu.Unlock()
	_, inMem := memTaint[workspace]
	delete(memTaint, workspace)
	taints, err := taintsLocked()
	if err != nil {
		return inMem, err
	}
	found := inMem
	digest := taintDigest(workspace)
	for _, t := range taints {
		if t.File != "" && (t.Workspace == workspace || (t.Unreadable && t.Digest == digest)) {
			if err := os.Remove(t.File); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return found, Causef(err, "cannot remove the exec taint record")
			}
			found = true
		}
	}
	return found, nil
}
