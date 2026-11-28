package discovery

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/config"
)

var (
	ErrAgentNotFound  = errors.New("agent not found")
	ErrAgentAmbiguous = errors.New("agent reference is ambiguous; use an instance ID")
)

// CanonicalConfigPath identifies the config location independently of spelling
// or symlink aliases. It does not read the config's contents.
func CanonicalConfigPath(path string) string {
	if path == "" {
		return ""
	}
	path = config.ExpandHome(path)
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	return filepath.Clean(path)
}

// ConfigInstanceID is deterministic across scans and restarts. Names, runtime
// frameworks and approved author aliases are not part of this identity.
func ConfigInstanceID(path string) string {
	path = CanonicalConfigPath(path)
	if path == "" {
		return ""
	}
	return fmt.Sprintf("discovered-%x", sha256.Sum256([]byte(path)))
}

// ManagedInstance distinguishes provisioned storage IDs from discovered IDs.
func ManagedInstance(d adapter.DiscoveredAgent) bool {
	return d.InstanceID != "" && !strings.HasPrefix(d.InstanceID, "discovered-")
}

// AgentID retains managed IDs and supplies a config identity for external
// adapters. Only agents with no config location fall back to their name.
func AgentID(d adapter.DiscoveredAgent) string {
	if d.InstanceID != "" {
		return d.InstanceID
	}
	if id := ConfigInstanceID(d.ConfigPath); id != "" {
		return id
	}
	return d.Name
}

// Find accepts a storage ID or an unambiguous native name. Display names and
// registry/guest author aliases are resolved only by the approved target map.
func (r Result) Find(ref string) (*AgentResult, error) {
	var found *AgentResult
	for i := range r.Agents {
		ar := &r.Agents[i]
		if ar.Agent.Name != ref && (ar.Agent.InstanceID == "" || ar.Agent.InstanceID != ref) {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("%w: %q", ErrAgentAmbiguous, ref)
		}
		found = ar
	}
	if found == nil {
		return nil, fmt.Errorf("%w: %q", ErrAgentNotFound, ref)
	}
	return found, nil
}
