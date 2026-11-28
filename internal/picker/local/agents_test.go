package local

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
)

const codexMiniWrapper = `#!/bin/sh
# Eyrie v0 spike: forward app-server stdio to the remote machine.
exec /usr/bin/ssh -T -o RequestTTY=no -o BatchMode=yes -o ConnectTimeout=10 \
  -o ServerAliveInterval=15 -o ServerAliveCountMax=12 \
  mini '/bin/zsh -l -c "exec /opt/homebrew/bin/codex app-server"'
`

func write(t *testing.T, path, body string, mode os.FileMode) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSSHWrapperHost(t *testing.T) {
	dir := t.TempDir()
	if h := adapter.SSHWrapperHost(write(t, filepath.Join(dir, "codex-mini"), codexMiniWrapper, 0o755)); h != "mini" {
		t.Fatalf("wrapper host = %q, want mini", h)
	}
	other := "#!/bin/sh\nexec ssh -p 2222 -i ~/.ssh/k user@box.local codex app-server\n"
	if h := adapter.SSHWrapperHost(write(t, filepath.Join(dir, "w2"), other, 0o755)); h != "user@box.local" {
		t.Fatalf("host = %q", h)
	}
	if h := adapter.SSHWrapperHost(write(t, filepath.Join(dir, "plain"), "#!/bin/sh\nexec codex \"$@\"\n", 0o755)); h != "" {
		t.Fatalf("plain script host = %q", h)
	}
	if h := adapter.SSHWrapperHost(write(t, filepath.Join(dir, "bin"), "\x7fELF....ssh mini", 0o755)); h != "" {
		t.Fatalf("binary host = %q", h)
	}
	if adapter.SSHWrapperHost(filepath.Join(dir, "missing")) != "" || adapter.SSHWrapperHost("codex") != "" {
		t.Fatal("missing file must be local")
	}
}

func TestCodexStatusReportsConfiguredProvider(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "codex-home")
	write(t, filepath.Join(home, "config.toml"), "model_provider = \"tfy-v1\"\nmodel = \"x\"\n[profiles.p]\nmodel_provider = \"other\"\n", 0o600)
	cfg := write(t, filepath.Join(dir, "config.json"), `{"model":"openai-primary/gpt-6.1-sol","codex_home":"`+home+`","binary_path":"/bin/echo"}`, 0o600)
	st, err := adapter.NewCodexAdapter("m", "m", cfg, "").Status(context.Background())
	if err != nil || st.Provider != "tfy-v1" || st.Model != "openai-primary/gpt-6.1-sol" || st.ProviderStatus != "" {
		t.Fatalf("local status = %+v, %v", st, err)
	}

	// No model_provider in the local config: Codex's default.
	home2 := filepath.Join(dir, "home2")
	write(t, filepath.Join(home2, "config.toml"), "model = \"gpt-5\"\n", 0o600)
	cfg2 := write(t, filepath.Join(dir, "c2.json"), `{"model":"gpt-5","codex_home":"`+home2+`","binary_path":"/bin/echo"}`, 0o600)
	if st, _ := adapter.NewCodexAdapter("m2", "m2", cfg2, "").Status(context.Background()); st.Provider != "openai" {
		t.Fatalf("default provider = %q", st.Provider)
	}

	// ssh wrapper: the remote config decides; Status does not guess.
	wrapper := write(t, filepath.Join(dir, "codex-mini"), codexMiniWrapper, 0o755)
	cfg3 := write(t, filepath.Join(dir, "c3.json"), `{"model":"openai-primary/gpt-6.1-sol","codex_home":"`+home2+`","binary_path":"`+wrapper+`"}`, 0o600)
	if st, _ := adapter.NewCodexAdapter("m3", "m3", cfg3, "").Status(context.Background()); st.Provider != "" {
		t.Fatalf("remote provider = %q, want unknown", st.Provider)
	}
}

