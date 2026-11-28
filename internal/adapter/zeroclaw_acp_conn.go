package adapter

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"time"
)

// JSON-RPC error codes the daemon uses (zeroclaw-api jsonrpc.rs error_codes).
const (
	acpErrMethodNotFound  = -32601
	acpErrSessionNotFound = -32000
	acpErrSessionBusy     = -32002
	acpErrSessionNotOwned = -32003
)

type acpRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// RPC messages are daemon-controlled. Escape at the error-string boundary so
// every wrapped diagnostic is safe without changing protocol fields or codes.
func (e *acpRPCError) Error() string {
	return fmt.Sprintf("%s (code %d)", strconv.QuoteToASCII(e.Message), e.Code)
}

type acpFrame struct {
	receivedAt time.Time
	JSONRPC    string          `json:"jsonrpc"`
	ID         json.RawMessage `json:"id,omitempty"`
	Method     string          `json:"method,omitempty"`
	Params     json.RawMessage `json:"params,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	Error      *acpRPCError    `json:"error,omitempty"`
}

func (f *acpFrame) isRequest() bool      { return f.Method != "" && len(f.ID) > 0 && string(f.ID) != "null" }
func (f *acpFrame) isNotification() bool { return f.Method != "" && !f.isRequest() }

// acpConn is one daemon-socket connection. The daemon binds turns,
// session ownership (tui_id) and cancellation to the connection, and closing
// it cancels an in-flight turn, so one connection lives for one turn.
type acpConn struct {
	conn net.Conn

	writeMu sync.Mutex
	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan *acpFrame

	// incoming carries notifications and server-initiated requests.
	incoming chan *acpFrame
	done     chan struct{}
	quit     chan struct{}
	quitOnce sync.Once
	readErr  error
}

func dialACP(ctx context.Context, sock string, timeout time.Duration) (*acpConn, error) {
	if _, err := os.Stat(sock); err != nil {
		return nil, err
	}
	d := net.Dialer{Timeout: timeout}
	nc, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return nil, err
	}
	c := &acpConn{
		conn:     nc,
		pending:  map[int64]chan *acpFrame{},
		incoming: make(chan *acpFrame, 256),
		done:     make(chan struct{}),
		quit:     make(chan struct{}),
	}
	go c.readLoop()

	initCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Form elicitation is advertised (ZeroCode parity) so the daemon sends
	// elicitation/create instead of silently answering None; Eyrie declines
	// each one and reports it.
	_, err = c.call(initCtx, "initialize", map[string]any{
		"protocol_version":   1,
		"clientCapabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}},
	})
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("initialize: %w", err)
	}
	return c, nil
}

func (c *acpConn) Close() error {
	c.quitOnce.Do(func() { close(c.quit) })
	return c.conn.Close()
}

func (c *acpConn) readLoop() {
	defer close(c.done)
	defer close(c.incoming)
	defer c.Close()
	r := bufio.NewReaderSize(c.conn, 64*1024)
	for {
		line, err := r.ReadBytes('\n')
		receivedAt := time.Now()
		if len(line) > 0 {
			var f *acpFrame
			if json.Unmarshal(line, &f) != nil || f == nil {
				// Do not discard a frame that could contain an approval.
				// Keep raw wire data and decoder details out of errors.
				err = errors.New("invalid ACP frame")
			} else {
				f.receivedAt = receivedAt
				if dispatchErr := c.dispatch(f); dispatchErr != nil {
					err = dispatchErr
				}
			}
		}
		if err != nil {
			c.mu.Lock()
			c.readErr = err
			for id, ch := range c.pending {
				close(ch)
				delete(c.pending, id)
			}
			c.mu.Unlock()
			return
		}
	}
}

func (c *acpConn) dispatch(f *acpFrame) error {
	if f.Method != "" {
		// A blocked chat consumer must not stop socket reads: the daemon's
		// relative approval timeout starts before we receive the frame. Close
		// the owning turn on overflow instead of stamping queued approvals
		// late, dropping events, or buffering an unbounded amount of output.
		select {
		case c.incoming <- f:
			return nil
		case <-c.quit:
			return errors.New("connection closed")
		default:
			return errors.New("ACP notification backlog exceeded")
		}
	}
	var id int64
	if len(f.ID) == 0 || string(f.ID) == "null" || json.Unmarshal(f.ID, &id) != nil {
		return errors.New("invalid ACP response ID")
	}
	c.mu.Lock()
	ch := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if ch != nil {
		ch <- f
	}
	return nil
}

func (c *acpConn) write(v any) error {
	return c.writeContext(context.Background(), v)
}

func (c *acpConn) writeContext(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-c.quit:
		return errors.New("connection closed")
	default:
	}
	deadline := time.Now().Add(10 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = c.conn.SetWriteDeadline(deadline)
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = c.conn.SetWriteDeadline(time.Now())
		close(interrupted)
	})
	defer func() {
		// Finish a running callback before releasing writeMu, so it cannot
		// expire the next request's freshly installed write deadline.
		if !stop() {
			<-interrupted
		}
	}()
	n, err := c.conn.Write(b)
	if n != len(b) && err == nil {
		err = io.ErrShortWrite
	}
	if n > 0 && err != nil {
		return errors.Join(ErrChatDeliveryUnknown, err)
	}
	return err
}

// send writes a request and returns the channel its response arrives on.
func (c *acpConn) send(method string, params any) (int64, chan *acpFrame, error) {
	return c.sendContext(context.Background(), method, params)
}

func (c *acpConn) sendContext(ctx context.Context, method string, params any) (int64, chan *acpFrame, error) {
	c.mu.Lock()
	if c.readErr != nil {
		err := c.readErr
		c.mu.Unlock()
		return 0, nil, fmt.Errorf("connection closed: %w", err)
	}
	c.nextID++
	id := c.nextID
	ch := make(chan *acpFrame, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	if err := c.writeContext(ctx, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return 0, nil, err
	}
	return id, ch, nil
}

// call sends a request and waits for its response. A JSON-RPC error comes
// back as *acpRPCError.
func (c *acpConn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return c.callWithWriteContext(ctx, ctx, method, params)
}

// callWithWriteContext can bound dispatch more tightly than the response wait.
// Once written, an approval grant's expiry must not cancel its acknowledgement.
func (c *acpConn) callWithWriteContext(ctx, writeCtx context.Context, method string, params any) (json.RawMessage, error) {
	_, ch, err := c.sendContext(writeCtx, method, params)
	if err != nil {
		return nil, err
	}
	select {
	case f, ok := <-ch:
		if !ok {
			return nil, errors.New("connection closed before response to " + method)
		}
		if f.Error != nil {
			return nil, f.Error
		}
		return f.Result, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// reply answers a server-initiated request.
func (c *acpConn) reply(id json.RawMessage, result any, rpcErr *acpRPCError) error {
	msg := map[string]any{"jsonrpc": "2.0", "id": id}
	if rpcErr != nil {
		msg["error"] = rpcErr
	} else {
		msg["result"] = result
	}
	return c.write(msg)
}

func acpErrCode(err error) int {
	var re *acpRPCError
	if errors.As(err, &re) {
		return re.Code
	}
	return 0
}
