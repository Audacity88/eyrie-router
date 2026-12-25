package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/projectstate"
	"golang.org/x/sys/unix"
)

func writeStateWakeFile(t *testing.T, path, endpoint string) {
	t.Helper()
	body, err := json.Marshal(map[string]stateWakeEndpoint{"reader-wake": {URL: endpoint, Key: "private-wake-key-fixture"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func stateWakeFixture(t *testing.T) (*projectstate.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := projectstate.Open(path, projectstate.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, err := s.RegisterAgent(t.Context(), "reader"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateProject(t.Context(), "project", "Project", "writer"); err != nil {
		t.Fatal(err)
	}
	if err := s.Subscribe(t.Context(), projectstate.Subscription{ProjectID: "project", AgentID: "reader", Sections: []string{"all"}, WakeRef: "reader-wake"}); err != nil {
		t.Fatal(err)
	}
	return s, path
}

func writeStateWakeChange(t *testing.T, s *projectstate.Store) {
	t.Helper()
	_, _, err := s.PutSection(t.Context(), projectstate.PutRequest{ProjectID: "project", Section: "state", Actor: "writer", Body: "private body never posted", Summary: "private summary never posted"})
	if err != nil {
		t.Fatal(err)
	}
}

func TestStateWakePayloadContentFree(t *testing.T) {
	payloads := make(chan []byte, 1)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Automation-Key") != "private-wake-key-fixture" || r.Header.Get("Authorization") != "Bearer " + "private-wake-key-fixture" {
			t.Error("wake key headers missing")
		}
		body, _ := io.ReadAll(r.Body)
		payloads <- body
		w.WriteHeader(http.StatusNoContent)
	}))
	defer endpoint.Close()
	s, _ := stateWakeFixture(t)
	wakePath := filepath.Join(t.TempDir(), "wake-urls.json")
	writeStateWakeFile(t, wakePath, endpoint.URL)
	stop, err := StartStateNotifier(t.Context(), s, wakePath, projectstate.NotifyOptions{PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	writeStateWakeChange(t, s)
	select {
	case body := <-payloads:
		var got map[string]json.RawMessage
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		want := []string{"type", "project_id", "version", "sections", "agent_id", "summary_sha256", "message_id"}
		if len(got) != len(want) {
			t.Fatalf("unexpected payload fields: %s", body)
		}
		for _, key := range want {
			if _, ok := got[key]; !ok {
				t.Errorf("missing %s", key)
			}
		}
		if string(got["type"]) != `"eyrie.state_changed"` || string(got["project_id"]) != `"project"` || string(got["agent_id"]) != `"writer"` || string(got["version"]) != "1" {
			t.Fatalf("wrong payload identity: %s", body)
		}
		var sections []string
		if json.Unmarshal(got["sections"], &sections) != nil || !reflect.DeepEqual(sections, []string{"state"}) {
			t.Fatalf("unexpected sections: %s", body)
		}
		for _, private := range []string{"private body", "private summary", "private-wake-key-fixture", endpoint.URL} {
			if bytes.Contains(body, []byte(private)) {
				t.Fatal("wake payload contains private content")
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no state wake")
	}
}

func TestStateWakeNoRedirect(t *testing.T) {
	var redirected atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected.Add(1) }))
	defer target.Close()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer endpoint.Close()
	path := filepath.Join(t.TempDir(), "wake-urls.json")
	writeStateWakeFile(t, path, endpoint.URL)
	sender, err := LoadStateWakeSender(path)
	if err != nil {
		t.Fatal(err)
	}
	err = sender.SendStateWake(t.Context(), "reader-wake", projectstate.StateWakePayload{Type: "eyrie.state_changed", MessageID: "same-message"})
	if !errors.Is(err, errRedirect) || redirected.Load() != 0 {
		t.Fatalf("redirect handling: err=%v, target requests=%d", err, redirected.Load())
	}
}

func TestStateWakeRefFileHygiene(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "wake-urls.json")
		writeStateWakeFile(t, path, "https://example.invalid/private")
		if _, err := LoadStateWakeSender(path); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()
		path, target := filepath.Join(dir, "wake-urls.json"), filepath.Join(dir, "target")
		writeStateWakeFile(t, target, "https://example.invalid/private")
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadStateWakeSender(path); !errors.Is(err, ErrStateWakeFile) {
			t.Fatalf("symlink accepted: %v", err)
		}
	})
	for _, mode := range []os.FileMode{0o640, 0o604, 0o660, 0o644, 0o700} {
		t.Run(mode.String(), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "wake-urls.json")
			writeStateWakeFile(t, path, "https://example.invalid/private")
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadStateWakeSender(path); !errors.Is(err, ErrStateWakeFile) {
				t.Fatalf("unsafe permissions accepted: %v", err)
			}
		})
	}
	t.Run("owner", func(t *testing.T) {
		uid := uint32(os.Getuid())
		st := unix.Stat_t{Mode: unix.S_IFREG | 0o600, Uid: uid + 1}
		if stateWakeFileSecure(&st, uid) {
			t.Fatal("another user's private file accepted")
		}
	})
	for _, endpoint := range []string{"http://example.invalid/wake", "http://localhost/wake", "ftp://127.0.0.1/wake", "https://user:password@example.invalid/wake", "https://example.invalid/wake#fragment", "http://127.0.0.1.example.invalid/wake", "https://example.invalid:65536/wake", "https://example.invalid:/wake"} {
		t.Run(endpoint, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "wake-urls.json")
			writeStateWakeFile(t, path, endpoint)
			if _, err := LoadStateWakeSender(path); !errors.Is(err, ErrStateWakeFile) {
				t.Fatalf("unsafe URL accepted: %v", err)
			}
		})
	}
	for _, endpoint := range []string{"http://127.0.0.1:8080/wake", "http://[::1]:8080/wake", "https://example.invalid/wake"} {
		if !validStateWakeEndpoint(stateWakeEndpoint{URL: endpoint, Key: "fixture-key"}) {
			t.Error("safe endpoint rejected")
		}
	}
	for _, body := range []string{`null`, `[]`, `{"reader-wake":{"url":"https://example.invalid","key":"fixture","key":"second"}}`, `{"reader-wake":{"url":"https://example.invalid","URL":"https://example.invalid","key":"fixture"}}`, `{"reader-wake":{"url":"https://example.invalid","key":"fixture","extra":true}}`, `{"reader-wake":{"url":"https://example.invalid","key":"fixture"},"reader-wake":{"url":"https://example.invalid","key":"fixture"}}`, `{} {}`, `{"https://bad-ref":{"url":"https://example.invalid","key":"fixture"}}`} {
		path := filepath.Join(t.TempDir(), "wake-urls.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadStateWakeSender(path); !errors.Is(err, ErrStateWakeFile) {
			t.Fatalf("malformed file accepted: %v", err)
		}
	}
}

