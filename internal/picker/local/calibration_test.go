package local

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
)

func lmWith(est, cal float64, quant string, moe bool, params float64, measured map[string]any) llmfitModel {
	m := llmfitModel{"estimated_tps": est, "best_quant": quant, "is_moe": moe, "params_b": params,
		"estimate_basis": map[string]any{"local_calibration": cal}}
	if cal == 0 {
		m["estimate_basis"] = map[string]any{"local_calibration": nil}
	}
	if measured != nil {
		m["measured_tps"] = measured
	}
	return m
}

func near(a, b float64) bool { return math.Abs(a-b) < 0.05 }

func TestBitsPerWeight(t *testing.T) {
	for q, want := range map[string]float64{
		"Q4_K_M": 4.85, "Q8_0": 8.5, "mlx-8bit": 8.5, "mlx-6bit": 6.5, "mlx-4bit": 4.5,
		"PTQ1_0": 1.75, "bfloat16": 16, "Q3_K_M": 3.9, "IQ2_XS": 2.5, "": 0, "weird": 0,
	} {
		if got := bitsPerWeight(q); !near(got, want) {
			t.Errorf("bitsPerWeight(%q) = %v, want %v", q, got, want)
		}
	}
}

func TestOwnCalibration(t *testing.T) {
	whole := func(v float64) *BenchResult { return &BenchResult{TokS: v, TokSBasis: basisWholeRequest} }
	samples := []calSample{
		// llmfit calibrated 3.0: roofline 52.6 at Q8_0; served Q4_K_M -> 52.6*8.5/4.85 = 92.2; 115.4/92.2 = 1.25
		{host: "mini", model: "llama3.2", lm: lmWith(157.8, 3.0, "Q8_0", false, 3.2, nil), servedQuant: "Q4_K_M", b: whole(115.4)},
		// roofline 6.07 at mlx-8bit, served mlx-6bit -> 7.93; 12.2/7.93 = 1.54
		{host: "mini", model: "qwen3.8", lm: lmWith(18.2, 3.0, "mlx-8bit", false, 27.8, nil), servedQuant: "mlx-6bit", b: whole(12.2)},
		// unknown served quant: no correction; 79.4/40.1 = 1.98
		{host: "mini", model: "woof", lm: lmWith(120.3, 3.0, "mlx-8bit", false, 4.0, nil), b: whole(79.4)},
		// excluded: MoE, generation basis, sub-1B, no llmfit entry
		{host: "mini", model: "laguna", lm: lmWith(140.6, 3.0, "mlx-8bit", true, 33, nil), b: whole(72.4)},
		{host: "mini", model: "old", lm: lmWith(30, 3.0, "Q8_0", false, 9, nil), b: &BenchResult{TokS: 999, TokSBasis: basisGeneration}},
		{host: "mini", model: "tiny", lm: lmWith(300, 3.0, "Q8_0", false, 0.5, nil), b: whole(999)},
		{host: "mini", model: "bonsai", lm: nil, b: whole(19.5)},
		{host: "laptop", model: "x", lm: lmWith(10, 0, "mlx-8bit", false, 4, nil), b: whole(15)},
	}
	cals := ownCalibration(samples)
	m := cals["mini"]
	if m == nil || m.N != 3 || !near(m.Factor, 1.54) || strings.Join(m.Models, ",") != "llama3.2,qwen3.8,woof" {
		t.Fatalf("mini = %+v", m)
	}
	if l := cals["laptop"]; l == nil || l.N != 1 || !near(l.Factor, 1.5) {
		t.Fatalf("laptop = %+v", l)
	}
}

func TestSpeedForOrder(t *testing.T) {
	cal := &hostCal{Factor: 1.5, N: 3, Models: []string{"a", "b", "c"}}
	gen := 61.2
	b := &BenchResult{TokS: 44.04, TokSBasis: basisWholeRequest, GenerationTokS: &gen, MeasuredAt: "2026-10-07T04:30:00+08:00", Provider: "llamacpp"}
	lm := lmWith(52.5, 3.0, "Q8_0", false, 9.7, nil)

	sp := speedFor(lm, b, cal, "Q4_K_M")
	if sp["basis"] != "measured" || sp["tok_s"] != 44.0 || sp["generation_tok_s"] != 61.2 || sp["llmfit_estimate_tok_s"] != 52.5 || sp["llmfit_calibration"] != 3.0 {
		t.Fatalf("measured = %v", sp)
	}
	// own estimate at the served quant: 17.5 * 8.5/4.85 * 1.5 = 46.0
	if !near(sp["own_estimate_tok_s"].(float64), 46.0) {
		t.Fatalf("own estimate = %v", sp["own_estimate_tok_s"])
	}

	sp = speedFor(lm, nil, cal, "Q4_K_M")
	if sp["basis"] != "estimated" || !near(sp["tok_s"].(float64), 46.0) || !strings.Contains(sp["method"].(string), "x 1.50") {
		t.Fatalf("own = %v", sp)
	}

	community := map[string]any{"tok_s": 74.045, "source": "community_llmfit", "hardware_label": "identical hardware", "sample_count": 2.0}
	sp = speedFor(lmWith(128.9, 3.0, "mlx-8bit", true, 36, community), nil, cal, "")
	if sp["basis"] != "measured_community_llmfit" || sp["tok_s"] != 74.0 {
		t.Fatalf("community = %v", sp)
	}

	sp = speedFor(lm, nil, nil, "")
	if sp["basis"] != "estimated" || sp["tok_s"] != 52.5 || !strings.Contains(sp["method"].(string), "no measurements") {
		t.Fatalf("llmfit only = %v", sp)
	}
	if sp := speedFor(nil, nil, nil, ""); sp["basis"] != "unknown" || sp["tok_s"] != nil {
		t.Fatalf("nothing = %v", sp)
	}
}

