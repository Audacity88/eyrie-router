package embedded

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const sandboxExecPath = "/usr/bin/sandbox-exec"

// Homebrew's bin follows the system directories so system tools win.
// execSandboxRefusesNewGit: the profile refuses creating .git and HEAD at any
// depth, so the command itself fails to make them. gitChanges still fails
// the call and neutralizes anything new (made outside the sandbox).
const execSandboxRefusesNewGit = true

const sandboxPath = execPath + ":/opt/homebrew/bin"

// sandbox-exec exits 71 (EX_OSERR) with a "sandbox-exec:" diagnostic when it
// cannot apply the profile; the approved command never started.
func sandboxLauncherRefused(code int, output string) bool {
	return code == 71 && strings.HasPrefix(output, "sandbox-exec:")
}

func sandboxCommand(ctx context.Context, spec execSpec) (*exec.Cmd, error) {
	binary, err := sandboxExecutable(sandboxExecPath)
	if err != nil {
		return nil, err
	}
	if spec.Mark == nil {
		return nil, errorf("exec refused: no process marker for this call")
	}
	argv, err := limitedShell(spec.Command)
	if err != nil {
		return nil, err
	}
	// Pass the policy as an argv value, never a workspace file the command can
	// replace. sandbox-exec refuses execution if the kernel rejects the policy.
	return exec.CommandContext(ctx, binary, append([]string{"-p", darwinExecProfile(spec.Workspace, spec.Git, spec.Mark.allowed, spec.Mark.denied)}, argv...)...), nil
}

// darwinSystemRoots are read and exec roots for system tools. All are
// root-owned and SIP-protected on a stock install; rootOwned re-checks each.
var darwinSystemRoots = []string{"/bin", "/sbin", "/usr/bin", "/usr/sbin", "/usr/lib", "/usr/libexec", "/usr/share", "/System/Library", "/Library/Apple/System/Library"}

func writeHomebrewGrants(p *strings.Builder, g brewGrants) {
	for _, keg := range g.kegs {
		fmt.Fprintf(p, "(allow file-read* process-exec (subpath %s))\n", strconv.Quote(keg))
		for _, d := range kegPrivate {
			fmt.Fprintf(p, "(deny file-read* process-exec (subpath %s))\n", strconv.Quote(filepath.Join(keg, d)))
		}
	}
	for _, link := range g.links {
		fmt.Fprintf(p, "(allow file-read* process-exec (literal %s))\n", strconv.Quote(link))
	}
	for _, m := range g.meta {
		fmt.Fprintf(p, "(allow file-read-metadata (literal %s))\n", strconv.Quote(m))
	}
	for _, d := range []string{"etc", "var"} {
		fmt.Fprintf(p, "(deny file-read* process-exec (subpath %s))\n", strconv.Quote(filepath.Join(homebrewPrefix, d)))
	}
}

