package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/fileutil"
)

var (
	ErrTargetMissing   = errors.New("target binding missing")
	ErrTargetAmbiguous = errors.New("target binding ambiguous")
	ErrTargetBlocked   = errors.New("target execution blocked")
)

// TargetBinding separates the visible identity from its storage and runtime IDs.
// Aliases are explicitly approved registry/guest author names, never inferred
// from DisplayName. NativeSessionID is the adapter session key; NativeThreadID
// is the runtime-owned thread it must already refer to, when known.
type TargetBinding struct {
	AgentID           string       `json:"agent_id"`
	DisplayName       string       `json:"display_name"`
	MachineID         string       `json:"machine_id"`
	Runtime           string       `json:"runtime"`
	RuntimeInstanceID string       `json:"runtime_instance_id"`
	RuntimeAlias      string       `json:"runtime_alias"`
	ConfigPath        string       `json:"config_path,omitempty"`
	NativeSessionID   string       `json:"native_session_id"`
	NativeThreadID    string       `json:"native_thread_id,omitempty"`
	ProjectID         string       `json:"project_id"`
	Role              string       `json:"role"`   // captain or worker
	Origin            string       `json:"origin"` // managed, discovered or track-only
	AuthorAliases     []string     `json:"author_aliases,omitempty"`
	OfferingID        string       `json:"offering_id,omitempty"`
	ConfigModel       string       `json:"config_model"`
	ModelMapping      ModelMapping `json:"model_mapping"`

	// Store-owned fingerprint; never refreshed from mutable config on dispatch.
	CodexRuntimeIdentity string `json:"codex_runtime_identity,omitempty"`
}

type ModelMapping struct {
	State string `json:"state"`           // mapped, unmapped or ambiguous
	Model string `json:"model,omitempty"` // exact runtime model
}

// CatalogOffering is the mapping projection supplied by the catalog owner.
// This is not a picker or a second catalog. Names and model substrings are
// deliberately absent; only exact IDs and explicit config aliases resolve.
type CatalogOffering struct {
	ID            string   `json:"id"`
	Runtime       string   `json:"runtime"`
	Model         string   `json:"model"`
	ConfigAliases []string `json:"config_aliases,omitempty"`
}

func (b TargetBinding) Validate(projectID string) error {
	for _, v := range []string{b.AgentID, b.DisplayName, b.MachineID, b.Runtime,
		b.RuntimeInstanceID, b.RuntimeAlias, b.NativeSessionID, b.ConfigModel} {
		if strings.TrimSpace(v) == "" || v != strings.TrimSpace(v) {
			return fmt.Errorf("target fields must be nonempty and trimmed")
		}
	}
	if b.ProjectID != projectID || projectID == "" {
		return fmt.Errorf("target belongs to a different project")
	}
	if b.Role != "captain" && b.Role != "worker" {
		return fmt.Errorf("target role must be captain or worker")
	}
	switch b.Runtime {
	case "zeroclaw", "openclaw", "picoclaw", "hermes", "codex", "embedded":
	case "external":
		if b.Origin != "track-only" {
			return fmt.Errorf("external runtime must be track-only")
		}
	default:
		return fmt.Errorf("unsupported target runtime")
	}
	if b.Origin != "managed" && b.Origin != "discovered" && b.Origin != "track-only" {
		return fmt.Errorf("invalid target origin")
	}
	if b.ConfigPath != "" && !filepath.IsAbs(b.ConfigPath) {
		return fmt.Errorf("target config_path must be absolute")
	}
	if b.Origin != "managed" && b.Runtime != "external" && b.ConfigPath == "" {
		return fmt.Errorf("external target needs an explicit config_path")
	}
	for _, alias := range b.AuthorAliases {
		if strings.TrimSpace(alias) == "" || alias != strings.TrimSpace(alias) {
			return fmt.Errorf("author aliases must be nonempty and trimmed")
		}
	}
	switch b.ModelMapping.State {
	case "mapped":
		if strings.TrimSpace(b.OfferingID) == "" || strings.TrimSpace(b.ModelMapping.Model) == "" {
			return fmt.Errorf("mapped target needs an offering ID and exact model")
		}
	case "unmapped", "ambiguous":
		if b.ModelMapping.Model != "" {
			return fmt.Errorf("unresolved model mapping cannot have a runtime model")
		}
	default:
		return fmt.Errorf("explicit model mapping state required")
	}
	return nil
}

// ExternallyWoken targets are tracked by Eyrie but have no adapter or lifecycle.
func (b TargetBinding) ExternallyWoken() bool {
	return b.Runtime == "external" && b.Origin == "track-only"
}

// MapConfigModel never selects among multiple matches, even if their model
// strings agree. OfferingID, when supplied, restricts the catalog search.
func MapConfigModel(runtime, configModel, offeringID string, offerings []CatalogOffering) (string, ModelMapping) {
	var matches []CatalogOffering
	for _, o := range offerings {
		if o.ID == "" || o.Model == "" || o.Runtime != runtime || (offeringID != "" && o.ID != offeringID) {
			continue
		}
		if configModel == o.Model || slices.Contains(o.ConfigAliases, configModel) {
			matches = append(matches, o)
		}
	}
	switch len(matches) {
	case 0:
		return offeringID, ModelMapping{State: "unmapped"}
	case 1:
		return matches[0].ID, ModelMapping{State: "mapped", Model: matches[0].Model}
	default:
		return offeringID, ModelMapping{State: "ambiguous"}
	}
}