func TestDescribeCodexRemote(t *testing.T) {
	dir := t.TempDir()
	wrapper := write(t, filepath.Join(dir, "codex-mini"), codexMiniWrapper, 0o755)
	cfg := write(t, filepath.Join(dir, "config.json"),
		`{"model":"openai-primary/gpt-6.1-sol","binary_path":"`+wrapper+`","threads":{"proj-1":"thread-abc"}}`, 0o600)
	f := &fake{}
	f.on("mini", "model_provider = \"tfy-v1\"\nmodel = \"openai-primary/gpt-6.1-sol\"\n", nil, "/bin/sh -c", "awk")
	s := testSource(t, f, nil)
	in := AgentInput{
		Agent:    adapter.DiscoveredAgent{Name: "coordinator", Framework: adapter.FrameworkCodex, ConfigPath: cfg},
		Status:   &adapter.AgentStatus{Model: "openai-primary/gpt-6.1-sol"},
		Projects: []ProjectRef{{ID: "proj-1", Name: "Eyrie v0"}},
	}
	info := s.DescribeAgent(context.Background(), in)
	if info.Host != "mini" || info.Provider != "tfy-v1" || info.Harness != "codex-app-server" || info.Model != "openai-primary/gpt-6.1-sol" {
		t.Fatalf("info = %+v", info)
	}
	if len(info.Continuity) != 1 || info.Continuity[0].ID != "thread-abc" || info.Continuity[0].Project != "Eyrie v0" {
		t.Fatalf("continuity = %+v", info.Continuity)
	}
	s.DescribeAgent(context.Background(), in)
	if f.count("mini|") != 1 {
		t.Fatalf("remote read not cached: %v", f.calls)
	}

	// mini unreachable: provider stays unknown, with the reason.
	f2 := &fake{}
	f2.on("mini", "", errors.New("ssh mini: host unreachable"))
	info = testSource(t, f2, nil).DescribeAgent(context.Background(), in)
	if info.Provider != "" || !strings.Contains(strings.Join(info.Notes, " "), "provider unknown") {
		t.Fatalf("unreachable info = %+v", info)
	}
}

func TestDescribeZeroClawACP(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("EYRIE_ZEROCLAW_TRANSPORT", "")
	t.Setenv("EYRIE_ZEROCLAW_AGENT", "")
	t.Setenv("EYRIE_ZEROCLAW_SOCKET", "")
	cfg := write(t, filepath.Join(dir, "config.toml"), `
schema_version = 3
[acp]
default_agent = "fable"
[agents.fable]
model_provider = "anthropic.tokenfix"
[providers.models.anthropic.tokenfix]
uri = "https://proxy.tokenfix.example.com/v1"
model = "claude-opus-5-5"
`, 0o600)
	in := AgentInput{
		Agent:    adapter.DiscoveredAgent{Name: "zeroclaw", Framework: adapter.FrameworkZeroClaw, Host: "127.0.0.1", Port: 42617, ConfigPath: cfg},
		Status:   &adapter.AgentStatus{Model: "gateway-default", Provider: "openrouter"},
		Projects: []ProjectRef{{ID: "63038794-4761-44b6-886e-6cae4e3a4462", Name: "Eyrie v0"}},
	}
	s := testSource(t, &fake{}, nil)

	// No socket: the adapter would use the gateway, whose model is Status's.
	info := s.DescribeAgent(context.Background(), in)
	if info.Harness != "zeroclaw-gateway" || info.Model != "gateway-default" || info.Host != "laptop" {
		t.Fatalf("gateway info = %+v", info)
	}

	write(t, filepath.Join(dir, "data", "daemon.sock"), "", 0o600)
	info = s.DescribeAgent(context.Background(), in)
	if info.Harness != "zeroclaw-acp" || info.Model != "claude-opus-5-5" || info.Provider != "anthropic.tokenfix" || info.Gateway != "proxy.tokenfix.example.com" {
		t.Fatalf("acp info = %+v", info)
	}
	pA, pB, pC := "63038794-4761-44b6-886e-6cae4e3a4462", "f2a848c2-98db-4ff9-845e-4d674046ca21", "3e1fd912-512f-4b70-b23d-224ef2ad1077"
	// Shared session id: the adapter's function, not a copy.
	want := adapter.ACPSessionID(pA, "fable", 0)
	if len(info.Continuity) != 1 || info.Continuity[0].ID != want || info.Continuity[0].Status != "" {
		t.Fatalf("continuity without a store = %+v", info.Continuity)
	}
	if !strings.Contains(strings.Join(info.Notes, " "), "ACP session store not read") {
		t.Fatalf("notes = %v", info.Notes)
	}

	// With a session store: A was killed at generation 0 and is active at
	// generation 1; B never had an ACP turn; C's only session was killed.
	write(t, filepath.Join(dir, "data", "sessions", "acp-sessions.db"), "", 0o600)
	in.Projects = []ProjectRef{{ID: pA, Name: "Eyrie v0"}, {ID: pB, Name: "Stop test"}, {ID: pC, Name: "Build Eyrie"}}
	rows := adapter.ACPSessionID(pA, "fable", 0) + "|1|2026-10-05T10:00:00Z|40\n" +
		adapter.ACPSessionID(pA, "fable", 1) + "|0|2026-10-07T01:00:00Z|12\n" +
		adapter.ACPSessionID(pC, "fable", 0) + "|1|2026-10-06T09:00:00Z|3\n"
	f := &fake{}
	f.on("", rows, nil, "/usr/bin/sqlite3 -readonly", adapter.ACPSessionID(pB, "fable", 0), adapter.ACPSessionID(pC, "fable", 7))
	info = testSource(t, f, nil).DescribeAgent(context.Background(), in)
	got := map[string]Continuity{}
	for _, c := range info.Continuity {
		got[c.Key] = c
	}
	if a := got[pA]; a.Status != "active" || *a.Generation != 1 || a.ID != adapter.ACPSessionID(pA, "fable", 1) || *a.MessageCount != 12 || a.LastActivity != "2026-10-07T01:00:00Z" {
		t.Fatalf("A = %+v", a)
	}
	if b := got[pB]; b.Status != "not_started" || *b.Generation != 0 || b.MessageCount != nil || b.ID != adapter.ACPSessionID(pB, "fable", 0) {
		t.Fatalf("B = %+v", b)
	}
	if c := got[pC]; c.Status != "killed" || *c.Generation != 0 || *c.MessageCount != 3 {
		t.Fatalf("C = %+v", c)
	}
	in.Projects = in.Projects[:1]

	t.Setenv("EYRIE_ZEROCLAW_TRANSPORT", "ws")
	if info := s.DescribeAgent(context.Background(), in); info.Harness != "zeroclaw-gateway" {
		t.Fatalf("forced ws: %+v", info)
	}

	in.Agent.Host = "10.0.0.9"
	t.Setenv("EYRIE_ZEROCLAW_TRANSPORT", "")
	if info := s.DescribeAgent(context.Background(), in); info.Harness != "zeroclaw-gateway" || info.Host != "10.0.0.9" {
		t.Fatalf("remote daemon: %+v", info)
	}
}

