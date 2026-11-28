package adapter

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

// Probe H-CC @194275ee: an explicit cancel that kills a contained CLI while it
// is mid-way through writing one stream-json line leaves a truncated final
// token. readStream marks the stream invalid and finish() checks invalid before
// the confirmed-kill branch, so a confirmed, contained user cancel is recorded
// as unknown (reconciliation required) instead of cancelled.
func TestProbeHCCCancelMidLineIsCancelled(t *testing.T) {
	cfg, dir := claudeFixture(t)
	start, _ := os.ReadFile(filepath.Join(dir, "start.jsonl"))
	partial := append(start, []byte(`{"type":"assistant","session_id":"fixture-session","message":{"model":"claude-sonnet-4-20250514","content":[{"type":"text","text":"half`)...)
	if err := os.WriteFile(filepath.Join(dir, "start.jsonl"), partial, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hang"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	a := fixtureClaude(t, cfg)
	h, err := a.Start(context.Background(), claudeRequest(cfg))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	select {
	case <-h.Events():
	case <-ctx.Done():
		t.Fatal("fixture did not start")
	}
	time.Sleep(200 * time.Millisecond)
	if err := h.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	r, err := h.Wait(ctx)
	if err != nil || r.State != harness.StateCancelled || r.Containment != workerContained {
		t.Fatalf("contained cancel mid-line result = %+v, error = %v", r, err)
	}
}
