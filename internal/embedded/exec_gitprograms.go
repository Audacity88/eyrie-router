//go:build darwin || linux

package embedded

import (
	"errors"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Git config names programs and files outside the git directory: editors,
// pagers, ssh and credential helpers, diff, merge and filter drivers,
// signing programs, shell aliases, remote helpers, and files git reads or
// writes (excludes, attributes, templates, ssl, signing and trace files).
// Host git runs or reads them later, outside the sandbox.
//
// Round 12 replaces modelling each program's argument grammar with one
// conservative rule (see analyzeCommand): a program-valued setting is
// accepted only as a single program, alone or followed by pure flags
// (-x, --flag), and that program must resolve outside the workspace. A
// path-valued setting must be absolute (or "~") and resolve outside the
// workspace. Everything else refuses exec. The usability cost is in the
// threat model (provider.go, (c)).
//
// Round 13 (Astra e9109a9 #2): every program-valued setting, whatever its
// syntax (a shell command, one literal program, a helper name git
// prefixes), goes through programSetting, and every program word in it
// through checkProgram, the only code that adds to configRefs.progPaths
// or .progNames (errlint_test.go checks this in the AST). So the shell,
// interpreter, wrapper and project-tool ban, the flag rule and the
// path rule apply to all of them; a key cannot be routed around them.
// programKeys is the table of keys; TestEveryProgramKeyBansShells
// enumerates it.

// configRefs is what one config entry makes host git run or read.
type configRefs struct {
	// abs are absolute raw paths ("~" expanded) found in the values of
	// keys Eyrie does not know (the catch-all): kept read-only when they
	// resolve into the workspace.
	abs []string
	// files are the absolute raw paths ("~" expanded) path-valued keys
	// name: files and directories git reads or writes. One that resolves
	// into the workspace, existing or not, refuses exec.
	files []string
	// repos are local repositories remote URLs name, absolute or relative
	// to where git runs. Relative ones in global config are not refused:
	// git opens a repository there, and every repository inside the
	// workspace is found by the workspace scan anyway.
	repos []string
	// progNames are programs host git looks up on PATH. Only
	// checkProgram adds to it.
	progNames []string
	// progPaths are the absolute raw paths ("~" expanded) of programs
	// host git runs. One that resolves into the workspace, existing or
	// not, refuses exec. Only checkProgram adds to it.
	progPaths []string
	// role is what the entry's programs are run for (settingRole); a
	// program is accepted only for a role it is listed for
	// (programAllowed).
	role programRole
	// flagOwner is the program word the setting passes arguments to, and
	// flags those arguments (pure flags, flagShape); exact is true when
	// the arguments are one of exactCommands. refuseUnlisted checks the
	// flags against the owner's own list (programSpec.flags).
	flagOwner string
	flags     []string
	exact     bool
}

// flagged reports that the setting passes its program arguments.
func (c configRefs) flagged() bool { return c.exact || len(c.flags) > 0 }

func (c *configRefs) add(o configRefs) {
	c.abs = append(c.abs, o.abs...)
	c.files = append(c.files, o.files...)
	c.repos = append(c.repos, o.repos...)
	c.progNames = append(c.progNames, o.progNames...)
	c.progPaths = append(c.progPaths, o.progPaths...)
}

// configName is the entry's full name as git prints it. It may hold a URL
// (credential.<url>.helper), so messages use safeName instead.
func (e gitConfigEntry) configName() string {
	if e.subsection != "" {
		return e.section + "." + e.subsection + "." + e.key
	}
	return e.section + "." + e.key
}

// programSyntax is how a program-valued setting names its program.
type programSyntax int

const (
	// syntaxCommand: a command git runs, through the shell or directly
	// (analyzeCommand): one program, alone or followed by pure flags.
	syntaxCommand programSyntax = iota + 1
	// syntaxLiteral: one program git runs without a shell and without
	// splitting (gpg-interface.c, prompt.c, the mergetool, difftool,
	// web--browse and help scripts quote it). The whole value is the
	// program (literalProgram), spaces included; "~" is not expanded.
	syntaxLiteral
	// syntaxGitProxy: core.gitProxy, a literal program optionally
	// followed by " for <domain>" (connect.c git_proxy_command_options).
	syntaxGitProxy
	// syntaxBang: a command only when it starts with "!"
	// (submodule.<name>.update); other values are git's own modes.
	syntaxBang
	// syntaxBoolOrCommand: a boolean or number, or else a command
	// (core.fsmonitor, pager.<cmd>).
	syntaxBoolOrCommand
	// syntaxCredentialHelper: "!command", an absolute command, or a
	// helper name git runs as git-credential-<name>, with pure flags.
	syntaxCredentialHelper
	// syntaxAlias: "!command", or a git command (git-<name> on PATH)
	// with pure flags.
	syntaxAlias
	// syntaxToolName: merge.tool, diff.tool: a built-in tool runs a
	// program of that name from PATH.
	syntaxToolName
	// syntaxRemoteHelper: remote.<name>.vcs, git-remote-<name> on PATH.
	syntaxRemoteHelper
)

// programKeys are the program-valued keys (section.key, or section.*.key
// for any subsection) and how each names its program. Keys whose name
// cannot be written this way are in programKeyOf.
var programKeys = map[string]programSyntax{
	"core.sshcommand": syntaxCommand, "core.editor": syntaxCommand, "core.pager": syntaxCommand,
	"core.alternaterefscommand": syntaxCommand,
	"sequence.editor":           syntaxCommand, "diff.external": syntaxCommand,
	"diff.*.command": syntaxCommand, "diff.*.textconv": syntaxCommand,
	"difftool.*.cmd": syntaxCommand, "mergetool.*.cmd": syntaxCommand,
	"merge.*.driver": syntaxCommand,
	"filter.*.clean": syntaxCommand, "filter.*.smudge": syntaxCommand, "filter.*.process": syntaxCommand,
	"gpg.ssh.defaultkeycommand": syntaxCommand,
	"interactive.difffilter":    syntaxCommand,
	"browser.*.cmd":             syntaxCommand, "man.*.cmd": syntaxCommand,
	"web.browser": syntaxCommand, "help.browser": syntaxCommand, "instaweb.browser": syntaxCommand, "instaweb.httpd": syntaxCommand,
	"sendemail.sendmailcmd": syntaxCommand, "sendemail.tocmd": syntaxCommand,
	"sendemail.cccmd": syntaxCommand, "sendemail.headercmd": syntaxCommand,
	"sendemail.*.sendmailcmd": syntaxCommand, "sendemail.*.tocmd": syntaxCommand,
	"sendemail.*.cccmd": syntaxCommand, "sendemail.*.headercmd": syntaxCommand,
	"imap.tunnel":       syntaxCommand,
	"trailer.*.command": syntaxCommand, "trailer.*.cmd": syntaxCommand,
	"tar.*.command": syntaxCommand, "guitool.*.cmd": syntaxCommand,
	"gc.recentobjectshook": syntaxCommand, "uploadpack.packobjectshook": syntaxCommand,
	"remote.*.receivepack": syntaxCommand, "remote.*.uploadpack": syntaxCommand,
	// Round 12: config-based hooks (git 2.36+, hook.<name>.command) and
	// git-svn's author program.
	"hook.*.command": syntaxCommand, "svn.authorsprog": syntaxCommand,

	"gpg.program": syntaxLiteral, "gpg.*.program": syntaxLiteral, "core.askpass": syntaxLiteral,
	"difftool.*.path": syntaxLiteral, "mergetool.*.path": syntaxLiteral,
	"browser.*.path": syntaxLiteral, "man.*.path": syntaxLiteral,
	"sendemail.smtpserver": syntaxLiteral, "sendemail.*.smtpserver": syntaxLiteral,
	"core.gitproxy": syntaxGitProxy,

	"submodule.*.update": syntaxBang,
	"core.fsmonitor":     syntaxBoolOrCommand,
	"credential.helper":  syntaxCredentialHelper, "credential.*.helper": syntaxCredentialHelper,
	"alias.*.command": syntaxAlias,
	"merge.tool":      syntaxToolName, "merge.guitool": syntaxToolName,
	"diff.tool": syntaxToolName, "diff.guitool": syntaxToolName,
	"remote.*.vcs": syntaxRemoteHelper,
}

// programKeyOf is the syntax of e when it is program-valued: a key in
// programKeys, or one of the keys that table cannot name (pager.<cmd>,
// alias.<name>, and git-lfs's lfs.extension.<name>.clean|smudge and
// lfs.customtransfer.<name>.path).
func programKeyOf(e gitConfigEntry) (programSyntax, bool) {
	sub := strings.ToLower(e.subsection)
	switch {
	case e.section == "pager" && e.subsection == "":
		return syntaxBoolOrCommand, true
	case e.section == "alias" && e.subsection == "":
		return syntaxAlias, true
	case e.section == "lfs" && strings.HasPrefix(sub, "extension.") && (e.key == "clean" || e.key == "smudge"):
		// git-lfs, which git runs as a filter, runs these too.
		return syntaxCommand, true
	case e.section == "lfs" && strings.HasPrefix(sub, "customtransfer.") && e.key == "path":
		return syntaxLiteral, true
	}
	if e.subsection == "" {
		syn, ok := programKeys[e.section+"."+e.key]
		return syn, ok
	}
	if syn, ok := programKeys[e.section+"."+sub+"."+e.key]; ok {
		return syn, true
	}
	syn, ok := programKeys[e.section+".*."+e.key]
	return syn, ok
}

// argumentKeys are keys whose value is arguments git or a tool git runs
// passes to a program; under the Round 12 rule each must be a pure flag.
var argumentKeys = map[string]bool{
	"sendemail.smtpserveroption": true, "sendemail.*.smtpserveroption": true,
}

// pathKeys are keys whose value is a file or directory git (or a tool git
// runs) reads or writes.
var pathKeys = map[string]bool{
	"core.excludesfile": true, "core.attributesfile": true,
	"commit.template": true, "init.templatedir": true,
	"blame.ignorerevsfile": true, "diff.orderfile": true,
	"mailmap.file": true, "format.signaturefile": true,
	"fsck.skiplist": true, "receive.fsck.skiplist": true, "fetch.fsck.skiplist": true,
	"gpg.ssh.allowedsignersfile": true, "gpg.ssh.revocationfile": true,
	"http.sslcert": true, "http.sslkey": true, "http.sslcainfo": true, "http.sslcapath": true,
	"http.cookiefile": true, "http.proxysslcert": true, "http.proxysslkey": true, "http.proxysslcainfo": true,
	"http.*.sslcert": true, "http.*.sslkey": true, "http.*.sslcainfo": true, "http.*.sslcapath": true,
	"http.*.cookiefile": true, "http.*.proxysslcert": true, "http.*.proxysslkey": true, "http.*.proxysslcainfo": true,
	"sendemail.aliasesfile": true, "sendemail.smtpsslcertpath": true,
	"sendemail.*.aliasesfile": true, "sendemail.*.smtpsslcertpath": true,
	"gitcvs.logfile": true, "help.htmlpath": true,
	// Round 12: files git-instaweb and git-svn read, and trace2 targets
	// git writes (see trace2Target).
	"instaweb.modulepath": true, "svn.authorsfile": true,
	"trace2.normaltarget": true, "trace2.perftarget": true, "trace2.eventtarget": true,
}

// urlKeys are keys whose value is a repository URL.
var urlKeys = map[string]bool{
	"remote.*.url": true, "remote.*.pushurl": true, "submodule.*.url": true, "bundle.*.uri": true,
	"fetch.bundleuri": true,
}

// unanalyzedKeys name paths that are not programs or files git reads on
// their own (trust and registration lists, the worktree, and keys handled
// elsewhere), so the catch-all below skips them.
var unanalyzedKeys = map[string]bool{
	"safe.directory": true, "maintenance.repo": true, "core.worktree": true,
	"core.hookspath": true, "include.path": true, "includeif.*.path": true,
}

func keyClass(set map[string]bool, e gitConfigEntry) bool {
	if e.subsection == "" {
		return set[e.section+"."+e.key]
	}
	return set[e.section+".*."+e.key] || set[e.section+"."+strings.ToLower(e.subsection)+"."+e.key]
}

// signingKeyID is a GPG key ID or fingerprint (8 to 40 hex digits, an
// optional 0x and a trailing "!"), the one non-literal user.signingKey
// value not read as a path: git passes it to gpg as -u. With gpg.format
// ssh git reads it as a path instead, so delegatedGitPaths refuses it when
// any of the group's config sets gpg.format=ssh.
var signingKeyID = regexp.MustCompile(`^(0x)?[0-9A-Fa-f]{8,40}!?$`)

// configEntryRefs returns what entry e makes host git run or read. An
// error is a *configRefusal, worded without the value.
func configEntryRefs(e gitConfigEntry) (configRefs, error) {
	var out configRefs
	if !e.inSection {
		return out, nil
	}
	v := e.value
	refuse := func(why label) (configRefs, error) {
		return configRefs{}, &configRefusal{why}
	}
	var err error
	var r configRefs
	known := true
	syn, isProgram := programKeyOf(e)
	switch {
	case !e.hasValue:
		// A bare key is boolean true: names nothing.
	case isProgram:
		r, err = programSetting(syn, v)
		if err == nil {
			r.role = settingRole(e)
			if why := refuseUnlisted(r); why != "" {
				return refuse(why)
			}
		}
	case e.section == "url" && (e.key == "insteadof" || e.key == "pushinsteadof") && e.subsection != "":
		// The subsection is what a matching URL is rewritten to.
		var why label
		if r, why = analyzeURL(e.subsection); why != "" {
			return refuse("rewrites URLs to an address that " + why)
		}
	case keyClass(urlKeys, e):
		var why label
		if r, why = analyzeURL(v); why != "" {
			return refuse(why)
		}
	case keyClass(argumentKeys, e) ||
		e.section == "lfs" && strings.HasPrefix(strings.ToLower(e.subsection), "customtransfer.") && e.key == "args":
		// lfs.customtransfer.<name>.args: arguments git-lfs passes to
		// the transfer agent it runs.
		if why := flagsOnly(v); why != "" {
			return refuse(why + "; " + commandRuleHint)
		}
	case e.is("trace2", "normaltarget") || e.is("trace2", "perftarget") || e.is("trace2", "eventtarget"):
		r, err = trace2Target(v)
	case keyClass(pathKeys, e):
		if e.is("help", "htmlpath") && strings.Contains(v, "://") {
			break // a URL the browser opens
		}
		r, err = configPathRefs(v)
	case e.is("user", "signingkey"):
		// Literal keys ("key::...", and "ssh-..." as git reads them in
		// gpg-interface.c is_literal_ssh_key) and GPG key IDs name no
		// file. Anything else is a path for ssh signing, whatever
		// gpg.format says here: the format can come from another file.
		if strings.HasPrefix(v, "key::") || strings.HasPrefix(v, "ssh-") || signingKeyID.MatchString(v) {
			break
		}
		r, err = configPathRefs(v)
	default:
		known = false
	}
	if err != nil {
		return configRefs{}, err
	}
	out.add(r)
	out.role = r.role
	out.flagOwner, out.flags, out.exact = r.flagOwner, r.flags, r.exact
	// Catch-all, for keys of git's this table misses and for other tools'
	// keys: any absolute or "~" path in any value is protected when it
	// resolves into the workspace.
	if !known && !keyClass(unanalyzedKeys, e) {
		abs, err := absolutePathWords(v)
		if err != nil {
			return configRefs{}, err
		}
		out.abs = append(out.abs, abs...)
	}
	return out, nil
}

// commandRuleHint is how a refused program setting can be rewritten.
const commandRuleHint = "Eyrie accepts a program setting only as one program outside the workspace, alone or followed by flags such as -x or --flag (no values, no \"=\", no paths, no shell syntax). Use a wrapper script outside the workspace, or unset it"

// programSetting reads the value of a program-valued key with syntax syn.
// It is the one way a program-valued key is analyzed: every program word
// it finds goes through checkProgram. An error is a *configRefusal.
func programSetting(syn programSyntax, v string) (configRefs, error) {
	var r configRefs
	var why label
	refuse := func(why label) (configRefs, error) {
		return configRefs{}, &configRefusal{why}
	}
	switch syn {
	case syntaxCommand:
		r, why = analyzeCommand(v)
	case syntaxLiteral:
		r, why = literalProgram(v)
	case syntaxGitProxy:
		lit, _, _ := strings.Cut(v, " for ")
		r, why = literalProgram(lit)
	case syntaxBang:
		if rest, ok := strings.CutPrefix(v, "!"); ok {
			r, why = analyzeCommand(rest)
		}
	case syntaxBoolOrCommand:
		if !gitBoolOrInt(v) {
			r, why = analyzeCommand(v)
		}
	case syntaxCredentialHelper:
		switch {
		case strings.TrimSpace(v) == "":
		case strings.HasPrefix(v, "!"):
			r, why = analyzeCommand(v[1:])
		case strings.HasPrefix(v, "/"):
			r, why = analyzeCommand(v)
		default:
			// git runs "git credential-<value>", which finds
			// git-credential-<name> on its exec path or PATH; the rest
			// are arguments, pure flags only.
			name, args, _ := strings.Cut(v, " ")
			if !plainProgramName(name) {
				return refuse("names a credential helper whose name is not a plain program name")
			}
			if why = flagsOnly(args); why == "" {
				why = r.checkProgram("git-credential-"+name, false)
				r.flagOwner, r.flags = "git-credential-"+name, strings.Fields(args)
			}
			if why == "" {
				why = r.checkProgram("git", false)
			}
		}
	case syntaxAlias:
		if rest, ok := strings.CutPrefix(v, "!"); ok {
			r, why = analyzeCommand(rest)
		} else if f := strings.Fields(v); len(f) > 0 {
			// A git command and its arguments; one git does not have is
			// git-<name> on PATH. Leading options are git's own
			// (git.c handle_alias: -c, --exec-path, --git-dir, ...),
			// which can set any config or program, so they refuse; the
			// subcommand's arguments are pure flags only (--upload-pack,
			// --exec and similar take a program).
			if strings.HasPrefix(f[0], "-") || !plainProgramName(f[0]) {
				return refuse("starts with git options or a git command that is not a plain program name")
			}
			if why = flagsOnly(strings.TrimPrefix(strings.TrimLeft(v, " \t"), f[0])); why == "" {
				why = r.checkProgram("git", false)
			}
			if why == "" {
				why = r.checkProgram("git-"+f[0], false)
			}
		}
	case syntaxToolName:
		// A tool without a <tool>.cmd is one of git's built-in tools,
		// which runs a program of that name (vimdiff, meld, ...) from
		// PATH. Any other name runs nothing.
		if plainProgramName(v) {
			why = r.checkProgram(v, false)
		}
	case syntaxRemoteHelper:
		if !plainProgramName(v) {
			return refuse("names a remote helper whose name is not a plain program name")
		}
		why = r.checkProgram("git-remote-"+v, false)
	default:
		return refuse("is a program setting Eyrie cannot read")
	}
	if why != "" {
		return refuse(why + "; " + commandRuleHint)
	}
	return r, nil
}

// checkProgram is the one program-word check: every program a config
// value makes host git run, whatever the syntax of the setting, is
// checked here and only here added to r. The program must not be a
// shell, interpreter, program wrapper or project tool (programKind), and
// must be an absolute or "~" path (progPaths: the caller refuses one that
// resolves into the workspace, and checks the kind of what it resolves
// to) or a plain name host git finds on PATH (progNames, checked the same
// way by protectSearchPath). tilde is true for a word starting with an
// unquoted "~" the shell expands. why is non-empty when Eyrie refuses.
func (r *configRefs) checkProgram(w string, tilde bool) (why label) {
	if k := programKind(w); k != plainProgram && k != editorProgram {
		return "runs a shell, interpreter, program wrapper or project tool, which runs code its input, arguments or directory names"
	}
	switch {
	case w == "":
		return "runs an empty program name"
	case tilde || strings.HasPrefix(w, "~"):
		if !tilde {
			// Unexpanded by git, but a tool reading the value through
			// a shell (difftool, mergetool, web--browse) expands it.
			return "names a program with \"~\", which git and the tools it runs expand differently. Use an absolute path"
		}
		ps, err := expandConfigPath(w, "/")
		if err != nil {
			return refusalWhy(err)
		}
		r.progPaths = append(r.progPaths, ps...)
	case strings.HasPrefix(w, "/"):
		r.progPaths = append(r.progPaths, w)
	case strings.Contains(w, "/"):
		return "runs a program by a relative path, which host git resolves against whatever directory it runs in, possibly inside this workspace"
	case plainProgramName(w):
		r.progNames = append(r.progNames, w)
	default:
		return "runs a program that is neither an absolute path nor a plain program name"
	}
	return ""
}

// refusalWhy is the wording of a *configRefusal, or a fixed text for any
// other error (whose text is never shown: exec_errors.go).
func refusalWhy(err error) label {
	var c *configRefusal
	if errors.As(err, &c) {
		return c.why
	}
	return "cannot be read"
}

// trace2Target reads trace2.*Target: a boolean or a number (stderr or a
// file descriptor), "af_unix:[stream:|dgram:]<path>", or a path git
// writes to (a file, or a directory it creates files in).
func trace2Target(v string) (configRefs, error) {
	if gitBoolOrInt(v) {
		return configRefs{}, nil
	}
	if rest, ok := strings.CutPrefix(v, "af_unix:"); ok {
		if r2, ok := strings.CutPrefix(rest, "stream:"); ok {
			rest = r2
		} else if r2, ok := strings.CutPrefix(rest, "dgram:"); ok {
			rest = r2
		}
		v = rest
	}
	return configPathRefs(v)
}

// gitBoolOrInt reports a value git reads as a boolean (git_parse_maybe_bool)
// or a plain integer, so it names no program.
func gitBoolOrInt(v string) bool {
	switch strings.ToLower(v) {
	case "", "true", "false", "yes", "no", "on", "off":
		return true
	}
	if strings.HasPrefix(v, "-") {
		v = v[1:]
	}
	if v == "" {
		return false
	}
	for _, c := range v {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// configPathRefs reads a path-valued entry: "~" and "%(prefix)/" as git
// expands them, or absolute. A relative path is relative to wherever git
// runs, possibly inside the workspace, and refuses.
func configPathRefs(v string) (configRefs, error) {
	var r configRefs
	if v == "" {
		return r, nil
	}
	if unusualPathText(v) {
		return r, &configRefusal{"has a control character or whitespace at either end"}
	}
	if rest, ok := strings.CutPrefix(v, ":(optional)"); ok {
		v = rest
	} else if strings.HasPrefix(v, ":(") {
		return r, &configRefusal{"starts with a path magic Eyrie does not know"}
	}
	if strings.HasPrefix(v, "/") || strings.HasPrefix(v, "~") || strings.HasPrefix(v, "%(prefix)/") {
		ps, err := expandConfigPath(v, "/")
		if err != nil {
			return r, err
		}
		r.files = ps
		return r, nil
	}
	return r, &configRefusal{"names a relative path; host git resolves it against whatever directory it runs in, which may be anywhere in this workspace. Use an absolute path outside the workspace"}
}

// absolutePathWords returns every absolute or "~" path in a value: each
// blank-separated word, and the part after "=" or a leading "!" or quote.
func absolutePathWords(v string) ([]string, error) {
	var out []string
	for _, w := range strings.FieldsFunc(v, func(c rune) bool { return c == ' ' || c == '\t' || c == '\n' || c == '"' || c == '\'' }) {
		cands := []string{strings.TrimPrefix(w, "!")}
		if _, after, ok := strings.Cut(w, "="); ok {
			cands = append(cands, after)
		}
		for _, c := range cands {
			if c == "~" || strings.HasPrefix(c, "~/") || strings.HasPrefix(c, "/") || strings.HasPrefix(c, "%(prefix)/") {
				ps, err := expandConfigPath(c, "/")
				if err != nil {
					return nil, err
				}
				out = append(out, ps...)
			}
		}
	}
	return out, nil
}

// knownSchemes are URL schemes git handles itself (no remote helper
// looked up by name).
var knownSchemes = map[string]bool{
	"http": true, "https": true, "ftp": true, "ftps": true,
	"git": true, "ssh": true, "git+ssh": true, "ssh+git": true,
}

// analyzeURL reads a repository URL as git's transport selection does
// (transport.c transport_get, connect.c parse_connect_url): a
// "<helper>::<address>" URL runs git-remote-<helper> from PATH ("ext::"
// runs its address as a shell command and refuses exec; "fd::" uses
// inherited file descriptors); "<scheme>://" is built in for the schemes
// git knows, a local path for file://, and git-remote-<scheme> otherwise;
// "host:path" with a colon before any slash is ssh; anything else is a
// local repository path. why is non-empty when Eyrie refuses it.
func analyzeURL(u string) (r configRefs, why label) {
	if u == "" {
		return r, ""
	}
	if unusualPathText(u) {
		return r, "has a control character or whitespace at either end"
	}
	if i := strings.Index(u, "::"); i > 0 && isURLSchemeName(u[:i]) {
		switch strings.ToLower(u[:i]) {
		case "ext":
			return r, `is an "ext::" URL, which runs a shell command`
		case "fd":
			return r, ""
		}
		if !plainProgramName(u[:i]) {
			return r, "names a remote helper that is not a plain program name"
		}
		return r, r.checkProgram("git-remote-"+u[:i], false)
	}
	if i := strings.Index(u, "://"); i > 0 && isURLSchemeName(u[:i]) {
		scheme := strings.ToLower(u[:i])
		if scheme == "file" {
			p := u[i+3:]
			if !strings.HasPrefix(p, "/") || strings.Contains(p, "%") {
				return r, "is a file:// URL Eyrie cannot read as a plain absolute path"
			}
			r.repos = []string{p}
			return r, ""
		}
		if !knownSchemes[scheme] {
			if !plainProgramName(u[:i]) {
				return r, "names a remote helper that is not a plain program name"
			}
			return r, r.checkProgram("git-remote-"+u[:i], false)
		}
		return r, ""
	}
	colon, slash := strings.Index(u, ":"), strings.Index(u, "/")
	if colon > 0 && (slash < 0 || colon < slash) {
		return r, "" // scp-like ssh address
	}
	// A local repository: git opens its git directory (path, path.git,
	// path/.git), which the caller discovers and protects like any other.
	// "~" may or may not be expanded, so both readings are kept.
	if strings.HasPrefix(u, "~") {
		ps, err := expandConfigPath(u, "/")
		if err != nil {
			return r, refusalWhy(err)
		}
		r.repos = append(r.repos, ps...)
	}
	r.repos = append(r.repos, u)
	return r, ""
}

// plainProgramName is a name git looks up on PATH as it is: letters,
// digits and . _ + - only, not "." or "..". A "/" would make git run it as
// a path relative to wherever it runs.
func plainProgramName(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("._+-", c) >= 0) {
			return false
		}
	}
	return true
}

func isURLSchemeName(s string) bool {
	for i, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.')) {
			return false
		}
	}
	return s != ""
}