// sbplRegexQuote escapes POSIX extended regex metacharacters.
func sbplRegexQuote(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(`\.^$|?*+()[]{}`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// marker and denied are the call's marker pair (execMark): the profile lets
// the call see marker and never denied.
func darwinExecProfile(workspace string, git *gitProtection, marker, denied string) string {
	var p strings.Builder
	p.WriteString(`(version 1)
(deny default)
(allow process-fork)
(allow signal (target same-sandbox))
(allow sysctl-read
    (sysctl-name "hw.ncpu") (sysctl-name "hw.activecpu")
    (sysctl-name "hw.logicalcpu") (sysctl-name "hw.physicalcpu")
    (sysctl-name "hw.memsize") (sysctl-name "hw.pagesize")
    (sysctl-name "hw.optional.arm64")
    (sysctl-name "kern.osrelease") (sysctl-name "kern.osversion")
    (sysctl-name "kern.ostype")
    (sysctl-name "hw.cachelinesize") (sysctl-name "hw.l1icachesize")
    (sysctl-name "hw.l1dcachesize") (sysctl-name "hw.l2cachesize")
    (sysctl-name "hw.cpufamily") (sysctl-name "hw.cputype")
    (sysctl-name "hw.cpusubtype") (sysctl-name "hw.pagesize_compat")
    (sysctl-name "hw.byteorder") (sysctl-name "hw.nperflevels")
    (sysctl-name-prefix "hw.perflevel") (sysctl-name-prefix "hw.optional."))
`)
	// Executables, dynamic libraries and system data needed by common tools.
	// Do not allow /Users, /private/var or /Library as general read roots.
	// Each must be root-owned and writable by nobody else (exec_hostpaths.go).
	for _, path := range darwinSystemRoots {
		if rootOwned(path) {
			fmt.Fprintf(&p, "(allow file-read* process-exec (subpath %s))\n", strconv.Quote(path))
		}
	}
	fmt.Fprintf(&p, "(allow file-read* file-write* process-exec (subpath %s))\n", strconv.Quote(workspace))
	// Host tools run git in this workspace, and git executes hooks and
	// core.fsmonitor from .git. Keep every .git, at any depth and in any letter
	// case (APFS is case-insensitive), read-only; this also refuses creating,
	// renaming or replacing one. A file named HEAD is what makes a directory a
	// bare repository to git, so the command may not create one either.
	// Later rules win.
	ws := sbplRegexQuote(workspace)
	fmt.Fprintf(&p, "(deny file-write* (regex %s) (regex %s))\n",
		strconv.Quote("^"+ws+`(/.*)?/\.[Gg][Ii][Tt](/.*)?$`),
		strconv.Quote("^"+ws+`(/.*)?/[Hh][Ee][Aa][Dd]$`))
	// Existing repositories, gitdir files, and the gitdir and commondir
	// targets they name.
	// Workspace paths repository config delegates to (include.path,
	// core.hooksPath), existing or not: the command may not create them.
	for _, path := range append(append([]string{}, git.trees...), git.missing...) {
		fmt.Fprintf(&p, "(deny file-write* (subpath %s))\n", strconv.Quote(path))
	}
	// .git symlink hops, and the directories leading to any protected path:
	// the entry itself may not be renamed, removed or replaced, while new
	// files inside the directory are still allowed.
	for _, path := range append(append([]string{}, git.links...), git.anchors...) {
		fmt.Fprintf(&p, "(deny file-write* (literal %s))\n", strconv.Quote(path))
	}
	// A setuid or setgid program would leave the user's uid, where the
	// process tracker looks. Seatbelt already refuses them; say so explicitly.
	p.WriteString("(deny process-exec* (file-mode #o4000) (file-mode #o2000))\n")
	// The per-call marker that identifies this call's processes to the tracker.
	fmt.Fprintf(&p, "(allow file-read-metadata (literal %s))\n", strconv.Quote(marker))
	// Permit only metadata traversal of workspace ancestors, not their contents.
	for parent := filepath.Dir(workspace); ; parent = filepath.Dir(parent) {
		fmt.Fprintf(&p, "(allow file-read-metadata (literal %s))\n", strconv.Quote(parent))
		if filepath.Dir(parent) == parent {
			break
		}
	}
	// dyld reads the root directory entry itself while loading /bin/sh; without
	// it every command aborts (SIGABRT) before running. This grants the "/"
	// directory node only, not anything below it.
	// /bin/sh is a trampoline that reads the /private/var/select/sh symlink to
	// choose the real shell, so grant that one link and nothing else there.
	p.WriteString(`(allow file-read* (literal "/"))
(allow file-read* (literal "/private/var/select/sh") (literal "/var/select/sh"))
`)
	// Developer tools: the /usr/bin git, make and python3 shims resolve the
	// selected developer directory and the Xcode license plist, and git reads
	// /etc/gitconfig. Root-owned only, like the system roots.
	for _, path := range []string{"/Applications/Xcode.app", "/Library/Developer/CommandLineTools"} {
		if rootOwned(path) {
			fmt.Fprintf(&p, "(allow file-read* process-exec (subpath %s))\n", strconv.Quote(path))
		}
	}
	for _, path := range []string{"/private/var/select/developer_dir", "/var/select/developer_dir",
		"/Library/Preferences/com.apple.dt.Xcode.plist", "/private/etc/gitconfig", "/etc/gitconfig"} {
		if rootOwned(path) {
			fmt.Fprintf(&p, "(allow file-read* (literal %s))\n", strconv.Quote(path))
		}
	}
	p.WriteString(`(allow file-read-metadata (literal "/var") (literal "/etc") (literal "/private") (literal "/private/var")
    (literal "/private/etc") (literal "/private/var/select") (literal "/opt") (literal "/Applications")
    (literal "/Library") (literal "/Library/Developer") (literal "/Library/Preferences"))
`)
	// Homebrew holds go. The prefix is user-owned and keeps configuration
	// and data beside the programs, so only the kegs of homebrewFormulae
	// (and their runtime dependencies) are granted, minus each keg's own
	// etc/, var/ and .bottle/. etc/ and var/ of the prefix are denied by
	// name as well, so a later grant cannot reopen them.
	writeHomebrewGrants(&p, homebrewGrant(homebrewPrefix, homebrewFormulae))
	p.WriteString(`(allow file-read* (literal "/dev/null") (literal "/dev/zero") (literal "/dev/random") (literal "/dev/urandom"))
(allow file-write-data (literal "/dev/null"))
`)
	// Round 15 (Astra on 39a2f04): the marker pair identifies this call's
	// processes only while the call can never see denied nor change
	// either file. They live in Eyrie's private marker directory, which no
	// workspace may hold or lie inside (gitsafe.ExecMarkDir); as a second
	// layer, deny both explicitly, last (later rules win): reading denied,
	// and any write in their directory.
	fmt.Fprintf(&p, "(deny file-read* (literal %s))\n", strconv.Quote(denied))
	fmt.Fprintf(&p, "(deny file-write* (subpath %s))\n", strconv.Quote(filepath.Dir(denied)))
	return p.String()
}
