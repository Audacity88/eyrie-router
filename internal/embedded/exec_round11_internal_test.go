//go:build darwin || linux

package embedded

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// Astra 520d38d #1, by class: pointer files are read exactly as git reads
// them (setup.c read_gitfile_gently, get_common_dir_noenv,
// worktree.c strbuf_rtrim), and anything git could read differently from
// Eyrie refuses.
func TestParseGitPointerExactly(t *testing.T) {
	ok := map[string]string{
		"gitdir: /a/b\n":      "/a/b",
		"gitdir: /a/b":        "/a/b",
		"gitdir: /a/b\r\n":    "/a/b", // git strips trailing CR and LF
		"gitdir: /a/b\n\n":    "/a/b",
		"gitdir: rel/a b/c\n": "rel/a b/c", // inner blanks are part of the path
		"gitdir: /é/x\n":      "/é/x",
	}
	for in, want := range ok {
		got, isPtr, err := parseGitPointer("f", []byte(in), gitdirPrefix)
		if err != nil || !isPtr || got != want {
			t.Errorf("%q: %q %v %v, want %q", in, got, isPtr, err, want)
		}
	}
	refuse := []string{
		"gitdir: /a/b \n", // Astra: git keeps the trailing space
		"gitdir: /a/b\t\n",
		"gitdir:  /a/b\n", // leading space in the path
		"gitdir: /a/b\n \n",
		"gitdir: /a/b\nsecond\n", // a second line is part of the path to git
		"gitdir: /a/b\x00junk\n",
		"gitdir: /a/\x1bb\n",
		"gitdir: /a/b\r\r \n",
		"gitdir: /a/\xffb\n",
		"gitdir:/a/b\n",
		"gitdir:\t/a/b\n",
		"GITDIR: /a/b\n",
		"Gitdir: /a/b\n",
		"\xef\xbb\xbfgitdir: /a/b\n",
		" gitdir: /a/b\n",
		"\ngitdir: /a/b\n",
		"gitdir: \n",
		"gitdir: ",
	}
	for _, in := range refuse {
		if got, isPtr, err := parseGitPointer("f", []byte(in), gitdirPrefix); err == nil {
			t.Errorf("%q not refused: %q %v", in, got, isPtr)
		}
	}
	if _, _, err := parseGitPointer("f", []byte("gitdir: /"+strings.Repeat("a", execMaxPointerSize)), gitdirPrefix); err == nil {
		t.Error("oversized pointer not refused")
	}
	// Not a pointer at all: git dies (invalid gitfile) and uses nothing.
	for _, in := range []string{"", "hello\n", "ref: refs/heads/main\n"} {
		if _, isPtr, err := parseGitPointer("f", []byte(in), gitdirPrefix); err != nil || isPtr {
			t.Errorf("%q: %v %v", in, isPtr, err)
		}
	}
	// commondir and worktrees/<id>/gitdir have no prefix.
	for in, want := range map[string]string{"../..\n": "../..", "/x/y\r\n": "/x/y"} {
		if got, isPtr, err := parseGitPointer("f", []byte(in), ""); err != nil || !isPtr || got != want {
			t.Errorf("commondir %q: %q %v %v", in, got, isPtr, err)
		}
	}
	for _, in := range []string{"../.. \n", "\n", "", " ../..\n", "../..\x00\n", "a\nb\n"} {
		if _, _, err := parseGitPointer("f", []byte(in), ""); err == nil {
			t.Errorf("commondir %q not refused", in)
		}
	}
}

// Astra 520d38d #1: every git-format file Eyrie parses refuses bytes git
// could read differently: alternates lines and config.
func TestGitFormatFilesRefuseUnusualBytes(t *testing.T) {
	for _, in := range []string{"[core]\n\tx = 1\x00\n", "[co\x00re]\n"} {
		if _, err := parseGitConfig([]byte(in)); err == nil {
			t.Errorf("config %q not refused", in)
		}
	}
	dir := t.TempDir()
	r, _ := newPathResolver(dir)
	for _, body := range []string{"/x/objects \n", "/x/objects\r\n", " /x/objects\n", "/x/objects\x00\n", "/x/\x1bobjects\n"} {
		objects := filepath.Join(dir, "objects")
		os.MkdirAll(filepath.Join(objects, "info"), 0o755)
		os.WriteFile(filepath.Join(objects, "info", "alternates"), []byte(body), 0o644)
		g := &gitProtection{seen: gitSeen{}}
		if err := g.protectAlternates(r, objects); err == nil {
			t.Errorf("alternates %q not refused", body)
		}
	}
}

