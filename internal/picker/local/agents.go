package local

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/BurntSushi/toml"
	"github.com/google/uuid"
)

// AgentInfo is what the picker and the commander need to know about one
// agent Eyrie can talk to: which model, through which route, in which
// harness, on which machine, and which sessions carry its history.
type AgentInfo struct {
	Model      string       `json:"model,omitempty"`
	Provider   string       `json:"provider,omitempty"` // provider profile / route ("anthropic.tokenfix", "gateway-v1")
	Gateway    string       `json:"gateway,omitempty"`  // host the provider route points at, when configured
	Harness    string       `json:"harness"`            // "zeroclaw-acp", "zeroclaw-gateway", "codex-app-server", ...
	Host       string       `json:"host"`               // "laptop", "mini", or a hostname
	Continuity []Continuity `json:"continuity,omitempty"`
	// ZeroClaw ACP agents: the provider/model the config names, and the
	// one the agent's most recent ledger request actually went through.
	RouteConfigured *RouteUse `json:"route_configured,omitempty"`
	RouteLastUsed   *RouteUse `json:"route_last_used,omitempty"`
	Notes           []string  `json:"notes,omitempty"`
}

// RouteUse is a provider route and model, with when it was last used.
type RouteUse struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	At       string `json:"at,omitempty"`
}

// Continuity names one persisted conversation the agent keeps.
type Continuity struct {
	Kind    string `json:"kind"` // "zeroclaw-acp-session" | "codex-thread"
	Key     string `json:"key"`  // Eyrie session key (project id) or "default"
	Project string `json:"project,omitempty"`
	ID      string `json:"id"`
	// ZeroClaw ACP sessions, read from ZeroCode's session store:
	// "not_started" (no ACP turn yet for this project and agent; a ZeroCode
	// session only exists after the first one), "active", or "killed" (the
	// latest generation was killed; the next turn opens generation+1).
	// Generation and ID are the current generation's. "" when the store
	// could not be read.
	Status       string `json:"status,omitempty"`
	Generation   *int   `json:"generation,omitempty"`
	MessageCount *int   `json:"message_count,omitempty"`
	LastActivity string `json:"last_activity,omitempty"`
}

// ProjectRef is a project the agent belongs to (its id is the session key).
type ProjectRef struct {
	ID   string
	Name string
}

// AgentInput is what DescribeAgent needs about one discovered agent.
type AgentInput struct {
	Agent    adapter.DiscoveredAgent
	Status   *adapter.AgentStatus // from the adapter's Status; may be nil
	Projects []ProjectRef
}

// DescribeAgent fills AgentInfo from local config files and the adapter's
// status. The only network call: for a Codex agent whose app-server runs
// on another machine, one ssh read of that machine's top-level Codex
// model settings (8 s timeout, cached 10 minutes).
func (s *Source) DescribeAgent(ctx context.Context, in AgentInput) AgentInfo {
	a := in.Agent
	info := AgentInfo{Harness: a.Framework, Host: hostLabel(a.Host)}
	if in.Status != nil {
		info.Model, info.Provider = in.Status.Model, in.Status.Provider
	}
	switch a.Framework {
	case adapter.FrameworkZeroClaw:
		s.describeZeroClaw(ctx, &info, in)
	case adapter.FrameworkCodex:
		s.describeCodex(ctx, &info, in)
	case adapter.FrameworkEmbedded:
		info.Harness, info.Host = "eyrie-embedded", "laptop"
	}
	return info
}

func hostLabel(h string) string {
	if h == "" || strings.EqualFold(h, "localhost") {
		return "laptop"
	}
	if ip := net.ParseIP(h); ip != nil && (ip.IsLoopback() || ip.IsUnspecified()) {
		return "laptop"
	}
	return h
}

