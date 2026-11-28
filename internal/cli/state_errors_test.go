package cli

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestStateErrorsPrintOnce(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, _, err := runStateCommand("agent", "add", "existing-bot"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"state", "agent", "add", "existing-bot"},
		{"state", "agent", "add", "Existing-Bot"},
		{"state", "agent", "revoke", "unknown-bot"},
		{"state", "agent", "add"},
		{"state", "agent", "list", "--unknown-flag"},
		{"state", "nosuch"},
		{"state", "project", "bogus"},
		{"state", "agent", "bogus"},
	} {
		t.Run(strings.Join(args[1:], " "), func(t *testing.T) {
			root := &cobra.Command{Use: "eyrie"}
			root.AddCommand(newStateCommand())
			var out, stderr bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&stderr)
			root.SetArgs(args)
			err := root.Execute()
			if err == nil {
				t.Fatal("invalid command succeeded")
			}
			if out.Len() != 0 || stderr.Len() != 0 {
				t.Fatalf("Cobra printed before caller: stdout %q, stderr %q", out.String(), stderr.String())
			}
			// Match cmd/eyrie's error handling and preserve its nonzero result.
			fmt.Fprintln(&stderr, err)
			if stderr.String() != err.Error()+"\n" {
				t.Fatalf("error printed more than once: %q", stderr.String())
			}
		})
	}
}

func TestRootUnknownCommandPrintsOnce(t *testing.T) {
	previousOut, previousErr := rootCmd.OutOrStdout(), rootCmd.ErrOrStderr()
	t.Cleanup(func() {
		rootCmd.SetOut(previousOut)
		rootCmd.SetErr(previousErr)
		rootCmd.SetArgs(nil)
	})
	var out, stderr bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&stderr)
	rootCmd.SetArgs([]string{"nosuchcmd"})
	err := rootCmd.Execute()
	if err == nil {
		t.Fatal("unknown root command succeeded")
	}
	if out.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("Cobra printed before caller: stdout %q, stderr %q", out.String(), stderr.String())
	}
	// Match cmd/eyrie's sole error printer and nonzero result.
	fmt.Fprintln(&stderr, err)
	if strings.Count(stderr.String(), "\n") != 1 || stderr.String() != err.Error()+"\n" {
		t.Fatalf("expected one error line: %q", stderr.String())
	}
}

func TestStateGroupHelpUnchanged(t *testing.T) {
	for _, path := range [][]string{{"state"}, {"state", "agent"}, {"state", "project"}} {
		for _, helpFlag := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/help=%t", strings.Join(path, "/"), helpFlag), func(t *testing.T) {
				render := func(legacy bool) string {
					root := &cobra.Command{Use: "eyrie"}
					root.AddCommand(newStateCommand())
					if legacy {
						cmd, _, err := root.Find(path)
						if err != nil {
							t.Fatal(err)
						}
						cmd.RunE = nil
						cmd.SetHelpFunc(nil)
					}
					var out bytes.Buffer
					root.SetOut(&out)
					root.SetErr(&out)
					args := append([]string(nil), path...)
					if helpFlag {
						args = append(args, "--help")
					}
					root.SetArgs(args)
					if err := root.Execute(); err != nil {
						t.Fatal(err)
					}
					return out.String()
				}
				if got, want := render(false), render(true); got != want {
					t.Fatalf("group help changed:\ngot %q\nwant %q", got, want)
				}
			})
		}
	}
}

func TestStateSilenceDoesNotAffectOtherCommands(t *testing.T) {
	root := &cobra.Command{Use: "eyrie"}
	root.AddCommand(newStateCommand(), &cobra.Command{Use: "other", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error { return fmt.Errorf("other error") }})
	var stderr bytes.Buffer
	root.SetOut(&stderr)
	root.SetErr(&stderr)
	root.SetArgs([]string{"other"})
	if err := root.Execute(); err == nil || !strings.Contains(stderr.String(), "Error: other error") || !strings.Contains(stderr.String(), "Usage:") {
		t.Fatalf("other-command output changed: %q, %v", stderr.String(), err)
	}
}
