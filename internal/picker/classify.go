package picker

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"text/template"
)

//go:embed prompts/*.tmpl prompts/*.json
var promptFS embed.FS

var tmpl = template.Must(template.New("").Funcs(template.FuncMap{
	"join": strings.Join,
	"json": func(v any) string { b, _ := json.Marshal(v); return string(b) },
}).ParseFS(promptFS, "prompts/*.tmpl"))

func render(name string, data any) (string, error) {
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// Classifier maps a task description onto 1-3 v0 task types.
type Classifier interface {
	Classify(ctx context.Context, text string) ([]string, CallStat, error)
	Name() string
}

// ---- FastScorer Choice --------------------------------------------------------

// Bands for reading FastScorer's distribution (tuned on docs/picker/examples.md,
// see classify_compare_test.go). The top choice always counts; another
// type joins when it carries real probability mass.
const (
	fastScorerSecondTypeMinP = 0.20
)

type fastScorerClassifier struct {
	j        *FastScorerClient
	question map[string]any
}

func NewFastScorerClassifier(j *FastScorerClient) (Classifier, error) {
	if j == nil {
		return nil, errors.New("no FastScorer client (EYRIE_PICKER_FAST_SCORER_KEY unset)")
	}
	b, err := promptFS.ReadFile("prompts/fast_scorer_task_type.json")
	if err != nil {
		return nil, err
	}
	var q map[string]any
	if err := json.Unmarshal(b, &q); err != nil {
		return nil, fmt.Errorf("prompts/fast_scorer_task_type.json: %w", err)
	}
	q["type"] = "choice"
	return &fastScorerClassifier{j: j, question: q}, nil
}

func (c *fastScorerClassifier) Name() string { return "fast-scorer:" + defaultFastScorerModel }

func (c *fastScorerClassifier) Classify(ctx context.Context, text string) ([]string, CallStat, error) {
	a, st, err := c.answer(ctx, text)
	if err != nil {
		return nil, st, err
	}
	return typesFromDistribution(a.Choice, a.Probabilities), st, nil
}

func (c *fastScorerClassifier) answer(ctx context.Context, text string) (FastChoiceAnswer, CallStat, error) {
	state := map[string]any{"request": clip(text, 60000)}
	ans, st, err := c.j.Ask(ctx, state, map[string]any{"task_type": c.question})
	st.Purpose = "classify"
	if err != nil {
		return FastChoiceAnswer{}, st, err
	}
	a, ok := ans["task_type"]
	if !ok || !contains(TaskTypes, a.Choice) {
		// Fixed text: the rejected value is model output and may echo the
		// prompt; it is not logged (Codex #562 P2).
		return a, st, errors.New("fast-scorer returned no usable task_type")
	}
	return a, st, nil
}

// typesFromDistribution: the top choice, then up to two more types whose
// probability is at least fastScorerSecondTypeMinP, highest first.
func typesFromDistribution(top string, p map[string]float64) []string {
	out := []string{top}
	type kv struct {
		k string
		v float64
	}
	var rest []kv
	for k, v := range p {
		if k != top && v >= fastScorerSecondTypeMinP && contains(TaskTypes, k) {
			rest = append(rest, kv{k, v})
		}
	}
	sort.Slice(rest, func(i, j int) bool { return rest[i].v > rest[j].v })
	for _, r := range rest {
		if len(out) == 3 {
			break
		}
		out = append(out, r.k)
	}
	return out
}

// ---- LLM (Haiku) ---------------------------------------------------------

const (
	classifierMaxTokens      = 1024
	classifierRetryMaxTokens = 4096
)

type llmClassifier struct{ llm LLM }

func NewLLMClassifier(l LLM) Classifier { return &llmClassifier{llm: l} }

func (c *llmClassifier) Name() string { return "llm:" + c.llm.ModelName() }

func (c *llmClassifier) Classify(ctx context.Context, text string) ([]string, CallStat, error) {
	prompt, err := render("classify.tmpl", map[string]any{"Text": clip(text, 60000)})
	if err != nil {
		return nil, CallStat{}, err
	}
	const system = "You classify tasks. Reply with JSON only."
	out, st, err := c.llm.Complete(ctx, system, prompt, classifierMaxTokens)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "max_tokens") && ctx.Err() == nil {
		var retryStat CallStat
		out, retryStat, err = c.llm.Complete(ctx, system, prompt, classifierRetryMaxTokens)
		// Classifier returns one statistic. Include both attempts rather than
		// hiding the tokens, latency, or cost of the truncated response.
		st.InputTokens += retryStat.InputTokens
		st.OutputTokens += retryStat.OutputTokens
		st.LatencyMS += retryStat.LatencyMS
		if st.CostUSD != nil && retryStat.CostUSD != nil {
			cost := *st.CostUSD + *retryStat.CostUSD
			st.CostUSD = &cost
		} else {
			st.CostUSD = nil
		}
	}
	st.Purpose = "classify"
	if err != nil {
		return nil, st, err
	}
	var v struct {
		Types []string `json:"types"`
	}
	if err := json.Unmarshal([]byte(extractJSON(out)), &v); err != nil {
		return nil, st, errors.New("classifier reply not JSON")
	}
	var types []string
	for _, t := range v.Types {
		if contains(TaskTypes, t) && !contains(types, t) && len(types) < 3 {
			types = append(types, t)
		}
	}
	if len(types) == 0 {
		return nil, st, fmt.Errorf("classifier returned no valid types (%d rejected)", len(v.Types))
	}
	return types, st, nil
}

// extractJSON returns the outermost {...} in s (models sometimes wrap
// JSON in fences or prose).
func extractJSON(s string) string {
	i := strings.Index(s, "{")
	j := strings.LastIndex(s, "}")
	if i < 0 || j < i {
		return s
	}
	return s[i : j+1]
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
