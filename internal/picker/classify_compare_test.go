package picker

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestClassifierCompare runs FastScorer and Haiku over the 15 example tasks and
// prints agreement with fable's labels and with each other, plus cost and
// latency. Network; gated: EYRIE_PICKER_CLASSIFY_COMPARE=1.
func TestClassifierCompare(t *testing.T) {
	if os.Getenv("EYRIE_PICKER_CLASSIFY_COMPARE") != "1" {
		t.Skip("set EYRIE_PICKER_CLASSIFY_COMPARE=1")
	}
	exs := loadExamples(t)
	jc, err := NewFastScorerClassifier(NewFastScorer(nil))
	if err != nil {
		t.Fatal(err)
	}
	haiku := NewFastLLM(nil)
	if haiku == nil {
		t.Fatal("no FAST_SCORER key")
	}
	hc := NewLLMClassifier(haiku)
	ctx := context.Background()
	var b strings.Builder
	var jTop, hTop, agree, jAny, hAny int
	var jCost, hCost float64
	var jLat, hLat int64
	fmt.Fprintf(&b, "| # | label | fast-scorer | fast-scorer conf / p | haiku |\n|---|---|---|---|---|\n")
	for _, e := range exs {
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		ja, js, jerr := jc.(*fastScorerClassifier).answer(cctx, e.classifyText())
		jt := typesFromDistribution(ja.Choice, ja.Probabilities)
		second := 0.0
		for k, v := range ja.Probabilities {
			if k != ja.Choice && v > second {
				second = v
			}
		}
		detail := fmt.Sprintf("%.2f / %.2f, next %.2f", ja.Confidence, ja.Probabilities[ja.Choice], second)
		ht, hs, herr := hc.Classify(cctx, e.classifyText())
		cancel()
		if jerr != nil || herr != nil {
			t.Errorf("row %s: fast-scorer=%v haiku=%v", e.N, jerr, herr)
			continue
		}
		if js.CostUSD != nil {
			jCost += *js.CostUSD
		}
		if hs.CostUSD != nil {
			hCost += *hs.CostUSD
		}
		jLat += js.LatencyMS
		hLat += hs.LatencyMS
		if contains(e.LabelTypes, jt[0]) {
			jTop++
		}
		if contains(e.LabelTypes, ht[0]) {
			hTop++
		}
		if jt[0] == ht[0] {
			agree++
		}
		if overlaps(jt, e.LabelTypes) {
			jAny++
		}
		if overlaps(ht, e.LabelTypes) {
			hAny++
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", e.N, strings.Join(e.LabelTypes, ", "), strings.Join(jt, ", "), detail, strings.Join(ht, ", "))
	}
	n := len(exs)
	fmt.Fprintf(&b, "\nTop type matches label: fast-scorer %d/%d, haiku %d/%d. Any type overlaps label: fast-scorer %d/%d, haiku %d/%d. FastScorer and Haiku top agree: %d/%d.\n", jTop, n, hTop, n, jAny, n, hAny, n, agree, n)
	fmt.Fprintf(&b, "Cost: fast-scorer $%.6f (estimated from input tokens), haiku $%.6f (gateway-reported). Mean latency: fast-scorer %d ms, haiku %d ms.\n", jCost, hCost, jLat/int64(n), hLat/int64(n))
	t.Log("\n" + b.String())
	if out := os.Getenv("EYRIE_PICKER_CLASSIFY_OUT"); out != "" {
		_ = os.WriteFile(out, []byte(b.String()), 0o644)
	}
}

func overlaps(a, b []string) bool {
	for _, x := range a {
		if contains(b, x) {
			return true
		}
	}
	return false
}
