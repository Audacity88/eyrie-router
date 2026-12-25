package bridge

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/projectstate"
)

// Small socket windows make stalled writes reproducible without relying on the
// host's autotuned multi-megabyte send and receive buffers.
type smallSendListener struct{ net.Listener }

func (l smallSendListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		err = c.(*net.TCPConn).SetWriteBuffer(4096)
		if err != nil {
			_ = c.Close()
		}
	}
	return c, err
}

func responseSocketServer(t *testing.T, s *Server) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(s.Handler())
	ts.Listener = smallSendListener{ts.Listener}
	ts.Config.ReadTimeout = s.http.ReadTimeout
	ts.Config.ReadHeaderTimeout = s.http.ReadHeaderTimeout
	ts.Config.WriteTimeout = s.http.WriteTimeout
	ts.Config.IdleTimeout = s.http.IdleTimeout
	ts.Config.MaxHeaderBytes = s.http.MaxHeaderBytes
	ts.Config.ConnState = s.http.ConnState
	ts.Start()
	t.Cleanup(ts.Close)
	return ts
}

func largeResponseProject(t *testing.T, f *stateFixture) {
	t.Helper()
	for i := 1; i <= 8; i++ {
		_, _, err := f.store.PutSection(context.Background(), projectstate.PutRequest{
			ProjectID: stateTestProject, Section: fmt.Sprintf("state/%d", i),
			Actor: "dan", Summary: "large response", Body: strings.Repeat("<", 32768),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func slowResponse(t *testing.T, ts *httptest.Server, key string) (net.Conn, *http.Response) {
	t.Helper()
	c, resp := pendingResponse(t, ts, stateProjectPath, key)
	if resp.StatusCode != 200 {
		t.Fatalf("slow reader status %d", resp.StatusCode)
	}
	return c, resp
}

func pendingResponse(t *testing.T, ts *httptest.Server, path, key string) (net.Conn, *http.Response) {
	t.Helper()
	d := net.Dialer{Timeout: time.Second, Control: func(_, _ string, raw syscall.RawConn) error {
		var sockErr error
		err := raw.Control(func(fd uintptr) {
			sockErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 1024)
		})
		if err != nil {
			return err
		}
		return sockErr
	}}
	c, err := d.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(12 * time.Second))
	if _, err := fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: test\r\nAuthorization: Bearer %s\r\n\r\n", path, key); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReaderSize(c, 1024), nil)
	if err != nil {
		t.Fatal(err)
	}
	return c, resp
}

func (w slotCheckingWriter) WriteHeader(status int) {
	if w.slots.occupied(true)+w.slots.occupied(false) != 0 {
		w.t.Error("response headers written with a slot held")
	}
	w.ResponseRecorder.WriteHeader(status)
}

func (w slotCheckingWriter) Write(body []byte) (int, error) {
	if w.slots.occupied(true)+w.slots.occupied(false) != 0 {
		w.t.Error("response body written with a slot held")
	}
	return w.ResponseRecorder.Write(body)
}

func TestStateResponsesReleaseSlotsIncludingErrors(t *testing.T) {
	for _, tc := range []struct{ method, path, body string }{
		{"GET", stateProjectPath, ""},
		{"POST", stateProjectPath + "/open_items", `{"text":"buffered write"}`},
		{"POST", stateProjectPath + "/decisions", `{"text":"buffered proposal"}`},
		{"POST", stateProjectPath + "/open_items", `{"text":"bad\nline"}`},
		{"POST", stateProjectPath + "/open_items", `{"unexpected":true}`},
		{"POST", stateProjectPath + "/decisions/missing/apply-decided", `{"approval_id":"missing"}`},
		{"GET", stateProjectPath + "/missing", ""},
	} {
		t.Run(tc.method+tc.path+tc.body, func(t *testing.T) {
			f := newStateFixture(t)
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			r.Header.Set("Authorization", "Bearer "+f.reader)
			w := slotCheckingWriter{httptest.NewRecorder(), t, f.srv.slots}
			f.srv.Handler().ServeHTTP(w, r)
		})
	}
}

func TestStateResponseCeilingFailsClosed(t *testing.T) {
	f := newStateFixture(t)
	f.srv.responseLimit = 100
	w := f.do(t, "GET", stateProjectPath, f.reader, "")
	stateWantStatus(t, w, 500)
	if w.Body.String() != "{\"error\":\"internal\"}\n" || w.Header().Get("ETag") != "" {
		t.Fatalf("oversized response leaked body or metadata: %s", w.Body.String())
	}
	buffer := newBufferedResponse(4)
	_, _ = buffer.Write([]byte("123"))
	if _, err := buffer.Write([]byte("45")); err == nil || buffer.body.Len() != 0 {
		t.Fatal("overflow did not discard the partial response")
	}
}

func assertQueuedStateRead(t *testing.T, f *stateFixture, path, key string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := httptest.NewRequest("GET", path, nil).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		f.srv.Handler().ServeHTTP(w, r)
		close(done)
	}()
	until := time.Now().Add(time.Second)
	for {
		f.srv.slots.mu.Lock()
		queued := len(f.srv.slots.queues[0])
		f.srv.slots.mu.Unlock()
		if queued != 0 {
			break
		}
		if time.Now().After(until) {
			t.Fatal("read did not queue behind the full pool")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
		stateWantStatus(t, w, 503)
	case <-time.After(time.Second):
		t.Fatal("canceled queued read did not finish")
	}
}

func waitResponseBudget(t *testing.T, b *responseBudget, want int) {
	t.Helper()
	until := time.Now().Add(3 * time.Second)
	for {
		used, pending := b.snapshot()
		if used == want {
			if want == 0 && len(pending) != 0 {
				t.Fatalf("zero bytes with pending principals: %v", pending)
			}
			return
		}
		if time.Now().After(until) {
			t.Fatalf("reserved %d bytes, want %d; pending %v", used, want, pending)
		}
		time.Sleep(time.Millisecond)
	}
}

// Monitor concurrently with serialization and socket writes, including refused
// growth and release. No reservation may overshoot even transiently.
func monitorResponseBudget(t *testing.T, b *responseBudget) func() {
	t.Helper()
	stop, done := make(chan struct{}), make(chan struct{})
	var invalid atomic.Bool
	check := func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		for i, used := range b.used {
			if used < 0 || used > b.limits[i] {
				invalid.Store(true)
			}
		}
		for _, n := range b.principals {
			if n < 1 || n > maxPendingPerPrincipal {
				invalid.Store(true)
			}
		}
	}
	go func() {
		defer close(done)
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			check()
			select {
			case <-stop:
				return
			case <-tick.C:
			}
		}
	}()
	return func() {
		close(stop)
		<-done
		check()
		if invalid.Load() {
			t.Error("response budget or principal cap exceeded, or double release")
		}
	}
}

