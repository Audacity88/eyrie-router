package embedded

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Round 13 (Astra e9109a9 #3, by class): every error the exec sandbox and
// gitsafe build goes through the sanitized constructor (gitsafe.Errorf,
// Causef, Wrapf), whose arguments are typed: a fixed label, a count, a
// mode, or a path made relative to the workspace. Nothing else can put
// text in an error. This test is the structural half of that rule: it
// parses the sources and fails on any other way to build or read an
// error's text. The other half is gitsafe.Sanitize at the tool boundary
// (runExec), which reduces anything that still slips through to its
// errno class.

// errLintFiles are the files under the rule, by directory.
var errLintDirs = []string{".", "../gitsafe"}

// errLintExempt are the files outside the rule, each with its reason.
var errLintExempt = map[string]string{
	// The constructor itself: it alone reads an error's text (Class keeps
	// only the errno or sentinel text).
	"../gitsafe/safeerr.go": "the sanitized constructor",
	// Not the exec sandbox: the agent loop, model providers, sessions and
	// the other tools never see sandbox paths or git config. The exec tool's
	// errors reach them already sanitized (runExec).
	"loop.go":               "agent loop, not the exec sandbox",
	"provider.go":           "model provider, not the exec sandbox",
	"provider_anthropic.go": "model provider, not the exec sandbox",
	"sessions.go":           "session store, not the exec sandbox",
	"tools.go":              "other built-in tools, not the exec sandbox",
}

type errLintFile struct {
	path string
	fset *token.FileSet
	f    *ast.File
	src  []string
}

func errLintSources(t *testing.T, exempt bool) []errLintFile {
	t.Helper()
	var out []errLintFile
	for _, dir := range errLintDirs {
		names, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		sort.Strings(names)
		for _, name := range names {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			key := name
			if dir == "." {
				key = filepath.Base(name)
			}
			if _, ok := errLintExempt[key]; ok != exempt {
				continue
			}
			data, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, name, data, parser.ParseComments)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, errLintFile{key, fset, f, strings.Split(string(data), "\n")})
		}
	}
	return out
}

func TestErrLintExemptionsExist(t *testing.T) {
	for name := range errLintExempt {
		path := name
		if !strings.Contains(name, "/") {
			path = filepath.Join(".", name)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("exempt file %s: %v", name, err)
		}
	}
}

func TestErrorsUseSanitizedConstructor(t *testing.T) {
	files := errLintSources(t, false)
	if len(files) < 10 {
		t.Fatalf("only %d files checked", len(files))
	}
	for _, lf := range files {
		line := func(n ast.Node) (int, string) {
			l := lf.fset.Position(n.Pos()).Line
			return l, lf.src[l-1]
		}
		fail := func(n ast.Node, why string) {
			l, text := line(n)
			t.Errorf("%s:%d: %s: %s", lf.path, l, why, strings.TrimSpace(text))
		}
		ast.Inspect(lf.f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BasicLit:
				if n.Kind == token.STRING && strings.Contains(n.Value, "%w") {
					fail(n, "%w wraps an error's text")
				}
			case *ast.CallExpr:
				sel, ok := n.Fun.(*ast.SelectorExpr)
				if ok {
					if pkg, ok := sel.X.(*ast.Ident); ok {
						switch pkg.Name + "." + sel.Sel.Name {
						case "fmt.Errorf", "errors.New", "errors.Join":
							fail(n, pkg.Name+"."+sel.Sel.Name+" builds an unsanitized error; use errorf/causef/wrapf")
						case "slog.Error", "slog.Warn", "slog.Info", "slog.Debug", "fmt.Sprintf", "fmt.Sprint", "fmt.Fprintf", "fmt.Printf":
							for _, a := range n.Args {
								if id, ok := a.(*ast.Ident); ok && (id.Name == "err" || strings.HasSuffix(id.Name, "err") || strings.HasSuffix(id.Name, "Err")) {
									fail(n, "an error value is formatted or logged raw; use gitsafe.SafeText")
								}
							}
						}
					}
					if sel.Sel.Name == "Error" && len(n.Args) == 0 {
						// Only an Error method may read its own receiver's
						// text (it is the text).
						fail(n, ".Error() reads an error's text; use gitsafe.SafeText or gitsafe.Reason")
					}
				}
				// A conversion to a label from anything but a constant
				// string needs a reason the text is safe.
				if isLabelConv(n.Fun) && len(n.Args) == 1 {
					if lit, ok := n.Args[0].(*ast.BasicLit); !ok || lit.Kind != token.STRING {
						if _, text := line(n); !strings.Contains(text, "// safe-label:") {
							fail(n, "label conversion of a non-constant needs a // safe-label: comment")
						}
					}
				}
			}
			return true
		})
	}
}

