package adapter

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Only this test binary is launched. The fixture records setup and dispatch
// separately so a context-blind start/cancel/resend cannot pass unnoticed.
func serveCodexContextFixture() bool {
	path := os.Getenv("EYRIE_FAKE_CODEX_CONTEXT")
	if path == "" {
		return false
	}
	log, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return true
	}
	defer log.Close()
	sc := bufio.NewScanner(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for sc.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		_, _ = log.Write(append(append([]byte(nil), sc.Bytes()...), '\n'))
		if len(req.ID) == 0 {
			continue
		}
		mode := os.Getenv("EYRIE_FAKE_CODEX_CONTEXT_MODE")
		result := map[string]any{}
		switch req.Method {
		case "thread/start":
			if mode == "start-eof" {
				return true
			}
			if mode == "hold-open" {
				continue
			}
			if mode == "mapping-save-error" {
				if err := os.Chmod(os.Getenv("EYRIE_FAKE_CODEX_CONFIG_DIR"), 0o500); err != nil {
					return true
				}
			}
			if mode != "start-no-id" {
				result["thread"] = map[string]any{"id": fmt.Sprintf("thr_fixture_%d", os.Getpid())}
			}
		case "thread/resume":
			if mode == "resume-error" {
				_ = enc.Encode(map[string]any{"id": req.ID, "error": map[string]any{"code": -32000, "message": "fixture thread missing"}})
				continue
			}
		case "turn/start":
			if mode == "reject" {
				_ = enc.Encode(map[string]any{"id": req.ID, "error": map[string]any{"code": -32602, "message": "fixture rejected"}})
				continue
			}
			result["turn"] = map[string]any{"id": "turn_fixture"}
		}
		_ = enc.Encode(map[string]any{"id": req.ID, "result": result})
		if req.Method == "turn/start" {
			status := "completed"
			if mode == "failed-turn" {
				status = "failed"
			}
			_ = enc.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"turn": map[string]any{"id": "turn_fixture", "status": status}}})
		}
	}
	return true
}

type contextFixtureCall struct {
	Method string `json:"method"`
	Params struct {
		Input []struct {
			Text string `json:"text"`
		} `json:"input"`
	} `json:"params"`
}

func contextFixtureCalls(t *testing.T, path string) []contextFixtureCall {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var calls []contextFixtureCall
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var call contextFixtureCall
		if err := json.Unmarshal([]byte(line), &call); err != nil {
			t.Fatal(err)
		}
		calls = append(calls, call)
	}
	return calls
}

func newContextFixtureAdapter(t *testing.T) (*CodexAdapter, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "requests.jsonl")
	home := filepath.Join(dir, "runtime")
	t.Setenv("CODEX_HOME", home)
	t.Setenv("EYRIE_FAKE_CODEX_CONTEXT", path)
	t.Setenv("EYRIE_FAKE_CODEX_CONTEXT_MODE", "")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	a := newTestCodexAdapter(t, codexConfig{BinaryPath: self, CWD: dir, CodexHome: home})
	a.id = t.Name()
	return a, path
}

func sendContextFixture(t *testing.T, a *CodexAdapter, key string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ch, err := a.StreamMessageContext(ctx, ContextMessage{Delta: "DELTA", Full: "FULL", Fallback: "LEGACY"}, key)
	if err != nil {
		return err
	}
	var term ChatEvent
	for event := range ch {
		term = event
	}
	if term.Type != "done" {
		return fmt.Errorf("fixture terminal: %+v", term)
	}
	return nil
}

func TestCodexContextFreshResumeReset(t *testing.T) {
	var _ ContextStreamer = (*CodexAdapter)(nil)
	var _ SessionFreshness = (*CodexAdapter)(nil)
	for _, key := range []string{"project", ""} {
		t.Run("key="+key, func(t *testing.T) {
			a, path := newContextFixtureAdapter(t)
			if err := sendContextFixture(t, a, key); err != nil {
				t.Fatal(err)
			}
			if !a.SessionFresh(key) {
				t.Fatal("first opened thread must report fresh")
			}
			// A new discovery instance must use the persisted mapping and
			// delivered-context receipt, not its own construction-time state.
			a = NewCodexAdapter(a.id, a.name, a.configPath, a.workspacePath)
			stale := NewCodexAdapter(a.id, a.name, a.configPath, a.workspacePath)
			if err := sendContextFixture(t, a, key); err != nil {
				t.Fatal(err)
			}
			if a.SessionFresh(key) {
				t.Fatal("resumed thread reported fresh after successful delivery")
			}
			if err := a.ResetSession(context.Background(), key); err != nil {
				t.Fatal(err)
			}
			if err := sendContextFixture(t, stale, key); err != nil {
				t.Fatal(err)
			}
			var methods, prompts []string
			for _, call := range contextFixtureCalls(t, path) {
				if strings.HasPrefix(call.Method, "thread/") || strings.HasPrefix(call.Method, "turn/") {
					methods = append(methods, call.Method)
				}
				if call.Method == "turn/start" {
					prompts = append(prompts, call.Params.Input[0].Text)
				}
			}
			if !reflect.DeepEqual(prompts, []string{"FULL", "DELTA", "FULL"}) || !reflect.DeepEqual(methods, []string{"thread/start", "turn/start", "thread/resume", "turn/start", "thread/start", "turn/start"}) {
				t.Fatalf("prompts=%v methods=%v", prompts, methods)
			}
		})
	}
}

