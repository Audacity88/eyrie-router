package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/projectstate"
)

func TestProjectStateChangedEvent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "state.db")
	reader, err := projectstate.Open(path, projectstate.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := reader.CreateProject(ctx, "project", "Shared project", "writer"); err != nil {
		t.Fatal(err)
	}
	// A separate connection represents a CLI or another bridge process. Event
	// delivery must not depend on writes through the attached Store value.
	writer, err := projectstate.Open(path, projectstate.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	s := &Server{events: NewEventBus()}
	stop := s.AttachProjectState(ctx, reader)
	defer stop()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/projects/{id}/events", s.handleProjectEvents)
	httpServer := httptest.NewServer(mux)
	defer httpServer.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL+"/api/projects/project/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := httpServer.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("event stream status=%d type=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	scanner := bufio.NewScanner(resp.Body)
	connected := readProjectStateEvent(t, scanner)
	if connected["type"] != "connected" {
		t.Fatalf("first stream event = %#v", connected)
	}
	_, _, err = writer.PutSection(ctx, projectstate.PutRequest{
		ProjectID: "project", Section: "state", Actor: "writer",
		Body: "private section body", Summary: "private change summary",
	})
	if err != nil {
		t.Fatal(err)
	}
	event := readProjectStateEvent(t, scanner)
	if event["type"] != "project_state.changed" || event["project_id"] != "project" ||
		event["version"] != float64(1) || event["agent_id"] != "writer" ||
		!reflect.DeepEqual(event["sections"], []any{"state"}) {
		t.Fatalf("changed event = %#v", event)
	}
	assertContentFreeProjectStateEvent(t, event)
	stop()
	stop() // Shutdown may follow an earlier bridge-start failure cleanup.
}

func readProjectStateEvent(t *testing.T, scanner *bufio.Scanner) map[string]any {
	t.Helper()
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
			t.Fatal(err)
		}
		return event
	}
	t.Fatalf("event stream ended: %v", scanner.Err())
	return nil
}

func assertContentFreeProjectStateEvent(t *testing.T, event map[string]any) {
	t.Helper()
	allowed := map[string]bool{"type": true, "project_id": true, "version": true,
		"sections": true, "agent_id": true, "timestamp": true}
	for key := range event {
		if !allowed[key] {
			t.Errorf("unexpected shared-state event field %q", key)
		}
	}
	body, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"private section body", "private change summary", "wake_ref", "summary_sha256"} {
		if strings.Contains(string(body), content) {
			t.Errorf("shared-state event contains %q", content)
		}
	}
}

func TestProjectStateNotifyFailedEvent(t *testing.T) {
	s := &Server{events: NewEventBus()}
	ch := s.events.Subscribe("project")
	defer s.events.Unsubscribe("project", ch)
	s.publishProjectStateEvent(projectstate.StateEvent{
		Type: "project_state.notify_failed", ProjectID: "project", Version: 7,
		Sections: []string{"state", "open_items"}, AgentID: "subscriber", FailureSeq: 3,
	})
	select {
	case event := <-ch:
		if event.Type != "project_state.notify_failed" || event.ProjectID != "project" ||
			event.AgentID != "subscriber" || event.Version != 7 {
			t.Fatalf("failed event = %#v", event)
		}
		data, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		assertContentFreeProjectStateEvent(t, fields)
	default:
		t.Fatal("terminal wake failure did not reach the existing event bus")
	}
}
