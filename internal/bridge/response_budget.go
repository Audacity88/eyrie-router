package bridge

import "sync"

const (
	bufferChunkBytes       = 64 << 10
	bufferedAgentBytes     = 96 << 20
	bufferedChiefBytes     = maxBufferedResponseBytes
	bufferedSmallBytes     = 1 << 20
	maxPendingPerPrincipal = 2
)

// responseBudget accounts allocated body capacity, from serialization until the
// socket write returns. Large agent responses cannot use either reserve. Small
// responses move out of the small pool atomically when they grow past one chunk.
// Limits are per listener, across every route and read/write admission pool.
type responseBudget struct {
	mu         sync.Mutex
	limits     [3]int
	used       [3]int
	principals map[string]int
}

const (
	agentResponsePool = iota
	chiefResponsePool
	smallResponsePool
)

func newResponseBudget() *responseBudget {
	return &responseBudget{
		limits:     [3]int{bufferedAgentBytes, bufferedChiefBytes, bufferedSmallBytes},
		principals: make(map[string]int),
	}
}

// reserve runs before allocating any chunks. The old reservation stays intact
// on refusal, so the caller can discard it through the ordinary release path.
func (b *responseBudget) reserve(w *bufferedResponse, capacity int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	pool := agentResponsePool
	if w.chief {
		pool = chiefResponsePool
	} else if capacity <= bufferChunkBytes {
		pool = smallResponsePool
	}
	if w.reserved == 0 && b.principals[w.principal] >= maxPendingPerPrincipal {
		return false
	}
	available := b.limits[pool] - b.used[pool]
	if pool == w.pool {
		available += w.reserved
	}
	if capacity > available {
		return false
	}
	if w.reserved == 0 {
		b.principals[w.principal]++
	}
	b.used[w.pool] -= w.reserved
	b.used[pool] += capacity
	w.pool, w.reserved = pool, capacity
	return true
}

func (b *responseBudget) release(w *bufferedResponse) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if w.reserved == 0 {
		return
	}
	b.used[w.pool] -= w.reserved
	b.principals[w.principal]--
	if b.principals[w.principal] == 0 {
		delete(b.principals, w.principal)
	}
	w.reserved = 0
}

// snapshot is the synchronized gauge used by package tests. Include every pool
// and principal so tests can check the global bound and cleanup atomically.
func (b *responseBudget) snapshot() (int, map[string]int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	pending := make(map[string]int, len(b.principals))
	for key, count := range b.principals {
		pending[key] = count
	}
	return b.used[0] + b.used[1] + b.used[2], pending
}
