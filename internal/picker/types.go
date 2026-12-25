// Package picker answers "I want to ___ using ___, and my priority is ___"
// with ranked model offerings, the reason, and labelled evidence.
//
// Shapes follow docs/picker/README.md (draft 1) and the two JSON Schemas
// next to it. One core (Engine.Recommend) serves the web page, the HTTP
// API and the commander's recommend_model tool.
package picker

import "encoding/json"

// TaskTypes is the fixed v0 task-type list (README section 2).
var TaskTypes = []string{
	"coding.spec", "coding.open", "coding.review", "coding.debug",
	"coding.subagent", "design.ui", "agent.computer-use", "research.long",
	"research.short", "reasoning.programmatic", "writing.long", "writing.edit",
	"data.bulk-generation", "data.extraction", "support.triage",
	"ops.automation", "other",
}

// Surfaces a request may name. "api" exists in the catalog schema; the
// UI offers the first four.
var Surfaces = []string{"web", "desktop", "cli", "api", "local"}

// Priorities are the four scored dimensions; every pick carries a 1-5
// score for each.
var Priorities = []string{"quality", "price", "speed", "privacy"}

// RankingKeys are the rankings every response carries, and the values a
// request's priority may take. "balanced" is computed in code from the
// four scores (see rankBy); it is the default.
var RankingKeys = []string{"balanced", "quality", "price", "speed", "privacy"}

// PlanAPI is the pseudo-plan that stands for pay-per-use API access in the
// "only what I already pay for" filter. Offerings with access.api and no
// subscription plan pass the filter only when the request names it.
const PlanAPI = "API (pay per use)"

// ---- catalog ---------------------------------------------------------

type Catalog struct {
	Updated   string     `json:"updated"`
	Offerings []Offering `json:"offerings"`
	// AmbiguousAliases: bare family names ("opus") -> dated candidates.
	// Entries that are not candidate lists ("_note", "_known_fact") are
	// skipped when the index is built.
	AmbiguousAliases map[string]json.RawMessage `json:"ambiguous_aliases,omitempty"`
}

type Offering struct {
	ID           string   `json:"id"`
	Model        Model    `json:"model"`
	Harness      Harness  `json:"harness"`
	Surface      string   `json:"surface"`
	Access       Access   `json:"access"`
	Limits       Limits   `json:"limits"`
	Capabilities []string `json:"capabilities"`
	Privacy      string   `json:"privacy"`
	Sources      []Source `json:"sources"`
	Updated      string   `json:"updated"`
	// Dispatch says how a pick gets run: by Eyrie, handed off to an app,
	// or by hand. LoadCatalog and mergeLocal normalise it (dispatch.go), so
	// it is never nil after loading and never claims an adapter Eyrie lacks.
	Dispatch *Dispatch `json:"dispatch,omitempty"`
}

// Dispatch modes. See dispatch.go for the rules.
const (
	DispatchEyrie   = "eyrie"
	DispatchHandoff = "handoff"
	DispatchManual  = "manual"
)

type Dispatch struct {
	Mode string `json:"mode"`
	// Adapter names the internal/adapter implementation for mode eyrie.
	Adapter string `json:"adapter,omitempty"`
	Note    string `json:"note,omitempty"`
}

type Model struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Maker    string   `json:"maker"`
	Released *string  `json:"released,omitempty"`
	Aliases  []string `json:"aliases,omitempty"`
}

type Harness struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Kind    string  `json:"kind"`
	Version *string `json:"version,omitempty"`
}

type Access struct {
	Plans []string `json:"plans,omitempty"`
	// PlanPrices: monthly USD per plan in Plans (null = not published).
	PlanPrices map[string]*float64 `json:"plan_prices,omitempty"`
	API        bool                `json:"api"`
	Price      *Price              `json:"price,omitempty"`
	Local      map[string]any      `json:"local,omitempty"`
}

type Price struct {
	InputUSDPerMTok  *float64 `json:"input_usd_per_mtok"`
	OutputUSDPerMTok *float64 `json:"output_usd_per_mtok"`
	PlanUSDMonth     *float64 `json:"plan_usd_month"`
}

type Limits struct {
	ContextTokens   *int    `json:"context_tokens"`
	MaxOutputTokens *int    `json:"max_output_tokens"`
	Notes           *string `json:"notes"`
}

type Source struct {
	URL       string `json:"url"`
	Retrieved string `json:"retrieved"`
	Claim     string `json:"claim,omitempty"`
}

// ---- observations ----------------------------------------------------

type Observation struct {
	ID           string      `json:"id"`
	Kind         string      `json:"kind"`
	Model        *string     `json:"model"`
	ModelRaw     string      `json:"model_raw"`
	Harness      *string     `json:"harness,omitempty"`
	Surface      *string     `json:"surface,omitempty"`
	Task         ObsTask     `json:"task"`
	Outcome      string      `json:"outcome"`
	OutcomeBasis string      `json:"outcome_basis"`
	Note         string      `json:"note,omitempty"`
	Metrics      *ObsMetrics `json:"metrics,omitempty"`
	Source       ObsSource   `json:"source"`
	Visibility   string      `json:"visibility"`
	Extracted    ObsExtract  `json:"extracted"`
	// Setup describes a multi-agent run (observation.schema.json "setup").
	// Absent or null means a single agent.
	Setup *ObsSetup `json:"setup,omitempty"`
}

