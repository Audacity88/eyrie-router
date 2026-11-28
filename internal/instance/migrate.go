package instance

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	econfig "github.com/Audacity88/eyrie-router/internal/config"
)

// MigrationResult reports what happened to a single instance.
type MigrationResult struct {
	InstanceID   string   `json:"instance_id"`
	InstanceName string   `json:"instance_name"`
	Framework    string   `json:"framework"`
	Applied      []string `json:"applied,omitempty"` // human-readable descriptions of changes
	Skipped      bool     `json:"skipped,omitempty"` // true if no changes needed
	Error        string   `json:"error,omitempty"`
}

// MigrateAll applies config migrations to all provisioned instances.
// Each migration is idempotent. ZeroClaw uses the guarded per-instance repair
// path, including daemon refusal and recovery backups.
func MigrateAll() ([]MigrationResult, error) {
	store, err := NewStore()
	if err != nil {
		return nil, fmt.Errorf("opening instance store: %w", err)
	}
	instances, err := store.List()
	if err != nil {
		return nil, fmt.Errorf("listing instances: %w", err)
	}

	var results []MigrationResult
	for _, inst := range instances {
		result := migrateInstance(store, inst)
		results = append(results, result)
	}
	return results, nil
}

func migrateInstance(store *Store, inst Instance) MigrationResult {
	r := MigrationResult{
		InstanceID:   inst.ID,
		InstanceName: inst.Name,
		Framework:    inst.Framework,
	}

	switch inst.Framework {
	case "zeroclaw":
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		rep, err := RepairZeroClaw(ctx, store, &inst, RepairOptions{})
		if rep != nil {
			r.Applied = rep.Changes
		}
		if err != nil {
			r.Error = err.Error()
			return r
		}
		r.Skipped = len(r.Applied) == 0
	default:
		r.Skipped = true
	}
	return r
}

// zeroclaw migration rule: a key path, the required value, and a reason.
type tomlRule struct {
	path   string // dot-separated: "security.sandbox.backend"
	value  any    // required value
	reason string // human-readable why
}

// Current ZeroClaw migration rules. Add new rules here as provisioner
// defaults change. Each rule is applied only if the current value doesn't
// match — existing correct values are left untouched.
var zeroClawRules = []tomlRule{
	{
		path:   "autonomy.level",
		value:  "full",
		reason: "ZeroClaw rejects 'autonomous'; expects readonly/supervised/full",
	},
	{
		path:   "security.sandbox.backend",
		value:  "none",
		reason: "macOS seatbelt blocks basic commands even inside workspace",
	},
	{
		path:   "http_request.enabled",
		value:  true,
		reason: "agents need HTTP access for Eyrie API calls",
	},
}

// zeroClawEnsureCommands references the shared default list.
// Migration adds any missing commands without removing existing ones.
var zeroClawEnsureCommands = DefaultAllowedCommands()

// fixZeroClawDefaults preserves the provisioner's required defaults inside
// guarded repair. Legacy autonomy settings must be fixed before ZeroClaw moves
// them into V3 risk profiles; existing V3 risk profiles are left intact.
func fixZeroClawDefaults(cfg map[string]any) []string {
	var applied []string
	v3 := isZeroClawV3(cfg)
	for _, rule := range zeroClawRules {
		if v3 && !strings.HasPrefix(rule.path, "http_request.") {
			continue
		}
		if setNestedValue(cfg, rule.path, rule.value) {
			applied = append(applied, fmt.Sprintf("%s = %v (%s)", rule.path, rule.value, rule.reason))
		}
	}
	if !v3 {
		if current := getNestedInt(cfg, "autonomy.max_tool_iterations"); current < 50 {
			setNestedValue(cfg, "autonomy.max_tool_iterations", int64(50))
			applied = append(applied, fmt.Sprintf("autonomy.max_tool_iterations: %d → 50 (default too low for working agents)", current))
		}
		if added := ensureAllowedCommands(cfg); len(added) > 0 {
			applied = append(applied, fmt.Sprintf("autonomy.allowed_commands: added %s", strings.Join(added, ", ")))
		}
		if removeBlockingFlags(cfg) {
			applied = append(applied, "autonomy: removed blocking flags and disabled Claude Code tools for headless operation")
		}
	}
	if c := fixHTTPRequestPrivateHosts(cfg); c != "" {
		applied = append(applied, c)
	}
	return applied
}

