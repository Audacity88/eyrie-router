package cli

import (
	"fmt"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/spf13/cobra"
)

var rootCmd = &cobra.Command{
	Use:           "eyrie",
	Version:       config.VersionString(),
	Short:         "Unified management for the Claw agent ecosystem",
	Long:          "Eyrie discovers, monitors, and controls all your Claw agents from one place.",
	SilenceErrors: true, // cmd/eyrie prints the returned error once.
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print Eyrie version",
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Fprintf(cmd.OutOrStdout(), "eyrie %s\n", config.VersionString())
	},
}

func Execute() error {
	if err := adapter.ClearInheritedWorkerRunMarker(); err != nil {
		return fmt.Errorf("clearing inherited worker marker: %w", err)
	}
	rootCmd.Version = config.VersionString()
	return rootCmd.Execute()
}

func init() {
	rootCmd.SetVersionTemplate("eyrie {{.Version}}\n")
	rootCmd.AddCommand(versionCmd, newStateCommand(), newWorkCommand())
}
