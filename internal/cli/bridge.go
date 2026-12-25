package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Audacity88/eyrie-router/internal/approvals"
	"github.com/Audacity88/eyrie-router/internal/bridge"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/projectstate"
	"github.com/Audacity88/eyrie-router/internal/server"
	"github.com/spf13/cobra"
)

var bridgeCmd = &cobra.Command{
	Use:   "bridge",
	Short: "Manage the chief bridge listener (off unless ~/.eyrie/bridge.toml exists)",
}

var bridgeTokenCmd = &cobra.Command{
	Use:   "token",
	Short: "Manage the bridge bearer token",
}

var bridgeTokenRotateCmd = &cobra.Command{
	Use:   "rotate",
	Short: "Generate a new bridge token, print it once, and store only its hash",
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := bridge.DefaultConfigPath()
		if err != nil {
			return err
		}
		tok, err := bridge.RotateToken(path)
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "New bridge token (shown once; only its hash is saved in %s):\n\n  %s\n\n", path, tok)
		fmt.Fprintln(cmd.OutOrStdout(), "Give it to the chief through a private secret request. Restart `eyrie dashboard` to apply.")
		return nil
	},
}

var bridgeCheckCmd = &cobra.Command{
	Use:   "check",
	Short: "Validate the bridge config without starting anything",
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := bridge.DefaultConfigPath()
		if err != nil {
			return err
		}
		cfg, err := bridge.LoadConfig(path)
		if errors.Is(err, bridge.ErrNotConfigured) {
			fmt.Fprintf(cmd.OutOrStdout(), "bridge off: %s does not exist\n", path)
			return nil
		}
		if err != nil {
			return err
		}
		if dash, derr := config.Load(); derr == nil {
			if why := bridgeConflict(cfg, dash); why != "" {
				return errors.New(why)
			}
		}
		fsys, rerrs := bridge.NewFS(cfg.Roots, cfg.ExtraDeny)
		defer fsys.Close()
		for _, e := range rerrs {
			fmt.Fprintf(cmd.OutOrStdout(), "warning: %v (root skipped)\n", e)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "bridge ok: 127.0.0.1:%d, roots %v, chief wake configured: %v, state enabled: %v\n", cfg.Port, fsys.Aliases(), cfg.WakeConfigured(), cfg.StateEnabled)
		return nil
	},
}

func init() {
	bridgeTokenCmd.AddCommand(bridgeTokenRotateCmd)
	bridgeCmd.AddCommand(bridgeTokenCmd, bridgeCheckCmd)
	rootCmd.AddCommand(bridgeCmd)
}

// startBridge starts the bridge listener when configured. It returns a stop
// func (always non-nil). Any config problem leaves the bridge off and is
// logged; the dashboard itself still runs.
// bridgeConflict reports why a bridge config can't run next to this
// dashboard, or "" if it can.
//   - The management API must be bound to loopback (acceptance check d).
//     With the bridge on, /api/chief/* can send prompts and read the chief
//     transcript; on 0.0.0.0 or a tailnet address, any client on that
//     network could reach it (a Host header check is not authentication).
//   - The bridge binds first, so a bridge port equal to the dashboard port
//     would take it and leave management unable to start.
func bridgeConflict(cfg bridge.Config, dash config.Config) string {
	if !loopbackBind(dash.Dashboard.Host) {
		return fmt.Sprintf("dashboard.host is %q; the bridge requires the management API to bind loopback (127.0.0.1, ::1 or localhost)", dash.Dashboard.Host)
	}
	if cfg.Port == dash.Dashboard.Port {
		return fmt.Sprintf("bridge port %d is the dashboard port; pick another (default %d)", cfg.Port, bridge.DefaultPort)
	}
	return ""
}

