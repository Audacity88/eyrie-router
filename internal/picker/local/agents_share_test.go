package local

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
)

func TestDescribeCodexRemoteWithRejectedTransferSyntax(t *testing.T) {
	dir := t.TempDir()
	wrapper := write(t, filepath.Join(dir, "codex-mini"), "#!/bin/sh\nexec ssh mini codex app-server 2>/dev/null\n", 0o755)
	cfg := write(t, filepath.Join(dir, "config.json"), `{"binary_path":"`+wrapper+`"}`, 0o600)
	f := &fake{}
	info := testSource(t, f, nil).DescribeAgent(context.Background(), AgentInput{
		Agent: adapter.DiscoveredAgent{Name: "reviewer", Framework: adapter.FrameworkCodex, ConfigPath: cfg},
	})
	if info.Host != "mini" || info.Provider != "" || len(f.calls) != 0 {
		t.Fatalf("remote inventory = %+v, calls = %v", info, f.calls)
	}
}