func TestLastUsedRouteFromLedger(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	write(t, filepath.Join(state, "costs.jsonl"),
		`{"usage":{"model":"claude-group/claude-opus-5-5","input_tokens":1000,"cost_usd":0.5,"timestamp":"2026-10-06T19:00:00Z"},"agent_alias":"fable"}
{"usage":{"model":"z-ai/glm-5.3-flash","input_tokens":10,"cost_usd":0.001,"timestamp":"2026-10-06T19:05:00Z"},"agent_alias":"experiment_ox"}
{"usage":{"model":"claude-group/claude-opus-5-5","input_tokens":2000,"cost_usd":0.25,"timestamp":"2026-10-06T19:08:48.9Z"},"agent_alias":"fable"}
`, 0o600)
	write(t, filepath.Join(state, "runtime-trace.jsonl"),
		// a tool call whose arguments mention parse_response.rs and cost_usd: must be ignored
		`{"@timestamp":"2026-10-06T19:08:49Z","attributes":{"_file":"crates/x/tool_execution.rs","input":"grep parse_response.rs cost_usd","input_tokens":"2000","cost_usd":"0.25"},"zeroclaw":{"agent_alias":"fable","model_provider":"WRONG"}}
{"@timestamp":"2026-10-06T19:00:01Z","attributes":{"_file":"crates/zeroclaw-runtime/src/agent/turn/parse_response.rs","input_tokens":"1000","cost_usd":"0.5"},"zeroclaw":{"agent_alias":"fable","model_provider":"anthropic.truefoundry"}}
{"@timestamp":"2026-10-06T19:08:50Z","attributes":{"_file":"crates/zeroclaw-runtime/src/agent/turn/parse_response.rs","input_tokens":"2000","cost_usd":"0.25000000001"},"zeroclaw":{"agent_alias":"fable","model_provider":"anthropic.tokenfix"}}
`, 0o600)
	r, err := lastUsedRoute(dir, "fable")
	if err != nil || r == nil || r.Provider != "anthropic.tokenfix" || r.Model != "claude-group/claude-opus-5-5" || r.At != "2026-10-06T19:08:48.9Z" {
		t.Fatalf("last = %+v, %v", r, err)
	}
	if r, err := lastUsedRoute(dir, "nobody"); err != nil || r != nil {
		t.Fatalf("unknown alias = %+v, %v", r, err)
	}
	// configured vs used, through DescribeAgent
	cfg := write(t, filepath.Join(dir, "config.toml"), "[acp]\ndefault_agent = \"fable\"\n[agents.fable]\nmodel_provider = \"anthropic.truefoundry\"\n[providers.models.anthropic.truefoundry]\nmodel = \"claude-group/claude-opus-5-5\"\n", 0o600)
	write(t, filepath.Join(dir, "data", "daemon.sock"), "", 0o600)
	// the daemon's data dir is dir/data: move state there
	os.MkdirAll(filepath.Join(dir, "data"), 0o700)
	os.Rename(state, filepath.Join(dir, "data", "state"))
	t.Setenv("EYRIE_ZEROCLAW_TRANSPORT", "")
	t.Setenv("EYRIE_ZEROCLAW_AGENT", "")
	t.Setenv("EYRIE_ZEROCLAW_SOCKET", "")
	info := testSource(t, &fake{}, nil).DescribeAgent(context.Background(), AgentInput{
		Agent: adapter.DiscoveredAgent{Name: "zeroclaw", Framework: adapter.FrameworkZeroClaw, Host: "127.0.0.1", ConfigPath: cfg}})
	if info.RouteConfigured == nil || info.RouteConfigured.Provider != "anthropic.truefoundry" || info.RouteLastUsed == nil || info.RouteLastUsed.Provider != "anthropic.tokenfix" {
		t.Fatalf("routes = %+v / %+v", info.RouteConfigured, info.RouteLastUsed)
	}
	if !strings.Contains(strings.Join(info.Notes, " "), "config says anthropic.truefoundry") {
		t.Fatalf("notes = %v", info.Notes)
	}
}

