package bridge

import (
	"context"
	"sync"
	"time"
)

const maxAuthFailureWindows = 1024

// limiter holds a token bucket per chief token or agent and a failed-auth
// counter per credential hash, or peer for requests without credentials.
type limiter struct {
	mu      sync.Mutex
	now     func() time.Time
	buckets map[string]*bucket

	// Failure bookkeeping never takes the successful-request bucket mutex.
	failMu    sync.Mutex
	fails     map[string]*window
	failSlots [maxAuthFailureWindows]window
	nextFail  int
}

type bucket struct {
	tokens float64
	last   time.Time
}

type window struct {
	key   string
	start time.Time
	n     int
}

func newLimiter() *limiter {
	return &limiter{now: time.Now, buckets: map[string]*bucket{}, fails: map[string]*window{}}
}

// allow takes one token from key's bucket (60/min refill, burst 20). When
// empty it returns how long until the next token.
func (l *limiter) allow(key string) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: rateBurst, last: now}
		l.buckets[key] = b
	}
	rate := float64(ratePerMinute) / 60.0 // per second
	b.tokens += now.Sub(b.last).Seconds() * rate
	if b.tokens > rateBurst {
		b.tokens = rateBurst
	}
	b.last = now
	if b.tokens < 1 {
		need := (1 - b.tokens) / rate
		return time.Duration(need * float64(time.Second)), false
	}
	b.tokens--
	return 0, true
}

// authFail records a failed auth for key.
func (l *limiter) authFail(key string) {
	l.failMu.Lock()
	defer l.failMu.Unlock()
	now := l.now()
	w, ok := l.fails[key]
	if !ok {
		// Reuse the oldest inserted slot in constant time. Credential rotation
		// cannot grow the cache or trigger a scan of existing windows.
		w = &l.failSlots[l.nextFail]
		delete(l.fails, w.key)
		*w = window{key: key, start: now, n: 1}
		l.fails[key] = w
		l.nextFail = (l.nextFail + 1) % len(l.failSlots)
		return
	}
	if now.Sub(w.start) >= time.Minute {
		w.start, w.n = now, 1
		return
	}
	if w.n <= authFailPerMin {
		w.n++
	}
}

// authBlocked reports more than authFailPerMin failures for this key in a minute.
func (l *limiter) authBlocked(key string) bool {
	l.failMu.Lock()
	defer l.failMu.Unlock()
	w, ok := l.fails[key]
	if !ok {
		return false
	}
	// Expiration is lazy. A stale slot is reset on its next failure or reused
	// by a new credential; no request sweeps the cache.
	return l.now().Sub(w.start) < time.Minute && w.n > authFailPerMin
}

// requestSlots separates reads from writes so SQLite writer waits cannot refuse
// reads. Each pool retains four agent slots and one chief-reserved slot. A
// principal may hold at most two admitted or queued requests across both pools.
// Agent queues are FIFO: a principal cannot renew ahead of a waiting reader.
type requestSlots struct {
	mu         sync.Mutex
	principals map[string]int
	pools      [2]slotPool
	queues     [2][]*slotWaiter
}

type slotPool struct{ used, agents int }

type slotWaiter struct {
	ready    chan struct{}
	admitted bool // protected by requestSlots.mu
}

func newRequestSlots() *requestSlots {
	return &requestSlots{principals: make(map[string]int)}
}

func slotPoolIndex(read bool) int {
	if read {
		return 0
	}
	return 1
}

func (s *requestSlots) acquire(principal string, read, chief bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pool := &s.pools[slotPoolIndex(read)]
	if s.principals[principal] >= maxPerPrincipal || pool.used >= maxConcurrent+chiefReserved || !chief && (pool.agents >= maxConcurrent || len(s.queues[slotPoolIndex(read)]) != 0) {
		return false
	}
	s.principals[principal]++
	pool.used++
	if !chief {
		pool.agents++
	}
	return true
}

// admit reserves a principal's allowance before queueing. At most two requests
// per agent can precede a new waiter, and subsequent arrivals cannot pass it.
// Waiting holds no handler slot. The chief continues to use immediate admission
// with its reserved capacity and never joins an agent queue.
func (s *requestSlots) admit(ctx context.Context, principal string, read, chief bool) bool {
	if chief {
		return s.acquire(principal, read, true)
	}
	i := slotPoolIndex(read)
	s.mu.Lock()
	if s.principals[principal] >= maxPerPrincipal {
		s.mu.Unlock()
		return false
	}
	s.principals[principal]++
	waiter := &slotWaiter{ready: make(chan struct{})}
	s.queues[i] = append(s.queues[i], waiter)
	s.dispatch(i)
	s.mu.Unlock()
	select {
	case <-waiter.ready:
		return true
	case <-ctx.Done():
		s.mu.Lock()
		if waiter.admitted {
			s.pools[i].used--
			s.pools[i].agents--
		} else {
			for j, pending := range s.queues[i] {
				if pending == waiter {
					s.queues[i] = append(s.queues[i][:j], s.queues[i][j+1:]...)
					break
				}
			}
		}
		s.dropPrincipal(principal)
		s.dispatch(i)
		s.mu.Unlock()
		return false
	}
}

// dispatch runs only with mu held. Chief occupancy may use shared capacity,
// but agents can never use the final reserved slot.
func (s *requestSlots) dispatch(i int) {
	pool := &s.pools[i]
	for len(s.queues[i]) != 0 && pool.agents < maxConcurrent && pool.used < maxConcurrent+chiefReserved {
		waiter := s.queues[i][0]
		s.queues[i][0] = nil
		s.queues[i] = s.queues[i][1:]
		pool.used++
		pool.agents++
		waiter.admitted = true
		close(waiter.ready)
	}
}

func (s *requestSlots) dropPrincipal(principal string) {
	s.principals[principal]--
	if s.principals[principal] == 0 {
		delete(s.principals, principal)
	}
}

func (s *requestSlots) release(principal string, read, chief bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pool := &s.pools[slotPoolIndex(read)]
	s.dropPrincipal(principal)
	pool.used--
	if !chief {
		pool.agents--
	}
	s.dispatch(slotPoolIndex(read))
}

func (s *requestSlots) occupied(read bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pools[slotPoolIndex(read)].used
}
