package cli

import (
	"context"
	"fmt"
	"time"

	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/spf13/cobra"
)

var instanceCmd = &cobra.Command{
	Use:   "instance",
	Short: "Maintain Eyrie-provisioned agent instances",
}

var instanceRepairFlags struct {
	rewriteKey bool
}

var instanceRepairCmd = &cobra.Command{
	Use:   "repair <id-or-name>",
	Short: "Bring a ZeroClaw instance's config up to what Eyrie provisions now",
	Long: `Repairs an Eyrie-provisioned ZeroClaw instance. Idempotent; backs up
config.toml and instance.json (.bak.<timestamp>) before changing anything.

  - drops a "schema_version = 3" stamp from a pre-V3 body (ZeroClaw's
    save_dirty stamps it on any save), then runs "zeroclaw config migrate"
  - moves the http_request host list to allowed_private_hosts (the
    "[http_request] malformed" warning)
  - gives bare OpenRouter model ids their vendor prefix
  - writes [acp] default_agent
  - sets the provider key from Eyrie's vault, encrypted by zeroclaw
    (kept if already set unless --rewrite-key)
  - points instance.json workspace_path at agents/<agent>/workspace

Uses the zeroclaw named by EYRIE_ZEROCLAW_BINARY (else PATH). Stop the
instance first; repair always refuses while its daemon is running.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		store, err := instance.NewStore()
		if err != nil {
			return err
		}
		inst, err := store.FindInstance(args[0])
		if err != nil {
			return err
		}
		vault, err := config.NewKeyVault()
		if err != nil {
			return fmt.Errorf("opening key vault: %w", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		rep, err := instance.RepairZeroClaw(ctx, store, inst, instance.RepairOptions{
			RewriteKey: instanceRepairFlags.rewriteKey, Keys: vault,
		})
		if rep != nil {
			cmd.Printf("Instance %s (%s)\n", rep.Instance, inst.ID)
			cmd.Printf("  zeroclaw: %s (%s)\n", rep.Binary, orUnknown(rep.Version))
			for _, b := range rep.Backups {
				cmd.Printf("  backup:   %s\n", b)
			}
			if len(rep.Changes) == 0 && err == nil {
				cmd.Println("  no changes: already repaired")
			}
			for _, c := range rep.Changes {
				cmd.Printf("  changed:  %s\n", c)
			}
			for _, n := range rep.Notes {
				cmd.Printf("  note:     %s\n", n)
			}
		}
		return err
	},
}

func orUnknown(s string) string {
	if s == "" {
		return "version unknown"
	}
	return s
}

func init() {
	rootCmd.AddCommand(instanceCmd)
	instanceCmd.AddCommand(instanceRepairCmd)
	instanceRepairCmd.Flags().BoolVar(&instanceRepairFlags.rewriteKey, "rewrite-key", false, "Replace a provider key that is already set")
}
