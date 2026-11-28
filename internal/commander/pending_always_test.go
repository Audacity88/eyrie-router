package commander

import (
	"reflect"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/embedded"
)

func TestAlwaysAllow(t *testing.T) {
	s := NewPendingStore()
	if s.IsAlwaysAllowed("send_to_project") {
		t.Fatal("allowed before AllowAlways")
	}
	s.AllowAlways("send_to_project")
	s.AllowAlways("restart_agent")
	if !s.IsAlwaysAllowed("send_to_project") {
		t.Fatal("not allowed after AllowAlways")
	}
	if got := s.AlwaysAllowed(); !reflect.DeepEqual(got, []string{"restart_agent", "send_to_project"}) {
		t.Fatalf("AlwaysAllowed = %v", got)
	}
	s.RevokeAlways("send_to_project")
	if s.IsAlwaysAllowed("send_to_project") {
		t.Fatal("still allowed after RevokeAlways")
	}
}

func TestListOpen(t *testing.T) {
	s := NewPendingStore()
	a := s.Add("send_to_project", map[string]any{"message": "one"}, "one", "call_1")
	time.Sleep(time.Millisecond)
	b := s.Add("send_to_project", map[string]any{"message": "two"}, "two", "call_2")
	if _, err := s.Approve(a.ID); err != nil {
		t.Fatal(err)
	}
	open := s.ListOpen()
	if len(open) != 1 || open[0].ID != b.ID || open[0].ToolCallID != "call_2" {
		t.Fatalf("ListOpen = %+v", open)
	}
	open[0].Args["message"] = "mutated"
	if again := s.ListOpen(); again[0].Args["message"] != "two" {
		t.Fatal("ListOpen returned the stored args map, not a copy")
	}
}

func TestStringList(t *testing.T) {
	got := stringList([]any{"zeroclaw", " coordinator ", "", 3, nil})
	if !reflect.DeepEqual(got, []string{"zeroclaw", "coordinator"}) {
		t.Fatalf("stringList = %v", got)
	}
	if stringList(nil) != nil || stringList("x") != nil {
		t.Fatal("non-array should give nil")
	}
}

func TestFindUnresolvedToolCallsAfterReload(t *testing.T) {
	var a, b embedded.ToolCall
	a.ID, a.Function.Name = "a", "send_to_project"
	b.ID, b.Function.Name = "b", "send_to_project"
	h := []embedded.Message{
		{Role: "user", Content: "go"},
		{Role: "assistant", ToolCalls: []embedded.ToolCall{a, b}},
		{Role: "tool", ToolCallID: "a", Content: "ok"},
	}
	got := findUnresolvedToolCalls(h)
	if len(got) != 1 || got[0].ID != "b" {
		t.Fatalf("unresolved = %+v", got)
	}
}

func TestAlwaysKeyScopesByProject(t *testing.T) {
	s := NewPendingStore()
	a := map[string]any{"project_id": "p1", "message": "x"}
	b := map[string]any{"project_id": "p2", "message": "x"}
	s.AllowAlways(AlwaysKey("send_to_project", a))
	if !s.IsAlwaysAllowed(AlwaysKey("send_to_project", a)) {
		t.Fatal("p1 not allowed")
	}
	if s.IsAlwaysAllowed(AlwaysKey("send_to_project", b)) {
		t.Fatal("always-approve for p1 leaked to p2")
	}
	if AlwaysKey("restart_agent", map[string]any{"name": "x"}) != "restart_agent" {
		t.Fatal("tool without project should key by tool")
	}
}

func TestTryBeginIsExclusive(t *testing.T) {
	c := &Commander{}
	if !c.TryBegin() {
		t.Fatal("first TryBegin failed")
	}
	if c.TryBegin() {
		t.Fatal("second TryBegin succeeded while the first was held")
	}
	if !c.Running() {
		t.Fatal("Running false while held")
	}
	c.End()
	if c.Running() || !c.TryBegin() {
		t.Fatal("End did not release")
	}
}
