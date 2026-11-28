package cli

import (
	"os"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

func TestExecuteClearsWorkerMarkerBeforeDispatch(t *testing.T) {
	const marker = "EYRIE_CODEX_WORKER_RUN_ID"
	for _, inherited := range []string{"v1/987654/gone/" + uuid.NewString(), "invalid-marker", ""} {
		t.Run(inherited, func(t *testing.T) {
			t.Setenv(marker, inherited)
			t.Setenv("EYRIE_TEST_STARTUP_KEEP", "preserved")
			previous := rootCmd
			t.Cleanup(func() { rootCmd = previous })
			dispatched := false
			rootCmd = &cobra.Command{Use: "fixture", Run: func(*cobra.Command, []string) {
				dispatched = true
				if _, present := os.LookupEnv(marker); present {
					t.Error("worker marker still present at command dispatch")
				}
				for _, env := range [][]string{os.Environ(), config.EnrichedEnv()} {
					for _, value := range env {
						if strings.HasPrefix(value, marker+"=") {
							t.Error("ordinary child would inherit worker marker")
						}
					}
				}
				if os.Getenv("EYRIE_TEST_STARTUP_KEEP") != "preserved" {
					t.Error("unrelated environment changed")
				}
			}}
			rootCmd.SetArgs([]string{})
			if err := Execute(); err != nil {
				t.Fatal(err)
			}
			if !dispatched {
				t.Fatal("startup never dispatched command")
			}
		})
	}
}
