package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/bridge"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/mailbox"
)

// This stdio fixture holds the turn open until turn/interrupt. It uses only
// shell builtins and cannot invoke Codex, tools, or any service.
const codexMailboxStopFixture = `#!/bin/sh
while IFS= read -r line; do
    case "$line" in *'"id":'*) ;; *) continue ;; esac
    id=${line#*\"id\":}
    id=${id%%,*}
    case "$line" in
        *'"method":"thread/start"'*) result='{"thread":{"id":"fixture-thread"}}' ;;
        *'"method":"turn/start"'*) result='{"turn":{"id":"fixture-turn"}}' ;;
        *'"method":"turn/interrupt"'*)
            printf '%s\n' "$line" > "$EYRIE_CODEX_INTERRUPT_FIXTURE"
            printf '{"id":%s,"result":{}}\n' "$id"
            printf '%s\n' '{"method":"turn/completed","params":{"threadId":"fixture-thread","turn":{"id":"fixture-turn","status":"interrupted"}}}'
            ;;
        *) result='{}' ;;
    esac
    case "$line" in
        *'"method":"turn/interrupt"'*) ;;
        *) printf '{"id":%s,"result":%s}\n' "$id" "$result" ;;
    esac
done
`

func TestCodexStopReachesInFlightMailboxTurn(t *testing.T) {
	for _, route := range []string{"agents", "instances"} {
		for _, availability := range []string{"available", "removed"} {
			t.Run(route+"/"+availability, func(t *testing.T) {
				s, inst := codexHandlerFixture(t, instance.StatusRunning)
				s.mux.HandleFunc("POST /api/instances/{id}/{action}", s.handleInstanceAction)
				bin := os.Getenv("EYRIE_CODEX_BINARY")
				if err := os.WriteFile(bin, []byte(codexMailboxStopFixture), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(filepath.Dir(inst.ConfigPath), "workspace"), 0o700); err != nil {
					t.Fatal(err)
				}
				interruptPath := filepath.Join(t.TempDir(), "interrupt.json")
				t.Setenv("EYRIE_CODEX_INTERRUPT_FIXTURE", interruptPath)
				a, err := s.MailboxTarget(t.Context(), inst.Name)
				if err != nil {
					t.Fatal(err)
				}
				// Bound and cancel only this fixture process, including on failure.
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				ch, err := a.StreamMailboxAttempt(ctx, "fixture work", "mailbox", "stop-"+route+"-"+availability)
				if err != nil {
					t.Fatal(err)
				}
				streamDone := make(chan struct{})
				var events []adapter.ChatEvent
				go func() {
					defer close(streamDone)
					for event := range ch {
						events = append(events, event)
					}
				}()
				t.Cleanup(func() {
					cancel()
					select {
					case <-streamDone:
					case <-time.After(5 * time.Second):
						t.Error("fixture stream did not end after cancellation")
					}
				})
				st, err := a.Status(t.Context())
				if err != nil || st.BusyState != "busy" {
					t.Fatalf("mailbox turn not active: %+v %v", st, err)
				}
				if availability == "removed" {
					if err := os.Remove(bin); err != nil {
						t.Fatal(err)
					}
				}
				path := "/api/agents/" + inst.Name + "/stop"
				if route == "instances" {
					path = "/api/instances/" + inst.ID + "/stop"
				}
				w := httptest.NewRecorder()
				s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
				if w.Code != http.StatusOK {
					t.Fatalf("stop: HTTP %d %s", w.Code, w.Body.String())
				}
				data, err := os.ReadFile(interruptPath)
				if err != nil {
					t.Fatalf("stop did not send turn/interrupt to the mailbox turn: %v", err)
				}
				var request struct {
					Method string
					Params struct{ ThreadID, TurnID string }
				}
				if err := json.Unmarshal(data, &request); err != nil || request.Method != "turn/interrupt" ||
					request.Params.ThreadID != "fixture-thread" || request.Params.TurnID != "fixture-turn" {
					t.Fatalf("wrong interrupt target: %s %v", data, err)
				}
				select {
				case <-streamDone:
					if len(events) == 0 || events[len(events)-1].Type != "error" {
						t.Fatalf("interrupted mailbox turn did not end in error: %+v", events)
					}
				case <-ctx.Done():
					t.Fatal("stop left mailbox turn in flight")
				}
				st, err = a.Status(t.Context())
				if err != nil || st.BusyState != "idle" {
					t.Fatalf("stopped mailbox run remains registered: %+v %v", st, err)
				}
				if availability == "removed" {
					if err := os.WriteFile(bin, []byte(codexMailboxStopFixture), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				assertCodexHandlerLifecycle(t, s, inst, instance.StatusStopped)
			})
		}
	}
}

// Port of the round-6 interactive probe: chat and project wake keep an adapter
// resolved before Stop, then try to register a turn after Stop has returned.
func TestProbeEYD1R6InteractiveTurnAfterStop(t *testing.T) {
	for _, route := range []string{"agents", "instances"} {
		for _, entry := range []string{"chat", "project"} {
			t.Run(route+"/"+entry, func(t *testing.T) {
				s, inst := codexHandlerFixture(t, instance.StatusRunning)
				s.mux.HandleFunc("POST /api/instances/{id}/{action}", s.handleInstanceAction)
				if err := os.WriteFile(os.Getenv("EYRIE_CODEX_BINARY"), []byte(codexMailboxStopFixture), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(filepath.Dir(inst.ConfigPath), "workspace"), 0o700); err != nil {
					t.Fatal(err)
				}
				a, err := s.findAgent(t.Context(), inst.Name)
				if err != nil {
					t.Fatal(err)
				}
				path := "/api/agents/" + inst.Name + "/stop"
				if route == "instances" {
					path = "/api/instances/" + inst.ID + "/stop"
				}
				w := httptest.NewRecorder()
				s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
				if w.Code != http.StatusOK {
					t.Fatalf("stop: HTTP %d %s", w.Code, w.Body.String())
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				var ch <-chan adapter.ChatEvent
				if entry == "project" {
					ch, err = sendWithContext(ctx, a, adapter.ContextMessage{Delta: "fixture work", Full: "fixture context"}, "project-session")
				} else {
					ch, err = a.StreamMessage(ctx, "fixture work", "chat-session")
				}
				// Reap any incorrectly accepted fixture before reporting failure.
				if ch != nil {
					cancel()
					for range ch {
					}
				}
				if ch != nil || !errors.Is(err, adapter.ErrMailboxStopped) {
					t.Fatalf("interactive turn accepted after Stop: stream=%v err=%v", ch != nil, err)
				}
				st, err := a.Status(t.Context())
				if err != nil || st.BusyState != "idle" {
					t.Fatalf("stopped agent became busy: %+v %v", st, err)
				}
				assertCodexHandlerLifecycle(t, s, inst, instance.StatusStopped)
			})
		}
	}
}

type codexMailboxStopDispatch struct {
	bridge.MailboxAgent
	result chan error
}

func (a *codexMailboxStopDispatch) StreamMailboxAttempt(ctx context.Context, message, session, attempt string) (<-chan adapter.ChatEvent, error) {
	ch, err := a.MailboxAgent.StreamMailboxAttempt(ctx, message, session, attempt)
	a.result <- err
	return ch, err
}

// Port of the round-5 probe: Stop completes after the final lifecycle resolve,
// before the real adapter registers its turn. Entering the streaming method is
// allowed; accepting a turn or consuming a delivery attempt is not.
func TestProbeEYD1R5StopAfterFinalResolve(t *testing.T) {
	for _, route := range []string{"agents", "instances"} {
		t.Run(route, func(t *testing.T) {
			s, inst := codexHandlerFixture(t, instance.StatusRunning)
			s.mux.HandleFunc("POST /api/instances/{id}/{action}", s.handleInstanceAction)
			if err := os.WriteFile(os.Getenv("EYRIE_CODEX_BINARY"), []byte(codexMailboxStopFixture), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(filepath.Dir(inst.ConfigPath), "workspace"), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("EYRIE_CODEX_INTERRUPT_FIXTURE", filepath.Join(t.TempDir(), "interrupt.json"))
			queue, err := mailbox.Open(filepath.Join(t.TempDir(), "mailbox.db"), mailbox.Options{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = queue.Close() })
			content, _ := json.Marshal([]string{inst.Name, "fixture-sender", "mailbox", "fixture work"})
			hash := sha256.Sum256(content)
			body, _ := json.Marshal(map[string]string{"session_key": "mailbox", "text": "fixture work", "content_sha256": hex.EncodeToString(hash[:])})
			if _, _, err := queue.Enqueue(t.Context(), "r5-work", inst.Name, "fixture-sender", string(body)); err != nil {
				t.Fatal(err)
			}
			path := "/api/agents/" + inst.Name + "/stop"
			if route == "instances" {
				path = "/api/instances/" + inst.ID + "/stop"
			}
			calls := 0
			stopped := make(chan *httptest.ResponseRecorder, 1)
			dispatched := make(chan error, 1)
			worker := bridge.NewMailboxIngress(queue, func(ctx context.Context, name string) (bridge.MailboxAgent, error) {
				a, err := s.MailboxTarget(ctx, name)
				if err != nil {
					return nil, err
				}
				calls++
				if calls == 3 {
					w := httptest.NewRecorder()
					s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
					stopped <- w
				}
				return &codexMailboxStopDispatch{MailboxAgent: a, result: dispatched}, nil
			})
			t.Cleanup(worker.Close)
			worker.Start()
			select {
			case w := <-stopped:
				if w.Code != http.StatusOK {
					t.Fatalf("stop: HTTP %d %s", w.Code, w.Body.String())
				}
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not reach the final resolve")
			}
			select {
			case err := <-dispatched:
				if !errors.Is(err, adapter.ErrMailboxStopped) {
					t.Fatalf("mailbox turn accepted after Stop: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not attempt dispatch")
			}
			worker.Close()
			msg, err := queue.Get(t.Context(), "r5-work")
			if err != nil || msg.State != mailbox.Queued || msg.Attempts != 0 {
				t.Fatalf("stopped delivery was not deferred: %+v %v", msg, err)
			}
			assertCodexHandlerLifecycle(t, s, inst, instance.StatusStopped)
			startPath := "/api/agents/" + inst.Name + "/start"
			if route == "instances" {
				startPath = "/api/instances/" + inst.ID + "/start"
			}
			w := httptest.NewRecorder()
			s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, startPath, nil))
			if w.Code != http.StatusOK {
				t.Fatalf("explicit start: HTTP %d %s", w.Code, w.Body.String())
			}
			assertCodexHandlerLifecycle(t, s, inst, instance.StatusRunning)
			worker = bridge.NewMailboxIngress(queue, func(ctx context.Context, name string) (bridge.MailboxAgent, error) {
				a, err := s.MailboxTarget(ctx, name)
				if err != nil {
					return nil, err
				}
				return &codexMailboxStopDispatch{MailboxAgent: a, result: dispatched}, nil
			})
			t.Cleanup(worker.Close)
			worker.Start()
			select {
			case err := <-dispatched:
				if err != nil {
					t.Fatalf("explicit start did not permit queued delivery: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not dispatch after explicit start")
			}
			worker.Close()
			msg, err = queue.Get(t.Context(), "r5-work")
			if err != nil || msg.Attempts != 1 {
				t.Fatalf("explicit start did not dispatch exactly once: %+v %v", msg, err)
			}
		})
	}
}

// Use the real adapter's health and busy checks, but count dispatch without
// launching a process. The active-turn interruption fixture above covers Stop
// after dispatch; this fixture covers Stop before the worker claims the work.
type codexMailboxDispatchFixture struct {
	bridge.MailboxAgent
	calls *atomic.Int32
	sent  chan struct{}
}

func (a *codexMailboxDispatchFixture) StreamMailboxAttempt(context.Context, string, string, string) (<-chan adapter.ChatEvent, error) {
	a.calls.Add(1)
	a.sent <- struct{}{}
	ch := make(chan adapter.ChatEvent, 1)
	ch <- adapter.ChatEvent{Type: "done"}
	close(ch)
	return ch, nil
}

func TestCodexStopBetweenResolveAndDispatch(t *testing.T) {
	for _, route := range []string{"agents", "instances"} {
		t.Run(route, func(t *testing.T) {
			s, inst := codexHandlerFixture(t, instance.StatusRunning)
			s.mux.HandleFunc("POST /api/instances/{id}/{action}", s.handleInstanceAction)
			queue, err := mailbox.Open(filepath.Join(t.TempDir(), "mailbox.db"), mailbox.Options{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = queue.Close() })
			content, _ := json.Marshal([]string{inst.Name, "fixture-sender", "mailbox", "fixture work"})
			hash := sha256.Sum256(content)
			body, _ := json.Marshal(map[string]string{"session_key": "mailbox", "text": "fixture work", "content_sha256": hex.EncodeToString(hash[:])})
			if _, _, err := queue.Enqueue(t.Context(), "held-work", inst.Name, "fixture-sender", string(body)); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			sent := make(chan struct{}, 4)
			stoppedScans := make(chan struct{}, 4)
			stopResult := make(chan *httptest.ResponseRecorder, 1)
			path := "/api/agents/" + inst.Name + "/"
			if route == "instances" {
				path = "/api/instances/" + inst.ID + "/"
			}
			first := true
			worker := bridge.NewMailboxIngress(queue, func(ctx context.Context, name string) (bridge.MailboxAgent, error) {
				a, err := s.MailboxTarget(ctx, name)
				if first {
					first = false
					// Stop after resolving the running adapter, then return that
					// stale adapter to the worker exactly as in the probe.
					w := httptest.NewRecorder()
					s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path+"stop", nil))
					stopResult <- w
				} else if err != nil {
					stoppedScans <- struct{}{}
				}
				if err != nil {
					return nil, err
				}
				return &codexMailboxDispatchFixture{MailboxAgent: a, calls: &calls, sent: sent}, nil
			})
			t.Cleanup(worker.Close)
			worker.Start()
			select {
			case w := <-stopResult:
				if w.Code != http.StatusOK {
					t.Fatalf("stop: HTTP %d %s", w.Code, w.Body.String())
				}
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not resolve fixture")
			}
			for range 2 {
				select {
				case <-stoppedScans:
				case <-sent:
					t.Fatal("worker dispatched after Stop returned success")
				case <-time.After(5 * time.Second):
					t.Fatal("worker did not recheck stopped lifecycle")
				}
			}
			worker.Close()
			msg, err := queue.Get(t.Context(), "held-work")
			if err != nil || msg.State != mailbox.Queued || msg.Attempts != 0 || calls.Load() != 0 {
				t.Fatalf("stopped fixture dispatched: %+v %v calls=%d", msg, err, calls.Load())
			}
			assertCodexHandlerLifecycle(t, s, inst, instance.StatusStopped)
			w := httptest.NewRecorder()
			s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path+"start", nil))
			if w.Code != http.StatusOK {
				t.Fatalf("explicit start: HTTP %d %s", w.Code, w.Body.String())
			}
			assertCodexHandlerLifecycle(t, s, inst, instance.StatusRunning)
			worker = bridge.NewMailboxIngress(queue, func(ctx context.Context, name string) (bridge.MailboxAgent, error) {
				a, err := s.MailboxTarget(ctx, name)
				return &codexMailboxDispatchFixture{MailboxAgent: a, calls: &calls, sent: sent}, err
			})
			t.Cleanup(worker.Close)
			worker.Start()
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				msg, err = queue.Get(t.Context(), "held-work")
				if err == nil && msg.State == mailbox.Handled {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			worker.Close()
			if err != nil || msg.State != mailbox.Handled || msg.Attempts != 1 || calls.Load() != 1 {
				t.Fatalf("explicit start did not dispatch once: %+v %v calls=%d", msg, err, calls.Load())
			}
		})
	}
}