func isLabelConv(fun ast.Expr) bool {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name == "label" || f.Name == "Label"
	case *ast.SelectorExpr:
		return f.Sel.Name == "Label"
	}
	return false
}

// Fix 2's structural guarantee: a program-valued setting reaches the
// program lists only through checkProgram (which applies the
// programKind ban, the tilde rule and the absolute/plain-name rule) and
// configRefs.add (which merges lists checkProgram built). The key tables
// Round 12 had (commandKeys, literalProgramKeys) are gone, so no key can be
// routed around programKeys.
func TestProgramListsOnlyBuiltByCheckProgram(t *testing.T) {
	allowed := map[string]bool{"checkProgram": true, "add": true}
	found := 0
	for _, lf := range errLintSources(t, false) {
		for _, d := range lf.f.Decls {
			if gd, ok := d.(*ast.GenDecl); ok {
				for _, s := range gd.Specs {
					if vs, ok := s.(*ast.ValueSpec); ok {
						for _, n := range vs.Names {
							if n.Name == "commandKeys" || n.Name == "literalProgramKeys" {
								t.Errorf("%s: the Round 12 table %s is back; program keys belong in programKeys", lf.path, n.Name)
							}
						}
					}
				}
			}
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				var targets []ast.Expr
				switch n := n.(type) {
				case *ast.AssignStmt:
					targets = n.Lhs
				case *ast.KeyValueExpr:
					targets = []ast.Expr{n.Key}
				case *ast.UnaryExpr:
					if n.Op == token.AND {
						targets = []ast.Expr{n.X}
					}
				}
				for _, e := range targets {
					name := ""
					switch e := e.(type) {
					case *ast.SelectorExpr:
						name = e.Sel.Name
					case *ast.Ident:
						name = e.Name
					}
					if name != "progPaths" && name != "progNames" {
						continue
					}
					found++
					if !allowed[fd.Name.Name] {
						t.Errorf("%s:%d: %s writes %s; only checkProgram (and configRefs.add) may",
							lf.path, lf.fset.Position(e.Pos()).Line, fd.Name.Name, name)
					}
				}
				return true
			})
		}
	}
	if found == 0 {
		t.Fatal("no writes to progPaths or progNames found; the test is not looking at the code")
	}
}

// TestResolverNameNeverSpellsOutsidePaths pins the fallback of
// pathResolver.name: an outside path with no recorded provenance, and
// one inside a recorded origin, are shown by label only.
func TestResolverNameNeverSpellsOutsidePaths(t *testing.T) {
	r := &pathResolver{root: "/ws", origins: map[string]label{"/EYRIE-R13-SECRET/repo": "the git directory named by .git"}}
	for _, p := range []string{"/EYRIE-R13-SECRET/other", "/EYRIE-R13-SECRET/repo", "/EYRIE-R13-SECRET/repo/config"} {
		got := string(r.name(p))
		if strings.Contains(got, "SECRET") || strings.Contains(got, "/") {
			t.Errorf("name(%q) = %q spells the path", p, got)
		}
	}
	if got := string(r.name("/ws/sub/x")); got != `workspace path "sub/x"` {
		t.Errorf("name(inside) = %q", got)
	}
}
