package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/mailbox"
	"github.com/Audacity88/eyrie-router/internal/project"
)

// These DTOs are an allowlist. AgentStatus.CurrentTask, health errors, config,
// transcripts and tool events must never be serialized by this endpoint.
type agentStatusView struct {
	Name              string                `json:"name"`
	DisplayName       string                `json:"display_name,omitempty"`
	Framework         string                `json:"framework"`
	Runtime           string                `json:"runtime"`
	Origin            string                `json:"origin"`
	RuntimeInstanceID string                `json:"runtime_instance_id,omitempty"`
	Alive             bool                  `json:"alive"`
	State             string                `json:"state"`
	Busy              bool                  `json:"busy"`
	CurrentTask       string                `json:"current_task,omitempty"`
	SessionID         string                `json:"session_id,omitempty"`
	TaskID            string                `json:"task_id,omitempty"`
	AttemptID         string                `json:"attempt_id,omitempty"`
	LastProgress      *time.Time            `json:"last_progress_at,omitempty"`
	Stale             bool                  `json:"stale"`
	Reason            string                `json:"reason,omitempty"`
	ApprovalState     string                `json:"approval_state,omitempty"`
	Mailbox           *agentMailboxView     `json:"mailbox_receipt,omitempty"`
	Capabilities      []agentCapabilityView `json:"capabilities"`
}

type agentMailboxView struct {
	RequestID   string     `json:"request_id"`
	AttemptID   string     `json:"attempt_id,omitempty"`
	State       string     `json:"state"`
	QueuedAt    time.Time  `json:"queued_at"`
	DeliveredAt *time.Time `json:"delivered_at,omitempty"`
	HandledAt   *time.Time `json:"handled_at,omitempty"`
}

type agentCapabilityView struct {
	AgentID    string `json:"agent_id,omitempty"`
	ProjectID  string `json:"project_id,omitempty"`
	OfferingID string `json:"offering_id,omitempty"`
	State      string `json:"state"` // ready, busy, unreachable or unmapped
	Reason     string `json:"reason,omitempty"`
}

// AttachMailboxStore shares the ingress store without opening another database
// or starting a worker. Called before the management server starts.
func (s *Server) AttachMailboxStore(store *mailbox.Store) { s.mailboxStore = store }

func (s *Server) handleAgentsStatus(w http.ResponseWriter, r *http.Request) {
	// Check the peer as well as the route's Host guard, including when the
	// dashboard is configured to bind all interfaces. Ignore forwarded headers.
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	if err != nil || ip == nil || !ip.IsLoopback() {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "loopback peer required"})
		return
	}
	views, _, err := s.agentStatusSnapshot(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, views)
}

