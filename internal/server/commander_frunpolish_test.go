package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/commander"
	"github.com/Audacity88/eyrie-router/internal/embedded"
)

func TestFRUNPolishCommanderHistoryArray(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store, err := commander.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{commander: commander.New(commander.Config{Store: store})}
	read := func() string {
		t.Helper()
		w := httptest.NewRecorder()
		s.handleCommanderHistory(w, httptest.NewRequest(http.MethodGet, "/api/commander/history", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("history status = %d, want 200", w.Code)
		}
		return strings.TrimSpace(w.Body.String())
	}
	if body := read(); body != "[]" {
		t.Errorf("fresh history = %s, want []", body)
	}
	want := []embedded.Message{{Role: "assistant", Content: "Hello"}}
	if err := store.Append(want[0]); err != nil {
		t.Fatal(err)
	}
	var messages []embedded.Message
	if err := json.Unmarshal([]byte(read()), &messages); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || messages[0].Role != want[0].Role || messages[0].Content != want[0].Content {
		t.Fatalf("stored history did not round-trip: %+v", messages)
	}
	if err := store.Clear(); err != nil {
		t.Fatal(err)
	}
	if body := read(); body != "[]" {
		t.Errorf("cleared history = %s, want []", body)
	}
	if err := store.Rewrite(nil); err != nil {
		t.Fatal(err)
	}
	if body := read(); body != "[]" {
		t.Errorf("empty file history = %s, want []", body)
	}
}
