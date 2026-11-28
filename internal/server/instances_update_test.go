package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/instance"
)

// Change metadata after the handler's initial read, while it decodes the body.
type instanceUpdateBody struct {
	io.Reader
	beforeRead func()
}

func (b *instanceUpdateBody) Read(p []byte) (int, error) {
	if b.beforeRead != nil {
		f := b.beforeRead
		b.beforeRead = nil
		f()
	}
	return b.Reader.Read(p)
}

func TestUpdateInstancePreservesConcurrentRepairAndStatus(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store, err := instance.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	inst := instance.Instance{ID: "fixture", Name: "before", Framework: "zeroclaw", Status: instance.StatusStopped, WorkspacePath: "/fixture/old"}
	if err := store.Save(inst); err != nil {
		t.Fatal(err)
	}
	body := &instanceUpdateBody{Reader: strings.NewReader(`{"name":"after","display_name":"Fixture"}`), beforeRead: func() {
		current, err := store.Get(inst.ID)
		if err != nil {
			t.Fatal(err)
		}
		current.WorkspacePath = "/fixture/migrated"
		if err := store.Save(*current); err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateStatus(inst.ID, instance.StatusStarting); err != nil {
			t.Fatal(err)
		}
	}}
	req := httptest.NewRequest(http.MethodPut, "/api/instances/fixture", body)
	req.SetPathValue("id", inst.ID)
	recorder := httptest.NewRecorder()
	s := &Server{instanceStore: store}
	s.handleUpdateInstance(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("update status: %d", recorder.Code)
	}
	saved, err := store.Get(inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Name != "after" || saved.DisplayName != "Fixture" || saved.WorkspacePath != "/fixture/migrated" || saved.Status != instance.StatusStarting {
		t.Fatal("name update overwrote concurrent repair or lifecycle metadata")
	}
	if err := store.Save(instance.Instance{ID: "other", Name: "taken"}); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodPut, "/api/instances/fixture", strings.NewReader(`{"name":"taken"}`))
	req.SetPathValue("id", inst.ID)
	recorder = httptest.NewRecorder()
	s.handleUpdateInstance(recorder, req)
	if recorder.Code != http.StatusBadRequest {
		t.Fatal("duplicate name accepted")
	}
}
