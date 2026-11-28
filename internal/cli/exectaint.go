package cli

import (
	"fmt"
	"strconv"
	"time"

	"github.com/Audacity88/eyrie-router/internal/gitsafe"
	"github.com/spf13/cobra"
)

var execTaintCmd = &cobra.Command{
	Use:   "exec-taint",
	Short: "List or clear workspaces where sandboxed exec is refused",
	Long: "When a sandboxed command leaves git metadata Eyrie cannot neutralize, Eyrie marks the workspace " +
		"unsafe and refuses exec and branch sharing there. Review the workspace, then clear the mark.",
}

var execTaintListCmd = &cobra.Command{
	Use:   "list",
	Short: "List workspaces marked unsafe",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		taints, err := gitsafe.Taints()
		if err != nil {
			return err
		}
		if len(taints) == 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "No workspaces are marked unsafe.")
			return nil
		}
		for _, t := range taints {
			if t.Unreadable {
				// The workspace is unknown: only the record's digest of its
				// path. "eyrie exec-taint clear <workspace>" removes it when
				// the digest matches; otherwise review and delete the file.
				what := "with a name Eyrie never writes (refuses nothing)"
				if t.Digest != "" {
					what = "for the workspace whose path digest is " + t.Digest
				}
				fmt.Fprintf(cmd.OutOrStdout(), "unreadable record %s  %s\n  %s\n", strconv.Quote(t.File), what, t.Reason)
				continue
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s  since %s\n  %s\n", strconv.Quote(t.Workspace), t.Time.Local().Format(time.RFC1123), t.Reason)
		}
		return nil
	},
}

var execTaintClearCmd = &cobra.Command{
	Use:   "clear <workspace>",
	Short: "Clear the unsafe mark on a workspace after reviewing it",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		found, err := gitsafe.ClearTaint(args[0])
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%s is not marked unsafe (see: eyrie exec-taint list)", strconv.Quote(args[0]))
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Cleared the unsafe mark on %s.\n", strconv.Quote(args[0]))
		return nil
	},
}

func init() {
	execTaintCmd.AddCommand(execTaintListCmd, execTaintClearCmd)
	rootCmd.AddCommand(execTaintCmd)
}
