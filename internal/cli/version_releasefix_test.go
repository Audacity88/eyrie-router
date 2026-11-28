package cli

import (
	"bytes"
	"os"
	"os/exec"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/config"
)

func TestFRUNReleaseFixVersionCommands(t *testing.T) {
	if os.Getenv("EYRIE_RELEASEFIX_VERSION_HELPER") == "1" {
		config.Version = "0.2.1"
		config.Commit = os.Getenv("EYRIE_RELEASEFIX_TEST_COMMIT")
		rootCmd.SetArgs([]string{os.Args[len(os.Args)-1]})
		if err := Execute(); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	}
	for _, tc := range []struct{ commit, want string }{
		{"56cd766", "eyrie 0.2.1 (56cd766)\n"},
		{"", "eyrie 0.2.1 (unknown)\n"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			for _, arg := range []string{"version", "--version"} {
				cmd := exec.Command(os.Args[0], "-test.run=^TestFRUNReleaseFixVersionCommands$", "--", arg)
				cmd.Env = append(os.Environ(), "EYRIE_RELEASEFIX_VERSION_HELPER=1", "EYRIE_RELEASEFIX_TEST_COMMIT="+tc.commit, "HOME="+t.TempDir())
				var out, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &out, &stderr
				if err := cmd.Run(); err != nil {
					t.Fatalf("%s: %v; stderr=%q", arg, err, stderr.String())
				}
				if out.String() != tc.want || stderr.Len() != 0 {
					t.Fatalf("%s: stdout=%q stderr=%q; want %q", arg, out.String(), stderr.String(), tc.want)
				}
			}
		})
	}
}
