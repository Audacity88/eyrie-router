package project

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Audacity88/eyrie-router/internal/fileutil"
)

// FieldUpdates contains only fields submitted by a project edit. Nil fields
// are omitted, including a null deadline, as in the project HTTP API.
type FieldUpdates struct {
	Name                *string    `json:"name"`
	Description         *string    `json:"description"`
	Goal                *string    `json:"goal"`
	Status              *string    `json:"status"`
	OrchestratorID      *string    `json:"orchestrator_id"`
	DefaultRespondentID *string    `json:"default_respondent_id"`
	Progress            *int       `json:"progress"`
	Deadline            *time.Time `json:"deadline"`
}

// UpdateFields compares only submitted fields with the caller's initial read
// under the shared write lock. An intervening change to any submitted field returns
// ErrConflict without writing anything; unrelated changes survive. This is a
// value precondition, so a field changed and restored to its initial value is
// accepted. The returned project includes the persisted revision and timestamp.
func (s *Store) UpdateFields(expected Project, update FieldUpdates) (*Project, error) {
	return s.updateFields(expected.ID, func(p *Project) (bool, error) {
		deadlineChanged := (p.Deadline == nil) != (expected.Deadline == nil)
		if p.Deadline != nil && expected.Deadline != nil {
			deadlineChanged = !p.Deadline.Equal(*expected.Deadline)
		}
		if update.Name != nil && p.Name != expected.Name ||
			update.Description != nil && p.Description != expected.Description ||
			update.Goal != nil && p.Goal != expected.Goal ||
			update.Status != nil && p.Status != expected.Status ||
			update.OrchestratorID != nil && p.OrchestratorID != expected.OrchestratorID ||
			update.DefaultRespondentID != nil && p.DefaultRespondentID != expected.DefaultRespondentID ||
			update.Progress != nil && p.Progress != expected.Progress ||
			update.Deadline != nil && deadlineChanged {
			return false, fmt.Errorf("project %q: %w", expected.ID, ErrConflict)
		}
		if update.Name != nil {
			if *update.Name == "" {
				return false, fmt.Errorf("project name cannot be empty")
			}
			p.Name = *update.Name
		}
		if update.Description != nil {
			p.Description = *update.Description
		}
		if update.Goal != nil {
			p.Goal = *update.Goal
		}
		if update.Status != nil {
			status := ProjectStatus(*update.Status)
			if !status.Valid() || !CanTransition(p.Status, status) {
				return false, fmt.Errorf("cannot transition from %q to %q", p.Status, status)
			}
			p.Status = status
		}
		if update.OrchestratorID != nil {
			p.OrchestratorID = *update.OrchestratorID
		}
		if update.DefaultRespondentID != nil {
			if ref := *update.DefaultRespondentID; ref != "" && !p.HasMember(ref) {
				return false, fmt.Errorf("project %q membership changed: %w", expected.ID, ErrConflict)
			}
			p.DefaultRespondentID = *update.DefaultRespondentID
		}
		p.ClearInvalidDefaultRespondent()
		if update.Progress != nil {
			if *update.Progress < 0 || *update.Progress > 100 {
				return false, fmt.Errorf("progress must be 0-100")
			}
			p.Progress = *update.Progress
		}
		if update.Deadline != nil {
			p.Deadline = update.Deadline
		}
		return true, nil
	})
}

// LinkCaptain updates only the captain, provided it has not changed since
// instance creation began. Unrelated project edits are preserved.
func (s *Store) LinkCaptain(projectID, expectedCaptainID, instanceID string) error {
	if strings.TrimSpace(instanceID) == "" {
		return fmt.Errorf("instanceID is required")
	}
	_, err := s.updateFields(projectID, func(p *Project) (bool, error) {
		if p.OrchestratorID != expectedCaptainID {
			return false, fmt.Errorf("project %q captain changed: %w", projectID, ErrConflict)
		}
		if p.OrchestratorID == instanceID {
			return false, nil
		}
		p.OrchestratorID = instanceID
		return true, nil
	})
	return err
}

// RemoveAgents removes only the supplied roster entries, preserving agents
// added while a reset was in progress. It returns the current persisted project.
func (s *Store) RemoveAgents(projectID string, instanceIDs []string) (*Project, error) {
	for _, id := range instanceIDs {
		if strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("instanceID is required")
		}
	}
	return s.updateFields(projectID, func(p *Project) (bool, error) {
		before := len(p.RoleAgentIDs)
		p.RoleAgentIDs = slices.DeleteFunc(p.RoleAgentIDs, func(id string) bool {
			return slices.Contains(instanceIDs, id)
		})
		return len(p.RoleAgentIDs) != before, nil
	})
}

// ClearInstanceReferences removes an instance from the current roster and
// clears the captain only if it still references that instance.
func (s *Store) ClearInstanceReferences(projectID, instanceID string) error {
	if strings.TrimSpace(instanceID) == "" {
		return fmt.Errorf("instanceID is required")
	}
	_, err := s.updateFields(projectID, func(p *Project) (bool, error) {
		changed := p.OrchestratorID == instanceID
		if changed {
			p.OrchestratorID = ""
		}
		before := len(p.RoleAgentIDs)
		p.RoleAgentIDs = slices.DeleteFunc(p.RoleAgentIDs, func(id string) bool { return id == instanceID })
		return changed || len(p.RoleAgentIDs) != before, nil
	})
	return err
}

// updateFields reads, changes and persists fields under the shared write lock.
func (s *Store) updateFields(id string, change func(*Project) (bool, error)) (*Project, error) {
	if err := validateProjectID(id); err != nil {
		return nil, err
	}
	unlock, err := s.lockWrite()
	if err != nil {
		return nil, err
	}
	defer unlock()
	data, err := os.ReadFile(s.path(id))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("project %q: %w", id, ErrNotFound)
		}
		return nil, err
	}
	var p Project
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, err
	}
	changed, err := change(&p)
	if err != nil {
		return nil, err
	}
	if p.ClearInvalidDefaultRespondent() {
		changed = true
	}
	if !changed {
		return &p, nil
	}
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
