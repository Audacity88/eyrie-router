package adapter

// ZeroClaw daemon-socket transport ("acp").
//
// ZeroCode talks to the ZeroClaw daemon over newline-delimited JSON-RPC 2.0
// on <data_dir>/daemon.sock. Sessions created there with chat_mode=acp are
// ordinary ZeroCode (Code pane) sessions, so a project conversation Eyrie
// runs through this transport is one Dan can open in ZeroCode. The gateway
// websocket (/ws/chat) stays for remote daemons, which are only reachable
// through the gateway.
//
// Reference: zeroclaw a318c5c8, crates/zeroclaw-runtime/src/rpc/dispatch.rs
// (daemon) and apps/zerocode/src/client.rs (client).
//
// Files: zeroclaw_acp.go (transport selection, session ids),
// zeroclaw_acp_conn.go (JSON-RPC connection), zeroclaw_acp_stream.go (turn).

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/google/uuid"
)

const (
	zcTransportACP = "acp"
	zcTransportWS  = "ws"

	// envZCTransport forces one transport: "acp" or "ws". Empty = auto.
	envZCTransport = "EYRIE_ZEROCLAW_TRANSPORT"
	// envZCSocket overrides the daemon socket path.
	envZCSocket = "EYRIE_ZEROCLAW_SOCKET"
	// envZCACPMemory=1 asks for memory tools in ACP sessions. The daemon
	// (a318c5c8) forces exclude_memory for chat_mode=acp, so today this
	// only changes what Eyrie sends; see acpExcludeMemory.
	envZCACPMemory = "EYRIE_ZEROCLAW_ACP_MEMORY"
)

// acpProbeTimeout bounds dial + initialize. A var so tests can shorten it.
var acpProbeTimeout = 3 * time.Second

// zcACPState is ACP state that has to outlive one adapter value:
// discovery.NewAgent builds a new ZeroClawAdapter for nearly every request
// (orchestrate.go, projects.go), so fields on the struct would reset every
// turn. Keyed by adapter id (the agent name).
var zcACPState = struct {
	sync.Mutex
	succeeded map[string]bool          // adapter id -> the ACP probe has worked at least once
	opens     map[string]acpOpenRecord // adapter id + "\x00" + session key -> latest session/new
}{succeeded: map[string]bool{}, opens: map[string]acpOpenRecord{}}

// acpOpenRecord is what the latest session/new for one key found.
type acpOpenRecord struct {
	Generation int
	Fresh      bool
	// CreatedAt is the session's created_at from session/list-acp: the
	// daemon stamps it when session/new creates the row, so a session
	// deleted and created again under the same id has a new one (its
	// incarnation). Empty when it was not looked up or not found.
	CreatedAt string
	// PendingFull: this session was fresh and no turn has completed in it
	// since, so the full context may not have reached it. The next open
	// of the same incarnation is fresh again until a turn completes
	// (Codex #615: a rejected or failed full-context prompt must not
	// leave the retry with only the delta).
	PendingFull bool
}

// acpRecordOpen stores the latest session/new result for (id, key) and
// reports whether that session needs full context: it opened empty or with
// unknown history (message_count <= 0),
// on a higher generation than the previous open in this process, or as a
// different incarnation (createdAt differs, or could not be read, after a
// previous open on the same generation: Codex #595). It
// also reports whether this open moved to a new generation: above the
// previous open, or, with no previous open in this process, a fresh
// session above generation 0.
func acpRecordOpen(id, key string, generation, messageCount int, createdAt string) (fresh, rotated bool) {
	k := id + "\x00" + key
	zcACPState.Lock()
	defer zcACPState.Unlock()
	prev, hadPrev := zcACPState.opens[k]
	fresh = messageCount <= 0 || (hadPrev && generation > prev.Generation) ||
		(hadPrev && generation == prev.Generation && (createdAt == "" || createdAt != prev.CreatedAt || prev.PendingFull))
	if hadPrev {
		rotated = generation > prev.Generation
	} else {
		rotated = fresh && generation > 0
	}
	zcACPState.opens[k] = acpOpenRecord{Generation: generation, Fresh: fresh, CreatedAt: createdAt, PendingFull: fresh}
	return fresh, rotated
}

// acpContextDelivered clears PendingFull after a turn completed in the
// session generation opened: whatever it was sent is in its history now.
func acpContextDelivered(id, key string, generation int) {
	k := id + "\x00" + key
	zcACPState.Lock()
	defer zcACPState.Unlock()
	if r, ok := zcACPState.opens[k]; ok && r.Generation == generation {
		r.PendingFull = false
		zcACPState.opens[k] = r
	}
}

func acpLastOpen(id, key string) (acpOpenRecord, bool) {
	zcACPState.Lock()
	defer zcACPState.Unlock()
	r, ok := zcACPState.opens[id+"\x00"+key]
	return r, ok
}