// --- Helpers ---

// setNestedValue sets a dot-path key in a nested map. Returns true if the
// value was changed (i.e., it was different or missing).
func setNestedValue(m map[string]any, path string, value any) bool {
	// Read existing value for change detection before writing.
	// If any intermediate key doesn't resolve to a map, the path doesn't
	// exist yet — treat that as "changed" so the write proceeds and the
	// migration is logged.
	parts := strings.Split(path, ".")
	existing := m
	resolved := true
	for _, p := range parts[:len(parts)-1] {
		next, ok := existing[p].(map[string]any)
		if !ok {
			resolved = false
			break
		}
		existing = next
	}
	if resolved && len(parts) > 0 {
		if old := existing[parts[len(parts)-1]]; fmt.Sprintf("%v", old) == fmt.Sprintf("%v", value) {
			return false
		}
	}
	return econfig.SetNestedValue(m, path, value)
}

// getNestedInt reads an integer from a dot-path in a nested map.
func getNestedInt(m map[string]any, path string) int {
	parts := strings.Split(path, ".")
	current := m
	for i := 0; i < len(parts)-1; i++ {
		next, ok := current[parts[i]].(map[string]any)
		if !ok {
			return 0
		}
		current = next
	}
	key := parts[len(parts)-1]
	switch v := current[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}

// ensureAllowedCommands adds missing commands to autonomy.allowed_commands.
// Returns the list of commands that were added.
func ensureAllowedCommands(cfg map[string]any) []string {
	autonomy, ok := cfg["autonomy"].(map[string]any)
	if !ok {
		autonomy = make(map[string]any)
		cfg["autonomy"] = autonomy
	}

	// Read existing commands
	existing := make(map[string]bool)
	if cmds, ok := autonomy["allowed_commands"].([]any); ok {
		for _, c := range cmds {
			if s, ok := c.(string); ok {
				existing[s] = true
			}
		}
	}

	// Add missing ones — sort existing keys for deterministic output
	var added []string
	sorted := make([]string, 0, len(existing))
	for k := range existing {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	result := make([]any, 0, len(sorted))
	for _, k := range sorted {
		result = append(result, k)
	}
	for _, cmd := range zeroClawEnsureCommands {
		if !existing[cmd] {
			result = append(result, cmd)
			added = append(added, cmd)
		}
	}
	if len(added) > 0 {
		autonomy["allowed_commands"] = result
	}
	return added
}

// removeBlockingFlags strips autonomy flags that override the allowed_commands
// allowlist. These were added by a previous provisioner version but break shell
// access because ZeroClaw classifies curl as high-risk.
//
// WHY auto_approve is NOT in this list: the provisioner intentionally sets
// auto_approve to a list of unblocked tools (Bash, Read, Write, http_request,
// web_fetch) because headless agents have no terminal to click "approve".
// Deleting it would cause Bash calls to hang waiting for approval. See
// provisioner.go.
func removeBlockingFlags(cfg map[string]any) bool {
	aut, ok := cfg["autonomy"].(map[string]any)
	if !ok {
		return false
	}
	changed := false
	for _, key := range []string{
		"block_high_risk_commands",
		"require_approval_for_medium_risk",
		"require_approval_for_actions",
	} {
		if _, exists := aut[key]; exists {
			delete(aut, key)
			changed = true
		}
	}
	// Ensure claude_code tools are disabled — their Bash tool has its own
	// permission system that blocks commands for headless agents. ZeroClaw's
	// native "shell" tool respects the autonomy config directly.
	for _, key := range []string{"claude_code", "claude_code_runner"} {
		section, ok := cfg[key].(map[string]any)
		if !ok {
			section = make(map[string]any)
			cfg[key] = section
		}
		if enabled, exists := section["enabled"]; !exists || enabled != false {
			section["enabled"] = false
			changed = true
		}
	}
	return changed
}