// shellPrograms are shells: "-c" makes their next argument a command,
// analyzed like the config value itself.
var shellPrograms = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "mksh": true, "yash": true,
	"fish": true, "csh": true, "tcsh": true, "rc": true, "es": true, "elvish": true, "nu": true,
	"xonsh": true, "pwsh": true, "powershell": true, "ash": true, "hush": true,
}

// interpreterPrograms run code: a script named by an argument, or their
// input (git appends a file to an editor command, and pipes output into a
// pager). As a program setting each refuses exec, alone or not (see
// analyzeCommand). Editors (vi, vim, emacs, ...) are not on this list:
// alone, they edit the file git names.
var interpreterPrograms = map[string]bool{
	"osascript": true, "perl": true, "ruby": true, "irb": true, "node": true, "nodejs": true,
	"php": true, "lua": true, "luajit": true, "tclsh": true, "wish": true, "expect": true,
	"awk": true, "gawk": true, "nawk": true, "mawk": true, "sed": true, "gsed": true,
	"java": true, "jshell": true, "swift": true, "rscript": true, "julia": true, "elixir": true,
	"erl": true, "escript": true, "guile": true, "racket": true, "sbcl": true, "ghc": true,
	"runghc": true, "runhaskell": true, "ocaml": true, "groovy": true, "kotlin": true, "scala": true,
	"source": true, ".": true,
	// Round 15: programs that run commands read from their input or a
	// script argument (m4 syscmd, dc "!", sqlite3 .shell, psql/mysql "\\!",
	// gdb/lldb shell, mail "~!", at/batch/crontab schedule it).
	"jimsh": true, "m4": true, "gm4": true, "dc": true, "sqlite3": true, "sqlite": true, "mysql": true,
	"mariadb": true, "psql": true, "gdb": true, "lldb": true, "mail": true, "mailx": true, "s-nail": true,
	"nail": true, "at": true, "batch": true, "crontab": true, "octave": true, "r": true, "gnuplot": true,
	"tcc": true, "pwsh-preview": true, "git-shell": true, "erb": true,
}

