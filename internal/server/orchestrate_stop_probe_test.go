package server

import (
	"context"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/project"
)

// A Stop must remain ineligible for Continue, including when an expected
// participant has its own deadline beneath the cancelled exchange context.
func TestProbeS203UserStopIsNotExchangeTimeLimitCut(t *testing.T) {
	for _, nested := range []bool{false, true} {
		name := "exchange"
		if nested {
			name = "participant deadline"
		}
		t.Run(name, func(t *testing.T) {
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			if nested {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Hour)
				defer cancel()
			}
			stop()
			res := markIfCut(agentStreamResult{display: "partial work"}, ctx)
			messages := []project.ChatMessage{{
				ID: "stopped", Sender: "fixture", Role: "captain", Content: res.display, ExchangeTimedOut: res.timedOut,
			}}
			if sender, err := project.ContinuationSender(messages, "stopped"); err == nil {
				t.Fatalf("Continue accepted user-stopped reply from %q: %q", sender, res.display)
			}
			if want := "partial work\n\n[stopped by user]"; res.display != want {
				t.Fatalf("stopped reply = %q, want %q", res.display, want)
			}
		})
	}
}