// agentStatusSnapshot is the read-only observation shared by status and picker.
func (s *Server) agentStatusSnapshot(ctx context.Context) ([]agentStatusView, []project.TargetBinding, error) {
	machineID, err := os.Hostname()
	if err != nil || machineID == "" {
		return nil, nil, errors.New("machine identity unavailable")
	}
	disc := discovery.Observe(ctx, s.cfg)
	var instances []instance.Instance
	if s.instanceStore != nil {
		instances, err = s.instanceStore.List()
		if err != nil {
			return nil, nil, errors.New("instance status unavailable")
		}
	}
	var bindings []project.TargetBinding
	if s.projectStore != nil {
		projects, err := s.projectStore.List()
		if err != nil {
			return nil, nil, errors.New("target status unavailable")
		}
		for _, p := range projects {
			bindings = append(bindings, p.TargetBindings...)
		}
	}
	// Keep stopped instances and missing binaries visible, even if discovery
	// omitted them. Their lifecycle metadata is not explicit task progress.
	observed := len(disc.Agents)
	for _, inst := range instances {
		found := false
		for _, ar := range disc.Agents {
			if ar.Agent.InstanceID == inst.ID {
				found = true
				break
			}
		}
		if !found {
			disc.Agents = append(disc.Agents, discovery.AgentResult{Agent: adapter.DiscoveredAgent{
				Name: inst.Name, DisplayName: inst.DisplayName, Framework: inst.Framework,
				InstanceID: inst.ID, ConfigPath: inst.ConfigPath,
			}})
		}
	}
	// Include explicitly registered external targets that discovery could not
	// observe. Track-only registration does not assert liveness.
	for _, b := range bindings {
		if b.MachineID != machineID || b.Validate(b.ProjectID) != nil {
			continue
		}
		stored := false
		if b.Origin == "managed" {
			for _, ar := range disc.Agents {
				if ar.Agent.InstanceID == b.RuntimeInstanceID && ar.Agent.Framework == b.Runtime {
					stored = true
				}
			}
		}
		if _, err := resolveBoundRuntime(b, disc); !stored && err == project.ErrTargetMissing {
			a := adapter.DiscoveredAgent{Name: b.RuntimeAlias, DisplayName: b.DisplayName,
				Framework: b.Runtime, ConfigPath: b.ConfigPath}
			if b.Origin == "managed" || strings.HasPrefix(b.RuntimeInstanceID, "discovered-") {
				a.InstanceID = b.RuntimeInstanceID
			}
			disc.Agents = append(disc.Agents, discovery.AgentResult{Agent: a})
		}
	}

	views := make([]agentStatusView, 0, len(disc.Agents))
	for i, ar := range disc.Agents {
		var st *adapter.AgentStatus
		// Embedded Status probes a provider and infers idle; neither is explicit
		// execution evidence. Other adapters are read-only status observations.
		if ar.Alive && ar.Agent.Framework != adapter.FrameworkEmbedded {
			statusCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			st, _ = discovery.NewAgent(ar.Agent).Status(statusCtx)
			cancel()
		}
		v := buildAgentStatusView(ar, st, time.Now())
		if i >= observed {
			v.State, v.Reason = "unknown", "runtime_not_observed"
		}
		// Codex discovery probes binary availability, not a live gateway.
		// A stopped managed instance remains offline unless a turn is active.
		if i >= observed || (ar.Agent.Framework == adapter.FrameworkCodex && !v.Busy) {
			for _, inst := range instances {
				if inst.ID == ar.Agent.InstanceID {
					switch inst.Status {
					case instance.StatusStopped, instance.StatusCreated:
						v.State, v.Reason, v.Alive = "offline", "runtime_stopped", false
					case instance.StatusError:
						v.State, v.Reason, v.Alive = "failed", "runtime_failed", false
					}
				}
			}
		}
		if s.mailboxStore != nil {
			// Ingress names recipients. Refuse to join a receipt by name when
			// more than one runtime uses it (S2-06 identity boundary).
			matches := 0
			for _, other := range disc.Agents {
				if other.Agent.Name == ar.Agent.Name {
					matches++
				}
			}
			if matches == 1 && ar.Agent.Framework == adapter.FrameworkCodex && ar.Agent.InstanceID != "" {
				receipt, err := s.mailboxStore.LatestReceipt(ctx, ar.Agent.Name)
				if err != nil {
					return nil, nil, errors.New("mailbox status unavailable")
				}
				applyStatusReceipt(&v, receipt)
			}
		}
		for _, b := range bindings {
			if resolved, err := resolveBoundRuntime(b, disc); err == nil && resolved.Agent == ar.Agent && b.MachineID == machineID && b.Origin == "track-only" {
				v.Origin = "track-only"
			}
		}
		v.Capabilities = projectAgentCapabilities(v, ar, disc, st, bindings, machineID)
		views = append(views, v)
	}
	return views, bindings, nil
}

// Five minutes without explicit progress marks a running observation stale.
// Staleness never changes running into idle or implies completion.
const agentProgressStaleAfter = 5 * time.Minute

