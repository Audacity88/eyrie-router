package projectstate

import (
	"context"
	"sync"
	"time"

	"github.com/Audacity88/eyrie-router/internal/approvals"
)

// approvalSQLContext records when database/sql first checks the context after
// an approvals API acquires its unconditional mutex. Before that check, a
// canceled call can be abandoned safely: database/sql refuses the canceled
// context before executing SQL. Once SQL starts, the caller must join the call
// to observe its actual outcome, especially Consume's commit result.
//
// Use only with the existing approvals Get, Consume, Create, CreateState,
// Pending and DecideNative APIs, which do not access the context before
// acquiring their mutex and do all SQL through database/sql with that context.
// No approval store internals are accessed.
type approvalSQLContext struct {
	context.Context
	mu      sync.Mutex
	started bool
}

func (c *approvalSQLContext) markStarted() {
	c.mu.Lock()
	c.started = true
	c.mu.Unlock()
}

func (c *approvalSQLContext) Done() <-chan struct{} {
	c.markStarted()
	return c.Context.Done()
}

func (c *approvalSQLContext) Err() error {
	c.markStarted()
	return c.Context.Err()
}

// callApproval makes mutex acquisition cancellable without abandoning an
// in-flight SQL operation. A queued call may outlive its caller, but retains
// the canceled context and cannot later consume an approval or write SQL.
func callApproval(ctx context.Context, call func(context.Context) (approvals.Request, error)) (approvals.Request, error) {
	if err := ctx.Err(); err != nil {
		return approvals.Request{}, err
	}
	c := &approvalSQLContext{Context: ctx}
	type result struct {
		request approvals.Request
		err     error
	}
	done := make(chan result, 1)
	go func() {
		r, err := call(c)
		done <- result{r, err}
	}()
	select {
	case r := <-done:
		return r.request, r.err
	case <-ctx.Done():
		c.mu.Lock()
		started := c.started
		c.mu.Unlock()
		if !started {
			// Cancellation is already visible to every future context check.
			return approvals.Request{}, ctx.Err()
		}
		// SQL may have committed while cancellation raced with its return.
		// Never return early and leave a possible late Consume behind.
		r := <-done
		return r.request, r.err
	}
}

// approvalFinishContext checks request cancellation at the first SQL context
// access, after the approvals mutex is acquired. Queued calls remain cancellable.
// Once admitted, both approval SQL and the state transaction survive disconnects.
// The five-second bound is shorter than the independent state transaction bound.
type approvalFinishContext struct {
	context.Context
	once   sync.Once
	active context.Context
	stop   context.CancelFunc
}

func (c *approvalFinishContext) start() {
	c.once.Do(func() {
		if c.Context.Err() != nil {
			c.active = c.Context
			return
		}
		c.active, c.stop = context.WithTimeout(context.WithoutCancel(c.Context), 5*time.Second)
	})
}

func (c *approvalFinishContext) Deadline() (time.Time, bool) {
	c.start()
	return c.active.Deadline()
}
func (c *approvalFinishContext) Done() <-chan struct{} {
	c.start()
	return c.active.Done()
}
func (c *approvalFinishContext) Err() error {
	c.start()
	return c.active.Err()
}
func (c *approvalFinishContext) close() {
	if c.stop != nil {
		c.stop()
	}
}
