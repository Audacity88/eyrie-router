package commander

import (
	"context"
	"fmt"

	"github.com/Audacity88/eyrie-router/internal/picker/local"
)

// listLocalModelsTool reports local models: what model-route serves
// (installed) and what llmfit recommends installing, each scored by llmfit
// on the machine that serves it. Read-only, so RiskAuto.
func listLocalModelsTool(src *local.Source) Tool {
	return Tool{
		Name: "list_local_models",
		Description: "List local models: the ones installed and served through model-route (endpoints on this laptop, forwarded to the remote machine or to laptop runtimes), then every curated candidate (Qwen, Llama, Gemma, Devstral, GLM, gpt-oss) that fits but is not installed, unranked (weigh fit.score and fit.score_components yourself against the task). " +
			"Each entry is a picker catalog offering (surface 'local', privacy 'local'); access.local has runtime, host (mini or laptop: the machine that actually runs it), installed, health, base_url, served_id, served_quant, speed {tok_s, basis measured|estimated, measured_at} and fit (llmfit's fit_level, score, memory_required_gb, best_quant, ...; scored_on says which machine, hardware_estimated whether that is a stand-in for the serving machine). " +
			"Use for 'what local models do I have', 'what would run well on the mini', or before recommending a model for private data. Cached 10 minutes. Returns {offerings, unmatched, warnings, max_context, timings, generated, cached}. " +
			"refresh_bench=true first measures real tok/s for every installed model with llmfit bench (real inference on the serving machine, a few minutes); use only when asked to measure.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"task_type": map[string]any{
					"type":        "string",
					"description": "Optional picker task type (coding.spec, coding.review, reasoning.programmatic, writing.long, agent.computer-use, ...) or llmfit use case (general, coding, reasoning, chat, multimodal, embedding). Filters the recommendations.",
				},
				"profile": map[string]any{
					"type":        "string",
					"description": "Optional llmfit hardware profile name (e.g. apple-m3-max-128gb, nvidia-rtx-4090) to score every model against that machine instead of the one serving it.",
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "Cap on llmfit discovery results per machine (default 5, max 30). Curated candidates are never capped. -1 = installed models only.",
				},
				"max_context": map[string]any{
					"type":        "integer",
					"description": "Context (tokens) llmfit assumes for memory estimates (default 32768 or $EYRIE_PICKER_MAX_CONTEXT).",
				},
				"include_llmfit_discovery": map[string]any{
					"type":        "boolean",
					"description": "Also list llmfit's own top recommendations from all of Hugging Face (community re-quants included). Off by default.",
				},
				"refresh_bench": map[string]any{
					"type":        "boolean",
					"description": "Measure installed models with llmfit bench before reporting (slow; real inference on the mini).",
				},
			},
		},
		Execute: func(ctx context.Context, args map[string]any) (string, error) {
			opts := local.Options{}
			opts.TaskType, _ = args["task_type"].(string)
			opts.Profile, _ = args["profile"].(string)
			if l, ok := args["limit"].(float64); ok && l > 0 {
				opts.Limit = int(l)
			}
			if l, ok := args["max_context"].(float64); ok && l > 0 {
				opts.MaxContext = int(l)
			}
			opts.IncludeLLMFitDiscovery, _ = args["include_llmfit_discovery"].(bool)
			if refresh, _ := args["refresh_bench"].(bool); refresh {
				if _, err := src.RefreshBench(ctx, local.BenchOptions{}); err != nil {
					return "", fmt.Errorf("bench: %w", err)
				}
			}
			if err := validateString("task_type", opts.TaskType, 0, 100); err != nil {
				return "", err
			}
			if err := validateString("profile", opts.Profile, 0, 300); err != nil {
				return "", err
			}
			r, err := src.Report(ctx, opts)
			if err != nil {
				return "", fmt.Errorf("local models: %w", err)
			}
			return marshalJSON(r)
		},
	}
}