func buildAgentStatusView(ar discovery.AgentResult, st *adapter.AgentStatus, now time.Time) agentStatusView {
	a := ar.Agent
	v := agentStatusView{Name: a.Name, DisplayName: a.DisplayName, Framework: a.Framework,
		Runtime: a.Framework, Origin: "discovered", RuntimeInstanceID: a.InstanceID, Alive: ar.Alive, State: "unknown"}
	if discovery.ManagedInstance(a) {
		v.Origin = "managed"
	}
	if !ar.Alive {
		v.State, v.Reason = "offline", "runtime_unreachable"
		return v
	}
	if st == nil {
		v.Reason = "status_unavailable"
		return v
	}
	if st.Execution != nil {
		e := st.Execution
		v.State = e.State
		v.SessionID, v.TaskID, v.AttemptID, v.LastProgress = e.SessionID, e.TaskID, e.AttemptID, e.LastProgress
		switch e.ApprovalState {
		case "pending", "approved", "denied", "expired":
			v.ApprovalState = e.ApprovalState
		}
		if v.ApprovalState == "pending" {
			v.State = "awaiting_approval"
		}
	} else {
		// Only values set by the adapter count. Do not call InferBusyState.
		switch st.BusyState {
		case "idle":
			v.State = "idle"
		case "busy":
			v.State = "running"
		case "error":
			v.State = "failed"
		}
	}
	switch v.State {
	case "running", "awaiting_approval":
		v.Busy = true
		v.CurrentTask = "runtime turn in progress"
		if v.State == "awaiting_approval" {
			v.CurrentTask = "awaiting approval"
		}
		if v.LastProgress == nil || v.LastProgress.IsZero() {
			v.Reason = "progress_unavailable"
		} else if now.Before(*v.LastProgress) {
			v.Reason = "progress_clock_skew"
		} else if now.Sub(*v.LastProgress) > agentProgressStaleAfter {
			v.Stale, v.Reason = true, "no_recent_explicit_progress"
		}
	case "idle":
	case "failed":
		v.Reason = "runtime_failed"
	default:
		v.State, v.Reason = "unknown", "execution_state_unknown"
	}
	return v
}

func applyStatusReceipt(v *agentStatusView, r *mailbox.Receipt) {
	if r == nil {
		return
	}
	v.Mailbox = &agentMailboxView{RequestID: r.RequestID, AttemptID: r.AttemptID, State: string(r.State), QueuedAt: r.QueuedAt}
	if !r.DeliveredAt.IsZero() {
		v.Mailbox.DeliveredAt = &r.DeliveredAt
	}
	if !r.HandledAt.IsZero() {
		v.Mailbox.HandledAt = &r.HandledAt
	}
	// A receipt is separate delivery evidence, never proof that the task
	// succeeded. An unresolved attempt must not project an idle target ready.
	if v.State == "idle" {
		switch r.State {
		case mailbox.Leased, mailbox.Dispatching, mailbox.Delivered, mailbox.Unknown:
			v.State, v.Reason = "unknown", "mailbox_attempt_unresolved"
		case mailbox.Dead:
			v.State, v.Reason = "failed", "mailbox_delivery_failed"
		}
	}
}

func projectAgentCapabilities(v agentStatusView, ar discovery.AgentResult, disc discovery.Result, st *adapter.AgentStatus, bindings []project.TargetBinding, machineID string) []agentCapabilityView {
	out := []agentCapabilityView{}
	for _, b := range bindings {
		resolved, err := resolveBoundRuntime(b, disc)
		if err != nil || resolved.Agent != ar.Agent {
			// Compare the exact discovered record, including storage identity.
			continue
		}
		c := agentCapabilityView{AgentID: b.AgentID, ProjectID: b.ProjectID, OfferingID: b.OfferingID, State: "unmapped"}
		switch {
		case b.Validate(b.ProjectID) != nil || b.ModelMapping.State != "mapped" || b.OfferingID == "":
			c.Reason = "offering_unmapped"
		case machineID == "":
			c.State, c.Reason = "unreachable", "machine_identity_unavailable"
		case b.MachineID != machineID:
			c.State, c.Reason = "unreachable", "runtime_on_another_machine"
		case b.Origin == "track-only":
			c.State, c.Reason = "unreachable", "runtime_track_only"
		case !v.Alive:
			c.State, c.Reason = "unreachable", v.Reason
		case st == nil || (st.Model != b.ConfigModel && st.Model != b.ModelMapping.Model):
			c.Reason = "runtime_model_unverified"
		case v.Busy:
			c.State = "busy"
		case v.State != "idle":
			c.State, c.Reason = "unreachable", v.Reason
		default:
			c.State = "ready"
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		out = append(out, agentCapabilityView{State: "unmapped", Reason: "target_binding_missing_or_ambiguous"})
	}
	return out
}