func (s *Source) describeZeroClaw(ctx context.Context, info *AgentInfo, in AgentInput) {
	a := in.Agent
	cfgPath := expandHome(a.ConfigPath)
	var cfg map[string]any
	if cfgPath != "" {
		if _, err := toml.DecodeFile(cfgPath, &cfg); err != nil {
			info.Notes = append(info.Notes, "config not readable: "+err.Error())
			cfg = nil
		}
	}

	// Transport the adapter would pick (zeroclaw_acp.go selectTransport):
	// ACP over the daemon socket when the daemon is local and the socket
	// exists, unless EYRIE_ZEROCLAW_TRANSPORT=ws.
	sock := daemonSocket(cfgPath, cfg)
	forced := strings.ToLower(strings.TrimSpace(os.Getenv("EYRIE_ZEROCLAW_TRANSPORT")))
	_, sockErr := os.Stat(sock)
	acp := forced == "acp" || (forced != "ws" && info.Host == "laptop" && cfg != nil && sockErr == nil)
	if !acp {
		info.Harness = "zeroclaw-gateway"
		return // the gateway's /api/status model (already in info) is what answers
	}
	info.Harness = "zeroclaw-acp"

	alias := strings.TrimSpace(os.Getenv("EYRIE_ZEROCLAW_AGENT"))
	if alias == "" {
		alias, _ = dig(cfg, "acp", "default_agent").(string)
	}
	if alias == "" {
		// The adapter refuses ACP turns without an alias (zeroclaw_acp_stream.go),
		// so this agent cannot answer over ACP as configured. Report the
		// config's top-level defaults, which the gateway would use.
		if m, _ := cfg["default_model"].(string); m != "" && info.Model == "" {
			info.Model = m
		}
		if p, _ := cfg["default_provider"].(string); p != "" && info.Provider == "" {
			info.Provider = p
		}
		info.RouteConfigured = &RouteUse{Provider: info.Provider, Model: info.Model}
		info.Notes = append(info.Notes, "daemon socket found but no ACP agent alias ([acp].default_agent or EYRIE_ZEROCLAW_AGENT): Eyrie's ACP turns to this agent fail until one is set; model/provider are the config's top-level defaults")
		return
	}
	info.Notes = append(info.Notes, "ACP agent "+alias)
	if ref, _ := dig(cfg, "agents", alias, "model_provider").(string); ref != "" {
		info.Provider = ref
		family, name, _ := strings.Cut(ref, ".")
		if m, _ := dig(cfg, "providers", "models", family, name, "model").(string); m != "" {
			info.Model = m
		} else {
			info.Model = ""
			info.Notes = append(info.Notes, "provider "+ref+" has no model set")
		}
		if uri, _ := dig(cfg, "providers", "models", family, name, "uri").(string); uri != "" {
			if u, err := url.Parse(uri); err == nil {
				info.Gateway = u.Host
			}
		}
	}
	info.RouteConfigured = &RouteUse{Provider: info.Provider, Model: info.Model}
	dataDir := filepath.Dir(sock)
	if last, err := lastUsedRoute(dataDir, alias); err != nil {
		info.Notes = append(info.Notes, "last-used route unknown: "+err.Error())
	} else if last != nil {
		info.RouteLastUsed = last
		if (last.Provider != "" && last.Provider != info.Provider) || (last.Model != "" && last.Model != info.Model) {
			info.Notes = append(info.Notes, fmt.Sprintf("last request (%s) went through %s %s; config says %s %s",
				last.At, orUnknown(last.Provider), last.Model, info.Provider, info.Model))
		}
	}
	if len(in.Projects) == 0 {
		return
	}
	sessions, err := s.acpSessions(ctx, filepath.Join(dataDir, "sessions", "acp-sessions.db"), in.Projects, alias)
	if err != nil {
		info.Notes = append(info.Notes, "ACP session store not read: "+err.Error())
	}
	info.Continuity = append(info.Continuity, sessions...)
}

func orUnknown(s string) string {
	if s == "" {
		return "(provider unknown)"
	}
	return s
}

