package cli

import (
	"encoding/json"

	"github.com/Audacity88/eyrie-router/internal/projectstate"
	"github.com/spf13/cobra"
)

// Subscription administration is local operator work. It neither authenticates
// an agent nor changes the agent's read or write rights.
func newStateSubscribeCommand() *cobra.Command {
	group := newStateGroup("subscribe", "Manage local shared-state subscriptions")
	var add projectstate.Subscription
	addCmd := &cobra.Command{
		Use: "add", Short: "Add or replace a project subscription", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withStateStore(cmd, func(store *projectstate.Store) error {
				return store.Subscribe(cmd.Context(), add)
			})
		},
	}
	addCmd.Flags().StringVar(&add.ProjectID, "project", "", "Project ID")
	addCmd.Flags().StringVar(&add.AgentID, "agent", "", "Registered agent ID")
	addCmd.Flags().StringSliceVar(&add.Sections, "sections", []string{"all"}, "Comma-separated state, owners, open_items, decisions, or all")
	addCmd.Flags().StringVar(&add.WakeRef, "wake-ref", "", "Opaque name in the private wake-urls file")
	_ = addCmd.MarkFlagRequired("project")
	_ = addCmd.MarkFlagRequired("agent")
	_ = addCmd.MarkFlagRequired("wake-ref")

	var removeProject, removeAgent string
	removeCmd := &cobra.Command{
		Use: "remove", Short: "Remove a project subscription", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withStateStore(cmd, func(store *projectstate.Store) error {
				return store.Unsubscribe(cmd.Context(), removeProject, removeAgent)
			})
		},
	}
	removeCmd.Flags().StringVar(&removeProject, "project", "", "Project ID")
	removeCmd.Flags().StringVar(&removeAgent, "agent", "", "Registered agent ID")
	_ = removeCmd.MarkFlagRequired("project")
	_ = removeCmd.MarkFlagRequired("agent")

	var listProject, listAgent string
	listCmd := &cobra.Command{
		Use: "list", Short: "List subscription metadata without wake credentials", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if listAgent != "" {
				if err := projectstate.ValidateID(listAgent); err != nil {
					return err
				}
			}
			return withStateStore(cmd, func(store *projectstate.Store) error {
				listed, err := store.ListSubscriptions(cmd.Context(), listProject)
				if err != nil {
					return err
				}
				out := make([]projectstate.Subscription, 0, len(listed))
				for _, sub := range listed {
					if listAgent == "" || sub.AgentID == listAgent {
						out = append(out, sub)
					}
				}
				return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
			})
		},
	}
	listCmd.Flags().StringVar(&listProject, "project", "", "Filter by project ID")
	listCmd.Flags().StringVar(&listAgent, "agent", "", "Filter by agent ID")
	group.AddCommand(addCmd, removeCmd, listCmd)
	return group
}

func newStateNotifyCommand() *cobra.Command {
	group := newStateGroup("notify", "Inspect shared-state notification delivery")
	var project string
	status := &cobra.Command{
		Use: "status", Short: "Show per-project delivery counts and failed deliveries", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withStateStore(cmd, func(store *projectstate.Store) error {
				status, err := store.NotifyStatus(cmd.Context(), project)
				if err != nil {
					return err
				}
				return json.NewEncoder(cmd.OutOrStdout()).Encode(status)
			})
		},
	}
	status.Flags().StringVar(&project, "project", "", "Filter by project ID")
	group.AddCommand(status)
	return group
}
