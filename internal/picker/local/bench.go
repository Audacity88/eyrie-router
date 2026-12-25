package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// BenchResult is one measured run of `llmfit bench` against a served model.
type BenchResult struct {
	Host        string  `json:"host"`  // machine that served it ("mini", "laptop")
	Route       string  `json:"route"` // local-route route
	Model       string  `json:"model"` // served id
	ServedQuant string  `json:"served_quant,omitempty"`
	Provider    string  `json:"provider"` // llmfit bench --provider
	URL         string  `json:"url"`      // endpoint benchmarked, on Host
	TokS        float64 `json:"tok_s"`
	// TokSBasis: output tokens over the whole request (llmfit's
	// OpenAI-compatible client), the same for every model. Results cached
	// before lane 2c measured Ollama models with the native client
	// (generation only) and say so here.
	TokSBasis string `json:"tok_s_basis"`
	// GenerationTokS: Ollama routes only, llmfit's native Ollama client
	// (eval_count / eval_duration: generation, prompt excluded).
	GenerationTokS  *float64 `json:"generation_tok_s,omitempty"`
	GenerationError string   `json:"generation_error,omitempty"`
	TTFTMs          *float64 `json:"ttft_ms,omitempty"`
	PromptTokens    int      `json:"prompt_tokens,omitempty"`
	OutputTokens    float64  `json:"output_tokens,omitempty"`
	Runs            int      `json:"runs"`
	MeasuredAt      string   `json:"measured_at"`
	Error           string   `json:"error,omitempty"`
}

type benchFile struct {
	Updated string        `json:"updated"`
	Results []BenchResult `json:"results"`
}

func (s *Source) benchPath() string {
	if s.BenchFile != "" {
		return s.BenchFile
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".eyrie", "picker", "local-bench.json")
}

func benchKey(host, route, model string) string { return host + "\x00" + route + "\x00" + model }

// loadBench reads the bench cache; a missing file is an empty cache.
func (s *Source) loadBench() (map[string]BenchResult, error) {
	data, err := os.ReadFile(s.benchPath())
	if os.IsNotExist(err) {
		return map[string]BenchResult{}, nil
	}
	if err != nil {
		return nil, err
	}
	var f benchFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", s.benchPath(), err)
	}
	m := map[string]BenchResult{}
	for _, r := range f.Results {
		if r.Error == "" && r.TokS > 0 {
			m[benchKey(r.Host, r.Route, r.Model)] = r
		}
	}
	return m, nil
}

// BenchOptions limits a refresh.
type BenchOptions struct {
	Models []string // served ids or route names; empty = every installed model
	Runs   int      // default 1
}

// RefreshBench runs `llmfit bench` once per installed model, on the
// machine that serves it (ssh for the mini, against the runtime's own port
// there, so llmfit's local results store is the serving machine's), and
// merges the results into the bench cache. Real inference: never call it
// from the request path. Returns this run's results, failures included.
func (s *Source) RefreshBench(ctx context.Context, opts BenchOptions) ([]BenchResult, error) {
	routes, _, err := s.readRoutes(ctx)
	if err != nil {
		return nil, err
	}
	runs := opts.Runs
	if runs <= 0 {
		runs = 1
	}
	want := map[string]bool{}
	for _, m := range opts.Models {
		want[m] = true
	}
	var results []BenchResult
	for _, rt := range routes {
		fromEndpoint, _ := s.endpointModels(ctx, rt)
		rt.Runtime, _ = detectRuntime(rt, fromEndpoint)
		for _, m := range routeModels(rt, fromEndpoint) {
			if len(want) > 0 && !want[m.ServedID] && !want[rt.Name] {
				continue
			}
			results = append(results, s.benchOne(ctx, rt, m, runs))
		}
	}
	if err := s.saveBench(results); err != nil {
		return results, err
	}
	return results, nil
}

// Basis strings for BenchResult.TokSBasis.
const (
	basisWholeRequest = "output tokens / whole request (prompt processing included)"
	basisGeneration   = "generation (ollama eval rate, time to first token excluded)"
)

