package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Audacity88/eyrie-router/internal/projectstate"
	"github.com/spf13/cobra"
)

func withStateStore(cmd *cobra.Command, fn func(*projectstate.Store) error) error {
	path, err := projectstate.DefaultPath()
	if err != nil {
		return err
	}
	store, err := projectstate.Open(path, projectstate.Options{})
	if err != nil {
		return err
	}
	defer store.Close()
	return fn(store)
}

// Cobra skips argument validation for groups without a Run function. Make
// these groups runnable so unknown children fail instead of displaying help.
func newStateGroup(use, short string) *cobra.Command {
	group := &cobra.Command{Use: use, Short: short, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
	// Render the existing group help without adding a runnable usage line.
	help := group.HelpFunc()
	group.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		view := *cmd
		view.RunE = nil
		help(&view, args)
	})
	return group
}

func newStateCommand() *cobra.Command {
	cmd := newStateGroup("state", "Manage local shared project state")
	agent := newStateGroup("agent", "Manage shared-state agent identities")
	agent.AddCommand(
		&cobra.Command{
			Use: "add NAME", Short: "Register an agent and print its key once", Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return withStateStore(cmd, func(store *projectstate.Store) error {
					key, err := store.RegisterAgent(cmd.Context(), args[0])
					if errors.Is(err, projectstate.ErrAgentExists) {
						return stateAgentError{"state: agent already exists", err}
					}
					if err != nil {
						return err
					}
					if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "Warning: this agent key is shown once; store it privately."); err != nil {
						return errors.New("state agent key warning could not be written")
					}
					if _, err := fmt.Fprintln(cmd.OutOrStdout(), key); err != nil {
						return errors.New("state agent key could not be written")
					}
					return nil
				})
			},
		},
		&cobra.Command{
			Use: "revoke NAME", Short: "Permanently revoke an agent key", Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return withStateStore(cmd, func(store *projectstate.Store) error {
					err := store.RevokeAgent(cmd.Context(), args[0])
					if errors.Is(err, projectstate.ErrNotFound) {
						return stateAgentError{"state: agent not found", err}
					}
					return err
				})
			},
		},
		&cobra.Command{
			Use: "list", Short: "List agent IDs and creation and revocation times", Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				return withStateStore(cmd, func(store *projectstate.Store) error {
					agents, err := store.ListAgents(cmd.Context())
					if err != nil {
						return err
					}
					type listedAgent struct {
						ID        string     `json:"id"`
						CreatedAt time.Time  `json:"created_at"`
						RevokedAt *time.Time `json:"revoked_at,omitempty"`
					}
					listed := make([]listedAgent, 0, len(agents))
					for _, agent := range agents {
						entry := listedAgent{ID: agent.ID, CreatedAt: agent.CreatedAt}
						if !agent.RevokedAt.IsZero() {
							entry.RevokedAt = &agent.RevokedAt
						}
						listed = append(listed, entry)
					}
					return json.NewEncoder(cmd.OutOrStdout()).Encode(listed)
				})
			},
		},
	)
	project := newStateGroup("project", "Manage shared-state projects")
	project.AddCommand(&cobra.Command{
		Use: "create ID TITLE", Short: "Create a project with no owners", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withStateStore(cmd, func(store *projectstate.Store) error {
				p, err := store.CreateProject(cmd.Context(), args[0], args[1], "operator")
				if err != nil {
					return err
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), p.ID)
				return err
			})
		},
	})
	cmd.AddCommand(agent, project, newStateSubscribeCommand(), newStateNotifyCommand())
	// The executable prints the returned error and selects the exit status.
	// Cobra checks the selected command and root, rather than inheriting these
	// flags, so apply them to each command in this state-only subtree.
	var silence func(*cobra.Command)
	silence = func(c *cobra.Command) {
		c.SilenceErrors, c.SilenceUsage = true, true
		for _, child := range c.Commands() {
			silence(child)
		}
	}
	silence(cmd)
	return cmd
}

// Keep the store error available to callers without showing project-specific
// wording for an agent operation.
type stateAgentError struct {
	message string
	cause   error
}

func (e stateAgentError) Error() string { return e.message }
func (e stateAgentError) Unwrap() error { return e.cause }
