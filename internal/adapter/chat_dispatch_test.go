package adapter

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestChatStartupFailuresConfirmNonDelivery(t *testing.T) {
	for _, transport := range []string{"invalid", zcTransportACP} {
		t.Run("zeroclaw/"+transport, func(t *testing.T) {
			t.Setenv(envZCTransport, transport)
			t.Setenv(envZCSocket, filepath.Join(t.TempDir(), "missing.sock"))
			z := NewZeroClawAdapter(t.Name(), "fixture", "http://fixture.invalid", "", "")
			for _, send := range []func() (<-chan ChatEvent, error){
				func() (<-chan ChatEvent, error) { return z.StreamMessage(context.Background(), "brief", "session") },
				func() (<-chan ChatEvent, error) {
					return z.StreamMessageContext(context.Background(), ContextMessage{Delta: "brief", Full: "full"}, "session")
				},
			} {
				ch, err := send()
				if ch != nil || !errors.Is(err, ErrChatNotDispatched) {
					t.Fatalf("startup failure channel=%v err=%v", ch, err)
				}
			}
		})
	}
	for _, framework := range []string{FrameworkZeroClaw, FrameworkPicoClaw} {
		t.Run(framework+"/websocket", func(t *testing.T) {
			t.Setenv(envZCTransport, zcTransportWS)
			var a Agent = NewZeroClawAdapter(t.Name(), "fixture", "http://fixture.invalid", "", "")
			if framework == FrameworkPicoClaw {
				a = NewPicoClawAdapter(t.Name(), "fixture", "fixture.invalid", 80, "", "")
			}
			// A cancelled dial exercises the startup error without network access.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			ch, err := a.StreamMessage(ctx, "brief", "session")
			if ch != nil || !errors.Is(err, ErrChatNotDispatched) || !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled dial channel=%v err=%v", ch, err)
			}
		})
	}
}

func TestCodexStartupFailuresConfirmNonDelivery(t *testing.T) {
	for _, refusal := range []string{"cancelled", "binary", "config", "busy"} {
		t.Run(refusal, func(t *testing.T) {
			binary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			a := &CodexAdapter{id: t.Name(), cfg: codexConfig{BinaryPath: binary}}
			ctx := context.Background()
			switch refusal {
			case "cancelled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case "binary":
				a.cfg.BinaryPath = filepath.Join(t.TempDir(), "missing")
			case "config":
				a.configPath = filepath.Join(t.TempDir(), "config.json")
				if err := os.WriteFile(a.configPath, []byte("invalid fixture"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "busy":
				owner := &codexRun{done: make(chan struct{})}
				if err := a.registerRun("session", owner); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { a.unregisterRun("session", owner) })
			}
			for _, send := range []func() (<-chan ChatEvent, error){
				func() (<-chan ChatEvent, error) { return a.StreamMessage(ctx, "brief", "session") },
				func() (<-chan ChatEvent, error) {
					return a.StreamMessageContext(ctx, ContextMessage{Delta: "brief", Full: "full"}, "session")
				},
			} {
				ch, err := send()
				if ch != nil || !errors.Is(err, ErrChatNotDispatched) {
					t.Fatalf("Codex startup refusal channel=%v err=%v", ch, err)
				}
				busy, _, _ := a.runSnapshot()
				if busy != (refusal == "busy") {
					t.Fatalf("startup refusal changed run ownership: busy=%v", busy)
				}
			}
		})
	}
}

func TestACPStartupRefusalsConfirmNonDeliveryAndKeepOwner(t *testing.T) {
	for _, refusal := range []string{"alias", "session", "busy"} {
		t.Run(refusal, func(t *testing.T) {
			t.Setenv("EYRIE_ZEROCLAW_AGENT", "fixture")
			z := NewZeroClawAdapter(t.Name(), "fixture", "http://fixture.invalid", "", "")
			key := "session"
			owner := &acpInflightEntry{cancel: func() {}}
			regKey := z.id + "\x00" + key
			switch refusal {
			case "alias":
				t.Setenv("EYRIE_ZEROCLAW_AGENT", "")
			case "session":
				key = ""
			case "busy":
				if _, taken := acpInflight.LoadOrStore(regKey, owner); taken {
					t.Fatal("fixture slot already taken")
				}
				t.Cleanup(func() { acpInflight.CompareAndDelete(regKey, owner) })
			}
			client, peer := net.Pipe()
			defer peer.Close()
			c := &acpConn{conn: client, quit: make(chan struct{})}
			defer c.Close()
			ch, err := z.streamMessageACP(context.Background(), c, "brief", "full", key)
			if ch != nil || !errors.Is(err, ErrChatNotDispatched) {
				t.Fatalf("ACP refusal channel=%v err=%v", ch, err)
			}
			if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("startup refusal did not close unused connection: %v", err)
			}
			if refusal == "busy" {
				if got, ok := acpInflight.Load(regKey); !ok || got != owner {
					t.Fatal("busy refusal replaced or released the running turn")
				}
			}
		})
	}
}