// Round 12: one rule instead of argument grammars. A program alone or
// with pure flags is accepted; everything else refuses (Astra 9168858 #2,
// #3 and the class "interpreter and wrapper argument grammars").
func TestAnalyzeCommand(t *testing.T) {
	type want struct{ progs, names []string }
	home, _ := os.UserHomeDir()
	ok := map[string]want{
		// Dan's real config on the mini.
		"code --wait":                              {names: []string{"code"}},
		"git-lfs filter-process":                   {names: []string{"git-lfs"}},
		"git-lfs clean -- %f":                      {names: []string{"git-lfs"}},
		"git-lfs smudge -- %f":                     {names: []string{"git-lfs"}},
		"/opt/homebrew/bin/gh auth git-credential": {progs: []string{"/opt/homebrew/bin/gh"}},
		// Programs alone or with pure flags.
		"/ws/tools/fsm.sh":            {progs: []string{"/ws/tools/fsm.sh"}},
		"less -F -R -X":               {names: []string{"less"}},
		"delta --dark --side-by-side": {names: []string{"delta"}},
		"vim":                         {names: []string{"vim"}},
		"nano -w":                     {names: []string{"nano"}},
		"~/bin/ed":                    {progs: []string{home + "/bin/ed"}},
	}
	for in, w := range ok {
		r, why := analyzeCommand(in)
		if why != "" {
			t.Errorf("%q refused: %s", in, why)
			continue
		}
		if !slices.Equal(r.progNames, w.names) || !slices.Equal(r.progPaths[:min(len(r.progPaths), len(w.progs))], w.progs) || len(w.progs) == 0 && len(r.progPaths) > 0 {
			t.Errorf("%q = %+v, want %+v", in, r, w)
		}
	}
	refuse := []string{
		// Shell syntax and expansion.
		"touch /tmp/x; false #", "a | b", "a && b", "a > f", "a < f", "$(x)", "`x`", "a\nb", "a *.sh", "a ?", "f(){ x; }; f", "!x", "a #c", "a\\ b", "a {x,y}",
		"$EDITOR", "${EDITOR} x", "X=1 prog", "sh $FILE", "env $X", "python3 \"$SCRIPT\"",
		"https://x/y", `a "$X"y`, `a "b\c"`, `a "b$c"`, "a 'b", `a "b`, "a ''",
		// Relative programs.
		"tools/fsm.sh", "./x", "../x --y",
		// Any non-flag argument, value or path (Astra 9168858 #2, #3).
		"sh tools/hook=1.sh", "python3 -X utf8 tools/new.py", "ssh -i /k/id", "ssh -o IdentitiesOnly=yes",
		"ssh -o ProxyCommand=/ws/p", "tool --path=a:/ws/q", "difft --config cfg/d.toml", "vimdiff $LOCAL $REMOTE",
		`meld "$LOCAL" "$REMOTE"`, "tool file:///ws/r", "a 'b c'", `"/My Proj/x.sh" --flag`, "git --no-pager log",
		"tool --format=%h", "less -FRX", "emacs -nw", "ssh -F/ws/cfg", "ssh -i~/k", "a ~b~c", "a b~c", "x -", "x --",
		"git-lfs clean -- %f extra", "gh auth git-credential --x", "git-lfs smudge %f",
		// Shells, interpreters, wrappers and project tools, even alone:
		// core.pager=sh runs git's output.
		"sh", "bash", "/bin/sh", "python3", "/usr/bin/perl", "node", "awk", "sed", "osascript", ".", "source",
		"env", "nice", "xargs", "sudo", "npx", "make", "bun", "/usr/local/bin/uv", "sh -c", "bash -e", "python3 -u",
		// git options that change config, programs or the repository.
		"git -c alias.x=y x", "git --exec-path=/ws/bin x", "git -C sub status", "/usr/bin/git --git-dir=x log",
	}
	for _, in := range refuse {
		if r, why := analyzeCommand(in); why == "" {
			t.Errorf("%q not refused: %+v", in, r)
		}
	}
}