// projectRunners load code from the directory they run in (package.json
// scripts and node_modules/.bin, Makefile, pyproject.toml, bunfig.toml,
// .envrc, ...), which for host git may be anywhere in the workspace. Eyrie
// cannot know which files that is, so a config value running one refuses
// exec.
var projectRunners = map[string]bool{
	"npx": true, "npm": true, "pnpm": true, "pnpx": true, "yarn": true, "bun": true, "bunx": true,
	"deno": true, "uv": true, "uvx": true, "poetry": true, "pipenv": true, "pdm": true, "hatch": true,
	"rye": true, "pixi": true, "conda": true, "mamba": true, "mise": true, "rtx": true, "asdf": true,
	"direnv": true, "nix": true, "nix-shell": true, "devbox": true, "make": true, "gmake": true,
	"rake": true, "just": true, "task": true, "cargo": true, "go": true, "mvn": true, "gradle": true,
	"gradlew": true, "mvnw": true, "mix": true, "bundle": true, "bundler": true, "composer": true,
	"dotnet": true, "sbt": true, "lein": true, "pre-commit": true, "husky": true, "lefthook": true,
	"turbo": true, "nx": true, "lerna": true, "corepack": true, "volta": true,
}

// programWrappers run another program named by one of their arguments
// (looked up on PATH), which may itself be an interpreter or a shell.
var programWrappers = map[string]bool{
	"env": true, "exec": true, "command": true, "builtin": true, "nohup": true, "nice": true,
	"time": true, "xargs": true, "sudo": true, "doas": true, "timeout": true, "gtimeout": true,
	"stdbuf": true, "setsid": true, "caffeinate": true, "arch": true, "script": true, "watch": true,
	"chronic": true, "busybox": true, "flock": true, "ionice": true, "chrt": true, "taskset": true,
	"pipx": true, "rbenv": true, "pyenv": true, "nodenv": true, "open": true, "xdg-open": true,
	"start": true, "run": true, "launchctl": true, "systemd-run": true,
}

