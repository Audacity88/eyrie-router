package cli

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/server"
	"github.com/spf13/cobra"
)

var dashboardCmd = newDashboardCommand()

func newDashboardCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use: "dashboard", Short: "Start the Eyrie web dashboard", RunE: runDashboard,
	}
	cmd.Flags().Bool("no-open", false, "Don't open the browser automatically")
	cmd.Flags().Int("port", 7200, "Dashboard port for this run (1-65535)")
	cmd.Flags().String("host", "127.0.0.1", "Dashboard host for this run")
	return cmd
}

func init() { rootCmd.AddCommand(dashboardCmd) }

func dashboardConfig(cmd *cobra.Command) (config.Config, error) {
	cfg, err := config.Load()
	if err != nil {
		return cfg, fmt.Errorf("loading config: %w", err)
	}
	if cmd.Flags().Changed("port") {
		cfg.Dashboard.Port, err = cmd.Flags().GetInt("port")
		if err != nil {
			return cfg, err
		}
	}
	if cmd.Flags().Changed("host") {
		cfg.Dashboard.Host, err = cmd.Flags().GetString("host")
		if err != nil {
			return cfg, err
		}
	}
	if cfg.Dashboard.Port < 1 || cfg.Dashboard.Port > 65535 {
		return cfg, fmt.Errorf("dashboard port must be between 1 and 65535")
	}
	return cfg, nil
}

func printDashboardURL(cmd *cobra.Command, url string) {
	cmd.Printf("Eyrie dashboard running at %s\n", url)
}

func runDashboard(cmd *cobra.Command, args []string) error {
	cfg, err := dashboardConfig(cmd)
	if err != nil {
		return err
	}
	dashboardNoOpen, err := cmd.Flags().GetBool("no-open")
	if err != nil {
		return err
	}
	// Check for tmux (required for persistent terminal sessions)
	if _, err := exec.LookPath("tmux"); err != nil {
		if runtime.GOOS == "windows" {
			return fmt.Errorf("tmux is required but not found. On Windows, install WSL and run: apt install tmux")
		}
		return fmt.Errorf("tmux is required but not found. Install it with: brew install tmux (macOS) or apt install tmux (Linux)")
	}

	url := "http://" + net.JoinHostPort(cfg.Dashboard.Host, strconv.Itoa(cfg.Dashboard.Port))

	if isEyrieDashboardRunning(cfg.Dashboard.Host, cfg.Dashboard.Port) {
		printDashboardURL(cmd, url)
		if cfg.Dashboard.OpenBrowser && !dashboardNoOpen {
			openBrowser(url)
		}
		return nil
	}

	srv, err := server.New(cfg)
	if err != nil {
		return fmt.Errorf("initializing server: %w", err)
	}

	// The bridge is a separate loopback listener with its own mux; it is
	// off unless ~/.eyrie/bridge.toml exists (see docs/bridge.md).
	stopBridge := startBridge(srv, cfg)
	var bridgeOnce sync.Once
	closeBridge := func() { bridgeOnce.Do(stopBridge) }
	defer closeBridge()

	if cfg.Dashboard.OpenBrowser && !dashboardNoOpen {
		go openBrowser(url)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		if !dashboardNoOpen {
			slog.Info("Shutting down dashboard...")
		}
		closeBridge() // stop its delivery worker before closing the shared mailbox
		if err := srv.Shutdown(context.Background()); err != nil {
			slog.Error("shutdown error", "error", err)
		}
	}()

	printDashboardURL(cmd, url)
	if !dashboardNoOpen {
		cmd.Println("Press Ctrl+C to stop.")
	}

	if err := srv.Start(); err != nil && ctx.Err() == nil {
		return err
	}

	return nil
}

// isEyrieDashboardRunning checks if an Eyrie dashboard is already serving on the given address
// by hitting the /api/agents endpoint (distinguishes Eyrie from some other process on the port).
func isEyrieDashboardRunning(host string, port int) bool {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	conn.Close()

	// Port is open -- verify it's actually Eyrie by probing our API
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://%s/api/agents", addr))
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "linux":
		cmd = exec.Command("xdg-open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		return
	}
	cmd.Run()
}
