package local

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Speed estimates for models we have not measured.
//
// llmfit's estimated_tps is a memory-bandwidth roofline, then multiplied
// by a per-machine factor (llmfit-core analysis.rs apply_local_calibration,
// v1.1.16): the median of measured/roofline over dense models of 1B+
// with a local llmfit bench or a community measurement on identical
// hardware, clamped to [0.05, 3.0]. On the mini that factor is the clamp,
// 3.0, from community data compiled into the binary (the mini had no local
// bench results when it was first seen). Our measurements on the mini give
// about 1.5-2x the roofline, so llmfit's calibrated figures overshoot.
//
// ownCalibration redoes llmfit's method with our own bench results (one
// basis: output tokens over the whole request), after correcting the
// roofline to the quant actually served. Unmeasured models get
// roofline x our factor, labelled with how it was derived.

// hostCal is our measured/roofline factor for one scoring machine.
type hostCal struct {
	Factor float64  `json:"factor"`
	N      int      `json:"n"`
	Models []string `json:"models"`
}

type calSample struct {
	host        string
	model       string
	lm          llmfitModel
	servedQuant string
	b           *BenchResult
}

// ownCalibration: per host, median of measured / quant-corrected roofline
// over dense models of 1B+ measured on the whole-request basis (llmfit's
// filter, our data). Hosts with no usable sample get no entry.
func ownCalibration(samples []calSample) map[string]*hostCal {
	ratios := map[string][]float64{}
	models := map[string][]string{}
	for _, s := range samples {
		if s.lm == nil || s.b == nil || s.b.TokS <= 0 || s.b.TokSBasis != basisWholeRequest {
			continue
		}
		if moe, _ := s.lm["is_moe"].(bool); moe {
			continue
		}
		if p, ok := s.lm.num("params_b"); ok && p < 1 {
			continue
		}
		roof, ok := rooflineAt(s.lm, s.servedQuant)
		if !ok || roof <= 0 {
			continue
		}
		ratios[s.host] = append(ratios[s.host], s.b.TokS/roof)
		models[s.host] = append(models[s.host], s.model)
	}
	out := map[string]*hostCal{}
	for h, rs := range ratios {
		sort.Float64s(rs)
		m := rs[len(rs)/2]
		if len(rs)%2 == 0 {
			m = (rs[len(rs)/2-1] + rs[len(rs)/2]) / 2
		}
		out[h] = &hostCal{Factor: m, N: len(rs), Models: models[h]}
	}
	return out
}

// uncalibrated is llmfit's roofline estimate before its local calibration.
func uncalibrated(lm llmfitModel) (float64, bool) {
	est, ok := lm.num("estimated_tps")
	if !ok || est <= 0 {
		return 0, false
	}
	if basis, _ := lm["estimate_basis"].(map[string]any); basis != nil {
		if c, ok := basis["local_calibration"].(float64); ok && c > 0 {
			return est / c, true
		}
	}
	return est, true
}

// rooflineAt is the roofline corrected from llmfit's quant (best_quant) to
// the served one: decode speed scales with bytes read per token, so by
// bits per weight. Unknown quants on either side: no correction.
func rooflineAt(lm llmfitModel, servedQuant string) (float64, bool) {
	u, ok := uncalibrated(lm)
	if !ok {
		return 0, false
	}
	from, to := bitsPerWeight(lm.str("best_quant")), bitsPerWeight(servedQuant)
	if from > 0 && to > 0 {
		return u * from / to, true
	}
	return u, true
}

var (
	mlxBitsQ = regexp.MustCompile(`(?i)^mlx-(\d+)bit$`)
	ggufQ    = regexp.MustCompile(`(?i)^(?:I?Q|TQ|PTQ)(\d)`)
)