const (
	plainProgram = iota
	wrapperProgram
	interpreterProgram
	shellProgram
	runnerProgram
	// editorProgram: a text editor. Given a pipe instead of a terminal
	// (git pipes its output into a pager, a filter's or helper's input),
	// vi, ed, ex, nano and the like read it as keystrokes or commands, and
	// those run shell commands (":!", "!"). Accepted only where git gives
	// it the terminal (roleEditor, roleTool); programAllowed enforces.
	editorProgram
)

// programName is the name programKind's bans classify: the base name, lower
// case (macOS and Windows volumes ignore case), without ".exe". Folding
// only widens what the bans refuse; the allowlist never folds (allowName).
func programName(word string) string {
	b := strings.ToLower(path.Base(word))
	return strings.TrimSuffix(b, ".exe")
}

// allowName is the name the allowlist matches: the exact base name, with
// no case, extension, version or prefix folding (Round 16, ZeroClaw on
// 15aa4e4: cutting at the first dot accepted macOS's vim wrapper less.sh
// as less, with less's flags, including -e, vim's Ex mode). Distribution
// names of an allowed program (vim.basic, nano-tiny, batcat, gpg2) are
// listed under their own names; versioned names (emacs-29.1, less-668)
// are not, and refuse.
func allowName(word string) string { return path.Base(word) }

