package adapter

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// One ssh wrapper parser (briefing hosts, Codex Status, picker inventory).
// Cases moved here from the briefing's former copy.
func TestSSHWrapperHostCases(t *testing.T) {
	dir := t.TempDir()
	cases := []struct{ name, body, want string }{
		{"codex-mini wrapper", "#!/bin/sh\n# comment mentioning ssh host\nexec /usr/bin/ssh -T -o RequestTTY=no -o BatchMode=yes -o ConnectTimeout=10 \\\n  -o ServerAliveInterval=15 -o ServerAliveCountMax=12 \\\n  mini '/bin/zsh -l -c \"exec /opt/homebrew/bin/codex app-server\"'\n", "mini"},
		{"user@host and -p", "#!/bin/bash\nssh -p 2222 dan@build-box.example codex app-server\n", "dan@build-box.example"},
		{"-oOption form", "#!/bin/sh\nexec ssh -oBatchMode=yes gpu1 codex\n", "gpu1"},
		{"stderr redirection", "#!/bin/sh\nexec ssh mini codex app-server 2>/dev/null\n", "mini"},
		{"preceding cd retains host", "#!/bin/sh\ncd /other/configs\nexec ssh -F ./ssh_config mini codex app-server\n", "mini"},
		{"no ssh", "#!/bin/sh\nexec /opt/homebrew/bin/codex \"$@\"\n", ""},
		{"binary, not a script", "\x7fELF....", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_"))
			if err := os.WriteFile(p, []byte(tc.body), 0o755); err != nil {
				t.Fatal(err)
			}
			if got := SSHWrapperHost(p); got != tc.want {
				t.Fatalf("SSHWrapperHost = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSSHWrapperRouteKeepsShellWords(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name, body string
		opts       []string
		dest       string
		errHas     string
	}{
		{"quoted -F path with a space", "#!/bin/sh\nexec ssh -T -F '/tmp/ssh config' mini codex app-server\n",
			[]string{"-T", "-F", "/tmp/ssh config"}, "mini", ""},
		{"double quotes and escaped space", "#!/bin/sh\nexec ssh -o \"ProxyCommand=nc %h 22\" -i ~/my\\ key \"user@worker-host\" codex\n",
			[]string{"-o", "ProxyCommand=nc %h 22", "-i", "~/my key"}, "user@worker-host", ""},
		{"attached argument", "#!/bin/sh\nexec ssh -p2222 -oBatchMode=yes mini codex\n",
			[]string{"-p2222", "-oBatchMode=yes"}, "mini", ""},
		{"-- before destination", "#!/bin/sh\nexec ssh -T -- mini codex\n", []string{"-T"}, "mini", ""},
		{"codex-mini wrapper", "#!/bin/sh\nexec /usr/bin/ssh -T -o RequestTTY=no -o BatchMode=yes \\\n  mini '/bin/zsh -l -c \"exec codex app-server\"'\n",
			[]string{"-T", "-o", "RequestTTY=no", "-o", "BatchMode=yes"}, "mini", ""},
		{"expansion in destination", "#!/bin/sh\nexec ssh -T \"$HOST\" codex\n", nil, "$HOST", "shell expansion"},
		{"command substitution in option", "#!/bin/sh\nexec ssh -F $(cfg) mini codex\n", nil, "mini", "shell expansion"},
		{"single-quoted dollar is literal", "#!/bin/sh\nexec ssh -o 'LocalCommand=echo $x' mini codex\n",
			[]string{"-o", "LocalCommand=echo $x"}, "mini", ""},
		{"-n would drop stdin", "#!/bin/sh\nexec ssh -Tn mini codex\n", nil, "mini", "-n"},
		{"-N runs no command", "#!/bin/sh\nexec ssh -N mini\n", nil, "mini", "-N"},
		{"quoted ssh after exec", "#!/bin/sh\nexec \"/usr/bin/ssh\" -T mini codex app-server\n", []string{"-T"}, "mini", ""},
		{"quoted ssh after env assignment", "#!/bin/sh\nLC_ALL=C exec 'ssh' -p 2222 mini codex\n", nil, "mini", "execution prefix"},
		{"unquoted ssh after timeout", "#!/bin/sh\nexec timeout 30 ssh -T mini codex\n", nil, "mini", "execution prefix"},
		{"preceding absolute cd", "#!/bin/sh\ncd /other/configs\nexec ssh -F ./ssh_config mini codex\n", nil, "mini", "preceding shell commands"},
		{"preceding relative cd", "#!/bin/sh\ncd ../other/configs\nexec ssh -F./ssh_config mini codex\n", nil, "mini", "preceding shell commands"},
		{"preceding exported home", "#!/bin/sh\nexport HOME=/other/home\nexec ssh mini codex\n", nil, "mini", "preceding shell commands"},
		{"preceding assignment", "#!/bin/sh\nHOME=/other/home\nexec ssh mini codex\n", nil, "mini", "preceding shell commands"},
		{"inline home", "#!/bin/sh\nHOME=/other/home exec ssh mini codex\n", nil, "mini", "execution prefix"},
		{"env directory", "#!/bin/sh\nexec env -C /other/configs ssh -F ./ssh_config mini codex\n", nil, "mini", "execution prefix"},
		{"login shell", "#!/bin/bash -l\nexec ssh -F ./ssh_config mini codex\n", nil, "mini", "interpreter arguments"},
		{"unsupported interpreter", "#!/usr/bin/python3\nexec ssh mini codex\n", nil, "mini", "shell interpreter"},
		{"quoted ssh as an argument", "#!/bin/sh\nexec runner \"ssh\" mini codex\n", nil, "", "outside command position"},
		{"unbalanced quote", "#!/bin/sh\nexec ssh -F '/tmp/x mini codex\n", nil, "", "unbalanced"},
		{"ssh after semicolon", "#!/bin/sh\nset -eu; exec ssh mini codex app-server\n", nil, "", "unsupported shell separator"},
		{"ssh after and", "#!/bin/sh\ntrue && exec ssh mini codex app-server\n", nil, "", "unsupported shell separator"},
		{"ssh after pipe", "#!/bin/sh\nprintf x | ssh mini codex app-server\n", nil, "", "unsupported shell separator"},
		{"separator after ssh", "#!/bin/sh\nexec ssh mini codex; echo done\n", nil, "mini", "unsupported shell separator"},
		{"stderr redirection", "#!/bin/sh\nexec ssh mini codex app-server 2>/dev/null\n", nil, "mini", "unsupported shell separator"},
		{"quoted separator is data", "#!/bin/sh\nexec ssh -o 'ProxyCommand=nc %h %p; exit' mini 'codex; app-server'\n", []string{"-o", "ProxyCommand=nc %h %p; exit"}, "mini", ""},
		{"local control flow", "#!/bin/sh\nif [ -d . ] && true; then\n  :; :\nfi\nexec /local/codex \"$@\"\n", nil, "", ""},
		{"remote after local control flow", "#!/bin/sh\ntrue && :; :\nexec ssh mini codex\n", nil, "mini", "preceding shell commands"},
		{"ssh beyond inspection limit", "#!/bin/sh\n" + strings.Repeat("# filler\n", 2048) + "exec ssh mini codex\n", nil, "", "completely inspected"},
		{"missing destination", "#!/bin/sh\nexec ssh -T\n", nil, "", "no destination"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_"))
			if err := os.WriteFile(p, []byte(tc.body), 0o755); err != nil {
				t.Fatal(err)
			}
			r, err := SSHWrapperRoute(p)
			if tc.errHas != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errHas) {
					t.Fatalf("err = %v, want %q", err, tc.errHas)
				}
				if r.Dest != tc.dest {
					t.Fatalf("Dest = %q, want %q (host still reported)", r.Dest, tc.dest)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if r.Dest != tc.dest || strings.Join(r.Opts, "|") != strings.Join(tc.opts, "|") {
				t.Fatalf("route %q / %q, want %q / %q", r.Opts, r.Dest, tc.opts, tc.dest)
			}
		})
	}
}

func TestCodexStatusRemoteProviderWithRejectedTransferSyntax(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("model_provider = \"fixture-local\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		"exec ssh mini codex app-server 2>/dev/null",
		"exec ssh mini codex app-server | cat",
		"exec ssh mini codex app-server; echo done",
		"set -eu; exec ssh mini codex \"$@\"",
		"true && exec ssh mini codex \"$@\"",
	} {
		t.Run(body, func(t *testing.T) {
			wrapper := filepath.Join(t.TempDir(), "codex-remote")
			if err := os.WriteFile(wrapper, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			a := &CodexAdapter{cfg: codexConfig{BinaryPath: wrapper, CodexHome: home}}
			st, err := a.Status(context.Background())
			if err != nil || st.Provider != "" || st.ProviderStatus != "" {
				t.Fatalf("remote status = %+v, %v; want unknown provider", st, err)
			}
		})
	}
	local := &CodexAdapter{cfg: codexConfig{BinaryPath: "/bin/sh", CodexHome: home}}
	if st, err := local.Status(context.Background()); err != nil || st.Provider != "fixture-local" {
		t.Fatalf("local control = %+v, %v", st, err)
	}
}