// bitsPerWeight approximates storage bits per weight, scales included
// (llama.cpp k-quant averages; MLX affine quant with group 64 adds 0.5).
// 0 = unknown.
func bitsPerWeight(q string) float64 {
	q = strings.TrimSpace(q)
	switch strings.ToUpper(q) {
	case "":
		return 0
	case "F32", "FLOAT32":
		return 32
	case "F16", "BF16", "FLOAT16", "BFLOAT16", "FP16":
		return 16
	case "FP8", "Q8_0", "MXFP8":
		return 8.5
	case "Q6_K":
		return 6.6
	case "Q5_K_M", "Q5_K_S", "Q5_0", "Q5_1":
		return 5.6
	case "Q4_K_M":
		return 4.85
	case "Q4_K_S", "Q4_0", "Q4_1", "NVFP4", "MXFP4":
		return 4.5
	case "Q3_K_M", "Q3_K_L":
		return 3.9
	case "Q3_K_S":
		return 3.5
	case "Q2_K":
		return 2.6
	case "PTQ1_0":
		return 1.75
	}
	if m := mlxBitsQ.FindStringSubmatch(q); m != nil {
		n, _ := strconv.Atoi(m[1])
		return float64(n) + 0.5
	}
	if m := ggufQ.FindStringSubmatch(q); m != nil {
		n, _ := strconv.Atoi(m[1])
		return float64(n) + 0.5
	}
	return 0
}

// speedFor is access.local.speed. Order of preference: our bench
// measurement; a measurement llmfit carries (community data for
// identical hardware, or llmfit's own local bench); roofline x our factor
// for this machine; llmfit's estimate as is. llmfit's estimate and its
// calibration factor are always included for comparison.
func speedFor(lm llmfitModel, b *BenchResult, cal *hostCal, servedQuant string) map[string]any {
	sp := map[string]any{"measured_at": nil}
	if lm != nil {
		if est, ok := lm.num("estimated_tps"); ok {
			sp["llmfit_estimate_tok_s"] = est
		}
		if basis, _ := lm["estimate_basis"].(map[string]any); basis != nil {
			if c, ok := basis["local_calibration"].(float64); ok {
				sp["llmfit_calibration"] = c
			}
		}
	}
	own := func() (float64, string, bool) {
		if lm == nil || cal == nil {
			return 0, "", false
		}
		roof, ok := rooflineAt(lm, servedQuant)
		if !ok {
			return 0, "", false
		}
		q := lm.str("best_quant")
		if bitsPerWeight(servedQuant) > 0 && bitsPerWeight(q) > 0 {
			q = servedQuant
		}
		return round1(roof * cal.Factor), fmt.Sprintf("llmfit roofline at %s x %.2f (our median measured/roofline over %d models on this machine: %s)",
			orDefault(q, "llmfit's quant"), cal.Factor, cal.N, strings.Join(cal.Models, ", ")), true
	}
	if v, method, ok := own(); ok {
		sp["own_estimate_tok_s"] = v
		if b != nil {
			sp["own_estimate_method"] = method
		}
	}
	switch {
	case b != nil:
		sp["tok_s"], sp["basis"], sp["measured_at"] = round1(b.TokS), "measured", b.MeasuredAt
		sp["tok_s_basis"], sp["bench_provider"] = b.TokSBasis, b.Provider
		if b.GenerationTokS != nil {
			sp["generation_tok_s"] = round1(*b.GenerationTokS)
		}
		if b.TTFTMs != nil {
			sp["ttft_ms"] = round1(*b.TTFTMs)
		}
		return sp
	}
	if lm != nil {
		if m, _ := lm["measured_tps"].(map[string]any); m != nil {
			if v, ok := m["tok_s"].(float64); ok && v > 0 {
				src, _ := m["source"].(string)
				sp["tok_s"], sp["basis"] = round1(v), "measured_"+orDefault(src, "llmfit")
				sp["measured_by"] = m
				// llmfit's community figures carry no quant or runtime
				// (benchmarks.rs lookup by model name only).
				sp["measured_quant"] = "unknown (llmfit community data records none)"
				return sp
			}
		}
	}
	if v, method, ok := own(); ok {
		sp["tok_s"], sp["basis"], sp["method"] = v, "estimated", method
		return sp
	}
	if est, ok := sp["llmfit_estimate_tok_s"]; ok {
		sp["tok_s"], sp["basis"], sp["method"] = est, "estimated", "llmfit estimate (no measurements on this machine to correct it)"
		return sp
	}
	sp["tok_s"], sp["basis"] = nil, "unknown"
	return sp
}

func round1(f float64) float64 { return float64(int64(f*10+0.5)) / 10 }

// baseKey identifies a model across builds: normalized basename without
// quant/format suffixes ("lmstudio-community/Qwen3.8-27B-MLX-6bit" and
// "Qwen/Qwen3.8-27B" share one).
func baseKey(name string) string {
	return "base:" + norm(stripQuant(path.Base(strings.TrimSuffix(name, "/"))))
}