// versionStem is name without a trailing version (tclsh8.5, python3.12,
// guile-3.0, lua5.4, node18, ruby_3): the program a versioned install
// name runs. It is name itself when name has no trailing digit.
func versionStem(name string) string {
	i := len(name)
	digit := false
	for i > 0 && strings.IndexByte("0123456789._-", name[i-1]) >= 0 {
		if name[i-1] >= '0' && name[i-1] <= '9' {
			digit = true
		}
		i--
	}
	if !digit || i == 0 {
		return name
	}
	return name[:i]
}

// programKind classifies a program by its name and by that name without a
// trailing version (Round 15, Astra on d250df1: tclsh8.5 passed as plain).
// The resolved file is classified the same way (refuseInside), so a link
// named like a plain program is judged by what it runs.
func programKind(word string) int {
	b := programName(word)
	stem := versionStem(b)
	in := func(m map[string]bool) bool { return m[b] || m[stem] }
	switch {
	case in(projectRunners):
		return runnerProgram
	case in(shellPrograms) || strings.HasPrefix(b, "bash") || strings.HasPrefix(b, "zsh"):
		return shellProgram
	case in(interpreterPrograms):
		return interpreterProgram
	case in(programWrappers):
		return wrapperProgram
	}
	for _, prefix := range []string{"python", "pypy", "perl", "ruby", "php", "lua", "node", "tclsh", "wish", "jimsh", "guile", "sqlite"} {
		if strings.HasPrefix(b, prefix) {
			return interpreterProgram
		}
	}
	// The editor kind is an allowance (editors are accepted as an editor
	// or tool), so it matches the exact name, or a listed distribution
	// name such as Debian's vim.basic (canonicalName), only.
	if editorPrograms[canonicalName(word)] {
		return editorProgram
	}
	return plainProgram
}

// editorPrograms are text editors (see editorProgram), including the
// Debian alternatives that pick one.
var editorPrograms = map[string]bool{
	"vi": true, "vim": true, "nvim": true, "view": true, "vimdiff": true, "nvi": true, "elvis": true,
	"vis": true, "lvim": true, "gvim": true, "mvim": true, "vile": true, "ex": true, "ed": true, "red": true,
	"nano": true, "rnano": true, "pico": true, "micro": true, "joe": true, "jed": true, "jstar": true,
	"emacs": true, "emacs-nox": true, "mg": true, "kak": true, "hx": true, "helix": true, "ne": true,
	"mcedit": true, "editor": true, "sensible-editor": true, "select-editor": true,
}

// programRole is what host git runs a program for: what it feeds the
// program and what the program's arguments mean there. Round 15 fix cycle
// 3 (Astra on 39a2f04: git-apply --unsafe-paths as a clean filter wrote
// outside the workspace; ssh-keygen -D as textconv loads git's file
// argument as a native library) makes the allowlist a list of (program,
// role, flags): a program is accepted only for the roles it is listed
// for, and only with the flags listed for it.
type programRole uint32

const (
	// roleEditor: core.editor, sequence.editor; git gives the program the
	// terminal and a message file.
	roleEditor programRole = 1 << iota
	// roleTool: diff and merge tools (merge.tool, difftool.<t>.cmd, ...).
	roleTool
	// rolePager: core.pager, pager.<cmd>, interactive.diffFilter; the
	// program reads git's output on its input.
	rolePager
	// roleTextconv: diff.<driver>.textconv; git appends a file name.
	roleTextconv
	// roleFilter: filter.<driver>.clean|smudge|process and git-lfs's
	// lfs.extension.<name>.clean|smudge; the program reads file contents.
	roleFilter
	// roleExtDiff: diff.external, diff.<driver>.command; git appends
	// file names and modes.
	roleExtDiff
	// roleSigner: gpg.program, gpg.<format>.program.
	roleSigner
	// roleKeyCommand: gpg.ssh.defaultKeyCommand.
	roleKeyCommand
	// roleSSH: core.sshCommand; git appends options, a host and a command.
	roleSSH
	// roleAskpass: core.askPass; git appends a prompt.
	roleAskpass
	// roleCredential: credential.helper; git appends get|store|erase.
	roleCredential
	// roleAlias: alias.<name> (git and the git command it names); it runs
	// only when the owner types the alias.
	roleAlias
	// roleRemoteHelper: remote.<name>.vcs (git-remote-<vcs>).
	roleRemoteHelper
	// roleGit: git itself, which host tools run.
	roleGit
	// roleOther: every other program setting (hooks, fsmonitor, merge
	// drivers, proxies, send-email, browser and man programs, ...). No
	// program is listed for it, so any program it names refuses exec.
	roleOther
)

