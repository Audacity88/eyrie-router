package server

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/Audacity88/eyrie-router/internal/projectstate"
)

// AttachProjectState forwards committed shared-state changes and terminal wake
// failures to the existing project event stream. It also observes changes made
// by other processes, and runs independently of webhook configuration. Attach
// before serving; the returned stop function waits for the reader to exit.
func (s *Server) AttachProjectState(ctx context.Context, store *projectstate.Store) func() {
	noop := func() {}
	if store == nil || s.events == nil {
		return noop
	}
	changeSeq, failureSeq, err := store.StateEventCursors(ctx)
	if err != nil {
		slog.Warn("project state events disabled", "reason", "state cursor unavailable")
		return noop
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				events, err := store.StateEventsSince(ctx, changeSeq, failureSeq)
				if err != nil {
					// A busy store must not lose events by advancing the cursor.
					continue
				}
				for _, event := range events {
					s.publishProjectStateEvent(event)
					if event.ChangeSeq > changeSeq {
						changeSeq = event.ChangeSeq
					}
					if event.FailureSeq > failureSeq {
						failureSeq = event.FailureSeq
					}
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(cancel)
		<-done
	}
}

func (s *Server) publishProjectStateEvent(event projectstate.StateEvent) {
	// Copy only the event metadata. Bodies, summaries, destinations and keys
	// never enter the dashboard event envelope.
	s.events.Publish(ProjectEvent{
		Type:      event.Type,
		ProjectID: event.ProjectID,
		Version:   event.Version,
		Sections:  append([]string(nil), event.Sections...),
		AgentID:   event.AgentID,
		Timestamp: time.Now().UTC(),
	})
}
