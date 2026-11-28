package local

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// liveDir holds raw outputs of the live runs (outside the repo: they
// describe Operator's machines).
func liveDir(t *testing.T) string {
	if v := os.Getenv("EYRIE_PICKER_LIVE_DIR"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".zeroclaw", "agents", "fable", "workspace", "eyrie-dot", "model-picker", "lane2c")
}

// recorder wraps a Runner and saves every call's stdout to dir (outputs
// over 1 MB are truncated: llmfit list / recommend -n 100000).
type recorder struct {
	run Runner
	dir string
	mu  sync.Mutex
	n   int
	log []string
}

var slugRE = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func (r *recorder) Run(ctx context.Context, host string, argv []string) ([]byte, error) {
	start := time.Now()
	out, err := r.run(ctx, host, argv)
	d := time.Since(start)
	r.mu.Lock()
	r.n++
	n := r.n
	where := host
	if where == "" {
		where = "laptop"
	}
	slug := slugRE.ReplaceAllString(filepath.Base(argv[0])+"-"+strings.Join(argv[1:], "-"), "_")
	if len(slug) > 90 {
		slug = slug[:90]
	}
	name := fmt.Sprintf("raw-%02d-%s-%s.txt", n, where, slug)
	r.log = append(r.log, fmt.Sprintf("%s %-7s %7s %9d B err=%v  %s", name, where, d.Round(time.Millisecond), len(out), err, strings.Join(argv, " ")))
	r.mu.Unlock()
	keep := out
	if len(keep) > 1<<20 {
		keep = append(append([]byte{}, keep[:1<<20]...), []byte("\n...[truncated]")...)
	}
	_ = os.WriteFile(filepath.Join(r.dir, name), keep, 0o600)
	return out, err
}

func liveSource(t *testing.T, sub string) (*Source, *recorder, string) {
	dir := filepath.Join(liveDir(t), sub)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s := NewSource()
	// fable's tool policy forbids ~/.config, so the live run does not read
	// model-route's config; runtimes come from endpoint replies. Operator's run
	// can set EYRIE_PICKER_LIVE_ROUTE_CONFIG=1 to read it.
	if os.Getenv("EYRIE_PICKER_LIVE_ROUTE_CONFIG") != "1" {
		s.RouteConfig = "off"
	}
	if d, err := dataDir(); err == nil {
		s.CandidatesPath = filepath.Join(d, "local-candidates.json")
	} else if wd, err := os.Getwd(); err == nil {
		s.CandidatesPath = filepath.Join(wd, "..", "..", "..", "data", "picker", "local-candidates.json")
	}
	rec := &recorder{run: s.Run, dir: dir}
	s.Run = rec.Run
	return s, rec, dir
}

