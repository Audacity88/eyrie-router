package local

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Route is one model-route route: a stable endpoint on the laptop that
// forwards either to the remote machine ("mini" mode) or to an SSD-backed
// runtime on the laptop ("local" mode).
type Route struct {
	Name       string   // "ollama", "woof", "bonsai", "coding"
	Kind       string   // "ollama" or "openai" (route api, from `model-route check`)
	Mode       string   // "mini" or "local"
	Listen     string   // "127.0.0.1:11434"
	Target     string   // forward target
	Healthy    bool     // target_health.healthy
	Version    string   // runtime version when the target reports one
	Models     []string // client-facing model ids (target_health.models)
	CatalogIDs []string // backing ids, e.g. the MLX model path behind "default_model"
	Error      string   // target_health error text, when unhealthy
	RemotePort int      // port on the mini (check: "Mini via 18081 -> 8080")
	LocalPort  int      // port of the laptop-owned runtime

	// From the route config (nil when not read).
	Config *RouteConfig
	// Runtime is llmfit's --force-runtime value for the build this route
	// serves: "llamacpp", "mlx", or "" (unknown: llmfit picks).
	Runtime      string
	RuntimeBasis string
}

// RouteConfig is the part of model-route's config.json this package uses
// (schema: DEFAULT_CONFIG in ~/.local/bin/model-route).
type RouteConfig struct {
	API          string              `json:"api"`
	Executable   string              `json:"executable"`
	Argv         []string            `json:"argv"`
	Env          map[string]string   `json:"env"`
	Cwd          string              `json:"cwd"`
	Models       string              `json:"models"`
	ModelIDs     []string            `json:"model_ids"`
	ModelAliases map[string][]string `json:"model_aliases"`
	RemotePort   int                 `json:"remote_port"`
}

// Host is the machine that actually serves the route.
func (r Route) Host() string {
	switch r.Mode {
	case "mini":
		return "mini"
	case "local":
		return "laptop"
	}
	return r.Mode
}

// BaseURL is what a client points at: Ollama's native base for ollama
// routes, the OpenAI-compatible /v1 base otherwise.
func (r Route) BaseURL() string {
	if r.Kind == "ollama" {
		return "http://" + r.Listen
	}
	return "http://" + r.Listen + "/v1"
}

// ModelsURL is the endpoint that lists the models the route serves.
func (r Route) ModelsURL() string {
	if r.Kind == "ollama" {
		return "http://" + r.Listen + "/api/tags"
	}
	return "http://" + r.Listen + "/v1/models"
}

// parseRouteStatus reads `model-route status`: a text header, one JSON
// object, then lsof listings. Only the JSON object is used.
func parseRouteStatus(out []byte) ([]Route, error) {
	start := -1
	for i := 0; i < len(out); {
		j := bytes.IndexByte(out[i:], '\n')
		line := out[i:]
		if j >= 0 {
			line = out[i : i+j]
		}
		if bytes.Equal(bytes.TrimSpace(line), []byte("{")) {
			start = i
			break
		}
		if j < 0 {
			break
		}
		i += j + 1
	}
	if start < 0 {
		return nil, fmt.Errorf("model-route status: no JSON object in output")
	}
	var doc struct {
		Routes map[string]struct {
			Mode         string `json:"mode"`
			Listen       string `json:"listen"`
			Target       string `json:"target"`
			TargetHealth struct {
				Healthy    bool     `json:"healthy"`
				Version    string   `json:"version"`
				Models     []string `json:"models"`
				CatalogIDs []string `json:"catalog_ids"`
				Error      string   `json:"error"`
			} `json:"target_health"`
		} `json:"routes"`
	}
	if err := json.NewDecoder(bytes.NewReader(out[start:])).Decode(&doc); err != nil {
		return nil, fmt.Errorf("model-route status: %w", err)
	}
	routes := make([]Route, 0, len(doc.Routes))
	for name, r := range doc.Routes {
		routes = append(routes, Route{
			Name: name, Mode: r.Mode, Listen: r.Listen, Target: r.Target,
			Healthy: r.TargetHealth.Healthy, Version: r.TargetHealth.Version,
			Models: r.TargetHealth.Models, CatalogIDs: r.TargetHealth.CatalogIDs,
			Error: r.TargetHealth.Error,
		})
	}
	sort.Slice(routes, func(i, j int) bool { return routes[i].Name < routes[j].Name })
	return routes, nil
}

// routeCheck is one line of `model-route check`.
type routeCheck struct {
	Kind       string
	RemotePort int
	LocalPort  int
}

var checkPortsRE = regexp.MustCompile(`Mini via \d+ -> (\d+); local (\d+)`)