type acpRow struct {
	killed       bool
	lastActivity string
	messages     int
}

// acpSessions reports, per project, the session the adapter would use now:
// generation 0, or the first generation after killed ones (the adapter's
// session/new loop). Read-only, through the sqlite3 CLI (3 s). When the
// store cannot be read, entries carry the generation-0 id and no status.
func (s *Source) acpSessions(ctx context.Context, db string, projects []ProjectRef, alias string) ([]Continuity, error) {
	var ids []string
	for _, p := range projects {
		for g := 0; g < adapter.ACPMaxGenerations; g++ {
			ids = append(ids, adapter.ACPSessionID(p.ID, alias, g))
		}
	}
	rows, err := s.queryACP(ctx, db, ids)
	var out []Continuity
	for _, p := range projects {
		c := Continuity{Kind: "zeroclaw-acp-session", Key: p.ID, Project: p.Name, ID: adapter.ACPSessionID(p.ID, alias, 0)}
		if err == nil {
			gen, lastKilled := -1, -1
			for g := 0; g < adapter.ACPMaxGenerations; g++ {
				r, ok := rows[adapter.ACPSessionID(p.ID, alias, g)]
				if !ok {
					break
				}
				if !r.killed {
					gen = g
					break
				}
				lastKilled = g
			}
			switch {
			case gen >= 0:
				c.Status = "active"
			case lastKilled >= 0:
				c.Status, gen = "killed", lastKilled
			default:
				c.Status, gen = "not_started", 0
			}
			g := gen
			c.Generation = &g
			c.ID = adapter.ACPSessionID(p.ID, alias, gen)
			if r, ok := rows[c.ID]; ok {
				n := r.messages
				c.MessageCount, c.LastActivity = &n, r.lastActivity
			}
		}
		out = append(out, c)
	}
	return out, err
}

// queryACP returns session_uuid -> row for the ids present in the store.
// ids are UUIDs this package computed, so inlining them is safe.
func (s *Source) queryACP(ctx context.Context, db string, ids []string) (map[string]acpRow, error) {
	if _, err := os.Stat(db); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if _, err := uuid.Parse(id); err != nil {
			return nil, fmt.Errorf("bad id %q", id)
		}
	}
	q := "select s.session_uuid, s.killed_at is not null, s.last_activity, " +
		"(select count(*) from acp_messages m where m.session_id = s.id) " +
		"from acp_sessions s where s.session_uuid in ('" + strings.Join(ids, "','") + "');"
	qctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := s.Run(qctx, "", []string{"/usr/bin/sqlite3", "-readonly", db, q})
	if err != nil {
		return nil, err
	}
	rows := map[string]acpRow{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, "|")
		if len(f) != 4 {
			continue
		}
		n, _ := strconv.Atoi(f[3])
		rows[f[0]] = acpRow{killed: f[1] == "1", lastActivity: f[2], messages: n}
	}
	return rows, nil
}

// daemonSocket mirrors ZeroClawAdapter.daemonSocketPath.
func daemonSocket(cfgPath string, cfg map[string]any) string {
	if v := strings.TrimSpace(os.Getenv("EYRIE_ZEROCLAW_SOCKET")); v != "" {
		return expandHome(v)
	}
	if cfgPath == "" {
		cfgPath = expandHome("~/.config/zeroclaw/config.toml")
	}
	dir := filepath.Dir(cfgPath)
	if d, _ := cfg["data_dir"].(string); strings.TrimSpace(d) != "" {
		d = expandHome(strings.TrimSpace(d))
		if !filepath.IsAbs(d) {
			d = filepath.Join(dir, d)
		}
		return filepath.Join(d, "daemon.sock")
	}
	return filepath.Join(dir, "data", "daemon.sock")
}

