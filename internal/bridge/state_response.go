package bridge

import (
	"errors"
	"net/http"
	"time"
)

const (
	// 103 sections at 32 KiB, six JSON bytes per body byte, plus metadata and
	// recent changes fit below 24 MiB. Lists also fail closed at this ceiling.
	maxBufferedResponseBytes = 24 << 20
	stateWriteDeadline       = 10 * time.Second
	staticResponseBytes      = 1024
)

var (
	errResponseLimit = errors.New("state response limit exceeded")
	errResponseBusy  = errors.New("buffered response budget exceeded")
	// Shared immutable upload errors own no per-request response-body capacity.
	// They must remain available when concurrent failed uploads exceed a
	// principal's pending-buffer cap, without replacing 408/400/413 with 503.
	uploadErrors = map[int][]byte{
		http.StatusBadRequest:            []byte("{\"error\":\"bad_request\"}\n"),
		http.StatusRequestTimeout:        []byte("{\"error\":\"request_timeout\"}\n"),
		http.StatusRequestEntityTooLarge: []byte("{\"error\":\"too_large\"}\n"),
	}
)

// responseBody uses fixed chunks rather than a growing contiguous buffer. This
// avoids temporarily retaining both old and new allocations during growth.
// Every allocation is reserved first, including unused capacity in the last chunk.
type responseBody struct {
	chunks [][]byte
	size   int
}

func (b *responseBody) Len() int { return b.size }

// bufferedResponse has no socket or Unwrap method. Handlers cannot stream, flush,
// or reach the client while they own an admission slot.
type bufferedResponse struct {
	header     http.Header
	staticBody []byte
	body       responseBody
	status     int
	limit      int
	failed     error
	budget     *responseBudget
	principal  string
	chief      bool
	pool       int
	reserved   int
}

func newBufferedResponse(limit int) *bufferedResponse {
	return &bufferedResponse{header: make(http.Header), limit: limit}
}

func (w *bufferedResponse) Header() http.Header { return w.header }

func (w *bufferedResponse) uploadError(status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.staticBody = uploadErrors[status]
}

func (w *bufferedResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

// release is idempotent, including after a failed growth or a panic. Drop body
// references before returning the reservation to another writer.
func (w *bufferedResponse) release() {
	w.body = responseBody{}
	w.staticBody = nil
	if w.budget != nil {
		w.budget.release(w)
	}
}

func (w *bufferedResponse) Write(p []byte) (int, error) {
	if w.failed != nil {
		return 0, w.failed
	}
	if len(p) > w.limit-w.body.Len() {
		w.failed = errResponseLimit
		w.release()
		return 0, w.failed
	}
	chunkSize := bufferChunkBytes
	if w.budget == nil {
		// Pre-authentication failures and refusals need only a tiny static body.
		chunkSize = min(staticResponseBytes, w.limit)
	}
	needed := w.body.size + len(p)
	capacity := len(w.body.chunks) * chunkSize
	if needed > capacity {
		capacity = ((needed + chunkSize - 1) / chunkSize) * chunkSize
		if w.budget != nil && !w.budget.reserve(w, capacity) {
			w.failed = errResponseBusy
			w.release()
			return 0, w.failed
		}
		for len(w.body.chunks)*chunkSize < capacity {
			w.body.chunks = append(w.body.chunks, make([]byte, 0, chunkSize))
		}
	}
	w.WriteHeader(http.StatusOK)
	n := len(p)
	for len(p) > 0 {
		index := w.body.size / chunkSize
		chunk := w.body.chunks[index]
		copied := min(len(p), cap(chunk)-len(chunk))
		w.body.chunks[index] = append(chunk, p[:copied]...)
		w.body.size += copied
		p = p[copied:]
	}
	return n, nil
}

func (s *Server) writeBufferedResponse(w http.ResponseWriter, response *bufferedResponse, start time.Time, state bool) {
	if state {
		deadline := time.Now().Add(s.stateWriteTimeout)
		// SetWriteDeadline replaces net/http's deadline. Preserve its outer bound
		// rather than giving a long-running handler another full write interval.
		if s.http.WriteTimeout > 0 && start.Add(s.http.WriteTimeout).Before(deadline) {
			deadline = start.Add(s.http.WriteTimeout)
		}
		if err := http.NewResponseController(w).SetWriteDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return // A real connection without an enforceable deadline fails closed.
		}
	}
	if response.failed != nil {
		// Discard status, metadata and partial body along with the refused reply.
		for _, name := range []string{"Cache-Control", "X-Content-Type-Options", "Content-Security-Policy", "Referrer-Policy"} {
			w.Header()[name] = response.header.Values(name)
		}
		// Failed uploads must still close rather than let net/http drain an
		// unfinished request after the wrapper has cleared its read deadline.
		if response.header.Get("Connection") == "close" {
			w.Header().Set("Connection", "close")
		}
		if errors.Is(response.failed, errResponseBusy) {
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "busy"})
		} else {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		}
		return
	}
	for name, values := range response.header {
		w.Header()[name] = values
	}
	status := response.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	if response.staticBody != nil {
		_, _ = w.Write(response.staticBody)
		return
	}
	for _, chunk := range response.body.chunks {
		if _, err := w.Write(chunk); err != nil {
			return
		}
	}
}
