package embedded

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"testing"
)

type deliveryTransport func(*http.Request) (*http.Response, error)

func (f deliveryTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProviderNonDeliveryClassification(t *testing.T) {
	for _, kind := range []string{"openai", "anthropic"} {
		for _, mode := range []string{"invalid URL", "dial failure", "uncertain failure"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				base := "http://fixture"
				if mode == "invalid URL" {
					base = ":invalid"
				}
				client := &http.Client{Transport: deliveryTransport(func(*http.Request) (*http.Response, error) {
					if mode == "dial failure" {
						return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("fixture refused")}
					}
					return nil, errors.New("fixture connection lost")
				})}
				var p LLMProvider
				if kind == "openai" {
					v := NewOpenAICompatProvider("", base)
					v.client = client
					p = v
				} else {
					v := NewAnthropicProvider("", base)
					v.client = client
					p = v
				}
				for _, stream := range []bool{false, true} {
					var err error
					if stream {
						_, err = p.ChatStream(context.Background(), []Message{{Role: "user", Content: "fixture"}}, nil, "fixture", nil, func(string) {})
					} else {
						_, err = p.Chat(context.Background(), []Message{{Role: "user", Content: "fixture"}}, nil, "fixture", nil)
					}
					if err == nil || errors.Is(err, ErrChatNotDelivered) != (mode != "uncertain failure") {
						t.Fatalf("stream=%v err=%v", stream, err)
					}
				}
			})
		}
	}
}

func TestProviderRedirectDialFailureRemainsUncertain(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: deliveryTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			if trace := httptrace.ContextClientTrace(r.Context()); trace != nil && trace.GotConn != nil {
				trace.GotConn(httptrace.GotConnInfo{})
			}
			return &http.Response{StatusCode: http.StatusTemporaryRedirect, Header: http.Header{"Location": {"http://next-fixture"}}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		}
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("fixture refused")}
	})}
	req, err := http.NewRequest("POST", "http://fixture", strings.NewReader("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := providerDo(client, req); err == nil || errors.Is(err, ErrChatNotDelivered) {
		t.Fatalf("redirect lost delivery uncertainty: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls=%d, want redirect followed by dial failure", calls)
	}
}

type deliveryProvider struct {
	calls         int
	acceptedFirst bool
}

func (p *deliveryProvider) Chat(context.Context, []Message, []ToolDef, string, map[string]any) (*Response, error) {
	panic("not used")
}
func (p *deliveryProvider) ChatStream(_ context.Context, _ []Message, _ []ToolDef, _ string, _ map[string]any, _ func(string)) (*Response, error) {
	p.calls++
	if p.acceptedFirst && p.calls == 1 {
		tc := ToolCall{ID: "fixture"}
		tc.Function.Name = "fixture"
		tc.Function.Arguments = "{}"
		return &Response{ToolCalls: []ToolCall{tc}}, nil
	}
	return nil, ErrChatNotDelivered
}

func TestLoopOnlyFirstPromptCanBeUndelivered(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		t.Run(map[bool]string{false: "first prompt failed", true: "later prompt failed"}[accepted], func(t *testing.T) {
			provider := &deliveryProvider{acceptedFirst: accepted}
			tools := NewToolRegistry()
			tools.Register(&Tool{Name: "fixture", Execute: func(context.Context, map[string]any) (string, error) { return "fixture", nil }})
			loop := NewAgentLoop(provider, tools, DefaultLoopConfig(), NewLogBuffer(8))
			found := false
			for ev := range loop.Run(context.Background(), "", []Message{{Role: "user", Content: "fixture"}}, "fixture") {
				if ev.Type == "error" {
					found = true
					if ev.NotDelivered == accepted {
						t.Fatalf("event=%+v after accepted=%v", ev, accepted)
					}
				}
			}
			if !found {
				t.Fatal("missing error")
			}
		})
	}
}

func TestLoopCancelledBeforePromptReportsNonDelivery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	provider := &deliveryProvider{}
	loop := NewAgentLoop(provider, NewToolRegistry(), DefaultLoopConfig(), NewLogBuffer(8))
	count := 0
	for ev := range loop.Run(ctx, "", nil, "fixture") {
		count++
		if ev.Type != "error" || !ev.NotDelivered {
			t.Fatalf("event=%+v", ev)
		}
	}
	if count != 1 || provider.calls != 0 {
		t.Fatalf("events=%d provider calls=%d", count, provider.calls)
	}
}