// parseRouteCheck reads `model-route check`: "Valid config: <path>", then
// lines like "woof: openai; client 8081; Mini via 18081 -> 8080; local 18091".
func parseRouteCheck(out []byte) (map[string]routeCheck, string) {
	checks := map[string]routeCheck{}
	cfgPath := ""
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		if p, ok := strings.CutPrefix(line, "Valid config: "); ok {
			cfgPath = strings.TrimSpace(p)
			continue
		}
		name, rest, ok := strings.Cut(line, ":")
		if !ok || strings.ContainsAny(name, " \t") {
			continue
		}
		kind, _, _ := strings.Cut(strings.TrimSpace(rest), ";")
		kind = strings.TrimSpace(kind)
		if kind != "ollama" && kind != "openai" {
			continue
		}
		c := routeCheck{Kind: kind}
		if m := checkPortsRE.FindStringSubmatch(line); m != nil {
			c.RemotePort, _ = strconv.Atoi(m[1])
			c.LocalPort, _ = strconv.Atoi(m[2])
		}
		checks[name] = c
	}
	return checks, cfgPath
}

// readRoutes runs `model-route status` and `model-route check` (both
// read-only; this package never runs mini|local|start|stop|install), then
// reads the route config unless RouteConfig is "off".
func (s *Source) readRoutes(ctx context.Context) ([]Route, []string, error) {
	var warnings []string
	sctx, cancel := context.WithTimeout(ctx, s.ModelRouteTimeout)
	defer cancel()
	out, err := s.Run(sctx, "", []string{s.ModelRoute, "status"})
	if err != nil {
		return nil, nil, fmt.Errorf("model-route status: %w", err)
	}
	routes, err := parseRouteStatus(out)
	if err != nil {
		return nil, nil, err
	}
	cctx, cancel2 := context.WithTimeout(ctx, s.ModelRouteTimeout)
	defer cancel2()
	checks := map[string]routeCheck{}
	cfgPath := ""
	if out, err := s.Run(cctx, "", []string{s.ModelRoute, "check"}); err == nil {
		checks, cfgPath = parseRouteCheck(out)
	} else {
		warnings = append(warnings, "model-route check: "+err.Error())
	}
	configs := map[string]*RouteConfig{}
	switch s.RouteConfig {
	case "off":
		warnings = append(warnings, "route config not read (RouteConfig=off); runtimes come from endpoint replies")
	default:
		p := s.RouteConfig
		if p == "" {
			p = cfgPath
		}
		if p != "" {
			if c, err := readRouteConfig(p); err != nil {
				warnings = append(warnings, "route config: "+err.Error())
			} else {
				configs = c
			}
		}
	}
	for i := range routes {
		r := &routes[i]
		c := checks[r.Name]
		r.Kind, r.RemotePort, r.LocalPort = c.Kind, c.RemotePort, c.LocalPort
		r.Config = configs[r.Name]
		if r.Kind == "" && r.Config != nil {
			r.Kind = r.Config.API
		}
		if r.Kind == "" { // check failed or did not list it: infer
			if r.Name == "ollama" || r.Version != "" {
				r.Kind = "ollama"
			} else {
				r.Kind = "openai"
			}
		}
		if r.RemotePort == 0 && r.Config != nil {
			r.RemotePort = r.Config.RemotePort
		}
	}
	return routes, warnings, nil
}

