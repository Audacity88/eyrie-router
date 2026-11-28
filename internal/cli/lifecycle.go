package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/manager"
	"github.com/spf13/cobra"
)

var startCmd = &cobra.Command{
	Use:   "start <agent-name>",
	Short: "Start an agent",
	Args:  cobra.ExactArgs(1),
	RunE:  makeLifecycleRunner(manager.ActionStart),
}

var stopCmd = &cobra.Command{
	Use:   "stop <agent-name>",
	Short: "Stop an agent",
	Args:  cobra.ExactArgs(1),
	RunE:  makeLifecycleRunner(manager.ActionStop),
}

var restartCmd = &cobra.Command{
	Use:   "restart <agent-name>",
	Short: "Restart an agent",
	Args:  cobra.ExactArgs(1),
	RunE:  makeLifecycleRunner(manager.ActionRestart),
}

func init() {
	rootCmd.AddCommand(startCmd)
	rootCmd.AddCommand(stopCmd)
	rootCmd.AddCommand(restartCmd)
}

func makeLifecycleRunner(action manager.LifecycleAction) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		cfg, err := config.Load()
		if err != nil {
			return fmt.Errorf("loading config: %w", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		name := args[0]
		// Resolve managed in-process agents before discovery, which omits
		// missing binaries. Their owning dashboard must stop active turns;
		// a separate CLI process cannot change its run registry or locks.
		store, err := instance.NewStore()
		if err != nil {
			return fmt.Errorf("instance store unavailable")
		}
		instances, err := store.List()
		if err != nil {
			return fmt.Errorf("failed to list instances")
		}
		for _, inst := range instances {
			if inst.Name == name && (inst.Framework == adapter.FrameworkCodex || inst.Framework == adapter.FrameworkEmbedded) {
				cmd.Printf("%s %s (%s)...\n", gerund(string(action)), name, inst.Framework)
				if err := dashboardLifecycle(ctx, cfg, inst.ID, action); err != nil {
					return fmt.Errorf("%s failed: %w", action, err)
				}
				cmd.Printf("Agent %q %s successfully.\n", name, pastTense(string(action)))
				return nil
			}
		}

		result := discovery.Run(ctx, cfg)
		for _, ar := range result.Agents {
			if ar.Agent.Name == name {
				if ar.Agent.Framework == adapter.FrameworkCodex || ar.Agent.Framework == adapter.FrameworkEmbedded {
					return fmt.Errorf("%s lifecycle requires a managed instance and its running Eyrie dashboard", ar.Agent.Framework)
				}
				fmt.Printf("%s %s (%s)...\n", gerund(string(action)), name, ar.Agent.Framework)

				if err := manager.Execute(ctx, ar.Agent.Framework, action); err != nil {
					return fmt.Errorf("%s failed: %w", action, err)
				}

				fmt.Printf("Agent %q %s successfully.\n", name, pastTense(string(action)))
				return nil
			}
		}

		return fmt.Errorf("agent %q not found. Run 'eyrie discover' to see available agents", name)
	}
}

func dashboardLifecycle(ctx context.Context, cfg config.Config, id string, action manager.LifecycleAction) error {
	if !loopbackBind(cfg.Dashboard.Host) || cfg.Dashboard.Port < 1 || cfg.Dashboard.Port > 65535 {
		return fmt.Errorf("in-process agent lifecycle requires a loopback Eyrie dashboard address")
	}
	host := strings.Trim(strings.TrimSpace(cfg.Dashboard.Host), "[]")
	endpoint := "http://" + net.JoinHostPort(host, strconv.Itoa(cfg.Dashboard.Port)) +
		"/api/instances/" + url.PathEscape(id) + "/" + string(action)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return fmt.Errorf("creating dashboard lifecycle request")
	}
	// Never follow a redirect to a different owner or report success from a
	// login page. The existing lifecycle API returns the persisted status.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("dashboard lifecycle request failed; use the running Eyrie dashboard to confirm the instance state")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("dashboard refused lifecycle action (HTTP %d)", resp.StatusCode)
	}
	want := instance.StatusRunning
	if action == manager.ActionStop {
		want = instance.StatusStopped
	}
	var receipt struct {
		Status instance.InstanceStatus `json:"status"`
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if err != nil || len(body) > 4096 || json.Unmarshal(body, &receipt) != nil || receipt.Status != want {
		return fmt.Errorf("dashboard did not confirm persisted lifecycle state")
	}
	return nil
}

func gerund(action string) string {
	switch action {
	case "stop":
		return "Stopping"
	case "restart":
		return "Restarting"
	default:
		return capitalize(action) + "ing"
	}
}

func pastTense(action string) string {
	switch action {
	case "stop":
		return "stopped"
	case "restart":
		return "restarted"
	default:
		return action + "ed"
	}
}

func capitalize(s string) string {
	if len(s) == 0 {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// loopbackBind reports whether host names this machine's loopback interface.
func loopbackBind(host string) bool {
	h := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(host), "["), "]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
