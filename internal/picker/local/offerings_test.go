package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- fixtures -------------------------------------------------------------

const statusFixture = `Host: fixture-host.example
Job: com.operator.model-route; loaded: true
state = running
{
  "ok": true,
  "routes": {
    "ollama": {"mode": "mini", "listen": "127.0.0.1:11434", "target": "127.0.0.1:11435",
      "target_health": {"healthy": true, "version": "0.35.0", "models": ["qwen3.5:9b", "llama3.2:latest"]}},
    "woof": {"mode": "mini", "listen": "127.0.0.1:8081", "target": "127.0.0.1:18081",
      "target_health": {"healthy": true, "models": ["default_model"],
        "catalog_ids": ["/nonexistent/Woof-demo/models/Underdog-Woof-4B-1.1"]}},
    "bonsai": {"mode": "local", "listen": "127.0.0.1:8082", "target": "127.0.0.1:18092",
      "target_health": {"healthy": false, "models": ["bonsai-mini"], "error": "connection refused"}},
    "coding": {"mode": "mini", "listen": "127.0.0.1:8083", "target": "127.0.0.1:18083",
      "target_health": {"healthy": true, "models": ["qwen3.8-27b", "devstral-small-2"]}}
  }
}
ollama.listen_port 11434:
COMMAND   PID USER
`

func checkFixture(cfgPath string) string {
	return `Valid config: ` + cfgPath + `
ollama: ollama; client 11434; Mini via 11435 -> 11434; local 11436
woof: openai; client 8081; Mini via 18081 -> 8080; local 18091
bonsai: openai; client 8082; Mini via 18082 -> 8082; local 18092
coding: openai; client 8083; Mini via 18083 -> 8083; local 18093
Read-only validation; executable/model availability and live API health were not checked.
`
}

// routeConfigFixture mirrors model-route's DEFAULT_CONFIG plus the coding
// route (air-coding-route.json on the mini, 2026-10-07).
func routeConfigFixture(t *testing.T, dir string) string {
	t.Helper()
	codingDir := filepath.Join(dir, "LocalModels-demo")
	write(t, filepath.Join(codingDir, "models.json"), `{
  "qwen3.8-27b": {"directory": "Qwen3.8-27B-MLX-6bit", "repository": "lmstudio-community/Qwen3.8-27B-MLX-6bit"},
  "devstral-small-2": {"directory": "Devstral-Small-2-24B-Instruct-2512-6bit", "repository": "mlx-community/Devstral-Small-2-24B-Instruct-2512-6bit"}
}`, 0o600)
	cfg := map[string]any{"version": 1, "routes": map[string]any{
		"ollama": map[string]any{"api": "ollama", "argv": []string{"serve"}, "model_ids": []string{"qwen3.5:9b", "llama3.2:latest"}, "remote_port": 11434},
		"woof": map[string]any{"api": "openai", "executable": "/ssd/Woof-demo/.venv/bin/python",
			"argv":      []string{"-m", "mlx_lm.server", "--model", "{models}/Underdog-Woof-4B-1.1"},
			"model_ids": []string{"default_model"}, "model_aliases": map[string][]string{"default_model": {"Underdog-Woof-4B-1.1"}}, "remote_port": 8080},
		"bonsai": map[string]any{"api": "openai", "executable": "/bin/sh",
			"argv":      []string{"/ssd/Bonsai-demo/scripts/start_llama_server.sh", "--alias", "bonsai-mini"},
			"env":       map[string]string{"BONSAI_GGUF": "{models}/gguf/27B/Ternary-Bonsai-2-27B-PTQ1_0.gguf"},
			"model_ids": []string{"bonsai-mini"}, "remote_port": 8082},
		"coding": map[string]any{"api": "openai", "executable": "/bin/zsh", "cwd": codingDir,
			"argv":      []string{codingDir + "/start-server.zsh", "router", "--port", "{port}"},
			"model_ids": []string{"qwen3.8-27b", "devstral-small-2"}, "remote_port": 8083},
	}}
	b, _ := json.Marshal(cfg)
	return write(t, filepath.Join(dir, "model-route-config.json"), string(b), 0o600)
}

const tagsFixture = `{"models":[
 {"name":"qwen3.5:9b","details":{"family":"qwen35","parameter_size":"9.7B","quantization_level":"Q4_K_M","context_length":262144},"capabilities":["completion","vision","tools"]},
 {"name":"llama3.2:latest","details":{"family":"llama","parameter_size":"3.2B","quantization_level":"Q4_K_M","context_length":131072},"capabilities":["completion","tools"]}]}`

var pages = map[string]string{
	"http://127.0.0.1:11434/api/tags": tagsFixture,
	"http://127.0.0.1:8081/v1/models": `{"object":"list","data":[{"id":"/nonexistent/Woof-demo/models/Underdog-Woof-4B-1.1","object":"model"}]}`,
	"http://127.0.0.1:8083/v1/models": `{"object":"list","data":[{"id":"qwen3.8-27b","owned_by":"local","max_model_len":262144},{"id":"devstral-small-2","owned_by":"local","max_model_len":393216}]}`,
}