func TestBaseKeyMatchesBuilds(t *testing.T) {
	if baseKey("lmstudio-community/Qwen3.8-27B-MLX-6bit") != baseKey("Qwen/Qwen3.8-27B") {
		t.Fatal("builds of one model must share a base key")
	}
	if baseKey("Qwen/Qwen3.5-9B") == baseKey("Qwen/Qwen3.5-4B") {
		t.Fatal("different sizes must differ")
	}
}

// Installed models feed the factor; candidates on the same machine use it;
// the laptop is scored without a profile.
func TestCalibrationAndLaptopInPipeline(t *testing.T) {
	dir := t.TempDir()
	f := &fake{}
	f.on("", strings.Replace(statusFixture, `"mode": "local"`, `"mode": "mini"`, 1), nil, "local-route status")
	f.on("", checkFixture(routeConfigFixture(t, dir)), nil, "local-route check")
	f.on("", dbFixture, nil, "llmfit --json list")
	withCal := func(m map[string]any, quality float64) map[string]any {
		m["estimated_tps"] = m["estimated_tps"].(float64) * 3
		m["estimate_basis"] = map[string]any{"local_calibration": 3.0}
		m["params_b"], m["is_moe"] = 9.7, false
		m["score_components"] = map[string]any{"quality": quality}
		return m
	}
	f.on("mini", fitJSON(withCal(fm("Qwen/Qwen3.5-9B", "llama.cpp", "Q8_0", "Perfect", 84, 17.5, "tool_use"), 80)), nil, "--force-runtime llamacpp")
	f.on("mini", fitJSON(), nil, "--force-runtime mlx")
	f.on("mini", fitJSON(
		withCal(fm("openai/gpt-oss-20b", "MLX", "mlx-8bit", "Perfect", 95, 50), 70),
		withCal(fm("Qwen/Qwen3.6-27B", "MLX", "mlx-8bit", "Good", 85, 8, "tool_use"), 93),
	), nil, "--min-fit good")
	f.on("mini", `{"error":{"kind":"model_not_found","message":"x"}}`, errors.New("exit 1"), "info")
	f.on("", fitJSON(fm("Qwen/Qwen3.6-27B", "MLX", "mlx-4bit", "Good", 70, 3, "tool_use")), nil, "--min-fit good")
	s := testSource(t, f, pages)
	if err := s.saveBench([]BenchResult{{Host: "mini", Route: "ollama", Model: "qwen3.5:9b", TokS: 46.0, TokSBasis: basisWholeRequest,
		MeasuredAt: "2026-10-07T04:30:00+08:00", Runs: 1}}); err != nil {
		t.Fatal(err)
	}
	r, err := s.Report(context.Background(), Options{TaskType: "writing.long", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	var mini []Offering
	laptop := false
	for _, o := range r.Offerings {
		if o.Access.Local["installed"] == false {
			switch o.Access.Local["host"] {
			case "mini":
				mini = append(mini, o)
			case "laptop":
				laptop = true
			}
		}
	}
	if !laptop {
		t.Fatalf("laptop candidates missing:\n%s", f.dump())
	}
	if len(mini) != 2 || mini[0].Model.ID != "qwen/qwen3.6-27b" {
		t.Fatalf("mini candidates (file order) = %+v", mini)
	}
	// factor: 46.0 / (17.5 * 8.5/4.85) = 1.5; gpt-oss: 50 * 1.5 = 75
	sp := mini[1].Access.Local["speed"].(map[string]any)
	if sp["basis"] != "estimated" || !near(sp["tok_s"].(float64), 75) || sp["llmfit_estimate_tok_s"] != 150.0 {
		t.Fatalf("gpt-oss speed = %v", sp)
	}
}

func TestProfileRequestGetsNoMiniFactor(t *testing.T) {
	dir := t.TempDir()
	f := &fake{}
	f.on("", statusFixture, nil, "local-route status")
	f.on("", checkFixture(routeConfigFixture(t, dir)), nil, "local-route check")
	f.on("", dbFixture, nil, "llmfit --json list")
	f.on("", "", errors.New("exited 1: Error: --profile cannot be combined with --force-runtime yet"), "--force-runtime")
	f.on("", fitJSON(fm("Qwen/Qwen3.5-9B", "MLX", "mlx-8bit", "Good", 70, 5.7)), nil, "--profile apple-m2-16gb", "recommend -n 100000 --no-dashboard")
	f.on("", fitJSON(fm("Qwen/Qwen3.6-27B", "MLX", "mlx-4bit", "Good", 70, 3, "tool_use")), nil, "--profile apple-m2-16gb", "--min-fit good")
	f.on("", `{"error":{"kind":"model_not_found","message":"x"}}`, errors.New("exit 1"), "info")
	s := testSource(t, f, pages)
	if err := s.saveBench([]BenchResult{{Host: "mini", Route: "ollama", Model: "qwen3.5:9b", TokS: 46.0, TokSBasis: basisWholeRequest, MeasuredAt: "x", Runs: 1}}); err != nil {
		t.Fatal(err)
	}
	r, err := s.Report(context.Background(), Options{Profile: "apple-m2-16gb", Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range r.Offerings {
		sp := o.Access.Local["speed"].(map[string]any)
		if _, ok := sp["own_estimate_tok_s"]; ok {
			t.Fatalf("%s got an own estimate from the mini's bench under a laptop profile: %v", o.ID, sp)
		}
	}
}
