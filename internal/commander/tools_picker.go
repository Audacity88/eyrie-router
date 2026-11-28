package commander

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/picker"
)

// recommendModelTool exposes the model picker core to the commander.
// Read-only: it reads the catalog and evidence and calls the picker's
// own LLMs; it changes nothing, so RiskAuto.
func recommendModelTool(vault *config.KeyVault) Tool {
	return Tool{
		Name: "recommend_model",
		Description: "Recommend which AI model, on which product (website, desktop app, CLI/coding agent, or local), " +
			"to use for a task, ranked for quality, price, speed and privacy, with the evidence behind each pick. " +
			"Use this whenever someone asks which model, agent or tool to use for something. " +
			"The result has five rankings (balanced, quality, price, speed, privacy); lead with the one matching their priority. " +
			"When you answer, name the top pick and surface, give the reason, and present each basis with its label " +
			"(team note, own data, benchmark, or the picker's own judgement) and who/when for team notes; " +
			"never present a judgement as a team note. If the result has conflicts, say the evidence disagrees and show both sides. " +
			"Mention the status (ready / needs a plan / needs setup) and anything ruled out that the user might have expected. " +
			"If the picker is not configured, relay its setup message to the user. Do not substitute built-in model advice. " +
			"Takes 5-30 seconds.",
		Risk: RiskAuto,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"task":        map[string]any{"type": "string", "description": "What the user wants to do, in a sentence."},
				"full_prompt": map[string]any{"type": "string", "description": "Optional: the whole prompt they would give the model, when they pasted one."},
				"surfaces": map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": picker.Surfaces},
					"description": "Where they will use it. Omit for anywhere."},
				"only_plans": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
					"description": "Only offerings covered by these subscriptions (e.g. \"Claude Pro\", \"ChatGPT Plus\", \"" + picker.PlanAPI + "\"). Omit for no restriction."},
				"models":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Limit to these model ids. Omit for all."},
				"priority": map[string]any{"type": "string", "enum": picker.RankingKeys, "description": "What matters most. Default balanced."},
				"have_plans": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
					"description": "Subscriptions the person already has (marks those offerings ready; does not filter). Ask or omit."},
				"audience": map[string]any{"type": "string", "enum": []string{"team", "operator"},
					"description": "team (default): private evidence shows as counts only. operator: Operator himself is asking, private notes may be quoted."},
			},
			"required": []string{"task"},
		},
		Execute: func(ctx context.Context, args map[string]any) (string, error) {
			req := picker.Request{
				Task:     strArg(args, "task"),
				Priority: strArg(args, "priority"),
				Audience: strArg(args, "audience"),
			}
			if fp := strArg(args, "full_prompt"); fp != "" {
				req.FullPrompt = &fp
			}
			if v, ok := args["surfaces"]; ok {
				req.Surfaces = stringList(v)
			}
			if v, ok := args["only_plans"]; ok {
				req.OnlyPlans = stringList(v)
			}
			if v, ok := args["have_plans"]; ok {
				req.HavePlans = stringList(v)
			}
			if v, ok := args["models"]; ok {
				if l := stringList(v); len(l) > 0 {
					req.Models = l
				}
			}
			eng, err := picker.RuntimeEngine(vault)
			if err != nil {
				return "", fmt.Errorf("picker unavailable: %w", err)
			}
			resp, err := eng.RecommendWithLessons(ctx, req)
			if errors.Is(err, picker.ErrRankerUnavailable) {
				return picker.ConfigurationHint() + " Tell the user to configure the picker before requesting recommendations; do not substitute built-in model advice.", nil
			}
			if err != nil {
				return "", err
			}
			return marshalJSON(resp)
		},
		Summarize: func(args map[string]any) string {
			return "recommend a model for: " + strings.TrimSpace(strArg(args, "task"))
		},
	}
}

func strArg(args map[string]any, k string) string {
	s, _ := args[k].(string)
	return strings.TrimSpace(s)
}
