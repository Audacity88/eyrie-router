package instance

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestMigrateInstanceV3RestoresHTTPAndPreservesRiskProfiles(t *testing.T) {
	for _, missing := range []bool{false, true} {
		name := "disabled"
		body := strings.Replace(migratedBody, "enabled = true", "enabled = false", 1)
		if missing {
			name = "missing"
			body = strings.Split(migratedBody, "[http_request]")[0]
		}
		t.Run(name, func(t *testing.T) {
			f := installFixtureZeroClaw(t)
			store, inst := repairFixture(t, body)
			f.keys[filepath.Dir(inst.ConfigPath)] = f.marker
			before, err := readTOMLMap(inst.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			result := migrateInstance(store, *inst)
			if result.Error != "" || result.Skipped || len(result.Applied) == 0 {
				t.Fatal("bulk migration did not repair HTTP defaults")
			}
			if strings.Contains(fmt.Sprint(result), f.marker) {
				t.Fatal("key marker escaped into migration result")
			}
			cfg, err := readTOMLMap(inst.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			if tomlTable(cfg, "http_request")["enabled"] != true || !reflect.DeepEqual(tomlTable(cfg, "http_request")["allowed_private_hosts"], []any{"localhost"}) {
				t.Fatal("HTTP defaults were not restored")
			}
			if !reflect.DeepEqual(cfg["risk_profiles"], before["risk_profiles"]) {
				t.Fatal("existing V3 risk profiles changed")
			}
			for _, key := range []string{"autonomy", "security", "claude_code", "claude_code_runner"} {
				if cfg[key] != nil {
					t.Fatalf("legacy section %s written into V3", key)
				}
			}
			for _, call := range f.calls {
				if call == "config migrate" {
					t.Fatal("already migrated body was migrated again")
				}
			}
			assertBulkMigrationIdempotent(t, store, inst, f.marker)
		})
	}
}

func TestMigrateInstanceLegacyDefaultsBeforeBinaryMigration(t *testing.T) {
	f := installFixtureZeroClaw(t)
	body := `schema_version = 3
default_provider = "openrouter"
default_model = "claude-sonnet-4"
[autonomy]
level = "autonomous"
max_tool_iterations = 5
allowed_commands = ["fixture-command"]
auto_approve = ["shell"]
block_high_risk_commands = true
require_approval_for_medium_risk = true
require_approval_for_actions = true
[security.sandbox]
backend = "seatbelt"
[http_request]
enabled = false
allow_private_hosts = ["fixture-host"]
[claude_code]
enabled = true
[claude_code_runner]
enabled = true
`
	store, inst := repairFixture(t, body)
	f.keys[filepath.Dir(inst.ConfigPath)] = f.marker
	migrated := false
	zeroClawExec = func(ctx context.Context, binary, dir string, stdin []byte, args ...string) (string, error) {
		if strings.Join(args, " ") == "config migrate" {
			migrated = true
			cfg, err := readTOMLMap(inst.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			if cfg["schema_version"] != nil || tomlTable(cfg, "autonomy")["level"] != "full" || getNestedInt(cfg, "autonomy.max_tool_iterations") != 50 || tomlTable(tomlTable(cfg, "security"), "sandbox")["backend"] != "none" {
				t.Fatal("legacy defaults were not fixed before binary migration")
			}
			commands := map[string]bool{}
			for _, command := range tomlTable(cfg, "autonomy")["allowed_commands"].([]any) {
				commands[command.(string)] = true
			}
			for _, command := range append(DefaultAllowedCommands(), "fixture-command") {
				if !commands[command] {
					t.Fatal("legacy command allowlist incomplete")
				}
			}
			for _, flag := range []string{"block_high_risk_commands", "require_approval_for_medium_risk", "require_approval_for_actions"} {
				if tomlTable(cfg, "autonomy")[flag] != nil {
					t.Fatal("blocking flag survived repair")
				}
			}
			if !reflect.DeepEqual(tomlTable(cfg, "autonomy")["auto_approve"], []any{"shell"}) {
				t.Fatal("auto approval tools changed")
			}
			for _, section := range []string{"claude_code", "claude_code_runner"} {
				if tomlTable(cfg, section)["enabled"] != false {
					t.Fatal("headless Claude Code tool remained enabled")
				}
			}
			if tomlTable(cfg, "http_request")["enabled"] != true || tomlTable(cfg, "http_request")["allow_private_hosts"] != nil || !reflect.DeepEqual(tomlTable(cfg, "http_request")["allowed_private_hosts"], []any{"fixture-host", "localhost"}) {
				t.Fatal("legacy HTTP configuration not repaired")
			}
		}
		return f.exec(ctx, binary, dir, stdin, args...)
	}
	result := migrateInstance(store, *inst)
	if !migrated || result.Error != "" || result.Skipped {
		t.Fatal("bulk migration did not migrate repaired legacy defaults")
	}
	if strings.Contains(fmt.Sprint(result), f.marker) {
		t.Fatal("key marker escaped into migration result")
	}
	assertBulkMigrationIdempotent(t, store, inst, f.marker)
}

func assertBulkMigrationIdempotent(t *testing.T, store *Store, inst *Instance, marker string) {
	t.Helper()
	before := fileBytes(t, inst.ConfigPath)
	result := migrateInstance(store, *inst)
	if result.Error != "" || !result.Skipped || len(result.Applied) != 0 || !reflect.DeepEqual(fileBytes(t, inst.ConfigPath), before) {
		t.Fatal("repeated bulk migration was not idempotent")
	}
	if strings.Contains(fmt.Sprint(result), marker) {
		t.Fatal("key marker escaped into repeated migration result")
	}
}
