package server

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Real HTTP connections over net.Pipe exercise active streams without sockets.
type workerPipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *workerPipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}
func (l *workerPipeListener) Close() error   { l.once.Do(func() { close(l.closed) }); return nil }
func (l *workerPipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func serveWorkerPipeFixture(t *testing.T, s *Server) (*workerPipeListener, <-chan error) {
	t.Helper()
	listener := &workerPipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- s.serveHTTP(listener) }()
	t.Cleanup(func() {
		listener.Close()
		s.httpCancel()
		s.server.Close()
	})
	return listener, done
}

func openWorkerPipeStream(t *testing.T, l *workerPipeListener, path string) *http.Response {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { client.Close(); server.Close() })
	if err := client.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	select {
	case l.conns <- server:
	case <-time.After(time.Second):
		t.Fatal("HTTP server did not accept fixture")
	}
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := req.Write(client); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(client), req)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream response = %d", response.StatusCode)
	}
	// Consume the entire initial frame so the handler can wait for events.
	reader := bufio.NewReader(response.Body)
	line, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(line, `"type":"connected"`) {
		t.Fatalf("initial SSE = %q, %v", line, err)
	}
	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	return response
}

func TestCodexWorkerShutdownTerminatesOpenEventStreams(t *testing.T) {
	s, dir, workspace := workerServerFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "hang"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if w := workerPost(t, s, context.Background(), workspace, "live"); w.Code != http.StatusAccepted {
		t.Fatal(w.Body)
	}
	deadline := time.Now().Add(time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "child")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake worker did not launch")
		}
		time.Sleep(time.Millisecond)
	}
	listener, serveDone := serveWorkerPipeFixture(t, s)
	responses := []*http.Response{
		openWorkerPipeStream(t, listener, "/api/projects/fixture/events"),
		openWorkerPipeStream(t, listener, "/api/chief/events"),
	}
	drained := make(chan error, len(responses))
	for _, response := range responses {
		go func() { _, err := io.Copy(io.Discard, response.Body); response.Body.Close(); drained <- err }()
	}
	// The listener closes while both clients remain connected. Exercise the
	// same post-Serve cleanup used by Start, with context.Background().
	listener.Close()
	select {
	case err := <-serveDone:
		if !errors.Is(err, net.ErrClosed) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Serve cleanup = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("open event streams held post-Serve cleanup")
	}
	for range responses {
		select {
		case err := <-drained:
			if err != nil {
				t.Fatalf("SSE termination = %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("event stream did not terminate")
		}
	}
	job := waitWorkerJob(t, s, "live")
	if !job.exitConfirmed {
		t.Fatal("HTTP cleanup returned before verified worker exit")
	}
	s.events.mu.RLock()
	subscribers := len(s.events.subs)
	s.events.mu.RUnlock()
	if subscribers != 0 {
		t.Fatal("shutdown retained event subscriptions")
	}
	restored := &Server{}
	if err := restored.initCodexWorkers(filepath.Join(dir, "workers.db")); err != nil {
		t.Fatal(err)
	}
	defer restored.codexWorkerStore.close()
	if !restored.codexWorkers["live"].exitConfirmed {
		t.Fatal("shutdown lost terminal outcome")
	}
}

func TestCodexWorkerShutdownBoundsUnresponsiveHTTPHandler(t *testing.T) {
	s, dir, _ := workerServerFixture(t)
	release, entered, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(release)
	s.mux.HandleFunc("GET /stalled", func(w http.ResponseWriter, r *http.Request) {
		defer close(exited)
		sse, _ := NewSSEWriter(w)
		_ = sse.WriteEvent(map[string]string{"type": "connected"})
		close(entered)
		<-release // Fixture deliberately ignores request cancellation.
	})
	listener, serveDone := serveWorkerPipeFixture(t, s)
	response := openWorkerPipeStream(t, listener, "/stalled")
	<-entered
	defer response.Body.Close()
	started := time.Now()
	// Start calls post-Serve cleanup with Background. A handler that ignores
	// cancellation must still let that path return within the HTTP budget.
	listener.Close()
	select {
	case err := <-serveDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("bounded HTTP cleanup = %v", err)
		}
	case <-time.After(7 * time.Second):
		t.Fatal("background HTTP cleanup was unbounded")
	}
	if time.Since(started) > 6*time.Second {
		t.Fatal("HTTP cleanup exceeded its five-second budget")
	}
	if _, err := io.ReadAll(response.Body); err == nil {
		t.Fatal("timed-out HTTP connection remained open")
	}
	restored := &Server{}
	if err := restored.initCodexWorkers(filepath.Join(dir, "workers.db")); err != nil {
		t.Fatal("verified workers retained ownership after HTTP close:", err)
	}
	defer restored.codexWorkerStore.close()
	// The handler remains blocked; connection cleanup, not its cooperation,
	// let shutdown finish. Cleanup releases it after the assertions.
	select {
	case <-exited:
		t.Fatal("fixture handler ended before release")
	default:
	}
}