// benchOne measures one served model. Every model gets the same primary
// basis, llmfit's OpenAI-compatible client (POST /v1/chat/completions,
// non-streaming: output tokens over the whole request). Ollama serves
// /v1 too; for Ollama routes llmfit's native client runs as well and its
// generation-only rate goes in GenerationTokS.
func (s *Source) benchOne(ctx context.Context, rt Route, m servedModel, runs int) BenchResult {
	host := rt.Host()
	r := BenchResult{Host: host, Route: rt.Name, Model: m.ServedID, ServedQuant: m.Quant, Runs: runs,
		MeasuredAt: s.Now().Format(time.RFC3339), TokSBasis: basisWholeRequest}
	switch {
	case rt.Kind == "ollama":
		r.Provider = "llamacpp" // OpenAI-compatible client against Ollama's /v1
	case rt.Runtime == "llamacpp" || rt.Runtime == "mlx" || rt.Runtime == "vllm":
		r.Provider = rt.Runtime
	default:
		r.Provider = "mlx" // llmfit's OpenAI-compatible client; the runtime itself is unknown
	}
	spec := s.Hosts[host]
	bin, sshHost := s.LLMFit, ""
	port := 0
	if spec.SSH != "" {
		bin, sshHost, port = s.RemoteLLMFit, spec.SSH, rt.RemotePort
	} else {
		port = rt.LocalPort
		if p := portOf(rt.Listen); p > 0 {
			port = p // local mode: the stable endpoint forwards to the laptop runtime
		}
	}
	if port == 0 {
		r.Error = "no port for the serving runtime (local-route check gave none)"
		return r
	}
	r.URL = fmt.Sprintf("http://127.0.0.1:%d", port)
	res, err := s.runBench(ctx, bin, sshHost, m.ServedID, r.Provider, r.URL, runs)
	if err != nil {
		r.Error = err.Error()
		return r
	}
	r.TokS, r.TTFTMs, r.OutputTokens, r.PromptTokens = res.tps, res.ttft, res.out, res.prompt
	if rt.Kind == "ollama" {
		if g, err := s.runBench(ctx, bin, sshHost, m.ServedID, "ollama", r.URL, runs); err == nil {
			v := g.tps
			r.GenerationTokS = &v
			if g.ttft != nil {
				r.TTFTMs = g.ttft // only the native client reports time to first token
			}
		} else {
			r.GenerationError = err.Error()
		}
	}
	return r
}

type benchRun struct {
	tps    float64
	ttft   *float64
	out    float64
	prompt int
}

func (s *Source) runBench(ctx context.Context, bin, sshHost, model, provider, url string, runs int) (benchRun, error) {
	bctx, cancel := context.WithTimeout(ctx, s.BenchTimeout)
	defer cancel()
	out, err := s.Run(bctx, sshHost, []string{bin, "bench", model, "--provider", provider, "--url", url,
		"--runs", fmt.Sprint(runs), "--json", "--no-dashboard"})
	if err != nil {
		return benchRun{}, err
	}
	var doc struct {
		Result struct {
			Runs []struct {
				PromptTokens int `json:"prompt_tokens"`
			} `json:"runs"`
			Summary struct {
				AvgTPS          float64  `json:"avg_tps"`
				AvgTTFTMs       *float64 `json:"avg_ttft_ms"`
				AvgOutputTokens float64  `json:"avg_output_tokens"`
			} `json:"summary"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return benchRun{}, fmt.Errorf("bench output: %w", err)
	}
	if doc.Error != nil {
		return benchRun{}, errors.New(doc.Error.Message)
	}
	b := benchRun{tps: doc.Result.Summary.AvgTPS, ttft: doc.Result.Summary.AvgTTFTMs, out: doc.Result.Summary.AvgOutputTokens}
	if len(doc.Result.Runs) > 0 {
		b.prompt = doc.Result.Runs[0].PromptTokens
	}
	if b.tps <= 0 {
		return b, errors.New("bench reported no throughput")
	}
	return b, nil
}

func portOf(listen string) int {
	_, p, ok := strings.Cut(listen, ":")
	if !ok {
		return 0
	}
	var n int
	fmt.Sscanf(p, "%d", &n)
	return n
}

// saveBench merges results into the cache file: a new success replaces
// the old entry; a failure is kept only when there is no success.
func (s *Source) saveBench(results []BenchResult) error {
	var f benchFile
	if data, err := os.ReadFile(s.benchPath()); err == nil {
		_ = json.Unmarshal(data, &f)
	}
	idx := map[string]int{}
	for i, r := range f.Results {
		idx[benchKey(r.Host, r.Route, r.Model)] = i
	}
	for _, r := range results {
		k := benchKey(r.Host, r.Route, r.Model)
		if i, ok := idx[k]; ok {
			if r.Error == "" || f.Results[i].Error != "" {
				f.Results[i] = r
			}
			continue
		}
		idx[k] = len(f.Results)
		f.Results = append(f.Results, r)
	}
	f.Updated = s.Now().Format(time.RFC3339)
	if err := os.MkdirAll(filepath.Dir(s.benchPath()), 0o700); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(f, "", "  ")
	tmp := s.benchPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	s.mu.Lock()
	s.cache = nil // reports computed before this bench are stale
	s.mu.Unlock()
	return os.Rename(tmp, s.benchPath())
}
