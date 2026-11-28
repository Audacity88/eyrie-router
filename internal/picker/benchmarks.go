package picker

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
)

// benchmarksFile is data/picker/benchmarks.json (lane 6;
// docs/picker/benchmarks.schema.json).
type benchmarksFile struct {
	Updated string `json:"updated"`
	Sources []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		URL  string `json:"url"`
		Kind string `json:"kind"`
	} `json:"sources"`
	Scores []struct {
		Model          *string  `json:"model"`
		ModelRaw       string   `json:"model_raw"`
		Metric         string   `json:"metric"`
		Value          float64  `json:"value"`
		Unit           string   `json:"unit"`
		HigherIsBetter bool     `json:"higher_is_better"`
		TaskTypes      []string `json:"task_types"`
		Harness        *string  `json:"harness"`
		Effort         *string  `json:"effort"`
		CostUSD        *float64 `json:"cost_usd"`
		Date           *string  `json:"date"`
		Source         string   `json:"source"`
		URL            string   `json:"url"`
		Notes          *string  `json:"notes"`
	} `json:"scores"`
}

// LoadBenchmarks turns each published score into a kind=benchmark,
// visibility=public observation, so the ranker can cite it and the
// validator accepts it as a benchmark basis. Missing file: none.
func LoadBenchmarks(path string) []Observation {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		slog.Warn("picker: cannot read benchmarks", "path", path, "error", err)
		return nil
	}
	var f benchmarksFile
	if err := json.Unmarshal(b, &f); err != nil {
		slog.Warn("picker: benchmarks.json rejected", "error", err)
		return nil
	}
	srcName := map[string]string{}
	srcKind := map[string]string{}
	for _, s := range f.Sources {
		srcName[s.ID], srcKind[s.ID] = s.Name, s.Kind
	}
	// Best score first within each model x metric, so pickBenchmarks
	// (which keeps the first row it sees per pair) keeps the best run.
	order := make([]int, len(f.Scores))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		x, y := f.Scores[order[a]], f.Scores[order[b]]
		if x.Metric != y.Metric {
			return x.Metric < y.Metric
		}
		if x.ModelRaw != y.ModelRaw {
			return x.ModelRaw < y.ModelRaw
		}
		if x.HigherIsBetter {
			return x.Value > y.Value
		}
		return x.Value < y.Value
	})
	var out []Observation
	for _, i := range order {
		r := f.Scores[i]
		var types []string
		for _, t := range r.TaskTypes {
			if contains(TaskTypes, t) && len(types) < 3 {
				types = append(types, t)
			}
		}
		if len(types) == 0 || r.ModelRaw == "" {
			continue
		}
		unit := map[string]string{"percent": "%", "usd": " USD"}[r.Unit]
		if unit == "" && r.Unit != "" {
			unit = " " + r.Unit
		}
		var detail []string
		if r.Harness != nil && *r.Harness != "" {
			detail = append(detail, "harness "+*r.Harness)
		}
		if r.Effort != nil && *r.Effort != "" {
			detail = append(detail, "effort "+*r.Effort)
		}
		if !r.HigherIsBetter {
			detail = append(detail, "lower is better")
		}
		kind := srcKind[r.Source]
		if kind == "vendor" {
			detail = append(detail, "vendor-reported")
		}
		note := fmt.Sprintf("%s: %g%s", r.Metric, r.Value, unit)
		if len(detail) > 0 {
			note += " (" + strings.Join(detail, ", ") + ")"
		}
		conf := 0.9
		switch kind {
		case "vendor":
			conf = 0.7
		case "aggregator":
			conf = 0.8
		}
		author := srcName[r.Source]
		out = append(out, Observation{
			ID:           fmt.Sprintf("bench:%s:%d", r.Source, i),
			Kind:         "benchmark",
			Model:        r.Model,
			ModelRaw:     r.ModelRaw,
			Task:         ObsTask{Summary: r.Metric, Types: types},
			Outcome:      "unknown",
			OutcomeBasis: "none",
			Note:         note,
			Source:       ObsSource{System: "web", Ref: r.URL, Author: &author, Date: r.Date},
			Visibility:   "public",
			Extracted:    ObsExtract{By: "data/picker/benchmarks.json", At: f.Updated, Confidence: conf},
		})
	}
	return out
}
