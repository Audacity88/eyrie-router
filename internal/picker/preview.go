package picker

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
)

// Preview is the fast first answer (about 2-3 s): FastScorer scores each model's
// fit for the task from the same evidence the ranker sees, and code scores
// price, speed and privacy from the catalog, gateway usage and local
// measurements. No reasons and no evidence labels: the page shows it as a
// quick estimate until Recommend's full answer arrives (Dan, 2026-10-07).
func (e *Engine) Preview(ctx context.Context, req Request) (*Response, error) {
	var snap obsSnapshot
	resp, err := e.preview(ctx, req, &snap)
	if err == nil {
		e.project(resp, req, &snap)
	}
	return resp, err
}

func (e *Engine) preview(ctx context.Context, req Request, snap *obsSnapshot) (*Response, error) {
	t0 := time.Now()
	if e.FastScorer == nil {
		return nil, &PreviewUnavailableError{}
	}
	if err := ValidateRequest(&req); err != nil {
		return nil, &RequestError{err}
	}
	var (
		types   []string
		calls   []CallStat
		clsName string
		wg      sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		types, calls, clsName = e.classify(ctx, req)
	}()
	wantLocal := len(req.Surfaces) == 0 || contains(req.Surfaces, "local")
	cat, err := e.loadCatalog(ctx, "", wantLocal)
	wg.Wait()
	if err != nil {
		return nil, err
	}
	if needsTools(types[0]) {
		cat.Offerings = dropToollessCandidates(cat.Offerings)
	}
	resp := &Response{Rankings: map[string][]Pick{}, Conflicts: []Conflict{}, RuledOut: []RuledOut{}, Offerings: map[string]Offering{}}
	for _, p := range RankingKeys {
		resp.Rankings[p] = []Pick{}
	}
	resp.Meta.CatalogUpdated = cat.Updated
	resp.Meta.Model = "fast-scorer:" + defaultFastScorerModel + " (quick estimate)"
	resp.Meta.Classifier = clsName
	resp.Meta.Calls = append(resp.Meta.Calls, calls...)
	resp.Meta.Preview = true
	resp.ReadAs.Types = types

	ix := NewAliasIndex(cat)
	var usage map[string]*ModelUsage
	if e.Usage != nil {
		usage = aggregateUsage(e.Usage.Rows(), ix)
		req.gateway = map[string]bool{}
		for id := range usage {
			req.gateway[id] = true
		}
	}
	survivors, ruled := Filter(cat.Offerings, req)
	resp.RuledOut = append(resp.RuledOut, ruled...)
	survivors, ruled = filterCapability(survivors, requiredCapability(types))
	resp.RuledOut = append(resp.RuledOut, ruled...)
	// Cap local suggestions only after every request and task filter, so
	// excluded suggestions cannot use a host's quota (Codex #364, #387).
	survivors = capLocalCandidates(survivors)
	if len(survivors) == 0 {
		e.finish(resp, t0, 0)
		return resp, nil
	}

	// One offering per model: the one they can use now, on the surface
	// that suits the task.
	reps := newestInFamily(representatives(survivors, req, types), ix)
	models := map[string]string{}
	for _, o := range reps {
		models[o.Model.ID] = o.Model.Name
	}
	sel := selectObservations(e.observationsFor(cat, snap), models, types, req.Audience)

	resp.Meta.Candidates = len(survivors)
	resp.Meta.CandidateModels = len(reps)
	quality, st, err := e.fastScorerQuality(ctx, req, types, reps, sel)
	resp.Meta.Calls = append(resp.Meta.Calls, st)
	if err != nil {
		e.finish(resp, t0, sel.used)
		return nil, fmt.Errorf("fast-scorer scoring: %w", err)
	}
	var cands []Pick
	for _, o := range reps {
		q, ok := quality[o.ID]
		if !ok {
			continue
		}
		cands = append(cands, Pick{
			Offering: o.ID, Status: Status(o, req), Basis: []Basis{},
			Scores: map[string]int{"quality": q, "price": priceScore(o, req), "speed": speedScore(o, usage), "privacy": privacyScore(o)},
		})
	}
	for _, pr := range RankingKeys {
		pool := cands
		if pr == "privacy" {
			pool = nil
			for _, c := range cands {
				if c.Scores["privacy"] >= 4 {
					pool = append(pool, c)
				}
			}
		}
		resp.Rankings[pr] = rankBy(pool, pr)
		for _, p := range resp.Rankings[pr] {
			for _, o := range reps {
				if o.ID == p.Offering {
					resp.Offerings[o.ID] = o
				}
			}
		}
	}
	e.finish(resp, t0, sel.used)
	return resp, nil
}

// representatives keeps one offering per model: ready first, then the
// surface that suits the task (CLI for coding, agent and ops work; the web
// app otherwise), then catalog order.
func representatives(offs []Offering, req Request, types []string) []Offering {
	prefCLI := strings.HasPrefix(types[0], "coding.") || strings.HasPrefix(types[0], "agent.") || strings.HasPrefix(types[0], "ops.")
	surfRank := func(s string) int {
		order := []string{"web", "desktop", "cli", "api", "local"}
		if prefCLI {
			order = []string{"cli", "desktop", "web", "api", "local"}
		}
		for i, x := range order {
			if x == s {
				return i
			}
		}
		return len(order)
	}
	best := map[string]Offering{}
	var order []string
	for _, o := range offs {
		cur, ok := best[o.Model.ID]
		if !ok {
			best[o.Model.ID] = o
			order = append(order, o.Model.ID)
			continue
		}
		a, b := statusRank(Status(o, req)), statusRank(Status(cur, req))
		if a < b || (a == b && surfRank(o.Surface) < surfRank(cur.Surface)) {
			best[o.Model.ID] = o
		}
	}
	out := make([]Offering, 0, len(order))
	for _, id := range order {
		out = append(out, best[id])
	}
	return out
}

