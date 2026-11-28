package adapter

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestProbe8d69ZeroClawWSCloseReasonEscapesDaemonText(t *testing.T) {
	t.Setenv(envZCTransport, "ws")
	for _, started := range []bool{false, true} {
		t.Run(fmt.Sprintf("session_started=%t", started), func(t *testing.T) {
			client, peer := net.Pipe()
			defer client.Close()
			defer peer.Close()
			if err := peer.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			old := http.DefaultClient.Transport
			t.Cleanup(func() { http.DefaultClient.Transport = old })
			http.DefaultClient.Transport = deliveryRoundTripper(func(r *http.Request) (*http.Response, error) {
				key := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
				return &http.Response{StatusCode: 101, Header: http.Header{"Upgrade": {"websocket"}, "Connection": {"Upgrade"}, "Sec-Websocket-Accept": {base64.StdEncoding.EncodeToString(key[:])}}, Body: client}, nil
			})
			daemonDone := make(chan error, 1)
			go func() {
				if started {
					data := []byte(`{"type":"session_start"}`)
					if _, err := peer.Write(append([]byte{0x81, byte(len(data))}, data...)); err != nil {
						daemonDone <- err
						return
					}
					_, payload, err := readDiagnosticClientFrame(peer)
					if err != nil {
						daemonDone <- err
						return
					}
					var prompt map[string]string
					if err := json.Unmarshal(payload, &prompt); err != nil || prompt["type"] != "message" || prompt["content"] != "fixture" {
						daemonDone <- fmt.Errorf("unexpected prompt: %q (%v)", payload, err)
						return
					}
				}
				// %q in nhooyr CloseError escapes controls but leaves U+3164 raw.
				payload := append([]byte{0x03, 0xf3}, []byte("fixture\u3164\u202e\n")...)
				if _, err := peer.Write(append([]byte{0x88, byte(len(payload))}, payload...)); err != nil {
					daemonDone <- err
					return
				}
				opcode, reply, err := readDiagnosticClientFrame(peer)
				if err != nil || opcode != 0x88 || len(reply) < 2 || binary.BigEndian.Uint16(reply) != 1011 {
					daemonDone <- fmt.Errorf("missing close acknowledgement: opcode=%x payload=%q err=%v", opcode, reply, err)
					return
				}
				var extra [1]byte
				if n, err := peer.Read(extra[:]); n != 0 || err != io.EOF {
					daemonDone <- fmt.Errorf("close path did not close connection: n=%d err=%v", n, err)
					return
				}
				daemonDone <- nil
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			z := NewZeroClawAdapter(t.Name(), "fixture", "http://fixture", "", "")
			ch, err := z.StreamMessage(ctx, "fixture", "fixture/isolated")
			if err != nil {
				t.Fatal(err)
			}
			var events []ChatEvent
			for ev := range ch {
				events = append(events, ev)
			}
			if err := <-daemonDone; err != nil {
				t.Fatal(err)
			}
			if len(events) != 1 || events[0].Type != "error" || events[0].NotDispatched != !started || events[0].NotDelivered != !started {
				t.Fatalf("close error changed delivery evidence: %+v", events)
			}
			prefix := "waiting for session_start: "
			if started {
				prefix = "connection read: "
			}
			got := events[0].Error
			if !strings.HasPrefix(got, prefix) || strings.ContainsAny(got, "\n\u202e\u3164") || !strings.Contains(got, `\u3164`) {
				t.Fatalf("unsafe WS close diagnostic = %q", got)
			}
			// ASCII quoting must preserve the full transport diagnostic and status.
			raw, err := strconv.Unquote(strings.TrimPrefix(got, prefix))
			if err != nil || !strings.Contains(raw, "StatusInternalError") || !strings.Contains(raw, "fixture\u3164") {
				t.Fatalf("close diagnostic lost reason/status: %q (%v)", got, err)
			}
		})
	}
}

func readDiagnosticClientFrame(r io.Reader) (byte, []byte, error) {
	var header [6]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, nil, err
	}
	if header[1]&128 == 0 || header[1]&127 >= 126 {
		return 0, nil, fmt.Errorf("unexpected client frame: %x", header)
	}
	payload := make([]byte, int(header[1]&127))
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	for i := range payload {
		payload[i] ^= header[2+i%4]
	}
	return header[0], payload, nil
}

type diagnosticWriteFailure struct {
	net.Conn
	err error
}

func (c diagnosticWriteFailure) Write([]byte) (int, error) { return 0, c.err }

