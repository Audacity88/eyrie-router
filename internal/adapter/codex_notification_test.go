package adapter

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"
)

// Use the fileChange sequence from 7d363d56's approval-relay fixture with
// the current adapter's decline response. The Approver bridge is not yet
// present in this base. Queue the whole sequence before the turn runs to
// check ordering independently of the readLoop/event-loop scheduling.
func TestCodexNotificationDrainBeforeApproval(t *testing.T) {
	const prefix = `{"method":"item/started","params":{"item":{"id":"i2","type":"fileChange","changes":[{"path":"/w/a.go","kind":"update","diff":"@@\n-a\n+b"}]}}}
{"id":"srv-1","method":"item/fileChange/requestApproval","params":{"itemId":"i2","threadId":"thr_fake","turnId":"u","startedAtMs":1}}
{"method":"item/agentMessage/delta","params":{"delta":"waiting-"}}
`
	events := runCodexNotificationFixture(t, prefix, true)
	if len(events) != 5 || events[0].Type != "tool_start" || events[1].Type != "error" || events[2].Type != "delta" || events[3].Type != "delta" || events[4].Type != "done" {
		t.Fatalf("events = %+v, want started item, approval handling, deltas, then done in wire order", events)
	}
	started := events[0]
	changes, _ := started.Args["changes"].([]any)
	if started.Tool != "fileChange" || started.ToolID != "i2" || len(changes) != 1 {
		t.Fatalf("started item = %+v, want fileChange i2 with one file", started)
	}
	change, _ := changes[0].(map[string]any)
	if change["path"] != "/w/a.go" || change["diff"] != "@@\n-a\n+b" {
		t.Fatalf("file context = %+v, want path and diff from item/started", change)
	}
	if events[2].Content != "waiting-" || events[3].Content != "after" || events[4].Content != "waiting-after" {
		t.Fatalf("deltas or terminal content out of order: %+v", events)
	}
}

func TestCodexNotificationOrderRequestBeforeDelta(t *testing.T) {
	const prefix = `{"id":"srv-1","method":"item/fileChange/requestApproval","params":{"itemId":"i2"}}
{"method":"item/agentMessage/delta","params":{"delta":"waiting-"}}
`
	events := runCodexNotificationFixture(t, prefix, true)
	if len(events) != 4 || events[0].Type != "error" || events[1].Type != "delta" || events[2].Type != "delta" || events[3].Type != "done" {
		t.Fatalf("events = %+v, want approval handling before later deltas and completion", events)
	}
	if events[1].Content != "waiting-" || events[2].Content != "after" || events[3].Content != "waiting-after" {
		t.Fatalf("deltas or terminal content out of order: %+v", events)
	}
}

func TestCodexNotificationOrderRequestBeforeCompletion(t *testing.T) {
	const prefix = `{"method":"item/started","params":{"item":{"id":"i2","type":"fileChange","changes":[{"path":"/w/a.go","kind":"update"}]}}}
{"id":"srv-1","method":"item/fileChange/requestApproval","params":{"itemId":"i2"}}
{"method":"turn/completed","params":{"turn":{"id":"u","status":"completed"}}}
`
	// Completion is already queued before the event loop starts. It must
	// neither hide the approval event nor prevent the decline response.
	events := runCodexNotificationFixture(t, prefix, false)
	if len(events) != 3 || events[0].Type != "tool_start" || events[0].ToolID != "i2" || events[1].Type != "error" || events[2].Type != "done" {
		t.Fatalf("events = %+v, want started item, approval handling, then completion", events)
	}
}

// A pending RPC reply acts as a barrier after all fixture messages have
// been queued. The fake server records the decline response, then sends
// the rest of the turn unless completion was included in the prefix.
func runCodexNotificationFixture(t *testing.T, prefix string, completeAfterResponse bool) []ChatEvent {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
	})
	c := newCodexRPCClient(inW, io.MultiReader(strings.NewReader(prefix+"{\"id\":1,\"result\":{}}\n"), outR))
	ready := make(chan codexRPCMessage, 1)
	c.pending["1"] = ready
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		c.readLoop()
	}()
	t.Cleanup(func() { c.shutdown(); _ = outW.Close(); <-readDone })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("fixture did not queue its notifications and approval")
	}
	response := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(inR)
		if !sc.Scan() {
			response <- "missing response"
			return
		}
		response <- sc.Text()
		if completeAfterResponse {
			_, _ = io.WriteString(outW, `{"method":"item/agentMessage/delta","params":{"delta":"after"}}
{"method":"turn/completed","params":{"turn":{"id":"u","status":"completed"}}}
`)
		}
		_ = outW.Close()
	}()
	ch := make(chan ChatEvent, 8)
	go runCodexStream(ctx, &lockedBuffer{}, c, nil, ch, func() {}, func() {}, time.Second)
	var events []ChatEvent
	for event := range ch {
		events = append(events, event)
	}
	select {
	case raw := <-response:
		var got struct {
			ID     string `json:"id"`
			Result struct {
				Decision string `json:"decision"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(raw), &got); err != nil || got.ID != "srv-1" || got.Result.Decision != "decline" {
			t.Fatalf("approval response = %s, error = %v; want srv-1 decline", raw, err)
		}
	case <-ctx.Done():
		t.Fatal("fixture got no approval response")
	}
	return events
}