// fastScorerQuality asks FastScorer, in one call, how well each model fits the task.
// The state carries the task and a compact evidence digest per model.
func (e *Engine) fastScorerQuality(ctx context.Context, req Request, types []string, reps []Offering, sel selection) (map[string]int, CallStat, error) {
	task := req.Task
	if task == "" && req.FullPrompt != nil {
		task = clip(*req.FullPrompt, 1500)
	}
	digest := map[string][]string{}
	for _, v := range sel.views {
		if len(digest[v.Model]) >= 3 {
			continue
		}
		line := v.Kind + ": " + clip(v.Summary, 120)
		if v.Note != "" {
			line += " (" + clip(v.Note, 120) + ")"
		}
		if v.Outcome != "" && v.Outcome != "unknown" {
			line += " outcome " + v.Outcome
		}
		digest[v.Model] = append(digest[v.Model], line)
	}
	for _, c := range sel.counts {
		digest[c.Model] = append(digest[c.Model], fmt.Sprintf("%s: %d reports, %d success, %d partial, %d failure", c.Type, c.N, c.Success, c.Partial, c.Failure))
	}
	var evidence []string
	qs := map[string]any{}
	keys := map[string]string{}
	for i, o := range reps {
		name := o.Model.Name
		if o.Surface == "local" {
			name += " (local model on " + hostOf(o) + ")"
		}
		if d := digest[o.Model.Name]; len(d) > 0 {
			evidence = append(evidence, name+": "+strings.Join(d, "; "))
		}
		k := fmt.Sprintf("m%d", i)
		keys[k] = o.ID
		qs[k] = map[string]any{
			"type":         "score",
			"instructions": "How good would " + name + " be at this task, judging by the team's evidence and general knowledge?",
			"criteria":     []string{"poor", "weak", "decent", "strong", "best"},
		}
	}
	state := map[string]any{"task": task, "task_types": strings.Join(types, ", "), "team_evidence": evidence}
	ans, st, err := e.FastScorer.Ask(ctx, state, qs)
	st.Purpose = "preview"
	if err != nil {
		return nil, st, err
	}
	out := map[string]int{}
	for k, a := range ans {
		id, ok := keys[k]
		if !ok || a.Score == nil {
			continue
		}
		// FastScorer's 0-4 expected score -> 1-5 dots.
		out[id] = int(math.Max(1, math.Min(5, math.Round(*a.Score+1))))
	}
	if len(out) == 0 {
		return nil, st, errors.New("fast-scorer returned no scores")
	}
	return out, st, nil
}

func hostOf(o Offering) string {
	h, _ := o.Access.Local["host"].(string)
	switch h {
	case "", "laptop":
		return "this laptop"
	case "mini":
		return "the local worker"
	}
	return h
}

// priceScore: 5 = cheapest to use. Local is free; API and gateway use
// follow input $/Mtok (same bands as the ranker prompt); plans follow the
// cheapest plan that includes it (free = 5).
func priceScore(o Offering, req Request) int {
	if o.Surface == "local" || o.Privacy == "local" {
		return 5
	}
	if p := o.Access.Price; p != nil && p.InputUSDPerMTok != nil && (o.Access.API || len(o.Access.Plans) == 0) {
		v := *p.InputUSDPerMTok
		switch {
		case v < 1:
			return 5
		case v < 3:
			return 4
		case v < 6:
			return 3
		case v < 12:
			return 2
		}
		return 1
	}
	if freePlan(o) != "" {
		return 5
	}
	if _, usd := cheapestPaidPlan(o); usd > 0 {
		if usd <= 20 {
			return 3
		}
		return 2
	}
	return 3
}

// speedScore from measured tokens/s: gateway medians for cloud models,
// lane 2's measurement for local ones; 3 when unknown.
func speedScore(o Offering, usage map[string]*ModelUsage) int {
	tps := 0.0
	if o.Surface == "local" {
		if sp, ok := o.Access.Local["speed"].(map[string]any); ok {
			tps, _ = sp["tok_s"].(float64)
		}
	} else if m := usage[o.Model.ID]; m != nil && m.P50TPOT > 0 && m.P50TPOT <= 100 {
		tps = 1000 / m.P50TPOT
	}
	switch {
	case tps == 0:
		return 3
	case tps >= 100:
		return 5
	case tps >= 60:
		return 4
	case tps >= 35:
		return 3
	case tps >= 20:
		return 2
	}
	return 1
}

func privacyScore(o Offering) int {
	if o.Surface != "local" && o.Privacy != "local" {
		return 1
	}
	if hostOf(o) == "this laptop" {
		return 5
	}
	return 4
}

// newestInFamily drops a model when a newer one of the same family
// (catalog ambiguous_aliases: opus 5 -> 5.5, fable 5 -> 5.1) is also
// listed. The full ranker is told the same in prose.
func newestInFamily(reps []Offering, ix *AliasIndex) []Offering {
	present := map[string]bool{}
	for _, o := range reps {
		present[o.Model.ID] = true
	}
	older := map[string]bool{}
	for _, fam := range ix.ambiguous { // newest first
		seenNewer := false
		for _, c := range fam {
			if seenNewer {
				older[c.Model] = true
			}
			if present[c.Model] {
				seenNewer = true
			}
		}
	}
	out := reps[:0]
	for _, o := range reps {
		if !older[o.Model.ID] {
			out = append(out, o)
		}
	}
	return out
}
