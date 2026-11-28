package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/mailbox"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

func init() {
	rootCmd.AddCommand(newConnectAgentCommand(), newMailboxCommand())
}

func newConnectAgentCommand() *cobra.Command {
	return &cobra.Command{
		Use: "connect-agent <name>", Short: "Connect agent: create an identity and print one copyable setup line",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			host := strings.Trim(cfg.Dashboard.Host, "[]")
			ip := net.ParseIP(host)
			if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
				return errors.New("agent messaging requires a loopback dashboard host")
			}
			path, err := mailbox.DefaultPath()
			if err != nil {
				return err
			}
			store, err := mailbox.Open(path, mailbox.Options{})
			if err != nil {
				return err
			}
			defer store.Close()
			return store.ConnectAgentWithSetup(cmd.Context(), args[0], func(agent, key string) error {
				endpoint := url.URL{Scheme: "ws", Host: net.JoinHostPort(host, fmt.Sprint(cfg.Dashboard.Port)), Path: "/api/mailbox/agents/" + agent + "/events"}
				line := mailboxSetupLine(endpoint.String(), key) + "\n"
				return writeMailboxOutput(cmd.OutOrStdout(), []byte(line))
			})
		},
	}
}

func mailboxSetupLine(endpoint, key string) string {
	return "EYRIE_AGENT_URL='" + endpoint + "' EYRIE_AGENT_KEY='" + key + "' eyrie mailbox listen"
}

func writeMailboxOutput(out io.Writer, payload []byte) error {
	n, err := out.Write(payload)
	if err == nil && n != len(payload) {
		return io.ErrShortWrite
	}
	return err
}

func mailboxCredentials() (string, string, error) {
	endpoint, key := os.Getenv("EYRIE_AGENT_URL"), os.Getenv("EYRIE_AGENT_KEY")
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "ws" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		!strings.HasPrefix(u.Path, "/api/mailbox/agents/rt:") || !strings.HasSuffix(u.Path, "/events") {
		return "", "", errors.New("use the setup line from eyrie connect-agent")
	}
	ip := net.ParseIP(u.Hostname())
	if u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return "", "", errors.New("agent messaging requires a loopback endpoint")
	}
	if key == "" {
		return "", "", errors.New("agent credential missing; use the setup line")
	}
	return endpoint, key, nil
}

func newMailboxCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "mailbox", Short: "Receive or send real-time agent messages"}
	listen := &cobra.Command{Use: "listen", Short: "Stream unread messages as JSON lines, then acknowledge each successful output", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			endpoint, key, err := mailboxCredentials()
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			err = listenMailbox(ctx, endpoint, key, http.DefaultClient, cmd.OutOrStdout())
			if ctx.Err() != nil {
				return nil
			}
			return err
		},
	}
	var id string
	send := &cobra.Command{Use: "send <rt:recipient> <text>", Short: "Queue a message, using this agent's credential", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			endpoint, key, err := mailboxCredentials()
			if err != nil {
				return err
			}
			requestID := id
			if requestID == "" {
				requestID = uuid.NewString()
			}
			if !mailbox.ValidMessageID(requestID) || len(args[1]) > mailbox.MaxTextBytes || strings.TrimSpace(args[1]) == "" {
				return errors.New("invalid message ID or text")
			}
			body, err := json.Marshal(mailbox.SendRequest{ID: requestID, To: args[0], Text: args[1]})
			if err != nil {
				return err
			}
			endpoint = "http" + strings.TrimSuffix(strings.TrimPrefix(endpoint, "ws"), "/events") + "/messages"
			ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			client := mailboxHTTPClient(http.DefaultClient)
			resp, err := client.Do(req)
			if err != nil {
				return fmt.Errorf("mailbox send failed; retry with --id %s", requestID)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusAccepted {
				return fmt.Errorf("mailbox send refused, HTTP %d; retry with --id %s", resp.StatusCode, requestID)
			}
			_, err = io.Copy(cmd.OutOrStdout(), io.LimitReader(resp.Body, 1024))
			if err != nil {
				return fmt.Errorf("mailbox receipt output failed; retry with --id %s: %w", requestID, err)
			}
			return nil
		},
	}
	send.Flags().StringVar(&id, "id", "", "Stable message ID for safe retries")
	cmd.AddCommand(listen, send)
	return cmd
}

// Agent credentials must not follow redirects to another destination.
func mailboxHTTPClient(base *http.Client) *http.Client {
	client := *base
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

func listenMailbox(ctx context.Context, endpoint, key string, client *http.Client, out io.Writer) error {
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	conn, _, err := websocket.Dial(dialCtx, endpoint, &websocket.DialOptions{HTTPClient: mailboxHTTPClient(client), HTTPHeader: http.Header{"Authorization": {"Bearer " + key}}})
	cancel()
	if err != nil {
		return errors.New("mailbox connection failed")
	}
	defer conn.CloseNow()
	conn.SetReadLimit(mailbox.MaxFrameBytes)
	for {
		var frame mailbox.Frame
		if wsjson.Read(ctx, conn, &frame) != nil {
			return errors.New("mailbox disconnected; reconnect with the setup line")
		}
		switch frame.Type {
		case "connected", "delivered":
		case "message":
			// Do not expose the lease receipt to stdout. Output success precedes ack.
			payload, err := json.Marshal(struct {
				ID     string `json:"id"`
				Sender string `json:"sender"`
				Text   string `json:"text"`
			}{frame.ID, frame.Sender, frame.Text})
			if err != nil {
				return err
			}
			if err := writeMailboxOutput(out, append(payload, '\n')); err != nil {
				return err
			}
			ackCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err = wsjson.Write(ackCtx, conn, mailbox.Frame{Type: "ack", ID: frame.ID, Receipt: frame.Receipt})
			cancel()
			if err != nil {
				return errors.New("mailbox acknowledgement failed; deduplicate by message ID on reconnect")
			}
		default:
			return errors.New("invalid mailbox frame")
		}
	}
}