// allRoles is every role (test stand-ins only: exec_allowlist_internal_test.go).
const allRoles = roleOther<<1 - 1

// settingRole is the role of the programs program setting e names;
// roleOther for the settings Eyrie accepts no program in (hooks, browsers,
// man and send-email programs, merge drivers, proxies, fsmonitor and the
// other commands git and its scripts run), which refuse exec when they
// name one.
func settingRole(e gitConfigEntry) programRole {
	sub := strings.ToLower(e.subsection)
	switch {
	case e.is("core", "editor"), e.is("sequence", "editor"):
		return roleEditor
	case e.is("merge", "tool"), e.is("merge", "guitool"), e.is("diff", "tool"), e.is("diff", "guitool"),
		(e.section == "difftool" || e.section == "mergetool") && e.subsection != "" && (e.key == "cmd" || e.key == "path"):
		return roleTool
	case e.is("core", "pager"), e.section == "pager" && e.subsection == "", e.is("interactive", "difffilter"):
		return rolePager
	case e.section == "diff" && e.subsection != "" && e.key == "textconv":
		return roleTextconv
	case e.section == "filter" && e.subsection != "" && (e.key == "clean" || e.key == "smudge" || e.key == "process"),
		e.section == "lfs" && strings.HasPrefix(sub, "extension.") && (e.key == "clean" || e.key == "smudge"):
		return roleFilter
	case e.is("diff", "external"), e.section == "diff" && e.subsection != "" && e.key == "command":
		return roleExtDiff
	case e.section == "gpg" && e.key == "program":
		return roleSigner
	case e.section == "gpg" && sub == "ssh" && e.key == "defaultkeycommand":
		return roleKeyCommand
	case e.is("core", "sshcommand"):
		return roleSSH
	case e.is("core", "askpass"):
		return roleAskpass
	case e.section == "credential" && e.key == "helper":
		return roleCredential
	case e.section == "alias" && (e.subsection == "" || e.key == "command"):
		return roleAlias
	case e.section == "remote" && e.subsection != "" && e.key == "vcs":
		return roleRemoteHelper
	}
	return roleOther
}

// refuseUnlisted is why a program setting may not run one of its
// programs. Git feeds a program data the command can write (a file's
// contents to a filter or textconv, diff output to a pager, a commit to a
// signer, file names to a tool), and what a program does with it depends on
// the program, the role git runs it in and its flags; no list of programs
// or flags that misbehave can be complete. So every program word must be
// listed for the setting's role (programAllowed), and the flags passed to
// the program must be its own listed flags.
func refuseUnlisted(r configRefs) label {
	for _, w := range append(append([]string(nil), r.progNames...), r.progPaths...) {
		if !programAllowed(w, r.role) {
			return unlistedProgramWhy
		}
	}
	if r.flagOwner != "" && r.role != roleAlias && !r.exact {
		for _, f := range r.flags {
			if !flagAllowed(r.flagOwner, f) {
				return unlistedFlagWhy
			}
		}
	}
	return ""
}

// unlistedProgramWhy is the refusal for a program programAllowed rejects.
const unlistedProgramWhy label = "runs a program Eyrie does not know to treat its input as data only in this setting; git feeds it content the command can write, and a program that reads that as commands would run them on the host. Eyrie accepts, per kind of setting, a fixed list: known pagers as a pager, a few textconv and filter programs (git-lfs, nbstripout), signers as gpg.program, ssh as core.sshCommand, credential helpers, text editors and diff/merge tools only as an editor or diff/merge tool"

// unlistedFlagWhy is the refusal for a flag flagAllowed rejects.
const unlistedFlagWhy label = "passes its program a flag Eyrie does not know to be safe for that program; a flag can make a program treat what git gives it (a file name, file contents) as code, a library or a place to write. Eyrie accepts only a short list of flags per program (for example less -F -R -X, code --wait)"

// programSpec is one allowlisted program: the roles it is accepted for and
// the flags it may be given. anyFlags is set only by test stand-ins.
type programSpec struct {
	roles    programRole
	flags    []string
	anyFlags bool
}

var (
	lessFlags   = []string{"-F", "-R", "-X", "-S", "-K", "-i", "-I", "-M", "-m", "-N", "-n", "-r", "-E", "-e", "-Q", "-q", "-c", "--quit-if-one-screen", "--RAW-CONTROL-CHARS", "--raw-control-chars", "--no-init", "--chop-long-lines", "--quit-on-intr", "--ignore-case", "--IGNORE-CASE", "--LONG-PROMPT", "--LINE-NUMBERS", "--quiet", "--silent", "--mouse"}
	vscodeFlags = []string{"--wait", "-w", "--new-window", "-n", "--reuse-window", "-r"}
)

