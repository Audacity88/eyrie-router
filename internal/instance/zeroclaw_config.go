package instance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/Audacity88/eyrie-router/internal/config"
)

// How a provider key reaches an Eyrie-provisioned ZeroClaw instance.
//
// Checked 2026-10-07 against ZeroClaw v0.8.4 (Homebrew) and the 0.8.5
// dogfood build (3541e272): neither reads OPENROUTER_API_KEY,
// ANTHROPIC_API_KEY, OPENAI_API_KEY or DEEPSEEK_API_KEY; the names only
// appear in error text. Both read the key from the instance config,
// `providers.models.<type>.<alias>.api_key`, encrypted with the
// instance's own .secret_key. Both accept it through
// `zeroclaw config patch -` (JSON Patch on stdin, so the key is never on
// a command line) and report it with `config get` as "is set". Both also
// have ZEROCLAW_<path> env overrides, but an override whose path does not
// resolve stops the daemon, so Eyrie does not use them.

// KeySource is where provider keys come from: Eyrie's KeyVault.
type KeySource interface {
	Get(provider string) string
}

// zeroClawExec is the subprocess boundary. Keys travel only on stdin. Output
// is inspected internally and is never included in errors or reports.
var zeroClawExec = func(ctx context.Context, binary, configDir string, stdin []byte, args ...string) (string, error) {
	full := append([]string{"--config-dir", configDir}, args...)
	cmd := exec.CommandContext(ctx, binary, full...)
	cmd.Env = config.EnrichedEnv()
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

type zeroClawRuntime struct{ binary, version string }

var zeroClawVersion = regexp.MustCompile(`^zeroclaw ([0-9]+)\.([0-9]+)\.([0-9]+)(?:[-+ (]|$)`)

// Pin one resolved executable for migrate/get/patch throughout this operation.
func newZeroClawRuntime(ctx context.Context, dir string) (zeroClawRuntime, error) {
	binary, err := config.ResolveZeroClawBinary()
	if err != nil {
		return zeroClawRuntime{}, err
	}
	out, err := zeroClawExec(ctx, binary, dir, nil, "--version")
	m := zeroClawVersion.FindStringSubmatch(strings.TrimSpace(out))
	if err != nil || m == nil {
		return zeroClawRuntime{}, errors.New("ZeroClaw binary preflight failed: unrecognized version")
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	patch, _ := strconv.Atoi(m[3])
	if major == 0 && (minor < 8 || minor == 8 && patch < 4) {
		return zeroClawRuntime{}, errors.New("ZeroClaw binary preflight failed: requires version 0.8.4 or newer")
	}
	return zeroClawRuntime{binary: binary, version: "zeroclaw " + m[1] + "." + m[2] + "." + m[3]}, nil
}

func (z zeroClawRuntime) exec(ctx context.Context, dir string, stdin []byte, args ...string) (string, error) {
	return zeroClawExec(ctx, z.binary, dir, stdin, args...)
}

func (z zeroClawRuntime) migrate(ctx context.Context, dir string) error {
	if _, err := z.exec(ctx, dir, nil, "config", "migrate"); err != nil {
		return errors.New("zeroclaw config migrate failed; subprocess output suppressed")
	}
	return nil
}

// zeroClawProviderRef names the agent Eyrie talks to and the provider
// profile it uses, from a V3 config.
type zeroClawProviderRef struct {
	Agent string // [agents.<Agent>]
	Type  string // providers.models.<Type>.<Alias>
	Alias string
}

func (r zeroClawProviderRef) keyPath() string {
	return "providers.models." + r.Type + "." + r.Alias + ".api_key"
}

var errNotV3 = errors.New("config is not in ZeroClaw's V3 layout (no [agents])")

func readTOMLMap(path string) (map[string]any, error) {
	var cfg map[string]any
	if _, err := toml.DecodeFile(config.ExpandHome(path), &cfg); err != nil {
		return nil, errors.New("cannot read or parse ZeroClaw config")
	}
	return cfg, nil
}

func tomlTable(m map[string]any, key string) map[string]any {
	t, _ := m[key].(map[string]any)
	return t
}

func tomlInt(m map[string]any, key string) int64 {
	switch v := m[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	}
	return 0
}

// isZeroClawV3 is true when the body is V3: a schema_version >= 3 and an
// [agents] table. A stamp alone is not enough (save_dirty stamps V1 files).
func isZeroClawV3(cfg map[string]any) bool {
	return tomlInt(cfg, "schema_version") >= 3 && len(tomlTable(cfg, "agents")) > 0
}

// zeroClawStampedButUnmigrated is ZeroClaw's save_dirty bug: a pre-V3
// single-agent body carrying `schema_version = 3`, so the loader skips
// migration and finds no agents.
func zeroClawStampedButUnmigrated(cfg map[string]any) bool {
	if tomlInt(cfg, "schema_version") < 3 || len(tomlTable(cfg, "agents")) > 0 {
		return false
	}
	for _, k := range []string{"default_provider", "default_model", "api_key", "autonomy", "default_temperature"} {
		if _, ok := cfg[k]; ok {
			return true
		}
	}
	return false
}

// zeroClawAgentFor picks the agent: [acp].default_agent, else the only
// [agents.*] table. Not EYRIE_ZEROCLAW_AGENT: that names an agent on
// Operator's own daemon, not on an instance.
func zeroClawAgentFor(cfg map[string]any) string {
	if v, _ := tomlTable(cfg, "acp")["default_agent"].(string); strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	agents := tomlTable(cfg, "agents")
	if len(agents) == 1 {
		for a := range agents {
			return a
		}
	}
	return ""
}

func zeroClawProviderRefFrom(cfg map[string]any) (zeroClawProviderRef, error) {
	if !isZeroClawV3(cfg) {
		return zeroClawProviderRef{}, errNotV3
	}
	ref := zeroClawProviderRef{Agent: zeroClawAgentFor(cfg)}
	if ref.Agent == "" {
		return ref, fmt.Errorf("no [acp] default_agent and %d agents: cannot tell which agent's provider gets the key", len(tomlTable(cfg, "agents")))
	}
	agent := tomlTable(tomlTable(cfg, "agents"), ref.Agent)
	if agent == nil {
		return ref, errors.New("selected ZeroClaw agent has no config table")
	}
	mp, _ := agent["model_provider"].(string)
	typ, alias, ok := strings.Cut(strings.TrimSpace(mp), ".")
	if !ok || typ == "" || alias == "" {
		return ref, errors.New("ZeroClaw model_provider must name a provider type and alias")
	}
	for _, name := range []string{ref.Agent, typ, alias} {
		if !validIDRe.MatchString(name) {
			return ref, errors.New("invalid ZeroClaw agent or provider identifier")
		}
	}
	if tomlTable(tomlTable(tomlTable(tomlTable(cfg, "providers"), "models"), typ), alias) == nil {
		return ref, errors.New("ZeroClaw agent references a missing provider profile")
	}
	ref.Type, ref.Alias = typ, alias
	return ref, nil
}

// secretIsSet asks zeroclaw whether a secret field holds a value.
func (z zeroClawRuntime) secretIsSet(ctx context.Context, configDir, path string) (bool, error) {
	out, err := z.exec(ctx, configDir, nil, "config", "get", path)
	if err != nil {
		return false, fmt.Errorf("zeroclaw config get %s failed; subprocess output suppressed", path)
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == path+" is set" || strings.HasPrefix(line, path+" is set (encrypted secret") {
			return true, nil
		}
		if line == path+" is not set" || strings.HasPrefix(line, path+" is not set (encrypted secret") {
			return false, nil
		}
	}
	return false, errors.New("zeroclaw config get returned an unrecognized secret status")
}

// deliverKey puts the vault's key for the instance's provider into
// its config, encrypted by zeroclaw itself. Keeps an existing key unless
// rewrite. Returns one line saying what it did.
func (z zeroClawRuntime) deliverKey(ctx context.Context, configPath string, keys KeySource, rewrite bool) (string, error) {
	cfg, err := readTOMLMap(configPath)
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", configPath, err)
	}
	ref, err := zeroClawProviderRefFrom(cfg)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(config.ExpandHome(configPath))
	path := ref.keyPath()
	if !rewrite {
		set, err := z.secretIsSet(ctx, dir, path)
		if err != nil {
			return "", err
		}
		if set {
			return path + " already set; kept (--rewrite-key replaces it)", nil
		}
	}
	if keys == nil {
		return "", fmt.Errorf("%s: no key source", path)
	}
	key := strings.TrimSpace(keys.Get(ref.Type))
	if key == "" {
		return "", fmt.Errorf("%s: Eyrie's vault has no %q key (add it in Eyrie settings, then run `eyrie instance repair`)", path, ref.Type)
	}
	patch, err := json.Marshal([]map[string]string{{
		"op":    "add",
		"path":  "/providers/models/" + ref.Type + "/" + ref.Alias + "/api_key",
		"value": key,
	}})
	if err != nil {
		return "", err
	}
	if _, err := z.exec(ctx, dir, patch, "config", "patch", "-"); err != nil {
		return "", fmt.Errorf("zeroclaw config patch %s failed; subprocess output suppressed", path)
	}
	set, err := z.secretIsSet(ctx, dir, path)
	if err != nil {
		return "", err
	}
	if !set {
		return "", fmt.Errorf("zeroclaw config patch ran but `config get %s` does not report it set", path)
	}
	return fmt.Sprintf("%s set from Eyrie's vault; zeroclaw encrypted it", path), nil
}

// normalizeOpenRouterModel adds the vendor prefix OpenRouter model ids
// need: ZeroClaw passes the model through verbatim, and OpenRouter has no
// "claude-sonnet-4", only "anthropic/claude-sonnet-4". The provisioner's
// old fallback wrote the bare name.
func normalizeOpenRouterModel(model string) string {
	m := strings.TrimSpace(model)
	if m == "" || strings.Contains(m, "/") {
		return model
	}
	switch {
	case strings.HasPrefix(m, "claude-"):
		return "anthropic/" + m
	case strings.HasPrefix(m, "gpt-"):
		return "openai/" + m
	case strings.HasPrefix(m, "gemini-"):
		return "google/" + m
	}
	return model
}

// fixZeroClawConfigMap applies Eyrie's own config fixes to a parsed
// instance config, V1 or V3. Returns what changed, one line each.
func fixZeroClawConfigMap(cfg map[string]any) []string {
	var changes []string
	if zeroClawStampedButUnmigrated(cfg) {
		delete(cfg, "schema_version")
		changes = append(changes, "removed `schema_version = 3` from a pre-V3 body (ZeroClaw save_dirty stamp), so `config migrate` runs")
	}
	if c := fixHTTPRequestPrivateHosts(cfg); c != "" {
		changes = append(changes, c)
	}
	// Model id: V1 top level, or V3 OpenRouter profiles.
	if p, _ := cfg["default_provider"].(string); p == "openrouter" {
		if m, ok := cfg["default_model"].(string); ok && normalizeOpenRouterModel(m) != m {
			cfg["default_model"] = normalizeOpenRouterModel(m)
			changes = append(changes, "default_model: added OpenRouter vendor prefix")
		}
	}
	or := tomlTable(tomlTable(tomlTable(cfg, "providers"), "models"), "openrouter")
	aliases := make([]string, 0, len(or))
	for a := range or {
		aliases = append(aliases, a)
	}
	sort.Strings(aliases)
	for _, a := range aliases {
		prof, _ := or[a].(map[string]any)
		if m, ok := prof["model"].(string); ok && normalizeOpenRouterModel(m) != m {
			prof["model"] = normalizeOpenRouterModel(m)
			changes = append(changes, "OpenRouter profile model: added vendor prefix")
		}
	}
	// [acp] default_agent: the alias Eyrie's ACP transport names. A V1 body
	// migrates to one agent called "default".
	if v, _ := tomlTable(cfg, "acp")["default_agent"].(string); strings.TrimSpace(v) == "" {
		agent := ""
		if isZeroClawV3(cfg) {
			agent = zeroClawAgentFor(cfg)
		} else if len(tomlTable(cfg, "agents")) == 0 {
			agent = "default"
		}
		if agent != "" {
			acp := tomlTable(cfg, "acp")
			if acp == nil {
				acp = map[string]any{}
				cfg["acp"] = acp
			}
			acp["default_agent"] = agent
			changes = append(changes, "[acp] default_agent: selected the instance agent")
		}
	}
	return changes
}

// fixHTTPRequestPrivateHosts moves a list under http_request.
// allow_private_hosts (a bool since ZeroClaw 0.5; a list there makes the
// whole section "malformed" and reset to defaults, so allowed_domains =
// ["localhost"] was not in effect either) to allowed_private_hosts, and
// makes sure localhost is allowed. "" when nothing changed.
func fixHTTPRequestPrivateHosts(cfg map[string]any) string {
	hr := tomlTable(cfg, "http_request")
	if hr == nil {
		return ""
	}
	legacy, legacyIsList := hr["allow_private_hosts"].([]any)
	current, _ := hr["allowed_private_hosts"].([]any)
	seen := map[string]bool{}
	merged := make([]any, 0, len(current)+len(legacy)+1)
	for _, src := range [][]any{current, legacy} {
		for _, h := range src {
			if s, ok := h.(string); ok && !seen[s] {
				seen[s] = true
				merged = append(merged, s)
			}
		}
	}
	addLocal := !seen["localhost"]
	if !legacyIsList && !addLocal {
		return ""
	}
	if addLocal {
		merged = append(merged, "localhost")
	}
	hr["allowed_private_hosts"] = merged
	if legacyIsList {
		delete(hr, "allow_private_hosts")
		return "http_request: moved host list to allowed_private_hosts"
	}
	return "http_request.allowed_private_hosts: added localhost"
}