func cfgEntry(section, subsection, key, value string) gitConfigEntry {
	return gitConfigEntry{section: section, subsection: subsection, key: key, value: value, hasValue: true, inSection: true}
}

// Astra 520d38d #3, by class: every key git documents as a program or a
// path (Documentation/config/*.adoc, v2.49.0) is analyzed. Round 12: a
// relative value refuses; an absolute one is a program or file the
// caller refuses inside the workspace; an unknown key's absolute paths
// are protected anyway.
func TestConfigProgramAndPathKeysCovered(t *testing.T) {
	keys := []string{
		"core.sshCommand", "core.editor", "core.askPass", "core.gitProxy", "core.alternateRefsCommand",
		"core.fsmonitor", "core.pager", "sequence.editor", "diff.external", "diff.x.command", "diff.x.textconv",
		"difftool.x.cmd", "difftool.x.path", "mergetool.x.cmd", "mergetool.x.path", "merge.x.driver",
		"filter.x.clean", "filter.x.smudge", "filter.x.process", "gpg.program", "gpg.ssh.program",
		"gpg.x509.program", "gpg.ssh.defaultKeyCommand", "interactive.diffFilter", "browser.x.cmd",
		"browser.x.path", "man.x.cmd", "man.x.path", "web.browser", "instaweb.httpd", "sendemail.sendmailCmd",
		"sendemail.smtpServer", "sendemail.toCmd", "sendemail.ccCmd", "sendemail.headerCmd",
		"sendemail.x.toCmd", "imap.tunnel", "trailer.x.command", "trailer.x.cmd", "tar.x.command",
		"guitool.x.cmd", "gc.recentObjectsHook", "uploadpack.packObjectsHook", "remote.o.receivepack",
		"remote.o.uploadpack", "pager.log", "credential.helper", "credential.https://x.helper",
		"alias.x", "lfs.extension.x.clean", "lfs.customtransfer.x.path", "hook.x.command", "svn.authorsProg",
	}
	files := []string{
		"core.excludesFile", "core.attributesFile", "commit.template", "init.templateDir",
		"blame.ignoreRevsFile", "diff.orderFile", "mailmap.file", "format.signatureFile",
		"fsck.skipList", "receive.fsck.skipList", "fetch.fsck.skipList", "gpg.ssh.allowedSignersFile",
		"gpg.ssh.revocationFile", "http.sslCAInfo", "http.sslCert", "http.sslKey", "http.cookieFile",
		"http.https://x.sslCert", "sendemail.aliasesFile", "sendemail.smtpSSLCertPath", "user.signingKey",
		"instaweb.modulePath", "svn.authorsFile", "trace2.normalTarget", "trace2.eventTarget", "trace2.perfTarget",
	}
	entry := func(k, v string) gitConfigEntry {
		parts := strings.Split(k, ".")
		e := cfgEntry(strings.ToLower(parts[0]), "", strings.ToLower(parts[len(parts)-1]), v)
		if len(parts) > 2 {
			e.subsection = strings.Join(parts[1:len(parts)-1], ".")
		}
		if k == "alias.x" || k == "credential.helper" || k == "credential.https://x.helper" {
			e.value = "!" + v
		}
		return e
	}
	for _, k := range append(append([]string{}, keys...), files...) {
		if _, err := configEntryRefs(entry(k, "tools/x.sh")); err == nil {
			t.Errorf("%s = tools/x.sh: relative value not refused", k)
		}
	}
	for _, k := range keys {
		if r, err := configEntryRefs(entry(k, "/ws/x.sh")); err != nil || !slices.Contains(r.progPaths, "/ws/x.sh") {
			t.Errorf("%s = /ws/x.sh: %+v %v", k, r, err)
		}
	}
	for _, k := range files {
		if r, err := configEntryRefs(entry(k, "/ws/x.sh")); err != nil || !slices.Contains(r.files, "/ws/x.sh") {
			t.Errorf("%s = /ws/x.sh: %+v %v", k, r, err)
		}
	}
	// A key Eyrie does not know: absolute and "~" paths still protected.
	if r, err := configEntryRefs(cfgEntry("thirdparty", "", "hook", "run /ws/y --cfg=/ws/z")); err != nil ||
		!slices.Contains(r.abs, "/ws/y") || !slices.Contains(r.abs, "/ws/z") {
		t.Errorf("unknown key: %+v %v", r, err)
	}
}