func (s *Source) describeCodex(ctx context.Context, info *AgentInfo, in AgentInput) {
	info.Harness = "codex-app-server"
	var cfg struct {
		BinaryPath string            `json:"binary_path"`
		Model      string            `json:"model"`
		ThreadID   string            `json:"thread_id"`
		Threads    map[string]string `json:"threads"`
	}
	if data, err := os.ReadFile(expandHome(in.Agent.ConfigPath)); err == nil {
		_ = json.Unmarshal(data, &cfg)
	}
	if info.Model == "" {
		info.Model = cfg.Model
	}
	info.Host = "laptop"
	route, routeErr := adapter.SSHWrapperRoute(adapter.CodexCommandPath(cfg.BinaryPath))
	if routeErr != nil {
		info.Host = "unknown"
		if route.Dest != "" {
			info.Host = s.hostForSSH(route.Dest)
		}
		info.Provider = ""
		info.Notes = append(info.Notes, "app-server route unknown; provider not probed")
	} else if dest := route.Dest; dest != "" {
		info.Host = s.hostForSSH(dest)
		info.Notes = append(info.Notes, "app-server runs on "+info.Host+" via "+cfg.BinaryPath)
		if info.Provider == "" {
			model, provider, err := s.remoteCodexConfig(ctx, dest)
			switch {
			case err != nil:
				info.Notes = append(info.Notes, "provider unknown: "+err.Error())
			default:
				info.Provider = provider
				if model != "" && cfg.Model != "" && model != cfg.Model {
					info.Notes = append(info.Notes, fmt.Sprintf("Eyrie asks for %s; %s's Codex default is %s", cfg.Model, info.Host, model))
				}
			}
		}
	}
	names := map[string]string{}
	for _, p := range in.Projects {
		names[p.ID] = p.Name
	}
	if cfg.ThreadID != "" {
		info.Continuity = append(info.Continuity, Continuity{Kind: "codex-thread", Key: "default", ID: cfg.ThreadID})
	}
	for key, id := range cfg.Threads {
		if id != "" {
			info.Continuity = append(info.Continuity, Continuity{Kind: "codex-thread", Key: key, Project: names[key], ID: id})
		}
	}
}

func (s *Source) hostForSSH(dest string) string {
	for name, h := range s.Hosts {
		if h.SSH == dest {
			return name
		}
	}
	return dest
}

type remoteCodex struct {
	at              time.Time
	model, provider string
	err             error
}

// remoteCodexConfig reads model and model_provider from the top level of
// the remote machine's Codex config.toml (the wrapper starts the
// app-server without CODEX_HOME, so $HOME/.codex unless the remote env
// sets it). awk stops at the first [section]: profile tables have their
// own model keys.
func (s *Source) remoteCodexConfig(ctx context.Context, dest string) (string, string, error) {
	s.rmu.Lock()
	if s.remote == nil {
		s.remote = map[string]remoteCodex{}
	}
	if c, ok := s.remote[dest]; ok && s.Now().Sub(c.at) < s.TTL {
		s.rmu.Unlock()
		return c.model, c.provider, c.err
	}
	s.rmu.Unlock()

	script := `f="${CODEX_HOME:-$HOME/.codex}/config.toml"; awk '/^[[:space:]]*\[/{exit} /^(model|model_provider)[[:space:]]*=/{print}' "$f"`
	rctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	out, err := s.Run(rctx, dest, []string{"/bin/sh", "-c", script})
	var model, provider string
	if err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			v = strings.Trim(strings.TrimSpace(v), `"'`)
			switch strings.TrimSpace(k) {
			case "model":
				model = v
			case "model_provider":
				provider = v
			}
		}
		if provider == "" {
			provider = "openai" // Codex's default when config.toml sets none
		}
	}
	s.rmu.Lock()
	s.remote[dest] = remoteCodex{at: s.Now(), model: model, provider: provider, err: err}
	s.rmu.Unlock()
	return model, provider, err
}

// dig walks nested TOML tables.
func dig(m map[string]any, keys ...string) any {
	var cur any = m
	for _, k := range keys {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[k]
	}
	return cur
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}