// acpClearOpen forgets the record for one key: its latest turn went over
// ws, which cannot report freshness.
func acpClearOpen(id, key string) {
	zcACPState.Lock()
	delete(zcACPState.opens, id+"\x00"+key)
	zcACPState.Unlock()
}

// SessionFresh implements SessionFreshness from the most recent ACP
// session/new for sessionKey in this process: true when that session
// opened empty or on a new generation. The ws transport cannot tell and
// reports false. The record is written when a turn opens its session,
// inside StreamMessage, so a check made before a send describes the
// previous send.
func (z *ZeroClawAdapter) SessionFresh(sessionKey string) bool {
	r, ok := acpLastOpen(z.id, sessionKey)
	return ok && r.Fresh
}

func acpMarkSucceeded(id string) {
	zcACPState.Lock()
	zcACPState.succeeded[id] = true
	zcACPState.Unlock()
}

func acpHasSucceeded(id string) bool {
	zcACPState.Lock()
	defer zcACPState.Unlock()
	return zcACPState.succeeded[id]
}

// acpForgetAdapter drops all package-level ACP state for one adapter id.
// Tests use it; adapters share ids across tests.
func acpForgetAdapter(id string) {
	zcACPState.Lock()
	delete(zcACPState.succeeded, id)
	for k := range zcACPState.opens {
		if strings.HasPrefix(k, id+"\x00") {
			delete(zcACPState.opens, k)
		}
	}
	zcACPState.Unlock()
}

// zcTransportChoice records which transport a StreamMessage call uses and why.
type zcTransportChoice struct {
	Transport string
	Reason    string
	Socket    string
	conn      *acpConn // initialized connection when Transport == acp
}

var zcTransportLog struct {
	sync.Mutex
	last map[string]string // adapter id -> last "transport: reason"
}

// logTransportChoice logs at Info when the choice for this adapter changes,
// at Debug otherwise, so every message does not add an Info line.
func (z *ZeroClawAdapter) logTransportChoice(c zcTransportChoice) {
	line := c.Transport + ": " + c.Reason
	zcTransportLog.Lock()
	if zcTransportLog.last == nil {
		zcTransportLog.last = map[string]string{}
	}
	changed := zcTransportLog.last[z.id] != line
	zcTransportLog.last[z.id] = line
	zcTransportLog.Unlock()
	attrs := []any{"agent", z.id, "transport", c.Transport, "reason", c.Reason, "socket", c.Socket}
	if changed {
		slog.Info("zeroclaw transport selected", attrs...)
	} else {
		slog.Debug("zeroclaw transport selected", attrs...)
	}
}

// selectTransport applies the rule: forced value wins (acp forced and the
// socket unusable is an error, never a silent fallback); otherwise acp when
// the daemon is local and its socket answers initialize. When acp is chosen
// the initialized connection is returned in the choice and reused for the
// turn, so the probe costs no extra connection.
//
// Auto mode never moves a conversation between sessions without saying so
// (review S6): the ws transport talks to the gateway session for the same
// key, which has none of the ACP session's history. So auto mode falls back
// to ws only when the socket file does not exist and ACP has never worked
// for this adapter in this process. A socket that exists but does not
// answer is an error, and once ACP has worked any probe failure is an
// error. EYRIE_ZEROCLAW_TRANSPORT=ws still forces ws.
func (z *ZeroClawAdapter) selectTransport(ctx context.Context) (zcTransportChoice, error) {
	forced := strings.ToLower(strings.TrimSpace(os.Getenv(envZCTransport)))
	switch forced {
	case "", zcTransportACP, zcTransportWS:
	default:
		return zcTransportChoice{}, fmt.Errorf("%s=%q: want acp or ws", envZCTransport, forced)
	}
	if forced == zcTransportWS {
		return zcTransportChoice{Transport: zcTransportWS, Reason: envZCTransport + "=ws"}, nil
	}

	sock := z.daemonSocketPath()
	stuck := false
	if forced == "" {
		if local, why := z.daemonIsLocal(); !local {
			return zcTransportChoice{Transport: zcTransportWS, Reason: "daemon not local: " + why, Socket: sock}, nil
		}
		stuck = acpHasSucceeded(z.id)
		if !stuck {
			if _, err := os.Stat(sock); errors.Is(err, fs.ErrNotExist) {
				return zcTransportChoice{Transport: zcTransportWS, Reason: "socket not found: " + err.Error(), Socket: sock}, nil
			}
		}
	}

	conn, err := dialACP(ctx, sock, acpProbeTimeout)
	if err != nil {
		switch {
		case forced == zcTransportACP:
			return zcTransportChoice{}, fmt.Errorf("%s=acp but daemon socket %s is unavailable: %w", envZCTransport, sock, err)
		case stuck:
			return zcTransportChoice{}, fmt.Errorf("daemon socket unavailable; not falling back to the gateway session, which has a different history (socket %s: %w)", sock, err)
		default:
			return zcTransportChoice{}, fmt.Errorf("daemon socket %s exists but did not answer; not falling back to the gateway session, which has a different history: %w", sock, err)
		}
	}
	acpMarkSucceeded(z.id)
	reason := "local daemon socket answered initialize"
	if forced == zcTransportACP {
		reason = envZCTransport + "=acp"
	}
	return zcTransportChoice{Transport: zcTransportACP, Reason: reason, Socket: sock, conn: conn}, nil
}

