package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/mailbox"
	"github.com/Audacity88/eyrie-router/internal/project"
)

func TestAgentStatusViewOrigin(t *testing.T) {
	for _, tc := range []struct {
		name, instanceID, origin string
	}{
		{"legacy discovery", "", "discovered"},
		{"stable discovery", discovery.ConfigInstanceID("/tmp/external/config.toml"), "discovered"},
		{"provisioned runtime", "runtime-1", "managed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, alive := range []bool{false, true} {
				ar := discovery.AgentResult{Agent: adapter.DiscoveredAgent{
					Name: "worker", Framework: adapter.FrameworkZeroClaw, InstanceID: tc.instanceID,
				}, Alive: alive}
				v := buildAgentStatusView(ar, nil, time.Now())
				if v.Origin != tc.origin || v.RuntimeInstanceID != tc.instanceID {
					t.Fatalf("alive=%v: origin=%q, instance ID=%q", alive, v.Origin, v.RuntimeInstanceID)
				}
			}
		})
	}
}

func TestAgentStatusCapabilityProjectionRejectsForeignMachine(t *testing.T) {
	b := serverTargetFixture()
	ar := discovery.AgentResult{Agent: adapter.DiscoveredAgent{Name: b.RuntimeAlias, Framework: b.Runtime,
		InstanceID: b.RuntimeInstanceID, ConfigPath: "/tmp/managed/config.json"}, Alive: true}
	disc := discovery.Result{Agents: []discovery.AgentResult{ar}}
	st := &adapter.AgentStatus{Model: b.ModelMapping.Model}
	for _, tc := range []struct {
		machine, state, reason string
		busy                   bool
	}{
		{"other-machine", "idle", "runtime_on_another_machine", false},
		{"other-machine", "running", "runtime_on_another_machine", true},
		{"", "idle", "machine_identity_unavailable", false},
	} {
		v := agentStatusView{State: tc.state, Alive: true, Busy: tc.busy}
		got := projectAgentCapabilities(v, ar, disc, st, []project.TargetBinding{b}, tc.machine)
		if len(got) != 1 || got[0].State != "unreachable" || got[0].Reason != tc.reason || got[0].OfferingID != b.OfferingID {
			t.Fatalf("machine %q state %q: %+v", tc.machine, tc.state, got)
		}
	}
}

type statusTimeoutTransport struct{}

func (statusTimeoutTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	// Simulate a gateway that hangs until its probe deadline, without a socket.
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func TestAgentStatusEndpointKeepsHealthyAgentWithFourTimeouts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("EYRIE_CODEX_BINARY", exe)
	previous := http.DefaultTransport
	http.DefaultTransport = statusTimeoutTransport{}
	t.Cleanup(func() { http.DefaultTransport = previous })
	cfg := config.Config{}
	for i := 0; i < 4; i++ {
		cfg.Agents = append(cfg.Agents, config.ManualAgent{Name: fmt.Sprintf("offline-%d", i), Framework: "zeroclaw", URL: "http://127.0.0.1:12345"})
	}
	cfg.Agents = append(cfg.Agents, config.ManualAgent{Name: "healthy-codex", Framework: "codex", URL: "http://127.0.0.1:12345"})
	s := &Server{mux: http.NewServeMux(), cfg: cfg}
	s.registerRoutes()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	r := httptest.NewRequest("GET", "/api/agents/status", nil).WithContext(ctx)
	r.Host, r.RemoteAddr = "127.0.0.1:7200", "127.0.0.1:1234"
	w := httptest.NewRecorder()
	started := time.Now()
	s.mux.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("timeouts suppressed inventory: %d %s", w.Code, w.Body.String())
	}
	if elapsed := time.Since(started); elapsed >= 8*time.Second {
		t.Fatalf("probes ran sequentially: %s", elapsed)
	}
	var views []agentStatusView
	if err := json.Unmarshal(w.Body.Bytes(), &views); err != nil {
		t.Fatal(err)
	}
	if len(views) != 5 {
		t.Fatalf("lost inventory rows: %+v", views)
	}
	for i, v := range views {
		if i < 4 && (v.Name != fmt.Sprintf("offline-%d", i) || v.State != "offline") {
			t.Fatalf("offline observation %d: %+v", i, v)
		}
		if i == 4 && (v.Name != "healthy-codex" || !v.Alive || v.State != "idle") {
			t.Fatalf("healthy observation lost: %+v", v)
		}
	}
}