func TestDescribeZeroClawACPWithoutAlias(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("EYRIE_ZEROCLAW_TRANSPORT", "")
	t.Setenv("EYRIE_ZEROCLAW_AGENT", "")
	t.Setenv("EYRIE_ZEROCLAW_SOCKET", "")
	cfg := write(t, filepath.Join(dir, "config.toml"), "default_model = \"claude-sonnet-4\"\ndefault_provider = \"openrouter\"\n", 0o600)
	write(t, filepath.Join(dir, "data", "daemon.sock"), "", 0o600)
	info := testSource(t, &fake{}, nil).DescribeAgent(context.Background(), AgentInput{
		Agent:  adapter.DiscoveredAgent{Name: "captain-a", Framework: adapter.FrameworkZeroClaw, Host: "127.0.0.1", ConfigPath: cfg},
		Status: &adapter.AgentStatus{Model: "claude-sonnet-4"},
	})
	if info.Harness != "zeroclaw-acp" || info.Provider != "openrouter" || info.Model != "claude-sonnet-4" ||
		info.RouteConfigured == nil || !strings.Contains(strings.Join(info.Notes, " "), "ACP turns to this agent fail") {
		t.Fatalf("info = %+v", info)
	}
}

func TestDescribeCodexUnknownRouteDoesNotProbe(t *testing.T) {
	for _, body := range []string{
		"set -eu; exec ssh mini codex \"$@\"",
		"exec ssh mini codex \"$@\" 2>/dev/null",
	} {
		t.Run(body, func(t *testing.T) {
			dir := t.TempDir()
			wrapper := write(t, filepath.Join(dir, "codex-unknown"), "#!/bin/sh\n"+body+"\n", 0o755)
			cfg := write(t, filepath.Join(dir, "config.json"),
				`{"binary_path":"`+wrapper+`","thread_id":"thread-fixture"}`, 0o600)
			f := &fake{}
			in := AgentInput{Agent: adapter.DiscoveredAgent{Framework: adapter.FrameworkCodex, ConfigPath: cfg},
				Status: &adapter.AgentStatus{Provider: "fixture-local"}}
			info := testSource(t, f, nil).DescribeAgent(context.Background(), in)
			if info.Provider != "" || len(f.calls) != 0 || !strings.Contains(strings.Join(info.Notes, " "), "route unknown") {
				t.Fatalf("unknown route info=%+v calls=%v", info, f.calls)
			}
			if strings.HasPrefix(body, "set") && info.Host != "unknown" {
				t.Fatalf("unknown route claimed local host: %+v", info)
			}
			if len(info.Continuity) != 1 || info.Continuity[0].ID != "thread-fixture" {
				t.Fatalf("continuity lost: %+v", info)
			}
		})
	}
}
