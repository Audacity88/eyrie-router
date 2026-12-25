package picker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/embedded"
)

// LLM is the one text-completion call the core needs.
type LLM interface {
	Complete(ctx context.Context, system, user string, maxTokens int) (string, CallStat, error)
	ModelName() string
}

// ---- OpenAI-compatible chat completions (OpenRouter, OpenAI-compatible) ----

// compatLLM is a minimal OpenAI-compatible client. It exists beside
// embedded.OpenAICompatProvider only to read the provider-reported cost
// (OpenRouter usage.cost, gateway usage.costInUSD), which the
// embedded provider drops.
type compatLLM struct {
	base, key, model string
	extra            map[string]any
	client           *http.Client
}

func newCompatLLM(base, key, model string, extra map[string]any) *compatLLM {
	return &compatLLM{base: strings.TrimRight(base, "/"), key: key, model: model, extra: extra,
		client: &http.Client{Timeout: 3 * time.Minute}}
}

func (c *compatLLM) ModelName() string { return c.model }

func (c *compatLLM) Complete(ctx context.Context, system, user string, maxTokens int) (string, CallStat, error) {
	st := CallStat{Model: c.model}
	body := map[string]any{
		"model": c.model,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
		"max_tokens":  maxTokens,
		"temperature": 0,
	}
	for k, v := range c.extra {
		body[k] = v
	}
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, "POST", c.base+"/chat/completions", bytes.NewReader(b))
	if err != nil {
		return "", st, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)
	t0 := time.Now()
	resp, err := c.client.Do(req)
	st.LatencyMS = time.Since(t0).Milliseconds()
	if err != nil {
		return "", st, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	st.LatencyMS = time.Since(t0).Milliseconds()
	if resp.StatusCode != 200 {
		return "", st, fmt.Errorf("%s returned %d%s", c.model, resp.StatusCode, safeErrorCode(rb))
	}
	var raw struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int      `json:"prompt_tokens"`
			CompletionTokens int      `json:"completion_tokens"`
			Cost             *float64 `json:"cost"`
			CostInUSD        *float64 `json:"costInUSD"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rb, &raw); err != nil {
		return "", st, fmt.Errorf("parse %s response: %w", c.model, err)
	}
	if raw.Usage != nil {
		st.InputTokens, st.OutputTokens = raw.Usage.PromptTokens, raw.Usage.CompletionTokens
		if raw.Usage.Cost != nil {
			st.CostUSD = raw.Usage.Cost
		} else if raw.Usage.CostInUSD != nil {
			st.CostUSD = raw.Usage.CostInUSD
		}
	}
	if len(raw.Choices) == 0 {
		return "", st, fmt.Errorf("%s returned no choices", c.model)
	}
	if raw.Choices[0].FinishReason == "length" {
		return raw.Choices[0].Message.Content, st, fmt.Errorf("%s hit max_tokens (%d)", c.model, maxTokens)
	}
	return raw.Choices[0].Message.Content, st, nil
}

// ---- any embedded.LLMProvider (Anthropic native) -----------------------

type providerLLM struct {
	p     embedded.LLMProvider
	model string
}

func (p providerLLM) ModelName() string { return p.model }

func (p providerLLM) Complete(ctx context.Context, system, user string, maxTokens int) (string, CallStat, error) {
	st := CallStat{Model: p.model}
	t0 := time.Now()
	resp, err := p.p.Chat(ctx, []embedded.Message{{Role: "system", Content: system}, {Role: "user", Content: user}},
		nil, p.model, map[string]any{"max_tokens": maxTokens, "temperature": 0})
	st.LatencyMS = time.Since(t0).Milliseconds()
	if err != nil {
		// The embedded provider puts the whole non-200 body in its error;
		// keep only the status (Codex #548 P2). Shared provider code is
		// left alone: the commander and agents use it too.
		return "", st, redactProviderError(p.model, err)
	}
	st.InputTokens, st.OutputTokens = resp.InputTokens, resp.OutputTokens
	return resp.Content, st, nil
}

// NewRanker returns the ranking LLM with the commander's provider choice
// (internal/commander/commander.go selectProvider): EYRIE_COMMANDER_PROVIDER
// "" / "openrouter" -> OpenRouter, "anthropic" -> Anthropic native, same
// vault keys and default models. EYRIE_PICKER_MODEL overrides the model.
//
// WHY a copy rather than a call: selectProvider is unexported and the
// commander package imports picker (recommend_model tool), so picker
// cannot import commander. At merge, exporting selectProvider would let
// both share one function. The provider and key are the commander's; the
// OpenRouter model differs (see below).
func NewRanker(vault *config.KeyVault) (LLM, error) {
	if vault == nil {
		vault = config.GetKeyVault()
	}
	override := strings.TrimSpace(os.Getenv("EYRIE_PICKER_MODEL"))
	switch strings.ToLower(strings.TrimSpace(os.Getenv("EYRIE_COMMANDER_PROVIDER"))) {
	case "anthropic":
		key := vault.Get("anthropic")
		if key == "" {
			return nil, fmt.Errorf("EYRIE_COMMANDER_PROVIDER=anthropic but no anthropic key in vault")
		}
		model := "claude-sonnet-4-6"
		if override != "" {
			model = override
		}
		return providerLLM{p: embedded.NewAnthropicProvider(key, ""), model: model}, nil
	case "", "openrouter":
		key := vault.Get("openrouter")
		if key == "" {
			return nil, fmt.Errorf("no OpenRouter API key in vault (Settings or OPENROUTER_API_KEY)")
		}
		// Default ranker: Gemini 3.8 Flash at low reasoning effort (Dan,
		// 2026-10-07: faster model). Measured on eval rows 1, 4, 9, 15:
		// 8.5 s and $0.005 a request, against 21 s and $0.025 for
		// anthropic/claude-sonnet-4.6, with the same top picks.
		model := "google/gemini-3.8-flash"
		reasoning := "low"
		if override != "" {
			model = override
			reasoning = "" // provider default unless EYRIE_PICKER_REASONING says otherwise
		}
		if r, ok := os.LookupEnv("EYRIE_PICKER_REASONING"); ok {
			reasoning = strings.TrimSpace(r)
		}
		extra := map[string]any{"usage": map[string]any{"include": true}}
		// EYRIE_PICKER_REASONING: "off" or an effort ("minimal", "low",
		// ...) for reasoning models; OpenRouter's unified field.
		switch r := reasoning; r {
		case "":
		case "off":
			extra["reasoning"] = map[string]any{"enabled": false}
		default:
			extra["reasoning"] = map[string]any{"effort": r}
		}
		if os.Getenv("EYRIE_PICKER_JSON_MODE") == "1" {
			extra["response_format"] = map[string]any{"type": "json_object"}
		}
		return newCompatLLM("https://openrouter.ai/api/v1", key, model, extra), nil
	case "openai-compatible", "openai":
		key := strings.TrimSpace(os.Getenv("EYRIE_PICKER_API_KEY"))
		if key == "" {
			key = strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
		}
		if key == "" {
			key = vault.Get("openai")
		}
		if key == "" {
			return nil, fmt.Errorf("EYRIE_COMMANDER_PROVIDER=openai-compatible requires EYRIE_PICKER_API_KEY or OPENAI_API_KEY")
		}
		base := strings.TrimSpace(os.Getenv("EYRIE_PICKER_BASE_URL"))
		if base == "" {
			base = "https://api.openai.com/v1"
		}
		model := "gpt-4o-mini"
		if override != "" {
			model = override
		}
		return newCompatLLM(base, key, model, nil), nil
	default:
		return nil, fmt.Errorf("unknown EYRIE_COMMANDER_PROVIDER=%q", os.Getenv("EYRIE_COMMANDER_PROVIDER"))
	}
}

// RankerSetupHint says, for the person at the page, how to get a ranking
// model working under the current configuration. It reads only the
// provider choice (EYRIE_COMMANDER_PROVIDER), never a key, so it is safe to
// show (an OpenRouter key cannot fix an Anthropic setup).
func RankerSetupHint() string {
	switch p := strings.ToLower(strings.TrimSpace(os.Getenv("EYRIE_COMMANDER_PROVIDER"))); p {
	case "", "openrouter":
		return "No ranking model is set up: add an OpenRouter key in Settings."
	case "anthropic":
		return "No ranking model is set up: the provider is set to Anthropic, so add an Anthropic key in Settings."
	default:
		return "No ranking model is set up: the commander provider setting is not one the picker supports (openrouter, anthropic, or openai-compatible). Fix it in Settings."
	}
}

// Optional fast classifier and fast scorer clients.
// Both are disabled (return nil) unless explicitly configured via env vars.
const (
	defaultFastClassifierModel = "anthropic/claude-haiku-4.5"
	defaultFastScorerModel     = "fast-scorer-v1"
	fastScorerUSDPerMTokIn     = 0.042
)

// NewFastLLM returns a cheap OpenAI-compatible classifier LLM when configured.
func NewFastLLM(vault *config.KeyVault) LLM {
	if vault == nil {
		vault = config.GetKeyVault()
	}
	model := strings.TrimSpace(os.Getenv("EYRIE_PICKER_FAST_MODEL"))
	if model == "" {
		return nil
	}
	if base := strings.TrimSpace(os.Getenv("EYRIE_PICKER_BASE_URL")); base != "" {
		key := strings.TrimSpace(os.Getenv("EYRIE_PICKER_API_KEY"))
		if key == "" {
			key = strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
		}
		if key != "" {
			return newCompatLLM(base, key, model, nil)
		}
	}
	if key := vault.Get("openrouter"); key != "" {
		return newCompatLLM("https://openrouter.ai/api/v1", key, model, nil)
	}
	return nil
}

// FastScorerClient calls an optional external fast-scoring HTTP endpoint.
type FastScorerClient struct {
	URL, Key string
	Model    string
	client   *http.Client
}

func NewFastScorer(vault *config.KeyVault) *FastScorerClient {
	url := strings.TrimSpace(os.Getenv("EYRIE_PICKER_FAST_SCORER_URL"))
	key := strings.TrimSpace(os.Getenv("EYRIE_PICKER_FAST_SCORER_KEY"))
	if url == "" || key == "" {
		return nil
	}
	model := strings.TrimSpace(os.Getenv("EYRIE_PICKER_FAST_SCORER_MODEL"))
	if model == "" {
		model = defaultFastScorerModel
	}
	return &FastScorerClient{URL: url, Key: key, Model: model, client: &http.Client{Timeout: 30 * time.Second}}
}

type FastChoiceAnswer struct {
	Type          string             `json:"type"`
	Choice        string             `json:"choice"`
	Score         *float64           `json:"score,omitempty"`
	Probabilities map[string]float64 `json:"probabilities"`
	Confidence    float64            `json:"confidence"`
}

func (j *FastScorerClient) Ask(ctx context.Context, state any, questions map[string]any) (map[string]FastChoiceAnswer, CallStat, error) {
	model := j.Model
	if model == "" {
		model = defaultFastScorerModel
	}
	st := CallStat{Model: model}
	b, _ := json.Marshal(map[string]any{"model": model, "state": state, "questions": questions})
	req, err := http.NewRequestWithContext(ctx, "POST", j.URL, bytes.NewReader(b))
	if err != nil {
		return nil, st, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+j.Key)
	t0 := time.Now()
	resp, err := j.client.Do(req)
	st.LatencyMS = time.Since(t0).Milliseconds()
	if err != nil {
		return nil, st, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != 200 {
		return nil, st, fmt.Errorf("fast scorer returned %d%s", resp.StatusCode, safeErrorCode(rb))
	}
	var out struct {
		Model   string                      `json:"model"`
		Answers map[string]FastChoiceAnswer `json:"answers"`
		Usage   struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rb, &out); err != nil {
		return nil, st, fmt.Errorf("parse fast scorer response: %w", err)
	}
	if out.Model != "" && out.Model != model {
		return nil, st, fmt.Errorf("fast scorer answered with another model than the pinned %s", model)
	}
	st.InputTokens, st.OutputTokens = out.Usage.InputTokens, out.Usage.OutputTokens
	cost := float64(out.Usage.InputTokens) * fastScorerUSDPerMTokIn / 1e6
	st.CostUSD = &cost
	return out.Answers, st, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// knownErrorCodes are provider error codes/types that may appear in logs.
// Anything else (including short strings that merely look like
// identifiers, e.g. a key) is dropped (Codex #548 P2).
var knownErrorCodes = map[string]bool{
	"invalid_api_key": true, "authentication_error": true, "permission_error": true,
	"not_found_error": true, "model_not_found": true, "invalid_request_error": true,
	"rate_limit_exceeded": true, "rate_limit_error": true, "rate_limited": true,
	"insufficient_quota": true, "context_length_exceeded": true, "overloaded_error": true,
	"api_error": true, "server_error": true, "timeout": true, "request_too_large": true,
	"400": true, "401": true, "402": true, "403": true, "404": true, "408": true,
	"413": true, "429": true, "500": true, "502": true, "503": true, "504": true, "529": true,
}

// safeErrorCode extracts a provider's error code from an error body if it
// is one of knownErrorCodes, for logs. The body itself is never logged: an
// upstream error can echo the prompt or a credential.
func safeErrorCode(body []byte) string {
	var v struct {
		Error any    `json:"error"`
		Code  any    `json:"code"`
		Type  string `json:"type"`
	}
	if json.Unmarshal(body, &v) != nil {
		return ""
	}
	var pick func(x any) []string
	pick = func(x any) []string {
		switch t := x.(type) {
		case string:
			return []string{t}
		case float64:
			return []string{fmt.Sprintf("%d", int(t))}
		case map[string]any:
			var out []string
			for _, k := range []string{"code", "type", "status"} {
				if c, ok := t[k]; ok {
					out = append(out, pick(c)...)
				}
			}
			return out
		}
		return nil
	}
	for _, c := range append(append(pick(v.Error), pick(v.Code)...), v.Type) {
		if knownErrorCodes[c] {
			return " (" + c + ")"
		}
	}
	return ""
}

var providerStatusRE = regexp.MustCompile(`returned (\d{3})`)

// redactProviderError keeps a provider error's HTTP status and drops its
// text. Transport errors without a status become a fixed message.
func redactProviderError(model string, err error) error {
	if m := providerStatusRE.FindStringSubmatch(err.Error()); m != nil {
		return fmt.Errorf("%s returned %s", model, m[1])
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return fmt.Errorf("%s: %w", model, err)
	}
	return fmt.Errorf("%s: request failed", model)
}