func expectResponseBusy(t *testing.T, resp *http.Response) {
	t.Helper()
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "1" || string(body) != "{\"error\":\"busy\"}\n" {
		t.Fatalf("budget refusal: status=%d retry=%q body=%q", resp.StatusCode, resp.Header.Get("Retry-After"), body)
	}
	if resp.Header.Get("ETag") != "" {
		t.Error("refused response leaked record metadata")
	}
}

func TestBufferedResponseBudgetCollusion(t *testing.T) {
	f := newStateFixture(t)
	largeResponseProject(t, f)
	const smallProject = "small-project"
	if _, err := f.store.CreateProject(context.Background(), smallProject, "Small", "dan"); err != nil {
		t.Fatal(err)
	}
	// Measure capacity with the same real serialization as the attack. The test
	// budget fits five large responses, rather than production's 96 MiB.
	large := f.do(t, "GET", stateProjectPath, f.owner, "")
	stateWantStatus(t, large, 200)
	capacity := (large.Body.Len() + bufferChunkBytes - 1) / bufferChunkBytes * bufferChunkBytes
	f.srv.responses.limits[agentResponsePool] = 5 * capacity
	f.srv.responses.limits[chiefResponsePool] = capacity
	f.srv.responses.limits[smallResponsePool] = 2 * bufferChunkBytes
	f.srv.stateWriteTimeout = 8 * time.Second
	// A real chief read on its own authenticated route.
	fsys, errs := NewFS(map[string]string{"test": t.TempDir()}, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	defer fsys.Close()
	f.srv.fs = fsys
	defer monitorResponseBudget(t, f.srv.responses)()
	ts := responseSocketServer(t, f.srv)
	var err error
	keys := make([]string, 3)
	for i := range keys {
		keys[i], err = f.store.RegisterAgent(context.Background(), fmt.Sprintf("colluder-%d", i))
		if err != nil {
			t.Fatal(err)
		}
	}
	var held []net.Conn
	accepted, refused := 0, 0
	client := &http.Client{Timeout: 2 * time.Second}
	// Pace on headers, exactly the exploit that escaped the handler-slot cap.
	for round := 0; round < 3; round++ {
		for _, key := range keys {
			c, resp := pendingResponse(t, ts, stateProjectPath, key)
			if resp.StatusCode == 200 {
				accepted++
				held = append(held, c)
			} else {
				refused++
				expectResponseBusy(t, resp)
				_ = c.Close()
			}
			used, pending := f.srv.responses.snapshot()
			if used > 5*capacity || len(pending) > 3 {
				t.Fatalf("attack reservation %d, pending %v", used, pending)
			}
			fairnessGET(t, client, ts.URL, stateProjectPath+"/version", f.reader)
			fairnessGET(t, client, ts.URL, stateProjectsPath+"/"+smallProject, f.reader)
			fairnessGET(t, client, ts.URL, "/bridge/v1/fs/roots", testToken)
		}
	}
	if accepted != 5 || refused != 4 {
		t.Fatalf("paced attack accepted=%d refused=%d, want 5 and 4", accepted, refused)
	}
	waitResponseBudget(t, f.srv.responses, 5*capacity)
	// Even a fresh principal cannot borrow the chief or small-response reserves
	// for a large reply when the general pool is full.
	c, resp := pendingResponse(t, ts, stateProjectPath, f.reader)
	expectResponseBusy(t, resp)
	_ = c.Close()
	for _, c := range held {
		_ = c.Close()
	}
	waitResponseBudget(t, f.srv.responses, 0)
}

func TestBufferedResponsePerPrincipalCap(t *testing.T) {
	f := newStateFixture(t)
	largeResponseProject(t, f)
	defer monitorResponseBudget(t, f.srv.responses)()
	ts := responseSocketServer(t, f.srv)
	var held []net.Conn
	for i := 0; i < maxPendingPerPrincipal+3; i++ {
		c, resp := pendingResponse(t, ts, stateProjectPath, f.owner)
		if i < maxPendingPerPrincipal {
			if resp.StatusCode != 200 {
				t.Fatalf("response %d status=%d", i, resp.StatusCode)
			}
			held = append(held, c)
		} else {
			expectResponseBusy(t, resp)
			_ = c.Close()
		}
	}
	_, pending := f.srv.responses.snapshot()
	if pending["agent/owner-bot"] != maxPendingPerPrincipal {
		t.Fatalf("pending %v", pending)
	}
	fairnessGET(t, &http.Client{Timeout: 2 * time.Second}, ts.URL, stateProjectPath, f.reader)
	for _, c := range held {
		_ = c.Close()
	}
	waitResponseBudget(t, f.srv.responses, 0)
}

func TestBufferedResponseBudgetReleasedOnEveryPath(t *testing.T) {
	for _, mode := range []string{"normal", "disconnect", "deadline", "oversized", "panic"} {
		t.Run(mode, func(t *testing.T) {
			f := newStateFixture(t)
			f.srv.stateWriteTimeout = 200 * time.Millisecond
			completed := make(chan struct{})
			// A test-only handler installed before serving exercises partial writes
			// and panic unwinding through the production wrapper and HTTP config.
			f.srv.handler = f.srv.wrap(func(w http.ResponseWriter, r *http.Request) {
				defer close(completed)
				chunk := bytes.Repeat([]byte("x"), bufferChunkBytes)
				count := 32
				if mode == "oversized" {
					count = maxBufferedResponseBytes/bufferChunkBytes + 1
				}
				for i := 0; i < count; i++ {
					_, _ = w.Write(chunk)
					if mode == "panic" && i == 1 {
						panic(http.ErrAbortHandler)
					}
				}
			})
			defer monitorResponseBudget(t, f.srv.responses)()
			ts := responseSocketServer(t, f.srv)
			if mode == "panic" {
				req, _ := http.NewRequest("GET", ts.URL+stateProjectPath, nil)
				req.Header.Set("Authorization", "Bearer "+f.owner)
				resp, err := ts.Client().Do(req)
				if resp != nil {
					resp.Body.Close()
				}
				if err == nil {
					t.Fatal("panic flushed partial success instead of dropping connection")
				}
			} else {
				c, resp := pendingResponse(t, ts, stateProjectPath, f.owner)
				switch mode {
				case "normal":
					n, err := io.Copy(io.Discard, resp.Body)
					if err != nil || n != 32*bufferChunkBytes || resp.StatusCode != 200 {
						t.Fatalf("normal response status=%d bytes=%d err=%v", resp.StatusCode, n, err)
					}
				case "oversized":
					body, err := io.ReadAll(resp.Body)
					if err != nil || resp.StatusCode != 500 || string(body) != "{\"error\":\"internal\"}\n" {
						t.Fatalf("oversized response status=%d body=%q err=%v", resp.StatusCode, body, err)
					}
				case "deadline":
					if used, _ := f.srv.responses.snapshot(); used == 0 {
						t.Fatal("stalled response was not reserved")
					}
					waitResponseBudget(t, f.srv.responses, 0)
					if _, err := io.Copy(io.Discard, resp.Body); err == nil {
						t.Fatal("deadline did not cut the unread body")
					}
				case "disconnect":
					var one [1]byte
					_, _ = resp.Body.Read(one[:])
					if used, _ := f.srv.responses.snapshot(); used == 0 {
						t.Fatal("mid-body disconnect had no reservation")
					}
				}
				_ = c.Close()
				_ = resp.Body.Close()
			}
			select {
			case <-completed:
			case <-time.After(time.Second):
				t.Fatal("handler did not finish")
			}
			waitResponseBudget(t, f.srv.responses, 0)
			if f.srv.slots.occupied(true)+f.srv.slots.occupied(false) != 0 {
				t.Fatal("response path leaked a slot")
			}
		})
	}
}

func TestBufferedResponseIncrementalCapacityAndReserves(t *testing.T) {
	b := newResponseBudget()
	b.limits = [3]int{3 * bufferChunkBytes, maxBufferedResponseBytes, bufferChunkBytes}
	makeResponse := func(principal string, chief bool) *bufferedResponse {
		w := newBufferedResponse(maxBufferedResponseBytes)
		w.budget, w.principal, w.chief = b, principal, chief
		return w
	}
	w := makeResponse("attacker", false)
	defer w.release()
	if _, err := w.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	waitResponseBudget(t, b, bufferChunkBytes) // capacity, not one byte of length
	if _, err := w.Write(bytes.Repeat([]byte("x"), 2*bufferChunkBytes)); err != nil {
		t.Fatal(err)
	}
	waitResponseBudget(t, b, 3*bufferChunkBytes)
	// Promotion returned the entire small reservation to the small pool.
	small := makeResponse("honest", false)
	defer small.release()
	_, _ = small.Write([]byte("ok"))
	waitResponseBudget(t, b, 4*bufferChunkBytes)
	chief := makeResponse("chief", true)
	defer chief.release()
	chunk := bytes.Repeat([]byte("c"), bufferChunkBytes)
	for i := 0; i < maxBufferedResponseBytes/bufferChunkBytes; i++ {
		if _, err := chief.Write(chunk); err != nil {
			t.Fatalf("chief reserve failed at chunk %d: %v", i, err)
		}
	}
	waitResponseBudget(t, b, 4*bufferChunkBytes+maxBufferedResponseBytes)
	// No spare bytes exist for growing the attacker; do not allocate a chunk.
	if _, err := w.Write(bytes.Repeat([]byte("x"), bufferChunkBytes)); err != errResponseBusy {
		t.Fatalf("incremental growth error %v", err)
	}
	if w.body.Len() != 0 || len(w.body.chunks) != 0 {
		t.Fatal("failed growth retained body")
	}
	w.release()
	w.release() // explicit idempotence after failure
	small.release()
	chief.release()
	waitResponseBudget(t, b, 0)
}

func TestUploadTimeoutPreservesStatusAtBufferedResponseCap(t *testing.T) {
	f := newStateFixture(t)
	largeResponseProject(t, f)
	f.srv.bodyTimeout = 100 * time.Millisecond
	ts := responseSocketServer(t, f.srv)
	var held []net.Conn
	for i := 0; i < maxPendingPerPrincipal; i++ {
		c, _ := slowResponse(t, ts, f.owner)
		held = append(held, c)
	}
	before, _ := f.srv.responses.snapshot()
	c, err := net.DialTimeout("tcp", ts.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := fmt.Fprintf(c, "POST %s/open_items HTTP/1.1\r\nHost: test\r\nAuthorization: Bearer %s\r\nContent-Length: 1000\r\n\r\n{", stateProjectPath, f.owner); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != 408 || !resp.Close || string(body) != "{\"error\":\"request_timeout\"}\n" {
		t.Fatalf("upload error at response cap: status=%d close=%t body=%q err=%v", resp.StatusCode, resp.Close, body, err)
	}
	if after, _ := f.srv.responses.snapshot(); after != before {
		t.Fatalf("static upload error allocated response capacity: before=%d after=%d", before, after)
	}
	for _, c := range held {
		_ = c.Close()
	}
	waitResponseBudget(t, f.srv.responses, 0)
}