// llmfit's database (llmfit --json list), trimmed.
var dbFixture = func() string {
	names := []string{
		"Qwen/Qwen3.5-9B", "someone/Qwen3.5-9B", "meta-llama/Llama-3.2-3B-Instruct", "meta-llama/Llama-3.2-3B",
		"ConwayResearch/Underdog-Woof-4B-1.1", "Qwen/Qwen3.8-27B", "lmstudio-community/Qwen3.8-27B-MLX-6bit",
		"prism-ml/Ternary-Bonsai-2-27B-mlx-2bit", "pipenetwork/Ternary-Bonsai-2-27B-MLX-4bit",
		"mistralai/Devstral-Small-2-24B-Instruct-2512",
		"Qwen/Qwen3.6-27B", "openai/gpt-oss-20b", "google/gemma-4-31B-it", "zai-org/GLM-5.3-Flash",
	}
	var out []map[string]any
	for _, n := range names {
		out = append(out, map[string]any{"name": n, "provider": strings.Split(n, "/")[0], "parameter_count": "9B"})
	}
	b, _ := json.Marshal(out)
	return string(b)
}()

func fitJSON(models ...map[string]any) string {
	b, _ := json.Marshal(map[string]any{"system": map[string]any{}, "models": models})
	return string(b)
}

func fm(name, runtime, quant, fit string, score, tps float64, caps ...string) map[string]any {
	return map[string]any{
		"name": name, "provider": strings.Split(name, "/")[0], "parameter_count": "9.7B", "fit_level": fit,
		"run_mode": "GPU", "score": score, "estimated_tps": tps, "memory_required_gb": 7.5, "best_quant": quant,
		"context_length": 262144, "effective_context_length": 32768, "runtime": runtime,
		"capability_ids": caps, "installed": false, "release_date": "2026-05-15",
	}
}

const candidatesFixture = `{
 "updated": "2026-10-07",
 "orgs": ["Qwen", "meta-llama", "google", "mistralai", "zai-org", "openai"],
 "candidates": [
  {"id": "Qwen/Qwen3.5-9B", "family": "Qwen", "maker": "Alibaba (Qwen)", "tools": true, "llmfit_names": ["Qwen/Qwen3.5-9B"], "source": "https://huggingface.co/Qwen/Qwen3.5-9B"},
  {"id": "Qwen/Qwen3.6-27B", "family": "Qwen", "maker": "Alibaba (Qwen)", "released": "2026-04-21", "tools": true, "llmfit_names": ["Qwen/Qwen3.6-27B"], "source": "https://huggingface.co/Qwen/Qwen3.6-27B"},
  {"id": "openai/gpt-oss-20b", "family": "gpt-oss", "maker": "OpenAI", "tools": true, "tools_basis": "maker's model card", "llmfit_names": ["openai/gpt-oss-20b"], "source": "https://huggingface.co/openai/gpt-oss-20b"},
  {"id": "google/gemma-4-31B-it", "family": "Gemma", "maker": "Google", "tools": true, "llmfit_names": ["google/gemma-4-31B-it"], "source": "https://huggingface.co/google/gemma-4-31B-it"},
  {"id": "zai-org/GLM-5.3-Flash", "family": "GLM", "maker": "Z.ai", "tools": null, "llmfit_names": ["zai-org/GLM-5.3-Flash"], "source": "https://huggingface.co/zai-org/GLM-5.3-Flash"},
  {"id": "mistralai/Devstral-2-123B-Instruct-2512", "family": "Devstral", "maker": "Mistral AI", "tools": true, "llmfit_names": [], "source": "x"}
 ]
}`

// --- fake runner ------------------------------------------------------------

type fake struct {
	mu    sync.Mutex
	rules []rule
	calls []string
}

type rule struct {
	host    string
	needles []string
	out     string
	err     error
	block   bool
}

func (f *fake) on(host string, out string, err error, needles ...string) *fake {
	f.rules = append(f.rules, rule{host: host, needles: needles, out: out, err: err})
	return f
}

func (f *fake) run(ctx context.Context, host string, argv []string) ([]byte, error) {
	joined := strings.Join(argv, " ")
	f.mu.Lock()
	f.calls = append(f.calls, host+"| "+joined)
	f.mu.Unlock()
next:
	for _, r := range f.rules {
		if r.host != host {
			continue
		}
		for _, n := range r.needles {
			if !strings.Contains(joined, n) {
				continue next
			}
		}
		if r.block {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return []byte(r.out), r.err
	}
	return nil, fmt.Errorf("fake: no rule for %s| %s", host, joined)
}

func (f *fake) count(sub string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

func (f *fake) dump() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.calls, "\n")
}

func getter(pages map[string]string) Getter {
	return func(ctx context.Context, url string) ([]byte, error) {
		if b, ok := pages[url]; ok {
			return []byte(b), nil
		}
		return nil, errors.New("connection refused")
	}
}

func testSource(t *testing.T, f *fake, pages map[string]string) *Source {
	t.Helper()
	dir := t.TempDir()
	now := time.Date(2026, 10, 7, 4, 0, 0, 0, time.FixedZone("+08", 8*3600))
	return &Source{
		Run: f.run, Get: getter(pages),
		ModelRoute: "/fake/model-route", LLMFit: "/fake/llmfit", RemoteLLMFit: "/remote/llmfit",
		Hosts: DefaultHosts, LLMFitNames: DefaultLLMFitNames,
		CandidatesPath:    write(t, filepath.Join(dir, "local-candidates.json"), candidatesFixture, 0o600),
		BenchFile:         filepath.Join(dir, "local-bench.json"),
		ModelRouteTimeout: time.Second, EndpointTimeout: time.Second, LLMFitTimeout: time.Second,
		BenchTimeout: time.Second, TTL: 10 * time.Minute, Now: func() time.Time { return now },
	}
}

