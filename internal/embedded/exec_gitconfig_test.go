//go:build darwin || linux

package embedded

import (
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitConfigList is what git config --file --list -z reads from cfg, one
// "name=value" or bare "name" per entry; ok is false when git rejects it.
func gitConfigList(t *testing.T, dir, cfg string) ([]string, bool) {
	t.Helper()
	file := filepath.Join(dir, "cfg")
	if err := os.WriteFile(file, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "config", "--file", file, "--list", "-z")
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.Output()
	if err != nil {
		return nil, false
	}
	var list []string
	for _, rec := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if rec == "" {
			continue
		}
		name, value, hasValue := strings.Cut(rec, "\n")
		if hasValue {
			list = append(list, name+"="+value)
		} else {
			list = append(list, name)
		}
	}
	return list, true
}

func parsedList(entries []gitConfigEntry) []string {
	var list []string
	for _, e := range entries {
		name := e.section
		if !e.inSection {
			name = e.key
		} else if e.subsection != "" {
			name += "." + e.subsection
		}
		if e.inSection {
			name += "." + e.key
		}
		if e.hasValue {
			list = append(list, name+"="+e.value)
		} else {
			list = append(list, name)
		}
	}
	return list
}

// The config parser decides which paths to protect, so it must read exactly
// what git reads, and refuse (fail closed) whatever it cannot: compare it with
// git config --list on tricky syntax.
func TestGitConfigParserMatchesGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	for i, cfg := range []string{
		"[core]\n\thooksPath = .githooks\n[include]\n\tpath = ../x.cfg\n",
		"[Core]\nHooksPath=  \"spaced path\"  # comment\n",
		"[include] path = a.cfg ; trailing\n[includeIf \"gitdir:~/w/\"]\n\tpath = \"b.cfg\"\n",
		"[includeIf \"gitdir/i:/A]B/\"]\n path = c\\\n.cfg\n",
		"[section.Sub]\n\tkey = v\n[section \"Quoted\\\"Sub\"]\nkey=a\\tb\\\\c\n",
		"# only comment\n; another\n[core]\n\tbare\n\tfsmonitor = \"x; y #\" # z\n",
		"[core]\n\thooksPath = a\"b c\"d e  \n[core]hooksPath = second\n",
		"[a]\n\tk = \"one\" two \"three\"\n\tk2 = x\\\n  y\n",
		// Astra 693fb64 #4: git accepts a leading UTF-8 BOM.
		"\xef\xbb\xbf[core]\n\thooksPath = h\n",
		"\xef\xbb\xbf[core]\r\n\thooksPath = crlf\r\n",
		"[a]\n\tk = \"\" x\n\tk2 = \\\n",
		"[a]\r\n\tk = v \\\r\n w\r\n",
	} {
		want, ok := gitConfigList(t, dir, cfg)
		if !ok {
			t.Errorf("case %d: git rejects it", i)
			continue
		}
		entries, err := parseGitConfig([]byte(cfg))
		if err != nil {
			t.Errorf("case %d: parser rejects what git reads: %v", i, err)
			continue
		}
		if got := parsedList(entries); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("case %d:\n got %q\nwant %q", i, got, want)
		}
	}
	// Syntax git rejects must be an error, not skipped.
	for i, cfg := range []string{
		"\xef\xbb\xbf\xef\xbb\xbf[core]\n\thooksPath = h\n", // only one BOM is stripped
		"[ core ]\n\thooksPath = h\n",
		"[core\n\thooksPath = h\n",
		"[core]\n\thooksPath = \"h\n",
		"[core]\n\thooksPath = \\q\n",
		"[core]\n\t1key = h\n",
		"[core]\n\tkey h\n",
		"[core \"x]\n",
		"[core \"x\"y]\n",
		"\x00[core]\n",
		"[core]\n\thooksPath = h\n\v[a]\n",
	} {
		if _, ok := gitConfigList(t, dir, cfg); ok {
			t.Errorf("reject case %d: git accepts it, fix the case", i)
		}
		if _, err := parseGitConfig([]byte(cfg)); err == nil {
			t.Errorf("reject case %d: parser accepted syntax git rejects: %q", i, cfg)
		}
	}
	// Random configs from git's special characters: whatever the parser
	// accepts, git must read identically. It may refuse something git reads
	// (that only fails closed), but that is reported so it stays rare.
	rng := rand.New(rand.NewSource(7))
	pieces := []string{"[", "]", "[core]", "[a \"b\"]", "[a.B]", " ", "\t", "\n", "\r\n", "\r", "=", "\"", "\\", "\\\n", "#", ";",
		"hooksPath", "k", "-", "1", ".", "x", "\xef\xbb\xbf", "\\n", "\\t", "\\\"", "\v"}
	accepted, conservative := 0, 0
	values := []string{"v", "\"q v\"", "a\"b\"c", " sp ", "x\\\ny", "\\t", "\\\"", "# c", "; c", "\"#\"", "\\q", "\"open", "\\"}
	for n := 0; n < 1500; n++ {
		var b strings.Builder
		if rng.Intn(4) == 0 {
			b.WriteString("\xef\xbb\xbf")
		}
		if n%3 == 0 { // free-form noise
			b.WriteString("[core]\n")
			for k := rng.Intn(24); k >= 0; k-- {
				b.WriteString(pieces[rng.Intn(len(pieces))])
			}
		} else { // line structure with noisy parts
			for k := rng.Intn(6); k >= 0; k-- {
				switch rng.Intn(4) {
				case 0:
					b.WriteString([]string{"[core]", "[Core]", "[a \"S b\"]", "[a.Sub]", "[include]", "[x \"q\\\"r\"]"}[rng.Intn(6)])
				case 1:
					b.WriteString(pieces[rng.Intn(len(pieces))])
				default:
					b.WriteString([]string{"\t", " ", ""}[rng.Intn(3)])
					b.WriteString([]string{"hooksPath", "path", "k-1", "bare"}[rng.Intn(4)])
					if rng.Intn(5) > 0 {
						b.WriteString([]string{" = ", "=", " =", "\t=\t"}[rng.Intn(4)])
						for v := rng.Intn(3); v >= 0; v-- {
							b.WriteString(values[rng.Intn(len(values))])
						}
					}
				}
				b.WriteString([]string{"\n", "\r\n", "\n\n", " # c\n"}[rng.Intn(4)])
			}
		}
		cfg := b.String()
		want, ok := gitConfigList(t, dir, cfg)
		entries, err := parseGitConfig([]byte(cfg))
		switch {
		case err == nil && !ok:
			t.Errorf("parser accepted what git rejects: %q", cfg)
		case err == nil:
			accepted++
			if got := parsedList(entries); strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("%q:\n got %q\nwant %q", cfg, got, want)
			}
		case ok:
			conservative++
			t.Logf("parser refuses what git reads (fails closed): %q (%v)", cfg, err)
		}
	}
	t.Logf("random: %d accepted and matched, %d refused though git reads them", accepted, conservative)
}