// SetTargetBindings atomically replaces only the routing map. It does not
// assign roster roles, change identity files or migrate runtime state.
// The expected revision must match under the shared write lock. On ErrConflict,
// reload and review the current map before replacing it. Success returns the
// persisted snapshot with its new revision, invalidating older snapshots.
func (s *Store) SetTargetBindings(id string, expectedRevision uint64, bindings []TargetBinding, offerings []CatalogOffering) (*Project, error) {
	if err := validateProjectID(id); err != nil {
		return nil, err
	}
	bindings = slices.Clone(bindings)
	var unmapped []string
	seen := map[string]bool{}
	for i := range bindings {
		b := &bindings[i]
		b.OfferingID, b.ModelMapping = MapConfigModel(b.Runtime, b.ConfigModel, b.OfferingID, offerings)
		if err := b.Validate(id); err != nil {
			return nil, err
		}
		if seen[b.AgentID] {
			return nil, fmt.Errorf("duplicate agent_id: %w", ErrTargetAmbiguous)
		}
		seen[b.AgentID] = true
		if b.ModelMapping.State != "mapped" && !slices.Contains(unmapped, b.ConfigModel) {
			unmapped = append(unmapped, b.ConfigModel)
		}
	}
	slices.Sort(unmapped)
	unlock, err := s.lockWrite()
	if err != nil {
		return nil, err
	}
	defer unlock()
	data, err := os.ReadFile(s.path(id))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var p Project
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, err
	}
	if p.Revision != expectedRevision {
		return nil, ErrConflict
	}
	freezeCodexRuntimeIdentities(bindings, p.TargetBindings)
	p.TargetBindings, p.UnmappedConfigModels = bindings, unmapped
	p.Revision++
	p.UpdatedAt = time.Now()
	data, err = json.MarshalIndent(p, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := fileutil.AtomicWrite(s.path(id), data, 0o600); err != nil {
		return nil, err
	}
	return &p, nil
}

// Preserve the first explicit runtime identity across config/registry edits.
// Legacy explicit bindings remain unresolved: reading their current file cannot
// reconstruct an original identity. A first explicit path is a binding write,
// not dispatch-time discovery. Unavailable configs also remain unresolved.
func freezeCodexRuntimeIdentities(bindings, previous []TargetBinding) {
	for i := range bindings {
		b := &bindings[i]
		b.CodexRuntimeIdentity = "" // Ignore caller-supplied fingerprints.
		if b.Runtime != adapter.FrameworkCodex {
			continue
		}
		var old *TargetBinding
		for j := range previous {
			if previous[j].AgentID == b.AgentID && previous[j].Runtime == adapter.FrameworkCodex {
				old = &previous[j]
				break
			}
		}
		if old != nil {
			b.CodexRuntimeIdentity = old.CodexRuntimeIdentity
			if old.CodexRuntimeIdentity != "" || old.ConfigPath != "" {
				continue
			}
		}
		if b.ConfigPath != "" {
			b.CodexRuntimeIdentity, _ = adapter.CodexRuntimeIdentity(b.ConfigPath)
		}
	}
}

// ResolveTarget accepts a stable agent ID or an approved author alias. Display
// names and native runtime aliases are not routing selectors. ID/alias
// collisions also fail closed; there is no preference for the first row.
func (p *Project) ResolveTarget(ref string) (*TargetBinding, error) {
	var found *TargetBinding
	for i := range p.TargetBindings {
		b := &p.TargetBindings[i]
		matches := b.AgentID == ref || slices.ContainsFunc(b.AuthorAliases, func(alias string) bool {
			return strings.EqualFold(alias, ref)
		})
		if !matches {
			continue
		}
		if found != nil {
			return nil, ErrTargetAmbiguous
		}
		found = b
	}
	if found == nil {
		return nil, ErrTargetMissing
	}
	if err := found.Validate(p.ID); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTargetBlocked, err)
	}
	copy := *found
	copy.AuthorAliases = slices.Clone(found.AuthorAliases)
	return &copy, nil
}

func (b TargetBinding) CheckExecution(machineID string, launch bool) error {
	if err := b.Validate(b.ProjectID); err != nil {
		return fmt.Errorf("%w: %v", ErrTargetBlocked, err)
	}
	if b.MachineID != machineID {
		return fmt.Errorf("%w: target is on another machine", ErrTargetBlocked)
	}
	if b.Origin == "track-only" || (launch && b.Origin != "managed") {
		return fmt.Errorf("%w: runtime origin does not permit this action", ErrTargetBlocked)
	}
	if b.ModelMapping.State != "mapped" {
		return fmt.Errorf("%w: config model is %s", ErrTargetBlocked, b.ModelMapping.State)
	}
	return nil
}