func save(t *testing.T, dir, name string, v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestLiveOfferings runs the real model-route and llmfit (on the mini over
// ssh). EYRIE_PICKER_LIVE=1 to run.
func TestLiveOfferings(t *testing.T) {
	if os.Getenv("EYRIE_PICKER_LIVE") != "1" {
		t.Skip("set EYRIE_PICKER_LIVE=1")
	}
	ctx := context.Background()
	s, rec, dir := liveSource(t, "live")

	start := time.Now()
	r, err := s.Report(ctx, Options{TaskType: "coding", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	total := time.Since(start)
	save(t, dir, "report-coding.json", r)
	save(t, dir, "catalog-coding.json", map[string]any{"updated": r.Generated[:10], "offerings": r.Offerings})

	// the same, scored against the laptop's llmfit profile
	lr, err := s.Report(ctx, Options{TaskType: "coding", Limit: 5, Profile: "apple-m2-16gb"})
	if err != nil {
		t.Fatal(err)
	}
	save(t, dir, "report-coding-laptop-profile.json", lr)
	save(t, dir, "catalog-coding-laptop-profile.json", map[string]any{"updated": lr.Generated[:10], "offerings": lr.Offerings})

	c0 := len(rec.log)
	r2, err := s.Report(ctx, Options{TaskType: "coding", Limit: 5})
	if err != nil || !r2.Cached || len(rec.log) != c0 {
		t.Fatalf("second call not cached")
	}

	// unreachable mini: the fallback should use the mini's own profile
	down, drec, ddir := liveSource(t, "live-mini-unreachable")
	down.Hosts = map[string]HostSpec{"laptop": DefaultHosts["laptop"], "mini": {SSH: "nonexistent-host.invalid", Chip: "Apple M5 Pro", MemoryGB: 64, ProfileHint: "apple-m5-pro"}}
	dstart := time.Now()
	dr, err := down.Report(ctx, Options{TaskType: "coding", Limit: 3})
	if err != nil {
		t.Fatalf("unreachable mini: %v", err)
	}
	save(t, ddir, "report-coding-mini-unreachable.json", dr)
	save(t, ddir, "catalog-coding-mini-unreachable.json", map[string]any{"updated": dr.Generated[:10], "offerings": dr.Offerings})

	logText := fmt.Sprintf("generated %s\ntotal %s\nwarnings:\n  %s\nunmatched: %+v\ntimings: %v\ncalls:\n  %s\n\nunreachable-mini run %s; warnings:\n  %s\ncalls:\n  %s\n",
		r.Generated, total.Round(time.Millisecond), strings.Join(r.Warnings, "\n  "), r.Unmatched, r.Timings,
		strings.Join(rec.log, "\n  "), time.Since(dstart).Round(time.Millisecond), strings.Join(dr.Warnings, "\n  "), strings.Join(drec.log, "\n  "))
	_ = os.WriteFile(filepath.Join(dir, "live-run.log"), []byte(logText), 0o600)
	t.Log(logText)
	for _, o := range r.Offerings {
		t.Logf("mini   %-58s %s", o.ID, brief(o))
	}
	for _, o := range lr.Offerings {
		t.Logf("laptop %-58s %s", o.ID, brief(o))
	}
	for _, o := range dr.Offerings {
		t.Logf("down   %-58s %s", o.ID, brief(o))
	}
	if !strings.Contains(strings.Join(dr.Warnings, "\n"), "llmfit profile apple-m5-pro-64gb") {
		t.Fatalf("unreachable mini did not use the mini profile: %v", dr.Warnings)
	}
}

// TestLiveBench measures every installed model with llmfit bench (real
// inference on the serving machine). EYRIE_PICKER_BENCH=1 to run. Writes
// ~/.eyrie/picker/local-bench.json.
func TestLiveBench(t *testing.T) {
	if os.Getenv("EYRIE_PICKER_BENCH") != "1" {
		t.Skip("set EYRIE_PICKER_BENCH=1")
	}
	s, rec, dir := liveSource(t, "bench")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	start := time.Now()
	var only []string
	if v := os.Getenv("EYRIE_PICKER_BENCH_MODELS"); v != "" {
		only = strings.Split(v, ",") // served ids or route names
	}
	res, err := s.RefreshBench(ctx, BenchOptions{Models: only})
	if err != nil {
		t.Fatal(err)
	}
	save(t, dir, "bench-results.json", res)
	_ = os.WriteFile(filepath.Join(dir, "bench-run.log"), []byte(strings.Join(rec.log, "\n")+"\n"), 0o600)
	t.Logf("bench took %s, cache %s", time.Since(start).Round(time.Second), s.benchPath())
	ok := 0
	for _, r := range res {
		gen := ""
		if r.GenerationTokS != nil {
			gen = fmt.Sprintf(" generation=%.1f", *r.GenerationTokS)
		}
		t.Logf("%-6s %-7s %-18s quant=%-8s provider=%-8s tok/s=%6.1f%s err=%s", r.Host, r.Route, r.Model, r.ServedQuant, r.Provider, r.TokS, gen, r.Error)
		if r.Error == "" {
			ok++
		}
	}
	if ok == 0 {
		t.Fatal("no model benchmarked")
	}
	// the report now carries measured speeds
	rep, err := s.Report(context.Background(), Options{TaskType: "coding", Limit: -1})
	if err != nil {
		t.Fatal(err)
	}
	save(t, dir, "report-after-bench.json", rep)
	for _, o := range rep.Offerings {
		t.Logf("%-50s speed=%v", o.ID, o.Access.Local["speed"])
	}
}

func brief(o Offering) string {
	l := o.Access.Local
	f, _ := l["fit"].(map[string]any)
	sp, _ := l["speed"].(map[string]any)
	fit := "fit=none"
	if f != nil {
		fit = fmt.Sprintf("%v score=%v mem=%vGB best=%v rt=%v on=%v est=%v match=%v", f["fit_level"], f["score"], f["memory_required_gb"], f["best_quant"], f["runtime"], f["scored_on"], f["hardware_estimated"], f["match"])
	}
	return fmt.Sprintf("host=%v inst=%v served=%v %s tok/s=%v(%v)", l["host"], l["installed"], l["served_quant"], fit, sp["tok_s"], sp["basis"])
}