// happyFake: the four routes, llmfit on the mini scoring under forced
// runtimes, and the curated candidates.
func happyFake(cfgPath string) *fake {
	f := &fake{}
	f.on("", statusFixture, nil, "model-route status")
	f.on("", checkFixture(cfgPath), nil, "model-route check")
	f.on("", dbFixture, nil, "llmfit --json list")
	f.on("mini", fitJSON(
		fm("Qwen/Qwen3.5-9B", "llama.cpp", "Q8_0", "Perfect", 84.0, 30.1, "vision", "tool_use"),
		fm("meta-llama/Llama-3.2-3B-Instruct", "llama.cpp", "Q8_0", "Perfect", 87.0, 70.2, "tool_use"),
	), nil, "--force-runtime llamacpp")
	f.on("mini", fitJSON(
		fm("ConwayResearch/Underdog-Woof-4B-1.1", "MLX", "mlx-8bit", "Perfect", 86.0, 40.1),
		fm("lmstudio-community/Qwen3.8-27B-MLX-6bit", "MLX", "mlx-6bit", "Perfect", 83.0, 9.9, "vision", "tool_use"),
	), nil, "--force-runtime mlx")
	f.on("mini", fitJSON(
		fm("Qwen/Qwen3.5-9B", "MLX", "mlx-8bit", "Perfect", 90.0, 17.5),
		fm("Qwen/Qwen3.6-27B", "MLX", "mlx-8bit", "Good", 85.0, 8.0, "tool_use"),
		fm("google/gemma-4-31B-it", "MLX", "mlx-4bit", "Good", 82.0, 9.0, "tool_use"),
		fm("openai/gpt-oss-20b", "MLX", "mlx-8bit", "Perfect", 80.0, 50.0),
		fm("zai-org/GLM-5.3-Flash", "MLX", "mlx-4bit", "Good", 99.0, 5.0),
		fm("someone/Random-Requant-4B", "MLX", "mlx-8bit", "Perfect", 99.0, 120.0),
	), nil, "--min-fit good")
	// devstral: not in the forced-mlx results -> info fallback
	f.on("mini", fitJSON(fm("mistralai/Devstral-Small-2-24B-Instruct-2512", "MLX", "mlx-8bit", "Perfect", 65.0, 7.0)), nil, "info mistralai/Devstral")
	// bonsai is served from the laptop (local mode)
	f.on("", fitJSON(), nil, "--force-runtime llamacpp")
	f.on("", fitJSON(fm("Qwen/Qwen3.6-27B", "MLX", "mlx-4bit", "Good", 70.0, 3.0, "tool_use")), nil, "--min-fit good")
	return f
}

func decode(t *testing.T, b []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("offerings JSON: %v\n%s", err, b)
	}
	return out
}

func loc(o map[string]any) map[string]any {
	return o["access"].(map[string]any)["local"].(map[string]any)
}

func byID(offs []map[string]any) map[string]map[string]any {
	m := map[string]map[string]any{}
	for _, o := range offs {
		m[o["id"].(string)] = o
	}
	return m
}

// --- tests -------------------------------------------------------------------

func TestParseRouteStatusAndCheck(t *testing.T) {
	routes, err := parseRouteStatus([]byte(statusFixture))
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 4 || routes[0].Name != "bonsai" || routes[0].Host() != "laptop" || routes[2].Host() != "mini" {
		t.Fatalf("routes = %+v", routes)
	}
	checks, cfg := parseRouteCheck([]byte(checkFixture("/x/config.json")))
	if cfg != "/x/config.json" || checks["woof"].Kind != "openai" || checks["woof"].RemotePort != 8080 || checks["woof"].LocalPort != 18091 {
		t.Fatalf("checks = %+v cfg=%q", checks, cfg)
	}
	if _, err := parseRouteStatus([]byte("Host: x\nno json\n")); err == nil {
		t.Fatal("want error without JSON")
	}
}

