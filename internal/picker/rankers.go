package picker

import (
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/Audacity88/eyrie-router/internal/config"
)

// RankerOption is a model the page may choose to write the full answer.
// All go through OpenRouter (Operator, 2026-10-07: Gemini stays the default,
// people may switch).
type RankerOption struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Note      string `json:"note"`
	Model     string `json:"-"`
	Reasoning string `json:"-"` // OpenRouter reasoning effort, "" = provider default
	JSONMode  bool   `json:"-"`
}

// RankerOptions, default first. Measured 2026-10-07 on one design task,
// all five at once: Gemini, Luna, Haiku 25-35 s cold; Sonnet 24 s;
// Opus 31 s. Warm, Gemini answers in 10-15 s.
var RankerOptions = []RankerOption{
	{ID: "gemini-flash", Label: "Gemini 3.8 Flash", Note: "default · fastest", Model: "google/gemini-3.8-flash", Reasoning: "low"},
	{ID: "gpt-luna", Label: "GPT-6 Luna", Note: "cheapest", Model: "openai/gpt-6-luna", Reasoning: "minimal"},
	{ID: "haiku", Label: "Claude Haiku 4.5", Note: "fast", Model: "anthropic/claude-haiku-4.5", JSONMode: true},
	{ID: "sonnet", Label: "Claude Sonnet 5.5", Note: "careful · slower", Model: "anthropic/claude-sonnet-5.5", Reasoning: "low"},
	{ID: "opus", Label: "Claude Opus 5.5", Note: "most thorough · slowest", Model: "anthropic/claude-opus-5.5", Reasoning: "low"},
}

// DefaultRankerID is used when a request names none.
const DefaultRankerID = "gemini-flash"

func rankerOption(id string) (RankerOption, bool) {
	for _, o := range RankerOptions {
		if o.ID == id {
			return o, true
		}
	}
	return RankerOption{}, false
}

// rankerPool builds and keeps one LLM per option.
type rankerPool struct {
	key string
	mu  sync.Mutex
	m   map[string]LLM
}

// newRankerPool returns nil unless the ranker runs on OpenRouter with no
// EYRIE_PICKER_MODEL override (a pinned model means no choice).
func newRankerPool(vault *config.KeyVault) *rankerPool {
	if vault == nil {
		vault = config.GetKeyVault()
	}
	if strings.TrimSpace(os.Getenv("EYRIE_PICKER_MODEL")) != "" {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("EYRIE_COMMANDER_PROVIDER"))) {
	case "", "openrouter":
	default:
		return nil
	}
	key := vault.Get("openrouter")
	if key == "" {
		return nil
	}
	return &rankerPool{key: key, m: map[string]LLM{}}
}

func (p *rankerPool) get(id string) (LLM, error) {
	opt, ok := rankerOption(id)
	if !ok {
		return nil, fmt.Errorf("unknown ranker %q", id)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if l, ok := p.m[id]; ok {
		return l, nil
	}
	extra := map[string]any{"usage": map[string]any{"include": true}}
	if opt.Reasoning != "" {
		extra["reasoning"] = map[string]any{"effort": opt.Reasoning}
	}
	if opt.JSONMode {
		extra["response_format"] = map[string]any{"type": "json_object"}
	}
	l := newCompatLLM("https://openrouter.ai/api/v1", p.key, opt.Model, extra)
	p.m[id] = l
	return l, nil
}

// Rankers lists the choices the page may offer (empty when the ranker is
// pinned by environment).
func (e *Engine) Rankers() []RankerOption {
	if e.rankers == nil {
		return nil
	}
	return RankerOptions
}

// rankerFor returns the LLM for a request: its chosen ranker when choice
// is available, else the engine's ranker.
func (e *Engine) rankerFor(id string) (LLM, string, error) {
	if e.rankers == nil || id == "" {
		if e.Ranker == nil {
			return nil, "", fmt.Errorf("%w: %v", ErrRankerUnavailable, e.RankerErr)
		}
		label := e.Ranker.ModelName()
		if e.rankers != nil {
			if o, ok := rankerOption(DefaultRankerID); ok && o.Model == label {
				label = o.Label
			}
		}
		return e.Ranker, label, nil
	}
	l, err := e.rankers.get(id)
	if err != nil {
		return nil, "", err
	}
	o, _ := rankerOption(id)
	return l, o.Label, nil
}