func TestConfigEntryRefsSpecialForms(t *testing.T) {
	type c struct {
		e     gitConfigEntry
		names []string
		repos []string
		bad   bool
	}
	cases := []c{
		{e: cfgEntry("core", "", "fsmonitor", "true")},
		{e: cfgEntry("core", "", "fsmonitor", "2")},
		{e: cfgEntry("core", "", "fsmonitor", "touch /tmp/x; false #"), bad: true},
		{e: cfgEntry("pager", "", "log", "false")},
		{e: cfgEntry("credential", "", "helper", "osxkeychain"), names: []string{"git", "git-credential-osxkeychain"}},
		{e: cfgEntry("credential", "", "helper", "store --file /ws/creds"), bad: true},
		{e: cfgEntry("credential", "", "helper", "cache --timeout=300"), bad: true},
		{e: cfgEntry("credential", "", "helper", "manager --no-ui"), bad: true}, // Round 15: flags not listed for the helper
		{e: cfgEntry("credential", "", "helper", "manager"), names: []string{"git", "git-credential-manager"}},
		{e: cfgEntry("credential", "", "helper", "")},
		{e: cfgEntry("credential", "", "helper", "!/opt/homebrew/bin/gh auth git-credential")},
		{e: cfgEntry("credential", "", "helper", "../x"), bad: true},
		{e: cfgEntry("alias", "", "st", "status -s -b"), names: []string{"git-status"}},
		{e: cfgEntry("alias", "", "st", "status -sb"), bad: true},
		{e: cfgEntry("alias", "", "lg", "!git log --oneline"), bad: true},
		{e: cfgEntry("alias", "", "f", "!f(){ echo; }; f"), bad: true},
		{e: cfgEntry("remote", "o", "vcs", "hg"), bad: true}, // Round 15: git-remote-hg is not listed
		{e: cfgEntry("remote", "o", "vcs", "https"), names: []string{"git-remote-https"}},
		{e: cfgEntry("remote", "o", "vcs", "../x"), bad: true},
		{e: cfgEntry("remote", "o", "url", "ext::sh -c touch% /tmp/x"), bad: true},
		{e: cfgEntry("remote", "o", "url", "EXT::sh"), bad: true},
		{e: cfgEntry("remote", "o", "url", "fd::3")},
		{e: cfgEntry("remote", "o", "url", "hg::https://x"), names: []string{"git-remote-hg"}},
		{e: cfgEntry("remote", "o", "url", "foo://x"), names: []string{"git-remote-foo"}},
		{e: cfgEntry("remote", "o", "url", "https://github.com/x/y")},
		{e: cfgEntry("remote", "o", "url", "git@github.com:x/y")},
		{e: cfgEntry("remote", "o", "url", "/srv/r.git"), repos: []string{"/srv/r.git"}},
		{e: cfgEntry("remote", "o", "url", "../r"), repos: []string{"../r"}},
		{e: cfgEntry("remote", "o", "url", "file:///srv/r"), repos: []string{"/srv/r"}},
		{e: cfgEntry("remote", "o", "url", "file://host/srv/r"), bad: true},
		{e: cfgEntry("remote", "o", "url", "file:///srv/%72"), bad: true},
		{e: cfgEntry("url", "ext::sh -c x", "insteadof", "https://"), bad: true},
		{e: cfgEntry("url", "/srv/mirror/", "insteadof", "https://x/"), repos: []string{"/srv/mirror/"}},
		{e: cfgEntry("submodule", "m", "update", "!sh x.sh"), bad: true},
		{e: cfgEntry("submodule", "m", "update", "rebase")},
		{e: cfgEntry("user", "", "signingkey", "keys/id"), bad: true},
		{e: cfgEntry("user", "", "signingkey", "id_ed25519"), bad: true},
		{e: cfgEntry("user", "", "signingkey", "dan@example.com"), bad: true},
		{e: cfgEntry("user", "", "signingkey", "0xDEADBEEF12345678")},
		{e: cfgEntry("user", "", "signingkey", "key::ssh-ed25519 AAAA")},
		{e: cfgEntry("user", "", "signingkey", "ssh-ed25519 AAAA")},
		{e: cfgEntry("trace2", "", "eventtarget", "1")},
		{e: cfgEntry("trace2", "", "eventtarget", "af_unix:dgram:rel/sock"), bad: true},
		{e: cfgEntry("help", "", "htmlpath", "https://git-scm.com/docs")},
		{e: cfgEntry("sendemail", "", "smtpserveroption", "--x")},
		{e: cfgEntry("sendemail", "", "smtpserveroption", "-oProxy=x"), bad: true},
		{e: cfgEntry("lfs", "customtransfer.t", "args", "--a /x"), bad: true},
		{e: cfgEntry("core", "", "excludesfile", ":(optional)/ws/ex")},
		{e: cfgEntry("core", "", "excludesfile", ":(glob)/ws/ex"), bad: true},
		{e: cfgEntry("core", "", "excludesfile", "/ws/ex ")},
	}
	cases[len(cases)-1].bad = true
	for _, k := range cases {
		r, err := configEntryRefs(k.e)
		if k.bad {
			if err == nil {
				t.Errorf("%s = %q not refused: %+v", k.e.configName(), k.e.value, r)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s = %q: %v", k.e.configName(), k.e.value, err)
			continue
		}
		for _, n := range k.names {
			if !slices.Contains(r.progNames, n) {
				t.Errorf("%s = %q: names %q lack %q", k.e.configName(), k.e.value, r.progNames, n)
			}
		}
		if !slices.Equal(r.repos, k.repos) {
			t.Errorf("%s = %q: repos %q, want %q", k.e.configName(), k.e.value, r.repos, k.repos)
		}
	}
}

func TestProtectSearchPath(t *testing.T) {
	ws, outside := t.TempDir(), t.TempDir()
	os.MkdirAll(filepath.Join(ws, "bin"), 0o755)
	os.MkdirAll(filepath.Join(ws, "tools"), 0o755)
	os.WriteFile(filepath.Join(ws, "tools", "myed"), []byte("#!/bin/sh\n"), 0o755)
	os.Symlink(filepath.Join(ws, "tools", "myed"), filepath.Join(outside, "myed"))
	os.Symlink(filepath.Join(ws, "tools", "later"), filepath.Join(outside, "later"))
	r, _ := newPathResolver(ws)
	// Outside PATH entries: a name that leads into the workspace through a
	// symlink refuses (Round 12), existing or not.
	if err := (&gitProtection{seen: gitSeen{}}).protectSearchPath(r, "/usr/bin:"+outside, searchNames(map[string]label{"git": "g"})); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"myed", "later"} {
		if err := (&gitProtection{seen: gitSeen{}}).protectSearchPath(r, "/usr/bin:"+outside, searchNames(map[string]label{"git": "g", n: "L"})); err == nil || !strings.Contains(err.Error(), "L, found through PATH entry 2") {
			t.Errorf("%s: %v", n, err)
		}
	}
	// The PATH entry is an environment value: named by number only.
	secretDir := filepath.Join(outside, "EYRIE-R12-SECRET-7f3a")
	os.Mkdir(secretDir, 0o755)
	os.Symlink(filepath.Join(ws, "tools", "myed"), filepath.Join(secretDir, "myed"))
	if err := (&gitProtection{seen: gitSeen{}}).protectSearchPath(r, secretDir, searchNames(map[string]label{"myed": "L"})); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("PATH entry leaked or not refused: %v", err)
	}
	// A PATH entry in the workspace (existing or not), or a relative one,
	// refuses: the command could add any program there.
	for _, p := range []string{"/usr/bin::/bin", ".:/usr/bin", "bin:/usr/bin", "/usr/bin:" + filepath.Join(ws, "bin"), filepath.Join(ws, "nope", "bin")} {
		if err := (&gitProtection{seen: gitSeen{}}).protectSearchPath(r, p, searchNames(map[string]label{"git": "g"})); err == nil {
			t.Errorf("PATH %q not refused", p)
		}
	}
}