// loopbackBind reports whether a listen host binds only loopback. An empty
// host means every interface, so it is not loopback.
func loopbackBind(host string) bool {
	h := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(host), "["), "]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func startBridge(srv *server.Server, dash config.Config) func() {
	noop := func() {}
	path, err := bridge.DefaultConfigPath()
	if err != nil {
		slog.Warn("bridge off", "error", err)
		return noop
	}
	cfg, err := bridge.LoadConfig(path)
	if errors.Is(err, bridge.ErrNotConfigured) {
		return noop
	}
	if err != nil {
		slog.Error("bridge refused to start", "error", err)
		return noop
	}
	if why := bridgeConflict(cfg, dash); why != "" {
		slog.Error("bridge refused to start", "error", why)
		return noop
	}
	fsys, rerrs := bridge.NewFS(cfg.Roots, cfg.ExtraDeny)
	for _, e := range rerrs {
		slog.Warn("bridge root skipped", "error", e)
	}
	storePath, err := bridge.DefaultStorePath()
	if err != nil {
		fsys.Close()
		slog.Error("bridge refused to start", "error", err)
		return noop
	}
	store, err := bridge.OpenStore(storePath)
	if err != nil {
		fsys.Close()
		slog.Error("bridge refused to start: store", "error", err)
		return noop
	}
	logPath := cfg.AccessLog
	if logPath == "" {
		if logPath, err = bridge.DefaultAccessLogPath(); err != nil {
			fsys.Close()
			store.Close()
			slog.Error("bridge refused to start", "error", err)
			return noop
		}
	}
	alog, err := bridge.OpenAccessLog(logPath)
	if err != nil {
		fsys.Close()
		store.Close()
		slog.Error("bridge refused to start: access log", "error", err)
		return noop
	}
	svc := bridge.NewService(store, cfg)
	mailStore := srv.MailboxStore()
	ingress := bridge.NewMailboxIngress(mailStore, srv.MailboxTarget)
	bs := bridge.NewServer(cfg, fsys, svc, alog)
	bs.AttachMailbox(ingress)
	// Bind first. If the port is taken, the Chief front door stays off:
	// sending prompts with nowhere for replies to land would strand them.
	ln, err := bs.Listen()
	if err != nil {
		ingress.Close()
		svc.Close()
		fsys.Close()
		_ = alog.Close()
		_ = store.Close()
		slog.Error("bridge refused to start", "error", err)
		return noop
	}
	closeState := attachBridgeState(bs, cfg, srv)
	srv.AttachChief(svc)
	svc.ResumePending()
	ingress.Start()
	go func() {
		if err := bs.ServeListener(ln); err != nil {
			slog.Error("bridge listener stopped", "error", err)
		}
	}()
	slog.Info("bridge listening", "addr", bs.Addr(), "roots", fsys.Aliases(), "chief_wake", cfg.WakeConfigured())
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = bs.Shutdown(ctx)
		closeState()
		ingress.Close()
		svc.Close()
		fsys.Close()
		_ = alog.Close()
		_ = store.Close()
	}
}

// attachBridgeState uses the management UI's approvals database (the dashboard
// inbox does not list state requests until picker). Failures disable
// only the optional state routes; diagnostics contain no paths or error text.
func attachBridgeState(bs *bridge.Server, cfg bridge.Config, dashboards ...*server.Server) func() {
	noop := func() {}
	if !cfg.StateEnabled {
		return noop
	}
	path, err := projectstate.DefaultPath()
	if err != nil {
		slog.Warn("bridge state disabled", "reason", "state path unavailable")
		return noop
	}
	store, err := projectstate.Open(path, projectstate.Options{})
	if err != nil {
		slog.Warn("bridge state disabled", "reason", "state store open failed")
		return noop
	}
	home, err := os.UserHomeDir()
	if err != nil {
		_ = store.Close()
		slog.Warn("bridge state disabled", "reason", "approvals path unavailable")
		return noop
	}
	appr, err := approvals.Open(filepath.Join(home, ".eyrie", "approvals", "approvals.db"), approvals.Options{})
	if err != nil {
		_ = store.Close()
		slog.Warn("bridge state disabled", "reason", "approvals store open failed")
		return noop
	}
	bs.AttachState(bridge.NewStateAPI(store, projectstate.NewGuard(store, appr)))
	ctx, cancel := context.WithCancel(context.Background())
	stopEvents := noop
	if len(dashboards) != 0 && dashboards[0] != nil {
		stopEvents = dashboards[0].AttachProjectState(ctx, store)
	}
	stopNotify := noop
	wakePath, err := bridge.DefaultStateWakePath()
	if err == nil {
		stopNotify, err = bridge.StartStateNotifier(ctx, store, wakePath, projectstate.NotifyOptions{})
	}
	if err != nil {
		stopNotify = noop
		slog.Warn("bridge state notifier disabled", "reason", "wake file unavailable or invalid")
	}
	return func() {
		cancel()
		stopNotify()
		stopEvents()
		_ = appr.Close()
		_ = store.Close()
	}
}
