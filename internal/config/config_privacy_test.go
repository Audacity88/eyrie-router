package config

import "testing"

func TestFRUNPrivacyCommandRoomConfigRoundTrip(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := Load()
	if err != nil || cfg.CommandRoom.MeshDir != "~/.eyrie/agent-mesh" {
		t.Fatalf("default mesh dir = %q, %v", cfg.CommandRoom.MeshDir, err)
	}
	cfg.CommandRoom.MeshDir = "~/private/mesh"
	if err := Save(cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load()
	if err != nil || loaded.CommandRoom != cfg.CommandRoom {
		t.Fatalf("loaded command room = %#v, %v; want %#v", loaded.CommandRoom, err, cfg.CommandRoom)
	}
}
