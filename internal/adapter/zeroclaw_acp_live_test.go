package adapter

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestZeroClawACPLive runs two cheap turns against the real local daemon.
// Gated: EYRIE_ACP_LIVE=1. Uses ~/.config/zeroclaw/config.toml (or
// EYRIE_ACP_LIVE_CONFIG) and agent EYRIE_ZEROCLAW_AGENT (default fable).
// HOME is redirected so Eyrie's enriched store is not written in ~.
func TestZeroClawACPLive(t *testing.T) {
	if os.Getenv("EYRIE_ACP_LIVE") != "1" {
		t.Skip("set EYRIE_ACP_LIVE=1 to run against the real daemon")
	}
	cfg := os.Getenv("EYRIE_ACP_LIVE_CONFIG")
	if cfg == "" {
		cfg = expandHome("~/.config/zeroclaw/config.toml")
	}
	if os.Getenv("EYRIE_ZEROCLAW_AGENT") == "" {
		t.Setenv("EYRIE_ZEROCLAW_AGENT", "fable")
	}
	t.Setenv(envZCTransport, "acp")
	t.Setenv("HOME", t.TempDir())
	infos := observe(t)

	z := NewZeroClawAdapter("zeroclaw-live", "zeroclaw-live", "http://127.0.0.1:42617", "", cfg)
	const key = "eyrie-acp-live-check"
	for turn := 1; turn <= 2; turn++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		ch, err := z.StreamMessage(ctx, "Eyrie ACP adapter live check. Reply with just OK, no tools.", key)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		var reply string
		for ev := range ch {
			switch ev.Type {
			case "done":
				reply = ev.Content
			case "error":
				t.Errorf("turn %d error: %s", turn, ev.Error)
			case "tool_start":
				t.Logf("turn %d tool_start %s", turn, ev.Tool)
			}
		}
		cancel()
		got := infos()
		if len(got) != turn {
			t.Fatalf("turn %d: %d session reports", turn, len(got))
		}
		i := got[turn-1]
		t.Logf("LIVE turn=%d reply=%q session_id=%s message_count_at_open=%d message_count_after=%d workspace=%s",
			turn, reply, i.SessionID, i.MessageCountNew, i.MessageCountDone, i.WorkspaceDir)
		if !strings.Contains(strings.ToUpper(reply), "OK") {
			t.Fatalf("turn %d reply %q lacks OK", turn, reply)
		}
	}
	got := infos()
	if got[0].SessionID != got[1].SessionID {
		t.Fatalf("session id changed: %s -> %s", got[0].SessionID, got[1].SessionID)
	}
	if got[1].MessageCountNew <= got[0].MessageCountNew {
		t.Fatalf("history did not grow: %d -> %d", got[0].MessageCountNew, got[1].MessageCountNew)
	}
}