// programSpecs is the program allowlist, by name (programName, or that
// name without a trailing version). Text editors (editorPrograms) are
// accepted as roleEditor and roleTool without an entry here; an entry gives
// one its flags.
var programSpecs = map[string]programSpec{
	// git, its credential and remote helpers, git-lfs (exactCommands)
	"git":                          {roles: roleGit | roleCredential | roleAlias},
	"git-credential-osxkeychain":   {roles: roleCredential},
	"git-credential-manager":       {roles: roleCredential},
	"git-credential-manager-core":  {roles: roleCredential},
	"git-credential-libsecret":     {roles: roleCredential},
	"git-credential-gnome-keyring": {roles: roleCredential},
	"git-credential-wincred":       {roles: roleCredential},
	"git-credential-cache":         {roles: roleCredential},
	"git-credential-store":         {roles: roleCredential},
	"gh":                           {roles: roleCredential},
	"glab":                         {roles: roleCredential},
	"git-remote-http":              {roles: roleRemoteHelper},
	"git-remote-https":             {roles: roleRemoteHelper},
	"git-remote-ftp":               {roles: roleRemoteHelper},
	"git-remote-ftps":              {roles: roleRemoteHelper},
	"git-lfs":                      {roles: roleFilter},
	"nbstripout":                   {roles: roleFilter},
	// pagers and diff highlighters
	"less":           {roles: rolePager, flags: lessFlags},
	"more":           {roles: rolePager},
	"most":           {roles: rolePager},
	"pg":             {roles: rolePager},
	"cat":            {roles: rolePager | roleTextconv | roleFilter},
	"delta":          {roles: rolePager, flags: []string{"--dark", "--light", "--side-by-side", "-s", "--line-numbers", "-n", "--navigate", "--color-only"}},
	"diff-so-fancy":  {roles: rolePager},
	"diff-highlight": {roles: rolePager},
	"bat":            {roles: rolePager, flags: []string{"-p", "--plain"}},
	"batcat":         {roles: rolePager, flags: []string{"-p", "--plain"}},
	"moar":           {roles: rolePager},
	"moor":           {roles: rolePager},
	"ov":             {roles: rolePager},
	"colordiff":      {roles: rolePager},
	"riff":           {roles: rolePager},
	"ydiff":          {roles: rolePager},
	"diffr":          {roles: rolePager},
	"difft":          {roles: roleExtDiff},
	// textconv programs
	"strings":  {roles: roleTextconv, flags: []string{"-a"}},
	"hexdump":  {roles: roleTextconv, flags: []string{"-C", "-v"}},
	"xxd":      {roles: roleTextconv},
	"od":       {roles: roleTextconv, flags: []string{"-c", "-x", "-v"}},
	"docx2txt": {roles: roleTextconv},
	"odt2txt":  {roles: roleTextconv},
	"catdoc":   {roles: roleTextconv},
	"plutil":   {roles: roleTextconv, flags: []string{"-p"}},
	"zcat":     {roles: roleTextconv},
	"gzcat":    {roles: roleTextconv},
	"bzcat":    {roles: roleTextconv},
	"xzcat":    {roles: roleTextconv},
	"zstdcat":  {roles: roleTextconv},
	"base64":   {roles: roleTextconv, flags: []string{"-d", "-D", "--decode"}},
	// signers (literal programs: no flags), ssh, askpass
	"gpg":                  {roles: roleSigner},
	"gpg2":                 {roles: roleSigner},
	"gpgsm":                {roles: roleSigner},
	"ssh-keygen":           {roles: roleSigner},
	"smimesign":            {roles: roleSigner},
	"gitsign":              {roles: roleSigner},
	"op-ssh-sign":          {roles: roleSigner},
	"ssh-add":              {roles: roleKeyCommand, flags: []string{"-L"}},
	"ssh":                  {roles: roleSSH, flags: []string{"-4", "-6", "-a", "-C", "-q", "-T", "-v", "-x", "-k"}},
	"plink":                {roles: roleSSH},
	"tortoiseplink":        {roles: roleSSH},
	"ssh-askpass":          {roles: roleAskpass},
	"ksshaskpass":          {roles: roleAskpass},
	"x11-ssh-askpass":      {roles: roleAskpass},
	"lxqt-openssh-askpass": {roles: roleAskpass},
	// editors' flags, and diff/merge tools and editors that are not in
	// editorPrograms
	"vi":            {roles: roleEditor | roleTool, flags: []string{"-f"}},
	"vim":           {roles: roleEditor | roleTool, flags: []string{"-f"}},
	"nvim":          {roles: roleEditor | roleTool, flags: []string{"-f"}},
	"gvim":          {roles: roleEditor | roleTool, flags: []string{"-f", "--nofork"}},
	"mvim":          {roles: roleEditor | roleTool, flags: []string{"-f", "--nofork"}},
	"emacsclient":   {roles: roleEditor, flags: []string{"-t", "-c", "--tty", "--create-frame"}},
	"code":          {roles: roleEditor | roleTool, flags: vscodeFlags},
	"code-insiders": {roles: roleEditor | roleTool, flags: vscodeFlags},
	"codium":        {roles: roleEditor | roleTool, flags: vscodeFlags},
	"cursor":        {roles: roleEditor | roleTool, flags: vscodeFlags},
	"vscode":        {roles: roleEditor | roleTool, flags: vscodeFlags},
	"subl":          {roles: roleEditor | roleTool, flags: []string{"-w", "--wait", "-n", "--new-window"}},
	"mate":          {roles: roleEditor | roleTool, flags: []string{"-w", "--wait"}},
	"zed":           {roles: roleEditor | roleTool, flags: []string{"-w", "--wait", "-n", "--new"}},
	"idea":          {roles: roleEditor | roleTool, flags: []string{"--wait"}},
	"charm":         {roles: roleEditor | roleTool, flags: []string{"--wait"}},
	"meld":          {roles: roleTool},
	"opendiff":      {roles: roleTool},
	"bcompare":      {roles: roleTool},
	"bcomp":         {roles: roleTool},
	"kdiff3":        {roles: roleTool},
	"p4merge":       {roles: roleTool},
	"smerge":        {roles: roleTool},
	"ksdiff":        {roles: roleTool},
	"tkdiff":        {roles: roleTool},
	"xxdiff":        {roles: roleTool},
	"diffuse":       {roles: roleTool},
	"diffmerge":     {roles: roleTool},
	"ecmerge":       {roles: roleTool},
	"tortoisemerge": {roles: roleTool},
	"winmergeu":     {roles: roleTool},
	"deltawalker":   {roles: roleTool},
	"guiffy":        {roles: roleTool},
	"kompare":       {roles: roleTool},
	"gvimdiff":      {roles: roleTool},
	"nvimdiff":      {roles: roleTool},
	"emerge":        {roles: roleTool},
}

// distroNames maps the exact names distributions install an allowed
// editor under (Debian's /etc/alternatives targets) to it. An explicit
// list, not a rule: other spellings (vim.sh, vim9, emacs-29.1) are not
// the program.
var distroNames = map[string]string{
	"vim.basic": "vim", "vim.tiny": "vim", "vim.nox": "vim", "vim.gtk": "vim", "vim.gtk3": "vim",
	"vim.athena": "vim", "vim.motif": "vim", "nano-tiny": "nano",
	"emacs-gtk": "emacs", "emacs-lucid": "emacs", "emacs-pgtk": "emacs",
}

// canonicalName is a program word's exact base name, or the program a
// listed distribution name (distroNames) stands for.
func canonicalName(word string) string {
	if c, ok := distroNames[allowName(word)]; ok {
		return c
	}
	return allowName(word)
}

// specFor is the allowlist entry for a program word, by its exact base
// name, or for a listed distribution name, its program's (canonicalName).
func specFor(word string) (programSpec, bool) {
	s, ok := programSpecs[canonicalName(word)]
	return s, ok
}

// sameProgram reports whether a setting that names named and passes it
// flags (checked for named) resolves to that program: the resolved file
// must have the exact same base name, or both be listed names of one
// program (vim -f resolving to Debian's vim.basic; refuseInside).
func sameProgram(resolved, named string) bool {
	return canonicalName(resolved) == canonicalName(named)
}

// programAllowed is the program allowlist (see refuseUnlisted): word must
// be accepted for every role in roles. It applies to the name a setting
// gives and to the file that name resolves to (refuseInside), so a link
// named like an allowed program is judged by what it runs. A renamed copy
// of another program under an allowed name is not recognized (provider.go
// (c)). An empty role set accepts nothing.
func programAllowed(word string, roles programRole) bool {
	if roles == 0 {
		return false
	}
	k := programKind(word)
	if k != plainProgram && k != editorProgram {
		return false
	}
	spec, listed := specFor(word)
	for bit := programRole(1); bit <= roles; bit <<= 1 {
		if roles&bit == 0 {
			continue
		}
		switch {
		case listed && spec.roles&bit != 0:
		case k == editorProgram && bit&(roleEditor|roleTool) != 0:
		case bit == roleAlias && strings.HasPrefix(allowName(word), "git-"):
			// The git command an alias names (git-<command>): it runs
			// only when the owner types the alias, with pure flags.
		default:
			return false
		}
	}
	return true
}

// flagAllowed reports whether flag is one of the listed flags of program
// word.
func flagAllowed(word, flag string) bool {
	spec, ok := specFor(word)
	return ok && (spec.anyFlags || slices.Contains(spec.flags, flag))
}

// commandWordByte are the bytes an unquoted command word may hold.
// Everything else (quotes, $, ;, |, &, <, >, (, ), `, \, *, ?, [, ], {, },
// #, !, ^, ', newline) is shell syntax or expansion Eyrie does not
// evaluate.
func commandWordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		strings.IndexByte("_./,:@+%=-", c) >= 0
}