func TestStateWakeWithinSeconds(t *testing.T) {
	woken := make(chan struct{}, 1)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case woken <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer endpoint.Close()
	s, _ := stateWakeFixture(t)
	path := filepath.Join(t.TempDir(), "wake-urls.json")
	writeStateWakeFile(t, path, endpoint.URL)
	stop, err := StartStateNotifier(t.Context(), s, path, projectstate.NotifyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	start := time.Now()
	writeStateWakeChange(t, s)
	select {
	case <-woken:
		if time.Since(start) >= 5*time.Second {
			t.Fatal("wake took five seconds or more")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("state write did not wake subscriber within five seconds")
	}
}

func TestStateNotifierOffWithoutWakeFile(t *testing.T) {
	s, _ := stateWakeFixture(t)
	stop, err := StartStateNotifier(t.Context(), s, filepath.Join(t.TempDir(), "missing.json"), projectstate.NotifyOptions{PollInterval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	writeStateWakeChange(t, s)
	time.Sleep(30 * time.Millisecond)
	pending, err := s.Pending(t.Context(), 0)
	if err != nil || len(pending) != 1 {
		t.Fatalf("disabled notifier consumed outbox: pending=%d, err=%v", len(pending), err)
	}
}

func TestStateWakeURLNeverLeaks(t *testing.T) {
	const marker = "PRIVATE-URL-QUERY-FIXTURE"
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, marker+" private-wake-key-fixture")
	}))
	defer endpoint.Close()
	s, dbPath := stateWakeFixture(t)
	path := filepath.Join(t.TempDir(), "wake-urls.json")
	writeStateWakeFile(t, path, endpoint.URL+"/"+marker+"?key="+marker)
	var logs bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(oldLogger)
	stop, err := StartStateNotifier(t.Context(), s, path, projectstate.NotifyOptions{PollInterval: time.Millisecond, RetryDelays: []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	writeStateWakeChange(t, s)
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, err := s.NotifyStatus(t.Context(), "project")
		if err != nil {
			stop()
			t.Fatal(err)
		}
		if len(status.Failed) != 0 {
			encoded, _ := json.Marshal(status)
			if bytes.Contains(encoded, []byte(marker)) || bytes.Contains(encoded, []byte("private-wake-key-fixture")) {
				t.Fatal("notification status leaks wake endpoint")
			}
			break
		}
		if time.Now().After(deadline) {
			stop()
			t.Fatal("failed notification was not finalized")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	for _, file := range []string{dbPath, dbPath + "-wal"} {
		data, err := os.ReadFile(file)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, private := range []string{endpoint.URL, marker, "private-wake-key-fixture"} {
			if bytes.Contains(data, []byte(private)) {
				t.Fatal("database contains wake URL or key")
			}
		}
	}
	if strings.Contains(logs.String(), marker) || strings.Contains(logs.String(), endpoint.URL) || strings.Contains(logs.String(), "private-wake-key-fixture") {
		t.Fatal("logs contain wake URL or key")
	}
	sender, err := LoadStateWakeSender(path)
	if err != nil {
		t.Fatal(err)
	}
	err = sender.SendStateWake(context.Background(), "reader-wake", projectstate.StateWakePayload{})
	if err == nil || strings.Contains(err.Error(), marker) || strings.Contains(err.Error(), endpoint.URL) || strings.Contains(err.Error(), "private-wake-key-fixture") {
		t.Fatal("wake error contains private endpoint information")
	}
}
