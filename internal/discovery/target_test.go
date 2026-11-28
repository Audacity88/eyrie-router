package discovery

import (
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
)

func TestTargetCodexAdapterUsesStorageIdentity(t *testing.T) {
	d := adapter.DiscoveredAgent{Name: "same-name", Framework: "codex", InstanceID: "runtime-1"}
	first := NewAgent(d)
	d.InstanceID = "runtime-2"
	if NewAgent(d).ID() == first.ID() {
		t.Fatal("repeated runtime names share active turns")
	}
	d.InstanceID, d.Name = "runtime-1", "renamed"
	if NewAgent(d).ID() != first.ID() {
		t.Fatal("display rename changed runtime ID")
	}
	d.InstanceID, d.ConfigPath = "", "/tmp/runtime-1/config.json"
	first = NewAgent(d)
	d.ConfigPath = "/tmp/runtime-2/config.json"
	if NewAgent(d).ID() == first.ID() {
		t.Fatal("external configs share active turns")
	}
}