// daemonIsLocal reports whether the gateway URL points at this machine and
// the daemon's config file is readable here (needed to find the socket).
func (z *ZeroClawAdapter) daemonIsLocal() (bool, string) {
	u, err := url.Parse(z.baseURL)
	if err != nil || u.Hostname() == "" {
		return false, fmt.Sprintf("cannot parse gateway url %q", z.baseURL)
	}
	host := u.Hostname()
	if !isLocalHost(host) {
		return false, "gateway host " + host + " is not this machine"
	}
	// Without a config path the socket cannot be located (unless pinned by
	// EYRIE_ZEROCLAW_SOCKET); never guess ~/.zeroclaw for an adapter that
	// did not come from local discovery.
	if z.configPath == "" {
		if strings.TrimSpace(os.Getenv(envZCSocket)) == "" {
			return false, "no config path to locate the daemon socket"
		}
	} else if _, err := os.Stat(expandHome(z.configPath)); err != nil {
		return false, "config not readable locally: " + err.Error()
	}
	return true, "gateway host " + host
}

func isLocalHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsUnspecified() {
			return true
		}
		addrs, _ := net.InterfaceAddrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
				return true
			}
		}
		return false
	}
	if h, err := os.Hostname(); err == nil && strings.EqualFold(strings.TrimSuffix(h, ".local"), strings.TrimSuffix(host, ".local")) {
		return true
	}
	return false
}

// daemonSocketPath resolves the daemon socket: EYRIE_ZEROCLAW_SOCKET, then
// data_dir from config.toml, then <config dir>/data/daemon.sock (daemon
// default: rpc/local.rs default_endpoint), with ~/.zeroclaw when the
// adapter has no config path.
func (z *ZeroClawAdapter) daemonSocketPath() string {
	if v := strings.TrimSpace(os.Getenv(envZCSocket)); v != "" {
		return expandHome(v)
	}
	cfgPath := expandHome(z.configPath)
	if cfgPath == "" {
		cfgPath = expandHome("~/.config/zeroclaw/config.toml")
	}
	cfgDir := filepath.Dir(cfgPath)
	var cfg struct {
		DataDir string `toml:"data_dir"`
	}
	if _, err := toml.DecodeFile(cfgPath, &cfg); err == nil && strings.TrimSpace(cfg.DataDir) != "" {
		d := expandHome(strings.TrimSpace(cfg.DataDir))
		if !filepath.IsAbs(d) {
			d = filepath.Join(cfgDir, d)
		}
		return filepath.Join(d, "daemon.sock")
	}
	return filepath.Join(cfgDir, "data", "daemon.sock")
}

// acpSessionNamespace scopes Eyrie's deterministic ZeroCode session ids.
var acpSessionNamespace = uuid.NewSHA1(uuid.NameSpaceURL, []byte("eyrie:zeroclaw-acp-session"))

// acpSessionID maps (project session key, agent alias) to one stable
// ZeroCode session id. The daemon accepts a caller-chosen session_id on
// session/new and rehydrates its history (dispatch.rs handle_session_new),
// so no mapping file is needed. generation > 0 is only used when the
// generation-0 session was killed in ZeroCode (the daemon then refuses that
// id forever with SESSION_NOT_FOUND).
func acpSessionID(sessionKey, alias string, generation int) string {
	name := sessionKey + "\x00" + alias
	if generation > 0 {
		name += fmt.Sprintf("\x00gen=%d", generation)
	}
	return uuid.NewSHA1(acpSessionNamespace, []byte(name)).String()
}

// acpExcludeMemory: default true (ZeroCode Code parity). The daemon forces
// it for chat_mode=acp regardless, so EYRIE_ZEROCLAW_ACP_MEMORY=1 is logged
// as having no effect rather than silently ignored.
func acpExcludeMemory() bool {
	if strings.TrimSpace(os.Getenv(envZCACPMemory)) == "1" {
		slog.Warn("EYRIE_ZEROCLAW_ACP_MEMORY=1: sending exclude_memory=false, but the ZeroClaw daemon forces exclude_memory for ACP sessions (dispatch.rs a318c5c8), so memory tools stay off")
		return false
	}
	return true
}

// ACPSessionID is the ZeroCode session id Eyrie uses for (Eyrie session
// key, ZeroClaw agent alias) at a generation: 0 first, then 1, 2, ... after
// each kill (see the session/new loop in zeroclaw_acp_stream.go). Exported
// for read-only status reporting (internal/picker/local).
func ACPSessionID(sessionKey, alias string, generation int) string {
	return acpSessionID(sessionKey, alias, generation)
}

// ACPMaxGenerations bounds the generations the adapter will try.
const ACPMaxGenerations = acpMaxGenerations