// shellVarWord matches a whole word that is one shell variable, bare or in
// double quotes: $X, ${X}, "$X", "${X}". Git sets such variables for
// difftool, mergetool and similar commands.
func shellVarWord(w string) bool {
	if len(w) >= 2 && w[0] == '"' && w[len(w)-1] == '"' {
		w = w[1 : len(w)-1]
	}
	if strings.HasPrefix(w, "${") && strings.HasSuffix(w, "}") {
		w = w[2 : len(w)-1]
	} else if strings.HasPrefix(w, "$") {
		w = w[1:]
	} else {
		return false
	}
	if w == "" {
		return false
	}
	for i := 0; i < len(w); i++ {
		c := w[i]
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || i > 0 && c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// commandToken is one shell word of a command Eyrie can read literally.
type commandToken struct {
	text   string // the word after quote removal
	tilde  bool   // starts with an unquoted "~" the shell expands
	plain  bool   // every byte of text is a commandWordByte
	isVar  bool   // the whole word is one variable (see shellVarWord)
	quoted bool
}

// tokenizeCommand splits s into words as sh does, accepting only what
// has a literal meaning: unquoted commandWordBytes, "~" at the start of a
// word or after "=", "," or ":", single-quoted text, double-quoted text
// without $, `, \ or !, and whole-word variables. Anything else returns
// why it cannot be read.
func tokenizeCommand(s string) (toks []commandToken, why label) {
	i := 0
	for {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			return toks, ""
		}
		start := i
		for i < len(s) && s[i] != ' ' && s[i] != '\t' {
			if s[i] == '\'' || s[i] == '"' {
				j := strings.IndexByte(s[i+1:], s[i])
				if j < 0 {
					return nil, "has an unterminated quote"
				}
				i += j + 2
				continue
			}
			i++
		}
		raw := s[start:i]
		if shellVarWord(raw) {
			toks = append(toks, commandToken{text: raw, isVar: true})
			continue
		}
		var tk commandToken
		var text strings.Builder
		for k := 0; k < len(raw); k++ {
			c := raw[k]
			switch {
			case c < 0x20 || c == 0x7f:
				return nil, "has a control character"
			case c == '\'' || c == '"':
				end := k + 1 + strings.IndexByte(raw[k+1:], c)
				inner := raw[k+1 : end]
				if strings.ContainsAny(inner, "\x00\n\r") || c == '"' && strings.ContainsAny(inner, "$`\\!") {
					return nil, "has quoted text with expansion, escapes or a newline Eyrie does not evaluate"
				}
				for b := 0; b < len(inner); b++ {
					if inner[b] < 0x20 || inner[b] == 0x7f {
						return nil, "has a control character"
					}
				}
				text.WriteString(inner)
				tk.quoted = true
				k = end
			case commandWordByte(c):
				text.WriteByte(c)
			case c == '~' && (k == 0 || strings.IndexByte("=,:", raw[k-1]) >= 0):
				if k == 0 {
					tk.tilde = true
				}
				text.WriteByte(c)
			default:
				return nil, "has shell syntax Eyrie does not evaluate"
			}
		}
		tk.text = text.String()
		tk.plain = true
		for k := 0; k < len(tk.text); k++ {
			if !commandWordByte(tk.text[k]) && !(tk.text[k] == '~' && !tk.quoted) {
				tk.plain = false
			}
		}
		toks = append(toks, tk)
	}
}

// flagShape is the only argument shape the Round 12 rule accepts: one
// short option letter or digit, or a long option name, with no value.
var flagShape = regexp.MustCompile(`^(-[A-Za-z0-9]|--[A-Za-z0-9][A-Za-z0-9-]*)$`)

// exactCommands are whole commands accepted as they are although their
// arguments are not pure flags: what git-lfs install and gh auth
// setup-git write. The program may be a path (checked like any program)
// or a name on PATH.
var exactCommands = map[string][][]string{
	"git-lfs": {{"clean", "--", "%f"}, {"smudge", "--", "%f"}, {"smudge", "--skip", "--", "%f"}, {"filter-process"}, {"filter-process", "--skip"}},
	"gh":      {{"auth", "git-credential"}},
}

// flagsOnly returns why args (blank-separated) are not all pure flags.
func flagsOnly(args string) label {
	toks, why := tokenizeCommand(args)
	if why != "" {
		return why
	}
	for _, tk := range toks {
		if why := flagWhy(tk); why != "" {
			return why
		}
	}
	return ""
}

func flagWhy(tk commandToken) label {
	switch {
	case tk.isVar:
		return "passes a shell variable as an argument"
	case tk.quoted || tk.tilde:
		return "passes a quoted or \"~\" argument"
	case strings.Contains(tk.text, "="):
		return "passes an argument with \"=\""
	case strings.Contains(tk.text, "/"):
		return "passes a path as an argument"
	case !strings.HasPrefix(tk.text, "-"):
		return "passes an argument that is not a flag"
	case !flagShape.MatchString(tk.text):
		return "passes a flag with a value, or several short flags in one word"
	}
	return ""
}

// analyzeCommand reads a command string git runs (with "sh -c" when it
// holds shell syntax, directly otherwise: run-command.c prepare_shell_cmd)
// under the Round 12 rule: it is one program word, alone or followed by
// pure flags (flagShape). Any other argument (a value, a path, "=", a
// variable, quoted text) and any shell syntax returns why, and the caller
// refuses exec. So does a shell, interpreter, program wrapper or project
// tool as the program, even alone: each runs code named by its input, its
// arguments or the directory it runs in (core.pager=sh runs git's output).
// Eyrie no longer models any program's argument grammar.
//
// The program word is an absolute or "~" path (progs) or a plain name
// host git finds on PATH (names); a relative path refuses. The caller
// refuses a program that resolves into the workspace.
//
// The rule assumes a flag takes no value: in a configuration that works,
// a value-taking flag followed by another flag (or by nothing) would be a
// misconfiguration. exactCommands lists the only exceptions.
// literalProgram reads a value git runs as one program without a shell:
// the whole value is the path, spaces and quotes included, and "~" is not
// expanded.
func literalProgram(v string) (r configRefs, why label) {
	if unusualPathText(v) {
		return r, "has a control character or whitespace at either end"
	}
	if why := r.checkProgram(v, false); why != "" {
		return configRefs{}, why
	}
	return r, ""
}

func analyzeCommand(s string) (r configRefs, why label) {
	toks, why := tokenizeCommand(s)
	if why != "" {
		return r, why
	}
	if len(toks) == 0 {
		return r, ""
	}
	prog := toks[0]
	w := prog.text
	switch {
	case prog.isVar:
		return r, "runs a program named by a shell variable"
	case w == "":
		return r, "runs an empty program name"
	case strings.Contains(w, "="):
		return r, "sets a variable before the program, or has \"=\" in it"
	case strings.Contains(w, "://"):
		return r, "runs a URL"
	case !prog.plain:
		return r, "runs a program whose name has spaces or shell characters"
	}
	if why := r.checkProgram(w, prog.tilde); why != "" {
		return configRefs{}, why
	}
	args := toks[1:]
	r.flagOwner = w
	if exact, ok := exactCommands[path.Base(w)]; ok {
		for _, want := range exact {
			if tokensAre(args, want) {
				r.exact = true
				return r, ""
			}
		}
	}
	for _, tk := range args {
		if why := flagWhy(tk); why != "" {
			return configRefs{}, why
		}
		r.flags = append(r.flags, tk.text)
	}
	return r, ""
}

func tokensAre(toks []commandToken, want []string) bool {
	if len(toks) != len(want) {
		return false
	}
	for i, tk := range toks {
		if tk.isVar || tk.quoted || tk.tilde || tk.text != want[i] {
			return false
		}
	}
	return true
}