func TestDetectRuntimeFromConfigAndEndpoint(t *testing.T) {
	dir := t.TempDir()
	cfgs, err := readRouteConfig(routeConfigFixture(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		route    Route
		endpoint []servedModel
		want     string
	}{
		{Route{Name: "ollama", Kind: "ollama", Config: cfgs["ollama"]}, nil, "llamacpp"},
		{Route{Name: "woof", Kind: "openai", Config: cfgs["woof"]}, nil, "mlx"},
		{Route{Name: "bonsai", Kind: "openai", Config: cfgs["bonsai"]}, nil, "llamacpp"},
		{Route{Name: "coding", Kind: "openai", Config: cfgs["coding"]}, nil, "mlx"}, // models.json lists MLX builds
		{Route{Name: "bonsai", Kind: "openai"}, []servedModel{{ServedID: "bonsai-mini", OwnedBy: "llamacpp"}}, "llamacpp"},
		{Route{Name: "woof", Kind: "openai"}, []servedModel{{ServedID: "x"}}, ""},
		// the name says nothing: a route called "ollama" serving an OpenAI API with mlx_lm is mlx
		{Route{Name: "ollama", Kind: "openai", Config: cfgs["woof"]}, nil, "mlx"},
	} {
		got, basis := detectRuntime(tc.route, tc.endpoint)
		if got != tc.want || basis == "" {
			t.Errorf("%s: runtime %q (%s), want %q", tc.route.Name, got, basis, tc.want)
		}
	}
}

func TestServedQuant(t *testing.T) {
	dir := t.TempDir()
	cfgs, _ := readRouteConfig(routeConfigFixture(t, dir))
	// GGUF file name in the launch env
	if q, _ := servedQuant(Route{Config: cfgs["bonsai"]}, servedModel{ServedID: "bonsai-mini"}); q != "PTQ1_0" {
		t.Fatalf("gguf quant = %q", q)
	}
	// manifest repository suffix (via routeModels)
	ms := routeModels(Route{Name: "coding", Models: []string{"qwen3.8-27b"}, Config: cfgs["coding"]}, nil)
	if ms[0].Quant != "mlx-6bit" || ms[0].Repository != "lmstudio-community/Qwen3.8-27B-MLX-6bit" {
		t.Fatalf("coding = %+v", ms[0])
	}
	// local MLX model directory with a quantization block
	mdir := filepath.Join(dir, "models", "Some-Model")
	write(t, filepath.Join(mdir, "config.json"), `{"quantization":{"bits":4,"group_size":64}}`, 0o600)
	if q, _ := servedQuant(Route{}, servedModel{BackingID: mdir}); q != "mlx-4bit" {
		t.Fatalf("config.json quant = %q", q)
	}
	write(t, filepath.Join(dir, "models", "Plain", "config.json"), `{"torch_dtype":"bfloat16"}`, 0o600)
	if q, _ := servedQuant(Route{}, servedModel{BackingID: filepath.Join(dir, "models", "Plain")}); q != "bfloat16" {
		t.Fatalf("dtype = %q", q)
	}
	// llama-server meta.ftype from the endpoint
	s := testSource(t, &fake{}, map[string]string{"http://127.0.0.1:8082/v1/models": `{"data":[{"id":"bonsai-mini","owned_by":"llamacpp","meta":{"n_ctx":262144,"n_params":26895998464,"ftype":"PTQ1_0 - 1.75 bpw ternary (group 128)"}}]}`})
	got, err := s.endpointModels(context.Background(), Route{Kind: "openai", Listen: "127.0.0.1:8082"})
	if err != nil || got[0].Quant != "PTQ1_0" || got[0].ContextLen != 262144 || got[0].OwnedBy != "llamacpp" {
		t.Fatalf("bonsai endpoint = %+v %v", got, err)
	}
}

func TestResolveNames(t *testing.T) {
	var models []dbModel
	if err := json.Unmarshal([]byte(dbFixture), &models); err != nil {
		t.Fatal(err)
	}
	ix := buildIndex(models)
	official := map[string]bool{"qwen": true, "meta-llama": true, "mistralai": true}
	s := &Source{LLMFitNames: DefaultLLMFitNames}
	dir := t.TempDir()
	cfgs, _ := readRouteConfig(routeConfigFixture(t, dir))
	ollama := Route{Name: "ollama", Kind: "ollama"}
	for _, tc := range []struct {
		route       Route
		m           servedModel
		name, match string
	}{
		// normalized name, tie between Qwen/ and someone/ -> official org
		{ollama, servedModel{ServedID: "qwen3.5:9b"}, "Qwen/Qwen3.5-9B", "name"},
		// Ollama ":latest" + parameter size -> instruct build
		{ollama, servedModel{ServedID: "llama3.2:latest", ParamSize: "3.2B"}, "meta-llama/Llama-3.2-3B-Instruct", "ollama-tag"},
		// route alias (model_aliases) -> unique basename
		{Route{Name: "woof", Config: cfgs["woof"]}, servedModel{ServedID: "default_model"}, "ConwayResearch/Underdog-Woof-4B-1.1", "name"},
		// served repository from models.json, exact
		{Route{Name: "coding", Config: cfgs["coding"]}, servedModel{ServedID: "qwen3.8-27b", Repository: "lmstudio-community/Qwen3.8-27B-MLX-6bit"}, "lmstudio-community/Qwen3.8-27B-MLX-6bit", "exact"},
		// without the manifest: plain name match to the upstream release
		{Route{Name: "coding"}, servedModel{ServedID: "qwen3.8-27b"}, "Qwen/Qwen3.8-27B", "name"},
		// exceptions table
		{Route{Name: "coding"}, servedModel{ServedID: "devstral-small-2"}, "mistralai/Devstral-Small-2-24B-Instruct-2512", "alias"},
		// Bonsai: two community builds of the same base, no official org -> unmatched
		{Route{Name: "bonsai", Config: cfgs["bonsai"]}, servedModel{ServedID: "bonsai-mini"}, "", ""},
	} {
		r := s.resolve(ix, official, tc.route, tc.m)
		if r.Name != tc.name || r.Match != tc.match {
			t.Errorf("%s: got %q (%s), want %q (%s); tried %v; %s", tc.m.ServedID, r.Name, r.Match, tc.name, tc.match, r.Tried, r.Notes)
		}
	}
	r := s.resolve(ix, official, Route{Name: "bonsai", Config: cfgs["bonsai"]}, servedModel{ServedID: "bonsai-mini"})
	if !strings.Contains(r.Notes, "ambiguous") || !strings.Contains(r.Notes, "prism-ml/Ternary-Bonsai-2-27B-mlx-2bit") {
		t.Errorf("bonsai notes = %q", r.Notes)
	}
}

func TestOfferingsPipeline(t *testing.T) {
	dir := t.TempDir()
	cfgPath := routeConfigFixture(t, dir)
	f := happyFake(cfgPath)
	s := testSource(t, f, pages)
	// a measured speed for qwen3.5:9b on the mini
	if err := s.saveBench([]BenchResult{{Host: "mini", Route: "ollama", Model: "qwen3.5:9b", TokS: 61.04, Provider: "ollama",
		TokSBasis: "generation", MeasuredAt: "2026-10-07T03:30:00+08:00", Runs: 1}}); err != nil {
		t.Fatal(err)
	}
	r, err := s.Report(context.Background(), Options{TaskType: "coding.spec", Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(r.Offerings)
	offs := decode(t, b)
	var ids []string
	for _, o := range offs {
		ids = append(ids, o["id"].(string))
		checkSchemaShape(t, o)
	}
	want := []string{
		"local.bonsai-mini@bonsai",
		"local.qwen3.8-27b@coding",
		"local.devstral-small-2@coding",
		"local.qwen3.5:9b@ollama",
		"local.llama3.2:latest@ollama",
		"local.underdog-woof-4b-1.1@woof",
		// candidates on the laptop (scored for completeness: bonsai is local mode)
		"local.qwen/qwen3.6-27b@mlx.laptop",
		// candidates on the mini, in candidate-file order (no ranking; Limit
		// does not cap candidates): installed Qwen3.5-9B
		// dropped, GLM (tools unknown) dropped for coding, random re-quant
		// never considered
		"local.qwen/qwen3.6-27b@mlx.mini",
		"local.openai/gpt-oss-20b@mlx.mini",
		"local.google/gemma-4-31b-it@mlx.mini",
	}
	if strings.Join(ids, "\n") != strings.Join(want, "\n") {
		t.Fatalf("ids:\n%s\nwant:\n%s\ncalls:\n%s", strings.Join(ids, "\n"), strings.Join(want, "\n"), f.dump())
	}
	m := byID(offs)

	q := loc(m["local.qwen3.5:9b@ollama"])
	fit := q["fit"].(map[string]any)
	if q["llmfit_runtime"] != "llamacpp" || q["served_quant"] != "Q4_K_M" || fit["best_quant"] != "Q8_0" || fit["runtime"] != "llama.cpp" {
		t.Fatalf("qwen local = %v", q)
	}
	sp := q["speed"].(map[string]any)
	if sp["basis"] != "measured" || sp["tok_s"] != 61.0 || sp["llmfit_estimate_tok_s"] != 30.1 {
		t.Fatalf("qwen speed = %v", sp)
	}
	w := loc(m["local.underdog-woof-4b-1.1@woof"])
	if w["llmfit_runtime"] != "mlx" || w["speed"].(map[string]any)["basis"] != "estimated" || w["served_id"] != "default_model" {
		t.Fatalf("woof = %v", w)
	}
	c := loc(m["local.qwen3.8-27b@coding"])
	if c["served_quant"] != "mlx-6bit" || c["fit"].(map[string]any)["match"] != "exact" || c["served_repository"] != "lmstudio-community/Qwen3.8-27B-MLX-6bit" {
		t.Fatalf("coding qwen = %v", c)
	}
	d := loc(m["local.devstral-small-2@coding"])
	if !strings.Contains(d["fit_note"].(string), "default runtime") {
		t.Fatalf("devstral fallback note = %v", d["fit_note"])
	}
	bo := loc(m["local.bonsai-mini@bonsai"])
	if bo["fit"] != nil || bo["served_quant"] != "PTQ1_0" || bo["llmfit_runtime"] != "llamacpp" || bo["host"] != "laptop" {
		t.Fatalf("bonsai = %v", bo)
	}
	if len(r.Unmatched) != 1 || r.Unmatched[0].ServedID != "bonsai-mini" {
		t.Fatalf("unmatched = %+v", r.Unmatched)
	}
	cand := loc(m["local.openai/gpt-oss-20b@mlx.mini"])
	if cand["installed"] != false || cand["fit"].(map[string]any)["match"] != "candidate" || !contains(toStrings(m["local.openai/gpt-oss-20b@mlx.mini"]["capabilities"]), "tools") {
		t.Fatalf("gpt-oss candidate = %v caps %v", cand, m["local.openai/gpt-oss-20b@mlx.mini"]["capabilities"])
	}
	// every llmfit call carries --max-context 32768 and --no-dashboard; no
	// discovery recommend without the option
	if n := f.count("llmfit --json"); n == 0 || f.count("--max-context 32768") != f.count("llmfit --json")-f.count("llmfit --json list") {
		t.Fatalf("max-context missing:\n%s", f.dump())
	}
	if f.count("--use-case") != 0 {
		t.Fatalf("discovery ran without the option:\n%s", f.dump())
	}
	if r.MaxContext != 32768 {
		t.Fatalf("max context = %d", r.MaxContext)
	}
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

func TestToolFilterOnlyForAgenticTasks(t *testing.T) {
	dir := t.TempDir()
	f := happyFake(routeConfigFixture(t, dir))
	s := testSource(t, f, pages)
	r, err := s.Report(context.Background(), Options{TaskType: "writing.long", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, o := range r.Offerings {
		if o.ID == "local.zai-org/glm-5.3-flash@mlx.mini" {
			found = true
		}
	}
	if !found {
		t.Fatal("GLM (tools unknown) should be a candidate for writing")
	}
}

func TestDiscoveryOptInAndMaxContextEnv(t *testing.T) {
	dir := t.TempDir()
	f := happyFake(routeConfigFixture(t, dir))
	f.rules = append([]rule{{host: "mini", needles: []string{"--use-case coding"}, out: fitJSON(fm("someone/Random-Requant-4B", "MLX", "mlx-8bit", "Perfect", 99, 120))}}, f.rules...)
	s := testSource(t, f, pages)
	t.Setenv("EYRIE_PICKER_MAX_CONTEXT", "65536")
	r, err := s.Report(context.Background(), Options{TaskType: "coding", Limit: 1, IncludeLLMFitDiscovery: true})
	if err != nil {
		t.Fatal(err)
	}
	last := r.Offerings[len(r.Offerings)-1]
	if last.Model.ID != "someone/random-requant-4b" || last.Access.Local["fit"].(map[string]any)["match"] != "recommendation" {
		t.Fatalf("last = %+v", last.Model)
	}
	if f.count("--max-context 65536") == 0 || f.count("--max-context 32768") != 0 || r.MaxContext != 65536 {
		t.Fatalf("env max context not used:\n%s", f.dump())
	}
}

// checkSchemaShape covers the catalog schema's required keys and enums;
// the full JSON Schema validation runs in the live test's python step.
func checkSchemaShape(t *testing.T, o map[string]any) {
	t.Helper()
	for _, k := range []string{"id", "model", "harness", "surface", "access", "limits", "capabilities", "privacy", "sources", "updated"} {
		if _, ok := o[k]; !ok {
			t.Fatalf("%v: missing %s", o["id"], k)
		}
	}
	if o["surface"] != "local" || o["privacy"] != "local" || o["harness"].(map[string]any)["kind"] != "local-runtime" {
		t.Fatalf("%v: surface/privacy/kind wrong", o["id"])
	}
	for _, k := range []string{"id", "name", "maker"} {
		if s, _ := o["model"].(map[string]any)[k].(string); s == "" {
			t.Fatalf("%v: model.%s empty", o["id"], k)
		}
	}
	if _, ok := loc(o)["speed"]; !ok {
		t.Fatalf("%v: no access.local.speed", o["id"])
	}
}

func TestMiniUnreachableUsesMiniProfile(t *testing.T) {
	dir := t.TempDir()
	f := &fake{}
	f.on("", statusFixture, nil, "model-route status")
	f.on("", checkFixture(routeConfigFixture(t, dir)), nil, "model-route check")
	f.on("", dbFixture, nil, "llmfit --json list")
	f.on("mini", "", fmt.Errorf("ssh mini: timeout: %w", ErrUnreachable))
	f.on("", `{"profiles":[{"name":"apple-m3-max-128gb","total_ram_gb":128},{"name":"apple-m5-pro-64gb","total_ram_gb":64}]}`, nil, "hardware list")
	f.on("", fitJSON(fm("Qwen/Qwen3.5-9B", "llama.cpp", "Q8_0", "Perfect", 84, 30)), nil, "--profile apple-m5-pro-64gb", "--force-runtime llamacpp")
	f.on("", fitJSON(fm("Qwen/Qwen3.6-27B", "MLX", "mlx-8bit", "Good", 85, 8, "tool_use")), nil, "--profile apple-m5-pro-64gb", "--min-fit good")
	f.on("", fitJSON(), nil, "--profile apple-m5-pro-64gb")
	f.on("", fitJSON(), nil, "recommend")
	f.on("", `{"error":{"kind":"model_not_found","message":"x"}}`, errors.New("exit 1"), "info")
	s := testSource(t, f, pages)
	r, err := s.Report(context.Background(), Options{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if n := f.count("mini|"); n != 1 {
		t.Fatalf("mini tried %d times, want 1:\n%s", n, f.dump())
	}
	var qwen Offering
	for _, o := range r.Offerings {
		if o.Model.ID == "qwen3.5:9b" {
			qwen = o
		}
	}
	fit, _ := qwen.Access.Local["fit"].(map[string]any)
	if fit == nil || fit["hardware_estimated"] != true || fit["scored_on"] != "mini" || !strings.Contains(fit["basis"].(string), "llmfit profile apple-m5-pro-64gb") {
		t.Fatalf("qwen fit = %v\n%s", fit, f.dump())
	}
}

func TestModelRouteMissingStillScoresCandidates(t *testing.T) {
	f := &fake{}
	f.on("", "", fmt.Errorf("/fake/model-route: %w", ErrNotInstalled), "model-route")
	f.on("", dbFixture, nil, "llmfit --json list")
	f.on("", fitJSON(fm("Qwen/Qwen3.6-27B", "MLX", "mlx-4bit", "Good", 70, 3, "tool_use")), nil, "--min-fit good")
	s := testSource(t, f, nil)
	r, err := s.Report(context.Background(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Offerings) != 1 || r.Offerings[0].Access.Local["host"] != "laptop" {
		t.Fatalf("offerings = %+v", r.Offerings)
	}
	if !strings.Contains(strings.Join(r.Warnings, "\n"), "installed models unknown") {
		t.Fatalf("warnings = %v", r.Warnings)
	}
}

func TestEverythingMissingIsAnError(t *testing.T) {
	f := &fake{}
	f.on("", "", ErrNotInstalled)
	s := testSource(t, f, nil)
	if _, err := s.Offerings(context.Background(), Options{}); err == nil || !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("err = %v", err)
	}
}

func TestRouteConfigOff(t *testing.T) {
	dir := t.TempDir()
	f := happyFake(routeConfigFixture(t, dir))
	s := testSource(t, f, pages)
	s.RouteConfig = "off"
	r, err := s.Report(context.Background(), Options{Limit: -1})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(r.Warnings, "\n"), "route config not read") {
		t.Fatalf("warnings = %v", r.Warnings)
	}
	for _, o := range r.Offerings {
		if o.Access.Local["route"] == "woof" && o.Access.Local["llmfit_runtime"] != "auto" {
			t.Fatalf("woof without config: runtime %v", o.Access.Local["llmfit_runtime"])
		}
	}
}

func TestLLMFitTimeout(t *testing.T) {
	f := &fake{}
	f.on("", "", ErrNotInstalled, "model-route")
	f.rules = append(f.rules, rule{host: "", needles: []string{"llmfit"}, block: true})
	s := testSource(t, f, nil)
	s.LLMFitTimeout = 50 * time.Millisecond
	start := time.Now()
	_, err := s.Report(context.Background(), Options{})
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestProfileScoresEverythingLocally(t *testing.T) {
	dir := t.TempDir()
	f := &fake{}
	f.on("", statusFixture, nil, "model-route status")
	f.on("", checkFixture(routeConfigFixture(t, dir)), nil, "model-route check")
	f.on("", dbFixture, nil, "llmfit --json list")
	f.on("", fitJSON(fm("Qwen/Qwen3.6-27B", "llama.cpp", "Q8_0", "Good", 85, 99, "tool_use")), nil, "--profile nvidia-rtx-4090", "--min-fit good")
	f.on("", fitJSON(), nil, "--profile nvidia-rtx-4090")
	f.on("", `{"error":{"kind":"model_not_found","message":"x"}}`, errors.New("exit 1"), "info")
	s := testSource(t, f, pages)
	r, err := s.Report(context.Background(), Options{Profile: "nvidia-rtx-4090", Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if f.count("mini|") != 0 {
		t.Fatalf("profile run must not ssh:\n%s", f.dump())
	}
	last := r.Offerings[len(r.Offerings)-1]
	if last.Model.ID != "qwen/qwen3.6-27b" || last.Access.Local["host"] != "profile:nvidia-rtx-4090" {
		t.Fatalf("last = %+v", last)
	}
}

func TestCacheTenMinutes(t *testing.T) {
	dir := t.TempDir()
	f := happyFake(routeConfigFixture(t, dir))
	s := testSource(t, f, pages)
	now := s.Now()
	s.Now = func() time.Time { return now }
	if _, err := s.Report(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	n := len(f.calls)
	r, err := s.Report(context.Background(), Options{})
	if err != nil || !r.Cached || len(f.calls) != n {
		t.Fatalf("second call not cached")
	}
	if _, err := s.Report(context.Background(), Options{MaxContext: 8192}); err != nil || len(f.calls) == n {
		t.Fatalf("different max context must not hit the cache")
	}
	n = len(f.calls)
	now = now.Add(11 * time.Minute)
	if _, err := s.Report(context.Background(), Options{}); err != nil || len(f.calls) == n {
		t.Fatalf("expired entry must recompute")
	}
}

func TestRefreshBench(t *testing.T) {
	dir := t.TempDir()
	f := &fake{}
	f.on("", statusFixture, nil, "model-route status")
	f.on("", checkFixture(routeConfigFixture(t, dir)), nil, "model-route check")
	f.on("mini", `{"result":{"model":"qwen3.5:9b","provider":"ollama","runs":[{"output_tokens":72,"prompt_tokens":37,"tps":61.2,"ttft_ms":43.9}],"summary":{"avg_tps":61.2,"avg_ttft_ms":43.9,"avg_output_tokens":72,"num_runs":1}}}`, nil,
		"bench qwen3.5:9b --provider ollama --url http://127.0.0.1:11434")
	f.on("mini", `{"result":{"runs":[{"prompt_tokens":40}],"summary":{"avg_tps":44.0,"avg_ttft_ms":null,"avg_output_tokens":300,"num_runs":1}}}`, nil,
		"bench qwen3.5:9b --provider llamacpp --url http://127.0.0.1:11434")
	f.on("mini", `{"result":{"summary":{"avg_tps":82.4,"avg_ttft_ms":null,"avg_output_tokens":60,"num_runs":1}}}`, nil,
		"bench default_model --provider mlx --url http://127.0.0.1:8080")
	f.on("mini", "", errors.New("exited 1: connection refused"), "bench")
	f.on("", `{"result":{"summary":{"avg_tps":16.5,"avg_output_tokens":91,"num_runs":1}}}`, nil,
		"bench bonsai-mini --provider llamacpp --url http://127.0.0.1:8082")
	s := testSource(t, f, pages)
	res, err := s.RefreshBench(context.Background(), BenchOptions{Models: []string{"qwen3.5:9b", "woof", "bonsai", "qwen3.8-27b"}})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]BenchResult{}
	for _, r := range res {
		got[r.Model] = r
	}
	if q := got["qwen3.5:9b"]; q.TokS != 44.0 || q.GenerationTokS == nil || *q.GenerationTokS != 61.2 || q.TTFTMs == nil || *q.TTFTMs != 43.9 ||
		q.PromptTokens != 40 || q.Host != "mini" || q.ServedQuant != "Q4_K_M" || q.Provider != "llamacpp" || q.TokSBasis != basisWholeRequest {
		t.Fatalf("qwen = %+v", q)
	}
	if w := got["default_model"]; w.TokS != 82.4 || w.Provider != "mlx" || !strings.Contains(w.TokSBasis, "whole request") {
		t.Fatalf("woof = %+v", w)
	}
	if b := got["bonsai-mini"]; b.TokS != 16.5 || b.Host != "laptop" || b.Provider != "llamacpp" {
		t.Fatalf("bonsai = %+v", b)
	}
	if c := got["qwen3.8-27b"]; c.Error == "" || c.Provider != "mlx" {
		t.Fatalf("coding failure = %+v", c)
	}
	if f.count("bench llama3.2") != 0 {
		t.Fatal("filter ignored")
	}
	// cache: successes kept, a later failure does not replace a success
	if err := s.saveBench([]BenchResult{{Host: "mini", Route: "ollama", Model: "qwen3.5:9b", Error: "boom"}}); err != nil {
		t.Fatal(err)
	}
	cache, err := s.loadBench()
	if err != nil || cache[benchKey("mini", "ollama", "qwen3.5:9b")].TokS != 44.0 || len(cache) != 3 {
		t.Fatalf("cache = %+v %v", cache, err)
	}
	raw, _ := os.ReadFile(s.benchPath())
	if !strings.Contains(string(raw), `"measured_at"`) {
		t.Fatalf("bench file = %s", raw)
	}
}

func TestUseCaseFor(t *testing.T) {
	for in, want := range map[string]string{
		"coding.spec": "coding", "coding.subagent": "coding", "design.ui": "coding",
		"reasoning.programmatic": "reasoning", "agent.computer-use": "multimodal",
		"support.triage": "chat", "writing.long": "general", "other": "", "": "",
		"embedding": "embedding", "nonsense": "",
	} {
		if got := UseCaseFor(in); got != want {
			t.Errorf("UseCaseFor(%q) = %q, want %q", in, got, want)
		}
	}
	if !needsTools("coding.review") || !needsTools("agent.computer-use") || needsTools("writing.long") {
		t.Error("needsTools")
	}
}

func TestExecRunnerTimeoutKillsProcessGroup(t *testing.T) {
	r := ExecRunner{ScratchDir: t.TempDir()}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := r.Run(ctx, "", []string{"/bin/sh", "-c", "sleep 30 & sleep 30"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("took %v", d)
	}
	out, err := r.Run(context.Background(), "", []string{"/bin/echo", "hello"})
	if err != nil || strings.TrimSpace(string(out)) != "hello" {
		t.Fatalf("echo: %q %v", out, err)
	}
	if _, err := r.Run(context.Background(), "", []string{"/nonexistent/llmfit"}); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("missing binary: %v", err)
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"/opt/homebrew/bin/llmfit": "/opt/homebrew/bin/llmfit",
		"a b":                      "'a b'",
		"it's":                     `'it'\''s'`,
		"":                         "''",
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestProfileWithForcedRuntimeRetriesUnforced(t *testing.T) {
	dir := t.TempDir()
	f := &fake{}
	f.on("", statusFixture, nil, "model-route status")
	f.on("", checkFixture(routeConfigFixture(t, dir)), nil, "model-route check")
	f.on("", dbFixture, nil, "llmfit --json list")
	f.on("", "", errors.New("exited 1: Error: --profile cannot be combined with --force-runtime yet"), "--force-runtime")
	f.on("", fitJSON(fm("Qwen/Qwen3.5-9B", "MLX", "mlx-8bit", "Good", 70, 5.7)), nil, "--profile apple-m2-16gb", "recommend -n 100000 --no-dashboard")
	f.on("", fitJSON(), nil, "--profile apple-m2-16gb")
	s := testSource(t, f, pages)
	r, err := s.Report(context.Background(), Options{Profile: "apple-m2-16gb", Limit: -1})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range r.Offerings {
		if o.Model.ID == "qwen3.5:9b" {
			fit, _ := o.Access.Local["fit"].(map[string]any)
			if fit == nil || !strings.Contains(fmt.Sprint(fit["basis"]), "runtime not forced") {
				t.Fatalf("qwen fit = %v note=%v\n%s", fit, o.Access.Local["fit_note"], f.dump())
			}
			return
		}
	}
	t.Fatal("qwen missing")
}

// Offering ids must not depend on whether the route config was readable:
// the picker core merges catalog entries by id.
func TestOfferingIDsStableWithoutRouteConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := routeConfigFixture(t, dir)
	ids := func(routeConfig string) []string {
		s := testSource(t, happyFake(cfg), pages)
		s.RouteConfig = routeConfig
		r, err := s.Report(context.Background(), Options{Limit: -1})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, o := range r.Offerings {
			out = append(out, o.ID)
		}
		return out
	}
	with, without := ids(""), ids("off")
	if strings.Join(with, ",") != strings.Join(without, ",") {
		t.Fatalf("ids differ:\nwith config:    %v\nwithout config: %v", with, without)
	}
}

// No ranking in lane 2: every fitting candidate, in candidate-file order,
// whatever llmfit's score says; score_components passed through.
func TestCandidatesUnrankedAndUncapped(t *testing.T) {
	dir := t.TempDir()
	f := happyFake(routeConfigFixture(t, dir))
	s := testSource(t, f, pages)
	r, err := s.Report(context.Background(), Options{TaskType: "writing.long", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	var mini []string
	for _, o := range r.Offerings {
		if o.Access.Local["installed"] == false && o.Access.Local["host"] == "mini" {
			mini = append(mini, o.Model.ID)
			if _, ok := o.Access.Local["fit"].(map[string]any)["score"]; !ok {
				t.Fatalf("%s: llmfit score not passed through", o.ID)
			}
		}
	}
	// GLM scores 99 in the fixture and gpt-oss 80; file order puts GLM last.
	want := "qwen/qwen3.6-27b,openai/gpt-oss-20b,google/gemma-4-31b-it,zai-org/glm-5.3-flash"
	if strings.Join(mini, ",") != want {
		t.Fatalf("mini candidates = %v, want %s", mini, want)
	}
}
