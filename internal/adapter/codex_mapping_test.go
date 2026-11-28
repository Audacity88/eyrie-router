package adapter

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestCodexThreadMappingSaveFailureRequiresReset(t *testing.T) {
	for _, session := range []string{"", "review"} {
		t.Run("session="+session, func(t *testing.T) {
			a, logPath := newContextFixtureAdapter(t)
			if err := a.updateConfig(func(cfg *codexConfig) {
				cfg.Threads = map[string]string{"saved": "thr_saved"}
				cfg.ContextPending = map[string]string{"saved": "thr_saved"}
				if session != "" {
					cfg.ThreadID = "thr_default"
				}
			}); err != nil {
				t.Fatal(err)
			}
			before := a.currentConfig()
			storeDir := filepath.Dir(a.configPath)
			t.Cleanup(func() { _ = os.Chmod(storeDir, 0o700) })
			t.Setenv("EYRIE_FAKE_CODEX_CONFIG_DIR", storeDir)
			t.Setenv("EYRIE_FAKE_CODEX_CONTEXT_MODE", "mapping-save-error")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			stream, err := a.StreamMessageContext(ctx, ContextMessage{Delta: "DELTA", Full: "FULL"}, session)
			if stream != nil || !errors.Is(err, os.ErrPermission) {
				t.Fatalf("stream=%v error=%v, want a config permission error without dispatch", stream, err)
			}
			for _, text := range []string{"created thread", "could not save its mapping", "repair config storage", "explicitly reset"} {
				if !strings.Contains(err.Error(), text) {
					t.Fatalf("error lacks %q: %v", text, err)
				}
			}
			key := codexSessionKey(session)
			assertPreserved := func(agent *CodexAdapter) {
				t.Helper()
				cfg := agent.currentConfig()
				if cfg.ThreadID != before.ThreadID || !reflect.DeepEqual(cfg.Threads, before.Threads) || !reflect.DeepEqual(cfg.ContextPending, before.ContextPending) || !cfg.StartPending[key] {
					t.Fatalf("save failure changed previous mappings or lost the creation marker: %+v", cfg)
				}
			}
			assertPreserved(a)
			dataBeforeReset, err := os.ReadFile(a.configPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := a.ResetSession(ctx, session); !errors.Is(err, os.ErrPermission) {
				t.Fatalf("reset with unwritable storage=%v, want permission error", err)
			}
			assertPreserved(a)
			dataAfterReset, err := os.ReadFile(a.configPath)
			if err != nil || !bytes.Equal(dataBeforeReset, dataAfterReset) {
				t.Fatalf("failed reset changed saved config: %v", err)
			}
			if err := os.Chmod(storeDir, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("EYRIE_FAKE_CODEX_CONTEXT_MODE", "")
			// Discovery and process restart both reconstruct adapters from disk.
			a = NewCodexAdapter(a.id, a.name, a.configPath, a.workspacePath)
			assertPreserved(a)
			if _, err := a.StreamMessage(ctx, "retry", session); err == nil || !strings.Contains(err.Error(), "unresolved thread/start") {
				t.Fatalf("retry=%v, want unresolved creation error", err)
			}
			sessions, err := a.Sessions(ctx)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, s := range sessions {
				found = found || s.Key == key
			}
			if !found {
				t.Fatal("unresolved session is unavailable for explicit reset")
			}
			if err := a.ResetSession(ctx, session); err != nil {
				t.Fatal(err)
			}
			if err := sendContextFixture(t, a, session); err != nil {
				t.Fatal(err)
			}
			starts, turns := 0, 0
			for _, call := range contextFixtureCalls(t, logPath) {
				switch call.Method {
				case "thread/start":
					starts++
				case "turn/start":
					turns++
				}
			}
			if starts != 2 || turns != 1 {
				t.Fatalf("starts=%d turns=%d, want only one new start after reset and one dispatched turn", starts, turns)
			}
		})
	}
}

func TestCodexThreadAmbiguousCreationBlocksRetry(t *testing.T) {
	for _, mode := range []string{"start-no-id", "start-eof", "hold-open"} {
		t.Run(mode, func(t *testing.T) {
			a, logPath := newContextFixtureAdapter(t)
			t.Setenv("EYRIE_FAKE_CODEX_CONTEXT_MODE", mode)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if _, err := a.StreamMessage(ctx, "first", "review"); err == nil {
				t.Fatal("ambiguous creation reported success")
			}
			a = NewCodexAdapter(a.id, a.name, a.configPath, a.workspacePath)
			t.Setenv("EYRIE_FAKE_CODEX_CONTEXT_MODE", "")
			if _, err := a.StreamMessage(context.Background(), "retry", "review"); err == nil || !strings.Contains(err.Error(), "unresolved thread/start") {
				t.Fatalf("retry=%v, want unresolved creation error", err)
			}
			starts := 0
			for _, call := range contextFixtureCalls(t, logPath) {
				if call.Method == "thread/start" {
					starts++
				}
				if call.Method == "turn/start" {
					t.Fatal("ambiguous creation dispatched a turn")
				}
			}
			if starts != 1 {
				t.Fatalf("thread/start count=%d, want 1", starts)
			}
		})
	}
}