func TestCodexContextRetryRetainsFull(t *testing.T) {
	for _, mode := range []string{"reject", "failed-turn"} {
		t.Run(mode, func(t *testing.T) {
			a, path := newContextFixtureAdapter(t)
			t.Setenv("EYRIE_FAKE_CODEX_CONTEXT_MODE", mode)
			if err := sendContextFixture(t, a, "project"); err == nil {
				t.Fatal("expected failed delivery")
			}
			a = NewCodexAdapter(a.id, a.name, a.configPath, a.workspacePath)
			t.Setenv("EYRIE_FAKE_CODEX_CONTEXT_MODE", "")
			if err := sendContextFixture(t, a, "project"); err != nil {
				t.Fatal(err)
			}
			if err := sendContextFixture(t, a, "project"); err != nil {
				t.Fatal(err)
			}
			var prompts []string
			for _, call := range contextFixtureCalls(t, path) {
				if call.Method == "turn/start" {
					prompts = append(prompts, call.Params.Input[0].Text)
				}
			}
			if !reflect.DeepEqual(prompts, []string{"FULL", "FULL", "DELTA"}) {
				t.Fatalf("prompts=%v", prompts)
			}
		})
	}
}

func TestCodexContextFailedResumeDoesNotDispatch(t *testing.T) {
	a, path := newContextFixtureAdapter(t)
	if err := a.updateConfig(func(cfg *codexConfig) { cfg.Threads = map[string]string{"project": "thr_saved"} }); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EYRIE_FAKE_CODEX_CONTEXT_MODE", "resume-error")
	err := sendContextFixture(t, a, "project")
	var re *CodexResumeError
	if !errors.As(err, &re) {
		t.Fatalf("error=%v, want resume error", err)
	}
	for _, call := range contextFixtureCalls(t, path) {
		if call.Method == "thread/start" || strings.HasPrefix(call.Method, "turn/") {
			t.Fatalf("unexpected request after failed resume: %s", call.Method)
		}
	}
	if a.currentConfig().Threads["project"] != "thr_saved" {
		t.Fatal("failed resume changed saved binding")
	}
}

func TestCodexContextCancelledPreparationDoesNotRecordOrDispatch(t *testing.T) {
	a, path := newContextFixtureAdapter(t)
	t.Setenv("EYRIE_FAKE_CODEX_CONTEXT_MODE", "hold-open")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := a.StreamMessageContext(ctx, ContextMessage{Delta: "DELTA", Full: "FULL"}, "project")
		done <- err
	}()
	deadline := time.After(3 * time.Second)
	for {
		opened := false
		for _, call := range contextFixtureCalls(t, path) {
			opened = opened || call.Method == "thread/start"
		}
		if opened {
			break
		}
		select {
		case <-deadline:
			t.Fatal("fixture never reached preparation")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := a.ResetSession(context.Background(), "project"); err == nil {
		t.Fatal("reset replaced an active preparation")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation error=%v", err)
	}
	cfg := a.currentConfig()
	if len(cfg.Threads) != 0 || len(cfg.ContextPending) != 0 || a.SessionFresh("project") || a.activeRun("project") != nil {
		t.Fatal("cancelled preparation recorded a thread, freshness, context receipt or active run")
	}
	for _, call := range contextFixtureCalls(t, path) {
		if strings.HasPrefix(call.Method, "turn/") {
			t.Fatalf("cancelled preparation dispatched %s", call.Method)
		}
	}
}

func TestCodexContextConcurrentSessionsKeepReceipts(t *testing.T) {
	a, path := newContextFixtureAdapter(t)
	other := NewCodexAdapter(a.id, a.name, a.configPath, a.workspacePath)
	done := make(chan error, 2)
	start := make(chan struct{})
	for i, agent := range []*CodexAdapter{a, other} {
		key := fmt.Sprintf("project-%d", i)
		go func() {
			<-start
			done <- sendContextFixture(t, agent, key)
		}()
	}
	close(start)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	a = NewCodexAdapter(a.id, a.name, a.configPath, a.workspacePath)
	cfg := a.currentConfig()
	if len(cfg.Threads) != 2 || len(cfg.ContextPending) != 0 {
		t.Fatalf("concurrent delivery lost bindings or receipts: threads=%v pending=%v", cfg.Threads, cfg.ContextPending)
	}
	for i := range 2 {
		if err := sendContextFixture(t, a, fmt.Sprintf("project-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	var prompts []string
	for _, call := range contextFixtureCalls(t, path) {
		if call.Method == "turn/start" {
			prompts = append(prompts, call.Params.Input[0].Text)
		}
	}
	if !reflect.DeepEqual(prompts, []string{"FULL", "FULL", "DELTA", "DELTA"}) {
		t.Fatalf("concurrent prompts=%v", prompts)
	}
}