// Keys git runs as one literal program, without a shell: the whole value
// is the path, spaces included. Round 12: a relative or "~" one refuses.
func TestConfigLiteralPrograms(t *testing.T) {
	for _, c := range []struct {
		e    gitConfigEntry
		prog string
		name string
		bad  bool
	}{
		{e: cfgEntry("gpg", "", "program", "/My Proj/gpg"), prog: "/My Proj/gpg"},
		{e: cfgEntry("gpg", "ssh", "program", "tools/ssh-keygen"), bad: true},
		{e: cfgEntry("core", "", "askpass", "/ws/ask pass"), prog: "/ws/ask pass"},
		{e: cfgEntry("core", "", "gitproxy", "/ws/px for example.com"), prog: "/ws/px"},
		{e: cfgEntry("core", "", "gitproxy", "px"), name: "px"},
		{e: cfgEntry("mergetool", "m", "path", "~/bin/m"), bad: true},
		{e: cfgEntry("gpg", "", "program", "my gpg"), bad: true},
		{e: cfgEntry("gpg", "", "program", "/ws/gpg "), bad: true},
	} {
		r, err := configEntryRefs(c.e)
		if c.bad {
			if err == nil {
				t.Errorf("%s = %q not refused: %+v", c.e.configName(), c.e.value, r)
			}
			continue
		}
		if err != nil || c.prog != "" && !slices.Contains(r.progPaths, c.prog) || c.name != "" && !slices.Contains(r.progNames, c.name) {
			t.Errorf("%s = %q: %+v %v", c.e.configName(), c.e.value, r, err)
		}
	}
}

