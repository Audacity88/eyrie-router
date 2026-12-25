package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFRUNPrivacyReviewGateRunnerPrecedence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("EYRIE_REVIEW_GATE_RUNNER", "")
	const missingMessage = "cannot find OpenRouter gate runner; pass --runner or set EYRIE_REVIEW_GATE_RUNNER"
	if path, err := resolveReviewGateRunner(""); err == nil || err.Error() != missingMessage || path != "" {
		t.Fatalf("missing runner = %q, %v", path, err)
	}
	homeRunner := filepath.Join(home, "Development", ".agents", "skills", "zeroclaw-pr-review-session", "scripts", "run-openrouter-gate.py")
	envRunner := filepath.Join(home, "env-runner.py")
	explicit := filepath.Join(home, "explicit-runner.py")
	for _, path := range []string{homeRunner, envRunner, explicit} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("# inert test runner\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(arg, want string) {
		t.Helper()
		got, err := resolveReviewGateRunner(arg)
		if err != nil || got != want {
			t.Fatalf("runner = %q, %v; want %q", got, err, want)
		}
	}
	check("", homeRunner)
	t.Setenv("EYRIE_REVIEW_GATE_RUNNER", envRunner)
	check("", envRunner)
	check(explicit, explicit)
	if _, err := resolveReviewGateRunner(filepath.Join(home, "missing.py")); err == nil {
		t.Fatal("missing explicit runner fell back")
	}
	t.Setenv("EYRIE_REVIEW_GATE_RUNNER", filepath.Join(home, "missing.py"))
	check("", homeRunner)
}
