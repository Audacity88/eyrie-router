package adapter

import (
	"context"
	"errors"
	"time"
)

type projectChatDeadlineKey struct{}

type chatDispatchReceiptKey struct{}

// ErrChatNotDispatched proves that startup failed before any prompt was sent.
// Failed prompt writes or later transport loss must not carry this marker.
var ErrChatNotDispatched = errors.New("chat prompt was not dispatched")

// DeferredChatDispatcher reports prompt delivery separately from opening its
// stream. When WithChatDispatchReceipt is set, it emits "dispatched" after
// sending the prompt, or an error with NotDispatched before delivery.
type DeferredChatDispatcher interface {
	DeferredChatDispatch()
}

func WithChatDispatchReceipt(ctx context.Context) context.Context {
	return context.WithValue(ctx, chatDispatchReceiptKey{}, true)
}

func reportChatDispatch(ctx context.Context, ch chan<- ChatEvent) {
	if ctx.Value(chatDispatchReceiptKey{}) == true {
		// Before response events, this buffered channel has room even if
		// cancellation has already arrived. Never drop a delivery receipt.
		ch <- ChatEvent{Type: "dispatched"}
	}
}

// WithProjectChatTimeout lets interactive project chat own the whole-turn
// deadline, so an adapter's shorter default cannot silently truncate it.
// Other callers, including supervised workers, retain their existing limits.
func WithProjectChatTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	return context.WithValue(ctx, projectChatDeadlineKey{}, true), cancel
}

func chatTurnContext(ctx context.Context, fallback time.Duration) (context.Context, context.CancelFunc) {
	if ctx.Value(projectChatDeadlineKey{}) == true {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, fallback)
}
