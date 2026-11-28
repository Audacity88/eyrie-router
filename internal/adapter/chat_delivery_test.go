package adapter

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/embedded"
)

type deliveryRoundTripper func(*http.Request) (*http.Response, error)

func (f deliveryRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Exercise the real WS adapter without a localhost listener. The connection
// closes either before session_start or after reading the complete prompt.
func TestChatAsyncDeliveryWebSocket(t *testing.T) {
	for _, framework := range []string{"zeroclaw", "picoclaw"} {
		for _, delivered := range []bool{false, true} {
			// PicoClaw sends immediately; a failed Write cannot prove non-delivery.
			t.Run(framework+map[bool]string{false: "/closed", true: "/sent"}[delivered], func(t *testing.T) {
				client, server := net.Pipe()
				defer client.Close()
				defer server.Close()
				old := http.DefaultClient.Transport
				t.Cleanup(func() { http.DefaultClient.Transport = old })
				http.DefaultClient.Transport = deliveryRoundTripper(func(r *http.Request) (*http.Response, error) {
					key := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
					return &http.Response{StatusCode: 101, Header: http.Header{"Upgrade": {"websocket"}, "Connection": {"Upgrade"}, "Sec-Websocket-Accept": {base64.StdEncoding.EncodeToString(key[:])}}, Body: client}, nil
				})
				readDone := make(chan error, 1)
				go func() {
					defer server.Close()
					if !delivered {
						readDone <- nil
						return
					}
					if framework == "zeroclaw" {
						msg := []byte(`{"type":"session_start"}`)
						if _, err := server.Write(append([]byte{0x81, byte(len(msg))}, msg...)); err != nil {
							readDone <- err
							return
						}
					}
					var h [2]byte
					if _, err := io.ReadFull(server, h[:]); err != nil {
						readDone <- err
						return
					}
					n := uint64(h[1] & 127)
					if n == 126 {
						var b [2]byte
						if _, err := io.ReadFull(server, b[:]); err != nil {
							readDone <- err
							return
						}
						n = uint64(binary.BigEndian.Uint16(b[:]))
					} else if n == 127 {
						var b [8]byte
						if _, err := io.ReadFull(server, b[:]); err != nil {
							readDone <- err
							return
						}
						n = binary.BigEndian.Uint64(b[:])
					}
					if h[1]&128 != 0 {
						n += 4
					}
					_, err := io.CopyN(io.Discard, server, int64(n))
					readDone <- err
				}()
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				var a Agent
				if framework == "zeroclaw" {
					t.Setenv("EYRIE_ZEROCLAW_TRANSPORT", "ws")
					a = NewZeroClawAdapter("fixture", "fixture", "http://fixture", "", "")
				} else {
					a = NewPicoClawAdapter("fixture", "fixture", "fixture", 0, "", "")
				}
				ch, err := a.StreamMessage(ctx, "hello", "fixture/isolated")
				if err != nil {
					t.Fatal(err)
				}
				var terminal *ChatEvent
				for ev := range ch {
					if ev.Type == "error" {
						v := ev
						terminal = &v
					}
				}
				if terminal == nil {
					t.Fatal("missing terminal failure")
				}
				want := framework == "zeroclaw" && !delivered
				if terminal.NotDelivered != want || terminal.NotDispatched != want {
					t.Fatalf("non-delivery=%v, want %v: %s", terminal.NotDelivered, want, terminal.Error)
				}
				if err := <-readDone; err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestChatAsyncDeliveryACP(t *testing.T) {
	for _, tc := range []struct {
		name string
		sent bool
		code int
		want bool
	}{
		{"open failed", false, 0, true}, {"mid-turn failure", true, 0, false},
		{"busy refusal", true, acpErrSessionBusy, true}, {"missing session", true, acpErrSessionNotFound, true}, {"unknown refusal", true, -32603, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turn := &acpTurn{c: &acpConn{quit: make(chan struct{})}, ch: make(chan ChatEvent, 1), parent: context.Background(), promptSent: tc.sent}
			if tc.code == 0 {
				turn.fail("fixture failure")
			} else {
				turn.promptError(&acpRPCError{Code: tc.code, Message: "fixture failure"})
			}
			if ev := <-turn.ch; ev.NotDelivered != tc.want || ev.NotDispatched != tc.want {
				t.Fatalf("event=%+v, want non-delivery=%v", ev, tc.want)
			}
		})
	}
	// A broken connection before any bytes are written is safe to retry.
	client, peer := net.Pipe()
	peer.Close()
	defer client.Close()
	c := &acpConn{conn: client, pending: make(map[int64]chan *acpFrame)}
	if _, _, err := c.send("session/prompt", map[string]string{"prompt": "fixture"}); err == nil || errors.Is(err, ErrChatDeliveryUnknown) {
		t.Fatalf("pre-write failure=%v", err)
	}
}

func TestChatAsyncDeliveryEmbedded(t *testing.T) {
	for _, flag := range []bool{false, true} {
		ev := embeddedEventToChatEvent(embedded.Event{Type: "error", Error: "fixture", NotDelivered: flag})
		if ev.NotDelivered != flag {
			t.Fatalf("lost embedded delivery status: %+v", ev)
		}
	}
}

func TestChatDeliveryMarkerCannotComeFromJSON(t *testing.T) {
	var ev ChatEvent
	if err := json.Unmarshal([]byte(`{"type":"error","not_delivered":true,"NotDelivered":true}`), &ev); err != nil {
		t.Fatal(err)
	}
	if ev.NotDelivered {
		t.Fatal("wire data asserted internal non-delivery")
	}
}

func TestChatAsyncDeliveryPicoCancelledBeforeWrite(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := http.DefaultClient.Transport
	t.Cleanup(func() { http.DefaultClient.Transport = old })
	http.DefaultClient.Transport = deliveryRoundTripper(func(r *http.Request) (*http.Response, error) {
		key := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		cancel()
		return &http.Response{StatusCode: 101, Header: http.Header{"Upgrade": {"websocket"}, "Connection": {"Upgrade"}, "Sec-Websocket-Accept": {base64.StdEncoding.EncodeToString(key[:])}}, Body: client}, nil
	})
	a := NewPicoClawAdapter("fixture", "fixture", "fixture", 0, "", "")
	ch, err := a.StreamMessage(ctx, "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for ev := range ch {
		count++
		if ev.Type != "error" || !ev.NotDelivered {
			t.Fatalf("event=%+v", ev)
		}
	}
	if count != 1 {
		t.Fatalf("events=%d, want terminal non-delivery", count)
	}
	var b [1]byte
	if n, err := peer.Read(b[:]); n != 0 || err != io.EOF {
		t.Fatalf("prompt written after cancellation: n=%d err=%v", n, err)
	}
}

type partialDeliveryConn struct {
	net.Conn
	n   int
	err error
}

func (c partialDeliveryConn) Write([]byte) (int, error)        { return c.n, c.err }
func (c partialDeliveryConn) SetWriteDeadline(time.Time) error { return nil }

func TestChatAsyncDeliveryACPWriteUncertainty(t *testing.T) {
	for _, tc := range []struct {
		name      string
		n         int
		err       error
		uncertain bool
	}{
		{"zero bytes", 0, io.ErrClosedPipe, false},
		{"partial write", 1, io.ErrClosedPipe, true},
		{"short write", 1, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &acpConn{conn: partialDeliveryConn{n: tc.n, err: tc.err}, pending: make(map[int64]chan *acpFrame)}
			_, _, err := c.send("session/prompt", map[string]string{"prompt": "fixture"})
			if err == nil || errors.Is(err, ErrChatDeliveryUnknown) != tc.uncertain {
				t.Fatalf("dispatch classification=%v", err)
			}
			if len(c.pending) != 0 {
				t.Fatal("failed dispatch retained pending request")
			}
		})
	}
}

func TestChatAsyncDeliveryACPCancelledBeforePrompt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	turn := &acpTurn{c: &acpConn{quit: make(chan struct{})}, ch: make(chan ChatEvent, 1), parent: ctx}
	turn.fail("fixture cancelled before prompt")
	select {
	case ev := <-turn.ch:
		if !ev.NotDelivered {
			t.Fatalf("event=%+v", ev)
		}
	default:
		t.Fatal("cancellation lost the non-delivery event")
	}
}

func TestChatAsyncDeliveryEmbeddedCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	loop := embedded.NewAgentLoop(nil, embedded.NewToolRegistry(), embedded.DefaultLoopConfig(), embedded.NewLogBuffer(8))
	a := &EmbeddedAdapter{running: true, loop: loop, workspacePath: t.TempDir()}
	ch, err := a.StreamMessage(ctx, "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for ev := range ch {
		count++
		if ev.Type != "error" || !ev.NotDelivered {
			t.Fatalf("event=%+v", ev)
		}
	}
	if count != 1 {
		t.Fatalf("events=%d, want buffered non-delivery", count)
	}
}

func TestChatAsyncDeliveryACPReleasesSlot(t *testing.T) {
	for _, mode := range []string{"open failed", "prompt refused", "prompt outcome unknown"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("EYRIE_ZEROCLAW_AGENT", "fixture")
			client, peer := net.Pipe()
			defer client.Close()
			defer peer.Close()
			c := &acpConn{conn: client, pending: make(map[int64]chan *acpFrame), incoming: make(chan *acpFrame, 8), done: make(chan struct{}), quit: make(chan struct{})}
			go c.readLoop()
			serverDone := make(chan error, 1)
			go func() {
				defer peer.Close()
				decoder := json.NewDecoder(peer)
				encoder := json.NewEncoder(peer)
				for {
					var f acpFrame
					if err := decoder.Decode(&f); err != nil {
						if err == io.EOF {
							err = nil
						}
						serverDone <- err
						return
					}
					reply := acpFrame{JSONRPC: "2.0", ID: f.ID}
					switch f.Method {
					case "session/state":
						if mode == "open failed" {
							reply.Error = &acpRPCError{Code: acpErrSessionNotOwned, Message: "fixture not opened"}
						} else {
							reply.Result = json.RawMessage(`{"state":"idle"}`)
						}
					case "session/new":
						reply.Result = json.RawMessage(`{"session_id":"fixture","message_count":1}`)
					case "session/list-acp":
						reply.Result = json.RawMessage(`{"sessions":[]}`)
					case "session/prompt":
						if mode == "prompt outcome unknown" {
							serverDone <- nil
							return
						}
						reply.Error = &acpRPCError{Code: acpErrSessionBusy, Message: "fixture refused"}
					default:
						serverDone <- errors.New("unexpected method")
						return
					}
					if err := encoder.Encode(reply); err != nil {
						serverDone <- err
						return
					}
				}
			}()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			z := NewZeroClawAdapter("fixture-pipe", "fixture", "http://fixture", "", "")
			ch, err := z.streamMessageACP(ctx, c, "fixture", "", "fixture/isolated")
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for ev := range ch {
				if ev.Type == "error" {
					count++
					if ev.NotDelivered != (mode != "prompt outcome unknown") {
						t.Fatalf("event=%+v", ev)
					}
				}
			}
			if count != 1 {
				t.Fatalf("terminal events=%d", count)
			}
			if _, busy := acpInflight.Load(z.id + "\x00fixture/isolated"); busy {
				t.Fatal("closed stream retained its slot")
			}
			if err := <-serverDone; err != nil {
				t.Fatal(err)
			}
			<-c.done
		})
	}
}