// A plain alias is git arguments: leading git options refuse, and so does
// any argument that is not a pure flag (Round 12).
func TestConfigAliasArguments(t *testing.T) {
	for _, v := range []string{"-c core.fsmonitor=/ws/x status", "--exec-path=/ws/bin status", "-p log", "log | sh",
		"log --output=/ws/out -- tools/y", "fetch --upload-pack x", "ls-remote --upload-pack=x", "log --format=%h"} {
		if _, err := configEntryRefs(cfgEntry("alias", "", "x", v)); err == nil {
			t.Errorf("alias %q not refused", v)
		}
	}
	r, err := configEntryRefs(cfgEntry("alias", "", "x", "log --oneline --graph"))
	if err != nil || !slices.Contains(r.progNames, "git-log") {
		t.Errorf("alias flags: %+v %v", r, err)
	}
}

// Round 12: each argument shape is refused for its own reason (the reasons
// overlap, so a missing check would otherwise go unnoticed).
func TestFlagWhyReasons(t *testing.T) {
	for in, want := range map[string]string{
		"--a=b": "\"=\"", "a/b": "path", "value": "not a flag", "-FRX": "several short flags", "--ok": "",
	} {
		toks, why := tokenizeCommand(in)
		if why != "" || len(toks) != 1 {
			t.Fatalf("%q: %v %s", in, toks, why)
		}
		got := string(flagWhy(toks[0]))
		if want == "" && got != "" || want != "" && !strings.Contains(got, want) {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// os errors repeat the path they are about; refusals keep only the cause.
func TestPathErrCauseDropsPath(t *testing.T) {
	const secret = "EYRIE-R12-SECRET-7f3a"
	for _, err := range []error{
		&os.PathError{Op: "open", Path: "/x/" + secret, Err: syscall.EACCES},
		&os.LinkError{Op: "link", Old: "/" + secret, New: "/y", Err: syscall.EEXIST},
		os.NewSyscallError("readlink "+secret, syscall.EINVAL),
	} {
		if got := causef(err, "test"); strings.Contains(got.Error(), secret) {
			t.Errorf("%v kept the path", got)
		}
	}
	if os.Getuid() != 0 {
		dir := filepath.Join(t.TempDir(), secret)
		os.Mkdir(dir, 0o755)
		os.WriteFile(filepath.Join(dir, "f"), nil, 0o644)
		os.Chmod(dir, 0)
		defer os.Chmod(dir, 0o755)
		if _, _, err := readGitFile(filepath.Join(dir, "f"), "a test file"); err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("unreadable file: %v", err)
		}
	}
}

// searchNames is names for protectSearchPath, none from an editor setting.
func searchNames(m map[string]label) map[string]labeledPath {
	out := map[string]labeledPath{}
	for n, l := range m {
		out[n] = labeledPath{path: n, label: l, roles: roleGit}
	}
	return out
}