// ObsSetup: the observed model's role in a multi-model setup, the other
// models it worked with, and a free-form pattern name.
type ObsSetup struct {
	Role    string   `json:"role"`
	With    []string `json:"with,omitempty"`
	Pattern string   `json:"pattern,omitempty"`
}

type ObsTask struct {
	Summary   string   `json:"summary"`
	Types     []string `json:"types"`
	FocusTags []string `json:"focus_tags,omitempty"`
}

type ObsMetrics struct {
	CostUSD   *float64 `json:"cost_usd"`
	CostKind  string   `json:"cost_kind,omitempty"`
	Tokens    *int64   `json:"tokens"`
	DurationS *float64 `json:"duration_s"`
	Turns     *int     `json:"turns"`
}

type ObsSource struct {
	System string  `json:"system"`
	Ref    string  `json:"ref"`
	Author *string `json:"author,omitempty"`
	Date   *string `json:"date"`
}

type ObsExtract struct {
	By         string  `json:"by"`
	At         string  `json:"at"`
	Confidence float64 `json:"confidence"`
}

// ---- API -------------------------------------------------------------

type Request struct {
	Task       string   `json:"task"`
	FullPrompt *string  `json:"full_prompt"`
	Surfaces   []string `json:"surfaces"`
	OnlyPlans  []string `json:"only_plans"`
	// HavePlans: plans the user already pays for. Sets status ("ready")
	// without filtering; only_plans filters. Optional.
	HavePlans []string `json:"have_plans,omitempty"`
	// Ranker: which model writes the full answer (RankerOptions id).
	// Empty = the default.
	Ranker string `json:"ranker,omitempty"`

	// gateway: catalog model ids the team's API Gateway gateway serves
	// (set by the engine from usage data; read by Status for PlanGateway).
	gateway  map[string]bool
	Models   []string `json:"models"`
	Priority string   `json:"priority"`
	Audience string   `json:"audience"`
}

type Response struct {
	ReadAs    ReadAs            `json:"read_as"`
	Rankings  map[string][]Pick `json:"rankings"`
	Conflicts []Conflict        `json:"conflicts"`
	// Offerings: every offering named in rankings, so a client can show
	// names and plans without the catalog (local suggestions appear only
	// here).
	Offerings map[string]Offering `json:"offerings,omitempty"`
	RuledOut  []RuledOut          `json:"ruled_out"`
	Meta      Meta                `json:"meta"`
}

type ReadAs struct {
	Summary string   `json:"summary"`
	Types   []string `json:"types"`
}

type Pick struct {
	Offering string         `json:"offering"`
	Status   string         `json:"status"`
	Why      string         `json:"why"`
	Basis    []Basis        `json:"basis"`
	WatchOut *string        `json:"watch_out"`
	Scores   map[string]int `json:"scores"`
	// TiedWith lists other picks in this ranking that score the same on
	// it (and on quality): the evidence does not separate them, and the
	// page says so instead of implying an order.
	TiedWith []string `json:"tied_with,omitempty"`
}

type Basis struct {
	Kind string   `json:"kind"`
	Text string   `json:"text"`
	Refs []string `json:"refs"`
	Date *string  `json:"date"`
}

type Conflict struct {
	Text string   `json:"text"`
	Refs []string `json:"refs"`
	// Models: catalog model ids the refs are about (set in code), so a
	// client can show the conflict on the card of the model it concerns.
	Models []string `json:"models,omitempty"`
}

type RuledOut struct {
	Offering string `json:"offering"`
	Reason   string `json:"reason"`
}

type Meta struct {
	CatalogUpdated   string     `json:"catalog_updated"`
	ObservationsUsed int        `json:"observations_used"`
	Model            string     `json:"model"`
	GeneratedAt      string     `json:"generated_at"`
	Classifier       string     `json:"classifier,omitempty"`
	Calls            []CallStat `json:"calls,omitempty"`
	// CostUSD is the total, set only when every call was priced.
	CostUSD *float64 `json:"cost_usd"`
	// CostAtLeastUSD: some calls were priced and some weren't; this is the
	// priced part, a lower bound. UnpricedCalls counts the rest.
	CostAtLeastUSD *float64 `json:"cost_at_least_usd,omitempty"`
	UnpricedCalls  int      `json:"unpriced_calls,omitempty"`
	LatencyMS      int64    `json:"latency_ms"`
	Dropped        []string `json:"dropped,omitempty"`
	// Relabelled lists claims whose refs did not check out after the
	// retry; they are kept with kind "judgement".
	Relabelled []string `json:"relabelled,omitempty"`
	// Preview: a quick FastScorer estimate (no reasons); the full answer follows.
	Preview bool `json:"preview,omitempty"`
	// RankerLabel: display name of the model that wrote the answer.
	RankerLabel string `json:"ranker_label,omitempty"`
	// Candidates: how many offerings (and models) the ranker weighed.
	Candidates      int `json:"candidates,omitempty"`
	CandidateModels int `json:"candidate_models,omitempty"`
}

// CallStat records one LLM/FastScorer call made for a request: tokens, cost when
// the provider reports it, and latency.
type CallStat struct {
	Purpose      string   `json:"purpose"`
	Model        string   `json:"model"`
	InputTokens  int      `json:"input_tokens"`
	OutputTokens int      `json:"output_tokens"`
	CostUSD      *float64 `json:"cost_usd"`
	LatencyMS    int64    `json:"latency_ms"`
}