func readRouteConfig(path string) (map[string]*RouteConfig, error) {
	data, err := os.ReadFile(expandHome(path))
	if err != nil {
		return nil, err
	}
	var doc struct {
		Routes map[string]*RouteConfig `json:"routes"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return doc.Routes, nil
}

// configStrings is every string in the route's launch config.
func (c *RouteConfig) configStrings() []string {
	if c == nil {
		return nil
	}
	out := append([]string{c.Executable}, c.Argv...)
	for _, v := range c.Env {
		out = append(out, v)
	}
	return out
}

// manifestEntry is one model in an optional <cwd>/models.json next to a
// route's runtime (the coding route's convention: alias -> repository,
// directory).
type manifestEntry struct {
	Repository string `json:"repository"`
	Directory  string `json:"directory"`
}

func (c *RouteConfig) manifest() map[string]manifestEntry {
	if c == nil || c.Cwd == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(c.Cwd, "models.json"))
	if err != nil {
		return nil
	}
	var m map[string]manifestEntry
	if json.Unmarshal(data, &m) != nil {
		return nil
	}
	return m
}

// detectRuntime decides llmfit's --force-runtime for a route from its
// config first, then from what the endpoint says about itself.
func detectRuntime(r Route, fromEndpoint []servedModel) (string, string) {
	if r.Kind == "ollama" {
		return "llamacpp", "Ollama route: GGUF on llama.cpp/ggml"
	}
	for _, s := range r.Config.configStrings() {
		l := strings.ToLower(s)
		switch {
		case strings.Contains(l, "mlx_lm") || strings.Contains(l, "mlx-lm"):
			return "mlx", "route config launches mlx_lm"
		case strings.Contains(l, ".gguf") || strings.Contains(l, "llama-server") || strings.Contains(l, "llama_server"):
			return "llamacpp", "route config launches llama.cpp / a GGUF file"
		}
	}
	for _, e := range r.Config.manifest() {
		l := strings.ToLower(e.Repository + " " + e.Directory)
		if strings.Contains(l, "mlx") {
			return "mlx", "route's models.json lists MLX builds"
		}
		if strings.Contains(l, "gguf") {
			return "llamacpp", "route's models.json lists GGUF builds"
		}
	}
	for _, m := range fromEndpoint {
		switch strings.ToLower(m.OwnedBy) {
		case "llamacpp", "llama.cpp":
			return "llamacpp", "endpoint reports owned_by llamacpp"
		case "vllm":
			return "vllm", "endpoint reports owned_by vllm"
		}
	}
	return "", "unknown runtime: llmfit picks (MLX on Apple Silicon)"
}

// servedModel is one model a route serves, merged from model-route's
// health report, the route config and the endpoint's own model list.
type servedModel struct {
	ServedID    string   // what a client sends ("qwen3.5:9b", "default_model")
	BackingID   string   // what the runtime loaded (MLX path, GGUF name), if different
	Repository  string   // exact Hugging Face repo of the served build, when known
	ModelDir    string   // model directory name from the route's models.json
	ParamSize   string   // "9.7B"
	Quant       string   // served quantization ("Q4_K_M", "PTQ1_0", "mlx-6bit")
	QuantBasis  string   // where Quant came from
	Family      string   // ollama details.family
	ContextLen  int64    // native/served context length when reported
	ParamsCount int64    // llama-server meta n_params
	OwnedBy     string   // /v1/models owned_by
	Caps        []string // runtime-reported capabilities ("tools", "vision")
}

// endpointModels lists models from the route's endpoint. Errors are
// returned to the caller, which falls back to model-route's list.
func (s *Source) endpointModels(ctx context.Context, r Route) ([]servedModel, error) {
	ectx, cancel := context.WithTimeout(ctx, s.EndpointTimeout)
	defer cancel()
	body, err := s.Get(ectx, r.ModelsURL())
	if err != nil {
		return nil, err
	}
	if r.Kind == "ollama" {
		var tags struct {
			Models []struct {
				Name    string `json:"name"`
				Details struct {
					Family        string `json:"family"`
					ParameterSize string `json:"parameter_size"`
					Quant         string `json:"quantization_level"`
					ContextLength int64  `json:"context_length"`
				} `json:"details"`
				Capabilities []string `json:"capabilities"`
			} `json:"models"`
		}
		if err := json.Unmarshal(body, &tags); err != nil {
			return nil, fmt.Errorf("%s: %w", r.ModelsURL(), err)
		}
		var out []servedModel
		for _, m := range tags.Models {
			sm := servedModel{
				ServedID: m.Name, ParamSize: m.Details.ParameterSize, Quant: m.Details.Quant,
				Family: m.Details.Family, ContextLen: m.Details.ContextLength, Caps: m.Capabilities,
			}
			if sm.Quant != "" {
				sm.QuantBasis = "ollama /api/tags quantization_level"
			}
			out = append(out, sm)
		}
		return out, nil
	}
	var list struct {
		Data []struct {
			ID            string `json:"id"`
			OwnedBy       string `json:"owned_by"`
			ContextLength int64  `json:"context_length"`
			MaxModelLen   int64  `json:"max_model_len"`
			Meta          *struct {
				NCtx      int64  `json:"n_ctx"`
				NCtxTrain int64  `json:"n_ctx_train"`
				NParams   int64  `json:"n_params"`
				FType     string `json:"ftype"`
			} `json:"meta"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("%s: %w", r.ModelsURL(), err)
	}
	var out []servedModel
	for _, d := range list.Data {
		m := servedModel{ServedID: d.ID, OwnedBy: d.OwnedBy, ContextLen: d.MaxModelLen}
		if m.ContextLen == 0 {
			m.ContextLen = d.ContextLength
		}
		if d.Meta != nil {
			if m.ContextLen == 0 {
				m.ContextLen = d.Meta.NCtx
			}
			if m.ContextLen == 0 {
				m.ContextLen = d.Meta.NCtxTrain
			}
			m.ParamsCount = d.Meta.NParams
			if d.Meta.FType != "" {
				q, _, _ := strings.Cut(d.Meta.FType, " - ")
				m.Quant, m.QuantBasis = strings.TrimSpace(q), "llama-server /v1/models meta.ftype"
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// routeModels merges model-route's list (client-facing ids), the route
// config (aliases, models.json, GGUF path) and the endpoint's list (which
// may name the backing model instead: Woof's MLX server answers
// /v1/models with the model path while clients send "default_model").
func routeModels(r Route, fromEndpoint []servedModel) []servedModel {
	byID := map[string]servedModel{}
	for _, m := range fromEndpoint {
		byID[m.ServedID] = m
	}
	ids := r.Models
	if len(ids) == 0 && r.Config != nil {
		ids = r.Config.ModelIDs
	}
	manifest := r.Config.manifest()
	var out []servedModel
	seen := map[string]bool{}
	for i, id := range ids {
		m, ok := byID[id]
		if !ok {
			m = servedModel{ServedID: id}
		}
		backing := ""
		if i < len(r.CatalogIDs) && r.CatalogIDs[i] != id {
			backing = r.CatalogIDs[i]
		} else if r.Config != nil && len(r.Config.ModelAliases[id]) > 0 {
			backing = r.Config.ModelAliases[id][0]
		}
		if backing != "" {
			m.BackingID = backing
			if em, ok := byID[backing]; ok {
				m.ContextLen, m.ParamsCount, m.OwnedBy = em.ContextLen, em.ParamsCount, em.OwnedBy
				if m.Quant == "" {
					m.Quant, m.QuantBasis = em.Quant, em.QuantBasis
				}
				seen[backing] = true
			}
		}
		if e, ok := manifest[id]; ok {
			// ModelDir, not BackingID: the offering id comes from the served
			// id (or a backing id model-route itself reports), so it does not
			// change with whether the route config could be read.
			m.Repository, m.ModelDir = e.Repository, e.Directory
		}
		if m.Quant == "" {
			m.Quant, m.QuantBasis = servedQuant(r, m)
		}
		seen[id] = true
		out = append(out, m)
	}
	for _, m := range fromEndpoint {
		if !seen[m.ServedID] {
			out = append(out, m)
		}
	}
	return out
}

var (
	ggufQuantRE = regexp.MustCompile(`(?i)[-_.]((?:IQ|Q|PTQ|TQ)\d[A-Z0-9_]*|BF16|F16|F32)\.gguf$`)
	mlxBitsRE   = regexp.MustCompile(`(?i)(?:^|[-_])(\d+)bit(?:$|[-_])`)
)

// servedQuant finds the quantization of the build a route serves when the
// endpoint does not say: a GGUF file name in the launch config, an
// "-Nbit" suffix on the repository or model directory, or the
// quantization block of a local MLX model's config.json.
func servedQuant(r Route, m servedModel) (string, string) {
	for _, s := range r.Config.configStrings() {
		if mm := ggufQuantRE.FindStringSubmatch(s); mm != nil {
			return strings.ToUpper(mm[1]), "GGUF file name in the route config"
		}
	}
	for _, s := range []string{m.Repository, m.ModelDir, m.BackingID} {
		if mm := mlxBitsRE.FindStringSubmatch(filepath.Base(s)); mm != nil {
			return "mlx-" + mm[1] + "bit", "repository / model directory name"
		}
	}
	dirs := []string{}
	if filepath.IsAbs(m.BackingID) {
		dirs = append(dirs, m.BackingID)
	}
	if r.Config != nil && r.Config.Models != "" {
		for _, d := range []string{m.BackingID, m.ModelDir} {
			if d != "" {
				dirs = append(dirs, filepath.Join(r.Config.Models, filepath.Base(d)))
			}
		}
	}
	for _, d := range dirs {
		data, err := os.ReadFile(filepath.Join(d, "config.json"))
		if err != nil {
			continue
		}
		var c struct {
			Quantization *struct {
				Bits int `json:"bits"`
			} `json:"quantization"`
			TorchDtype string `json:"torch_dtype"`
			Dtype      string `json:"dtype"`
		}
		if json.Unmarshal(data, &c) != nil {
			continue
		}
		if c.Quantization != nil && c.Quantization.Bits > 0 {
			return fmt.Sprintf("mlx-%dbit", c.Quantization.Bits), "model config.json quantization"
		}
		if t := c.TorchDtype + c.Dtype; t != "" {
			return t, "model config.json dtype (unquantized)"
		}
	}
	return "", ""
}
