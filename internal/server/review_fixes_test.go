package server

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMarkIfCut(t *testing.T) {
	live := context.Background()
	if got := markIfCut(agentStreamResult{display: "full"}, live); got.display != "full" {
		t.Fatalf("live ctx changed reply: %q", got.display)
	}
	dead, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-dead.Done()
	got := markIfCut(agentStreamResult{display: "half"}, dead)
	if !strings.HasSuffix(got.display, cutOffMarker) {
		t.Fatalf("cut reply not marked: %q", got.display)
	}
	if markIfCut(agentStreamResult{}, dead).display != "" {
		t.Fatal("empty reply should stay empty (so it counts as no reply)")
	}
}

// Keepalive and WriteEvent write from different goroutines; run with -race.
func TestSSEKeepaliveConcurrentWrites(t *testing.T) {
	rec := httptest.NewRecorder()
	sse, err := NewSSEWriter(rec)
	if err != nil {
		t.Fatal(err)
	}
	stop := sse.Keepalive(time.Millisecond)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = sse.WriteEvent(map[string]string{"type": "x"}) }()
	}
	wg.Wait()
	time.Sleep(5 * time.Millisecond)
	stop()
	stop() // idempotent
	body := rec.Body.String()
	if !strings.HasPrefix(body, ": keepalive\n\n") {
		t.Fatalf("first bytes should be the keepalive comment, got %q", body[:min(len(body), 40)])
	}
	if strings.Count(body, "data: ") != 50 {
		t.Fatalf("want 50 data frames, got %d", strings.Count(body, "data: "))
	}
}