func TestZeroClawWSSendErrorEscapesTransportText(t *testing.T) {
	t.Setenv(envZCTransport, "ws")
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	if err := peer.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("fixture\u3164\u202e\n")
	old := http.DefaultClient.Transport
	t.Cleanup(func() { http.DefaultClient.Transport = old })
	http.DefaultClient.Transport = deliveryRoundTripper(func(r *http.Request) (*http.Response, error) {
		key := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		return &http.Response{StatusCode: 101, Header: http.Header{"Upgrade": {"websocket"}, "Connection": {"Upgrade"}, "Sec-Websocket-Accept": {base64.StdEncoding.EncodeToString(key[:])}}, Body: diagnosticWriteFailure{Conn: client, err: failure}}, nil
	})
	daemonDone := make(chan error, 1)
	go func() {
		data := []byte(`{"type":"session_start"}`)
		if _, err := peer.Write(append([]byte{0x81, byte(len(data))}, data...)); err != nil {
			daemonDone <- err
			return
		}
		var extra [1]byte
		if n, err := peer.Read(extra[:]); n != 0 || err != io.EOF {
			daemonDone <- fmt.Errorf("send failure did not close connection: n=%d err=%v", n, err)
			return
		}
		daemonDone <- nil
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	z := NewZeroClawAdapter(t.Name(), "fixture", "http://fixture", "", "")
	ch, err := z.StreamMessage(ctx, "fixture", "fixture/isolated")
	if err != nil {
		t.Fatal(err)
	}
	var events []ChatEvent
	for ev := range ch {
		events = append(events, ev)
	}
	if err := <-daemonDone; err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Type != "error" || events[0].NotDispatched || events[0].NotDelivered {
		t.Fatalf("send failure changed unknown delivery evidence: %+v", events)
	}
	got := events[0].Error
	if !strings.HasPrefix(got, "sending message: ") || strings.ContainsAny(got, "\n\u202e\u3164") {
		t.Fatalf("unsafe WS send diagnostic = %q", got)
	}
	raw, err := strconv.Unquote(strings.TrimPrefix(got, "sending message: "))
	if err != nil || !strings.Contains(raw, failure.Error()) {
		t.Fatalf("send diagnostic lost transport cause: %q (%v)", got, err)
	}
}

func TestProbe5107ZeroClawWSErrorFrameEscapesDaemonMessage(t *testing.T) {
	t.Setenv(envZCTransport, "ws")
	for _, tc := range []struct{ message, shown string }{
		{"fixture\u202e\nrefused approval_request\u3164", `"fixture\u202e\nrefused approval_request\u3164"`},
		{`fixture\u202e\n`, `"fixture\\u202e\\n"`},
		{"fixture café/文件", `"fixture caf\u00e9/\u6587\u4ef6"`},
	} {
		t.Run(tc.shown, func(t *testing.T) {
			client, peer := net.Pipe()
			defer client.Close()
			defer peer.Close()
			if err := peer.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			old := http.DefaultClient.Transport
			t.Cleanup(func() { http.DefaultClient.Transport = old })
			http.DefaultClient.Transport = deliveryRoundTripper(func(r *http.Request) (*http.Response, error) {
				key := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
				return &http.Response{StatusCode: 101, Header: http.Header{"Upgrade": {"websocket"}, "Connection": {"Upgrade"}, "Sec-Websocket-Accept": {base64.StdEncoding.EncodeToString(key[:])}}, Body: client}, nil
			})
			daemonDone := make(chan error, 1)
			go func() {
				writeFrame := func(frame any) error {
					data, err := json.Marshal(frame)
					if err != nil {
						return err
					}
					header := []byte{0x81, 126, 0, 0}
					binary.BigEndian.PutUint16(header[2:], uint16(len(data)))
					_, err = peer.Write(append(header, data...))
					return err
				}
				if err := writeFrame(map[string]string{"type": "session_start"}); err != nil {
					daemonDone <- err
					return
				}
				// The fixture prompt fits a single short, masked client frame.
				var header [6]byte
				if _, err := io.ReadFull(peer, header[:]); err != nil {
					daemonDone <- err
					return
				}
				if header[0] != 0x81 || header[1]&128 == 0 || header[1]&127 >= 126 {
					daemonDone <- fmt.Errorf("unexpected prompt frame: %x", header)
					return
				}
				payload := make([]byte, int(header[1]&127))
				if _, err := io.ReadFull(peer, payload); err != nil {
					daemonDone <- err
					return
				}
				for i := range payload {
					payload[i] ^= header[2+i%4]
				}
				var prompt map[string]string
				if err := json.Unmarshal(payload, &prompt); err != nil || prompt["type"] != "message" || prompt["content"] != "fixture" {
					daemonDone <- fmt.Errorf("unexpected prompt: %q (%v)", payload, err)
					return
				}
				if err := writeFrame(map[string]string{"type": "error", "message": tc.message}); err != nil {
					daemonDone <- err
					return
				}
				var extra [1]byte
				if n, err := peer.Read(extra[:]); n != 0 || err != io.EOF {
					daemonDone <- fmt.Errorf("error path did not close connection: n=%d err=%v", n, err)
					return
				}
				daemonDone <- nil
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			z := NewZeroClawAdapter(t.Name(), "fixture", "http://fixture", "", "")
			ch, err := z.StreamMessage(ctx, "fixture", "fixture/isolated")
			if err != nil {
				t.Fatal(err)
			}
			var events []ChatEvent
			for ev := range ch {
				events = append(events, ev)
			}
			if err := <-daemonDone; err != nil {
				t.Fatal(err)
			}
			if len(events) != 1 || events[0].Type != "error" || events[0].NotDispatched || events[0].NotDelivered {
				t.Fatalf("terminal error changed delivery evidence: %+v", events)
			}
			if got := events[0].Error; got != tc.shown || strings.ContainsAny(got, "\n\u202e\u3164") {
				t.Fatalf("unsafe WS diagnostic = %q; want %q", got, tc.shown)
			}
		})
	}
}

func TestProbeA83CCodexResumeErrorEscapesThreadID(t *testing.T) {
	threadID := "fixture\u202e\nrefused approval_request\u3164"
	a := newTestCodexAdapter(t, codexConfig{Threads: map[string]string{"review": threadID}})
	f := &fakeCodexServer{resumeErr: "fixture refusal"}
	c := startFakeCodex(t, f)
	defer c.shutdown()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := a.codexThread(ctx, c, "review", a.currentConfig())
	var resume *CodexResumeError
	var rpc *codexRPCError
	if !errors.As(err, &resume) || !errors.As(err, &rpc) || resume.ThreadID != threadID || rpc.Message != f.resumeErr {
		t.Fatalf("resume error lost protocol identity: %v", err)
	}
	if a.currentConfig().Threads["review"] != threadID || len(f.seen()) != 1 || f.seen()[0] != "thread/resume" {
		t.Fatal("failed resume changed the mapping or started a new thread")
	}
	want := `codex thread/resume failed for session "review" (thread "fixture\u202e\nrefused approval_request\u3164"): "fixture refusal"; reset the session to start a new thread`
	if err.Error() != want || strings.ContainsAny(err.Error(), "\n\u202e\u3164") {
		t.Fatalf("unsafe resume diagnostic = %q; want %q", err.Error(), want)
	}
}

func TestCodexThreadMappingErrorEscapesThreadID(t *testing.T) {
	threadID := "fixture\u202e\nrefused approval_request\u3164"
	a := newTestCodexAdapter(t, codexConfig{})
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	if err := peer.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	c := newCodexRPCClient(client, client)
	defer c.shutdown()
	go c.readLoop()
	daemonDone := make(chan error, 1)
	go func() {
		var req codexRPCMessage
		if err := json.NewDecoder(peer).Decode(&req); err != nil {
			daemonDone <- err
			return
		}
		if req.Method != "thread/start" {
			daemonDone <- fmt.Errorf("unexpected request: %s", req.Method)
			return
		}
		// Intent saved successfully; only the response mapping save fails.
		if err := os.Remove(a.configPath); err != nil {
			daemonDone <- err
			return
		}
		if err := os.Mkdir(a.configPath, 0o700); err != nil {
			daemonDone <- err
			return
		}
		daemonDone <- json.NewEncoder(peer).Encode(map[string]any{"id": req.ID, "result": map[string]any{"thread": map[string]string{"id": threadID}}})
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := a.codexThread(ctx, c, "review", a.currentConfig())
	if daemonErr := <-daemonDone; daemonErr != nil {
		t.Fatal(daemonErr)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || !a.currentConfig().StartPending["review"] || a.currentConfig().Threads["review"] != "" {
		t.Fatalf("mapping failure lost its cause or creation intent: %v", err)
	}
	want := `codex created thread "fixture\u202e\nrefused approval_request\u3164" for session "review" but could not save its mapping;`
	if !strings.HasPrefix(err.Error(), want) || strings.ContainsAny(err.Error(), "\n\u202e\u3164") {
		t.Fatalf("unsafe mapping diagnostic = %q; want prefix %q", err.Error(), want)
	}
}