func TestAgentStatusEndpointJoinsStoresWithoutLifecycleWrites(t *testing.T) {
	machineID, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("EYRIE_CODEX_BINARY", exe)
	is, err := instance.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	ps, err := project.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	p, err := ps.Create(project.CreateRequest{Name: "status-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	ms, err := mailbox.Open(filepath.Join(t.TempDir(), "mailbox.db"), mailbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer ms.Close()
	var bindings []project.TargetBinding
	for _, tc := range []struct {
		id    string
		state instance.InstanceStatus
	}{
		{"ready-runtime", instance.StatusRunning}, {"stopped-runtime", instance.StatusStopped},
	} {
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"model":"exact-model"}`), 0600); err != nil {
			t.Fatal(err)
		}
		inst := instance.Instance{ID: tc.id, Name: tc.id, Framework: "codex", ConfigPath: cfgPath, Status: tc.state}
		if err := is.Save(inst); err != nil {
			t.Fatal(err)
		}
		b := serverTargetFixture()
		b.MachineID = machineID
		b.AgentID, b.RuntimeInstanceID, b.RuntimeAlias, b.ProjectID = tc.id, tc.id, tc.id, p.ID
		b.ConfigModel, b.ConfigPath = "exact-model", cfgPath
		bindings = append(bindings, b)
	}
	// A registered external runtime absent from discovery remains visible.
	tracked := serverTargetFixture()
	tracked.MachineID = machineID
	tracked.AgentID, tracked.RuntimeAlias, tracked.ProjectID = "tracked", "tracked", p.ID
	tracked.Origin, tracked.ConfigPath, tracked.ConfigModel = "track-only", "/tmp/unobserved/config.json", "exact-model"
	bindings = append(bindings, tracked)
	fresh, err := ps.Get(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ps.SetTargetBindings(p.ID, fresh.Revision, bindings, []project.CatalogOffering{{ID: "offering-1", Runtime: "codex", Model: "exact-model"}}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, _, err := ms.Enqueue(ctx, "request-1", "ready-runtime", "sender", "excluded-message-body"); err != nil {
		t.Fatal(err)
	}
	m, err := ms.ClaimDelivery(ctx, "ready-runtime", "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ms.RecordDelivery(ctx, m.ID, m.LeaseToken, "unknown"); err != nil {
		t.Fatal(err)
	}
	s := &Server{mux: http.NewServeMux(), instanceStore: is, projectStore: ps}
	s.AttachMailboxStore(ms)
	s.registerRoutes()
	r := httptest.NewRequest("GET", "/api/agents/status", nil)
	r.Host, r.RemoteAddr = "127.0.0.1:7200", "127.0.0.1:1234"
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("status endpoint: %d %s", w.Code, w.Body.String())
	}
	var views []agentStatusView
	if err := json.Unmarshal(w.Body.Bytes(), &views); err != nil {
		t.Fatal(err)
	}
	if len(views) != 3 {
		t.Fatalf("inventory: %+v", views)
	}
	byName := map[string]agentStatusView{}
	for _, v := range views {
		byName[v.Name] = v
	}
	v := byName["ready-runtime"]
	if v.State != "unknown" || v.Mailbox == nil || v.Mailbox.AttemptID != m.LeaseToken || v.Capabilities[0].State != "unreachable" {
		t.Fatalf("unresolved receipt: %+v", v)
	}
	v = byName["stopped-runtime"]
	if v.State != "offline" || v.Alive || v.Capabilities[0].State != "unreachable" {
		t.Fatalf("stopped target: %+v", v)
	}
	v = byName["tracked"]
	if v.Origin != "track-only" || v.State != "unknown" || v.Reason != "runtime_not_observed" || v.Capabilities[0].State != "unreachable" {
		t.Fatalf("unobserved target: %+v", v)
	}
	inst, err := is.Get("stopped-runtime")
	if err != nil || inst.Status != instance.StatusStopped {
		t.Fatal("GET mutated instance lifecycle")
	}
	if strings.Contains(w.Body.String(), "excluded-") || strings.Contains(w.Body.String(), "config.json") {
		t.Fatal("endpoint exposed private data")
	}
}

func TestAgentStatusEndpointPreservesAbsentDiscoveredTarget(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	machineID, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	ps, err := project.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	// The config is absent from discovery, but both projects still bind its ID.
	configPath := filepath.Join(t.TempDir(), "config.toml")
	instanceID := discovery.ConfigInstanceID(configPath)
	for i := range 2 {
		p, err := ps.Create(project.CreateRequest{Name: fmt.Sprintf("dropout-%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		b := serverTargetFixture()
		b.MachineID, b.ProjectID = machineID, p.ID
		b.Runtime, b.RuntimeAlias, b.RuntimeInstanceID = "zeroclaw", "worker", instanceID
		b.Origin, b.ConfigPath, b.ConfigModel = "track-only", configPath, "exact-model"
		if _, err := ps.SetTargetBindings(p.ID, p.Revision, []project.TargetBinding{b}, []project.CatalogOffering{
			{ID: b.OfferingID, Runtime: b.Runtime, Model: "exact-model"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{mux: http.NewServeMux(), projectStore: ps}
	s.registerRoutes()
	r := httptest.NewRequest("GET", "/api/agents/status", nil)
	r.Host, r.RemoteAddr = "127.0.0.1:7200", "127.0.0.1:1234"
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status endpoint: %d %s", w.Code, w.Body.String())
	}
	var views []agentStatusView
	if err := json.Unmarshal(w.Body.Bytes(), &views); err != nil {
		t.Fatal(err)
	}
	if len(views) != 1 {
		t.Fatalf("absent runtime produced duplicate rows: %+v", views)
	}
	v := views[0]
	if v.RuntimeInstanceID != instanceID || v.Origin != "track-only" || v.State != "unknown" || v.Reason != "runtime_not_observed" || v.Alive {
		t.Fatalf("absent runtime lost identity or status: %+v", v)
	}
	if len(v.Capabilities) != 2 || v.Capabilities[0].ProjectID == v.Capabilities[1].ProjectID {
		t.Fatalf("project bindings were lost: %+v", v.Capabilities)
	}
	for _, c := range v.Capabilities {
		if c.AgentID != "agent-1" || c.State != "unreachable" || c.Reason != "runtime_track_only" {
			t.Fatalf("absent runtime became unmapped: %+v", c)
		}
	}
}

func TestAgentStatusStatesAndPayloadExclusion(t *testing.T) {
	now := time.Now().UTC()
	old := now.Add(-10 * time.Minute)
	for _, tc := range []struct {
		name, state, approval, reason string
		alive, busy, stale            bool
		progress                      *time.Time
	}{
		{name: "idle", state: "idle", alive: true},
		{name: "running", state: "running", alive: true, busy: true, progress: &now},
		{name: "offline", state: "offline", reason: "runtime_unreachable"},
		{name: "approval", state: "awaiting_approval", approval: "pending", alive: true, busy: true, progress: &now},
		{name: "failed", state: "failed", alive: true, reason: "runtime_failed"},
		{name: "unknown", state: "unknown", alive: true, reason: "execution_state_unknown"},
		{name: "stale", state: "running", alive: true, busy: true, stale: true, progress: &old, reason: "no_recent_explicit_progress"},
		{name: "no progress", state: "running", alive: true, busy: true, reason: "progress_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ar := discovery.AgentResult{Agent: adapter.DiscoveredAgent{Name: "worker", Framework: "codex", InstanceID: "runtime-1"}, Alive: tc.alive}
			st := &adapter.AgentStatus{CurrentTask: "excluded-prompt-and-trace", Provider: "excluded-provider", Channels: []string{"excluded-tool-event"},
				Execution: &adapter.ExecutionStatus{State: tc.state, TaskID: "task-1", AttemptID: "attempt-1", LastProgress: tc.progress, ApprovalState: tc.approval}}
			got := buildAgentStatusView(ar, st, now)
			if got.State != tc.state || got.Busy != tc.busy || got.Stale != tc.stale || got.Reason != tc.reason {
				t.Fatalf("status = %+v", got)
			}
			data, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), "excluded-") {
				t.Fatalf("private payload serialized: %s", data)
			}
			if tc.alive && (got.TaskID != "task-1" || got.AttemptID != "attempt-1") {
				t.Fatal("lost task identity")
			}
		})
	}
	// A recent LastTask and an error count are not explicit execution evidence.
	v := buildAgentStatusView(discovery.AgentResult{Alive: true}, &adapter.AgentStatus{LastTask: &now, Errors24h: 100}, now)
	if v.State != "unknown" || v.LastProgress != nil {
		t.Fatalf("inferred execution: %+v", v)
	}
}

func TestAgentStatusCapabilityProjectionUsesExactBindings(t *testing.T) {
	b := serverTargetFixture()
	ar := discovery.AgentResult{Agent: adapter.DiscoveredAgent{Name: b.RuntimeAlias, Framework: b.Runtime,
		InstanceID: b.RuntimeInstanceID, ConfigPath: "/tmp/managed/config.json"}, Alive: true}
	disc := discovery.Result{Agents: []discovery.AgentResult{ar}}
	st := &adapter.AgentStatus{Model: b.ModelMapping.Model}
	for _, tc := range []struct {
		state, want string
		alive, busy bool
	}{
		{"idle", "ready", true, false}, {"running", "busy", true, true},
		{"awaiting_approval", "busy", true, true}, {"offline", "unreachable", false, false},
		{"failed", "unreachable", true, false}, {"unknown", "unreachable", true, false},
	} {
		v := agentStatusView{State: tc.state, Alive: tc.alive, Busy: tc.busy}
		got := projectAgentCapabilities(v, ar, disc, st, []project.TargetBinding{b}, b.MachineID)
		if len(got) != 1 || got[0].State != tc.want || got[0].OfferingID != b.OfferingID {
			t.Fatalf("%s: %+v", tc.state, got)
		}
	}
	v := agentStatusView{State: "idle", Alive: true}
	other := ar
	other.Agent.InstanceID = "other-runtime"
	disc.Agents = append(disc.Agents, other)
	got := projectAgentCapabilities(v, other, disc, st, []project.TargetBinding{b}, b.MachineID)
	if got[0].State != "unmapped" || got[0].OfferingID != "" {
		t.Fatalf("name-only join: %+v", got)
	}
	disc.Agents = append(disc.Agents, ar)
	got = projectAgentCapabilities(v, ar, disc, st, []project.TargetBinding{b}, b.MachineID)
	if got[0].State != "unmapped" {
		t.Fatalf("ambiguous runtime: %+v", got)
	}
	disc.Agents = disc.Agents[:1]
	st.Model = "different-model"
	got = projectAgentCapabilities(v, ar, disc, st, []project.TargetBinding{b}, b.MachineID)
	if got[0].State != "unmapped" {
		t.Fatalf("model drift: %+v", got)
	}
	b.ModelMapping.State = "unmapped"
	got = projectAgentCapabilities(v, ar, disc, st, []project.TargetBinding{b}, b.MachineID)
	if got[0].State != "unmapped" {
		t.Fatalf("missing mapping: %+v", got)
	}
}

func TestAgentStatusReceiptDoesNotImplyTaskCompletion(t *testing.T) {
	now := time.Now()
	for _, state := range []mailbox.State{mailbox.Queued, mailbox.Delivered, mailbox.Handled, mailbox.Unknown, mailbox.Dead} {
		v := agentStatusView{State: "idle", Alive: true}
		applyStatusReceipt(&v, &mailbox.Receipt{RequestID: "request-1", AttemptID: "attempt-1", State: state,
			QueuedAt: now, DeliveredAt: now, LastError: "excluded-error-text"})
		if v.LastProgress != nil || v.TaskID != "" {
			t.Fatal("delivery was treated as task progress")
		}
		if (state == mailbox.Unknown || state == mailbox.Delivered) && v.State != "unknown" {
			t.Fatalf("unresolved attempt: %+v", v)
		}
		if state == mailbox.Dead && v.State != "failed" {
			t.Fatalf("dead attempt: %+v", v)
		}
		data, _ := json.Marshal(v)
		if strings.Contains(string(data), "excluded-") {
			t.Fatal("receipt exposed runtime errors")
		}
	}
}

func TestAgentStatusRouteRequiresLoopbackHostAndPeer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("EYRIE_CODEX_BINARY", exe)
	s := &Server{mux: http.NewServeMux(), cfg: config.Config{Agents: []config.ManualAgent{}}}
	s.registerRoutes()
	for _, tc := range []struct {
		host, peer string
		code       int
	}{
		{"127.0.0.1:7200", "127.0.0.1:1234", 200},
		{"localhost:7200", "[::1]:1234", 200},
		{"attacker.example", "127.0.0.1:1234", 403},
		{"127.0.0.1:7200", "192.0.2.1:1234", 403},
	} {
		r := httptest.NewRequest("GET", "/api/agents/status", nil)
		r.Host, r.RemoteAddr = tc.host, tc.peer
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		w := httptest.NewRecorder()
		managementHandler(s.mux, "0.0.0.0").ServeHTTP(w, r)
		if w.Code != tc.code {
			t.Fatalf("%s %s: %d %s", tc.host, tc.peer, w.Code, w.Body.String())
		}
		if w.Code == 200 && (w.Body.String() != "[]\n" || w.Header().Get("Cache-Control") != "no-store") {
			t.Fatalf("unexpected empty status response: %s", w.Body.String())
		}
	}
}
