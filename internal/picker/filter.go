package picker

import (
	"fmt"
	"sort"
	"strings"
)

// ValidateRequest normalises a request in place and returns an error a
// handler can report as 400.
func ValidateRequest(r *Request) error {
	r.Task = strings.TrimSpace(r.Task)
	if r.FullPrompt != nil {
		fp := strings.TrimSpace(*r.FullPrompt)
		if fp == "" {
			r.FullPrompt = nil
		} else {
			r.FullPrompt = &fp
		}
	}
	if r.Task == "" && r.FullPrompt == nil {
		return fmt.Errorf("task or full_prompt is required")
	}
	if len(r.Task) > 4000 {
		return fmt.Errorf("task is longer than 4000 characters; use full_prompt")
	}
	if r.FullPrompt != nil && len(*r.FullPrompt) > 200_000 {
		return fmt.Errorf("full_prompt is longer than 200000 characters")
	}
	if r.Priority == "" {
		r.Priority = "balanced"
	}
	if r.Ranker != "" {
		if _, ok := rankerOption(r.Ranker); !ok {
			return fmt.Errorf("ranker must be one of the listed options, got %q", r.Ranker)
		}
	}
	if !contains(RankingKeys, r.Priority) {
		return fmt.Errorf("priority must be one of %s", strings.Join(RankingKeys, ", "))
	}
	if r.Audience == "" {
		r.Audience = "team"
	}
	if r.Audience != "team" && r.Audience != "operator" {
		return fmt.Errorf("audience must be team or operator")
	}
	for _, s := range r.Surfaces {
		if !contains(Surfaces, s) {
			return fmt.Errorf("unknown surface %q (allowed: %s)", s, strings.Join(Surfaces, ", "))
		}
	}
	if r.Models != nil && len(r.Models) == 0 {
		return fmt.Errorf("models is an empty list; use null for all models")
	}
	return nil
}

// Filter applies the request's surface, plan and model constraints in
// code. Every offering lands in exactly one of the two results.
func Filter(offs []Offering, r Request) (keep []Offering, out []RuledOut) {
	for _, o := range offs {
		if reason := ruleOut(o, r); reason != "" {
			out = append(out, RuledOut{Offering: o.ID, Reason: reason})
			continue
		}
		keep = append(keep, o)
	}
	return keep, out
}

func ruleOut(o Offering, r Request) string {
	if len(r.Surfaces) > 0 && !contains(r.Surfaces, o.Surface) {
		return fmt.Sprintf("not available on the surfaces you chose (this one is %s)", surfaceLabel(o.Surface))
	}
	if r.Models != nil && !contains(r.Models, o.Model.ID) {
		return "you left this model out"
	}
	if r.OnlyPlans != nil && !passesPlansFor(o, r) {
		switch {
		case len(o.Access.Plans) > 0:
			return "needs " + orList(o.Access.Plans) + ", which you did not list"
		case o.Access.API:
			return "pay-per-use API; you asked for only what you already pay for"
		}
		return "not covered by the plans you listed"
	}
	return ""
}

// passesPlans: local and free offerings always pass; plan offerings pass
// when one of their plans is listed; API-only offerings pass when PlanAPI
// is listed.
func passesPlans(o Offering, plans []string) bool {
	if o.Surface == "local" || o.Privacy == "local" {
		return true
	}
	for _, p := range o.Access.Plans {
		if contains(plans, p) {
			return true
		}
	}
	if len(o.Access.Plans) == 0 {
		if o.Access.API {
			return contains(plans, PlanAPI)
		}
		return true // free
	}
	return false
}

// Status is decided in code from the catalog and the request, never by
// the ranking model. A plan the user has (have_plans or only_plans), or a
// free plan, makes a plan offering ready; installed local models are ready.
func Status(o Offering, r Request) string {
	if o.Surface == "local" || o.Privacy == "local" {
		inst, _ := o.Access.Local["installed"].(bool)
		health, _ := o.Access.Local["health"].(string)
		switch {
		case inst && (health == "" || health == "healthy"):
			return "ready"
		case inst:
			// Installed but its route is down or the host is unreachable:
			// nothing to set up, it just can't run now.
			return "unavailable"
		}
		return "needs_setup"
	}
	have := append(append([]string{}, r.HavePlans...), r.OnlyPlans...)
	if o.Access.API && r.gateway[o.Model.ID] && contains(have, PlanTFY) {
		return "ready"
	}
	if len(o.Access.Plans) > 0 {
		for _, p := range o.Access.Plans {
			if contains(have, p) {
				return "ready"
			}
		}
		if freePlan(o) != "" {
			return "ready"
		}
		if o.Access.API && contains(have, PlanAPI) {
			return "ready"
		}
		return "needs_plan"
	}
	if o.Access.API {
		if contains(have, PlanAPI) {
			return "ready"
		}
		return "needs_setup"
	}
	return "ready"
}

// freePlan returns the name of a $0 plan that includes the offering, or "".
func freePlan(o Offering) string {
	for _, p := range o.Access.Plans {
		if v, ok := o.Access.PlanPrices[p]; ok && v != nil && *v == 0 {
			return p
		}
	}
	return ""
}

// cheapestPaidPlan returns the lowest-priced paid plan with a published
// price, for "needs ..." labels.
func cheapestPaidPlan(o Offering) (string, float64) {
	best, bestP := "", 0.0
	for _, p := range o.Access.Plans {
		v, ok := o.Access.PlanPrices[p]
		if !ok || v == nil || *v == 0 {
			continue
		}
		if best == "" || *v < bestP {
			best, bestP = p, *v
		}
	}
	return best, bestP
}

// plansText lists plans with their monthly price for the ranker.
func plansText(o Offering) string {
	var parts []string
	for _, p := range o.Access.Plans {
		if v, ok := o.Access.PlanPrices[p]; ok && v != nil {
			parts = append(parts, fmt.Sprintf("%s ($%g/mo)", p, *v))
		} else {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, ", ")
}

// requiredCapability returns a capability the top task type cannot do
// without, or "".
func requiredCapability(types []string) string {
	if len(types) > 0 && types[0] == "agent.computer-use" {
		return "computer_use"
	}
	return ""
}

// filterCapability rules out offerings lacking cap, unless that would
// leave nothing (then the ranking explains the gap instead).
func filterCapability(offs []Offering, cap string) ([]Offering, []RuledOut) {
	if cap == "" {
		return offs, nil
	}
	var keep []Offering
	var out []RuledOut
	for _, o := range offs {
		if contains(o.Capabilities, cap) {
			keep = append(keep, o)
		} else {
			out = append(out, RuledOut{Offering: o.ID, Reason: "the catalog lists no " + strings.ReplaceAll(cap, "_", " ") + " for this one"})
		}
	}
	if len(keep) == 0 {
		return offs, nil
	}
	return keep, out
}

func surfaceLabel(s string) string {
	switch s {
	case "web":
		return "a website"
	case "desktop":
		return "a desktop app"
	case "cli":
		return "a CLI / coding agent"
	case "api":
		return "an API"
	case "local":
		return "on your machine"
	}
	return s
}

func orList(xs []string) string {
	if len(xs) == 1 {
		return "a " + xs[0] + " plan"
	}
	return "a " + strings.Join(xs[:len(xs)-1], ", ") + " or " + xs[len(xs)-1] + " plan"
}

// ---- observation selection ------------------------------------------

// MaxObservationsInPrompt caps the quotable evidence sent to the ranker;
// MaxPerModel keeps one much-discussed model from filling it.
// Benchmarks have their own caps.
var (
	MaxObservationsInPrompt = 40
	MaxPerModel             = 6
	MaxBenchmarksInPrompt   = 16
	MaxBenchmarksPerModel   = 3
)

// Relayed reports whether an observation is a teammate passing on someone
// else's claim (lane 5 origin tags): news, or a benchmark they read about.
func Relayed(o Observation) bool {
	for _, t := range o.Task.FocusTags {
		if t == "origin:relayed_news" || t == "origin:relayed_benchmark" {
			return true
		}
	}
	return false
}

type obsView struct {
	ID, Model, Kind, Outcome, OutcomeBasis, Who, Date, Summary, Note string
	Types                                                            []string
	Confidence                                                       float64
}

type aggView struct{ ID, Text string }

type countView struct {
	Model, Type                         string
	N, Success, Partial, Failure, Other int
}

type selection struct {
	views     []obsView
	aggs      []aggView
	counts    []countView
	byID      map[string]Observation // quotable observations sent
	aggIDs    map[string]bool
	aggCounts map[string][3]int // agg id -> success, partial, failure
	private   map[string]bool   // private observation ids sent with text (audience operator)
	used      int               // observations that informed the prompt (sent + aggregated)
	// aggConflicts: private aggregates with both successes and failures.
	aggConflicts []Conflict
}

// quotable reports whether an observation's text may be shown to the
// audience (README section 2: team site quotes team + public only;
// private shows as counts).
func quotable(o Observation, audience string) bool {
	if audience == "operator" {
		return true
	}
	return o.Visibility == "team" || o.Visibility == "public"
}

// selectObservations picks evidence for the surviving models and the
// classified types. Matching types first, then general ("other") items;
// within a group: higher confidence, explicit outcomes, newer.
func selectObservations(all []Observation, models map[string]string, types []string, audience string) selection {
	sel := selection{byID: map[string]Observation{}, aggIDs: map[string]bool{}, aggCounts: map[string][3]int{}, private: map[string]bool{}}
	var cands, benches []cand
	type ck struct{ m, t string }
	counts := map[ck]*countView{}
	type agg struct {
		model, typ string
		n, s, p, f int
	}
	aggs := map[ck]*agg{}
	for _, o := range all {
		if o.Model == nil {
			continue
		}
		name, ok := models[*o.Model]
		if !ok {
			continue
		}
		matched := ""
		for _, t := range o.Task.Types {
			if contains(types, t) {
				matched = t
				break
			}
		}
		general := matched == "" && contains(o.Task.Types, "other")
		if matched == "" && !general {
			continue
		}
		key := matched
		if key == "" {
			key = "other"
		}
		if o.Kind == "benchmark" {
			// A benchmark's text goes to the prompt as is, so it obeys the
			// same visibility rule as notes (Codex #420 P1). A private
			// benchmark is not sent at all: it has no outcome to count.
			if matched != "" && quotable(o, audience) { // general benchmarks say nothing about this task
				benches = append(benches, cand{o, true})
			}
			continue
		}
		c := counts[ck{name, key}]
		if c == nil {
			c = &countView{Model: name, Type: key}
			counts[ck{name, key}] = c
		}
		c.N++
		switch o.Outcome {
		case "success":
			c.Success++
		case "partial":
			c.Partial++
		case "failure":
			c.Failure++
		default:
			c.Other++
		}
		if quotable(o, audience) {
			cands = append(cands, cand{o, matched != ""})
			continue
		}
		a := aggs[ck{*o.Model, key}]
		if a == nil {
			a = &agg{model: *o.Model, typ: key}
			aggs[ck{*o.Model, key}] = a
		}
		a.n++
		switch o.Outcome {
		case "success":
			a.s++
		case "partial":
			a.p++
		case "failure":
			a.f++
		}
		sel.used++
	}
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.match != b.match {
			return a.match
		}
		if ra, rb := Relayed(a.o), Relayed(b.o); ra != rb {
			return rb // first-hand before relayed
		}
		if a.o.Extracted.Confidence != b.o.Extracted.Confidence {
			return a.o.Extracted.Confidence > b.o.Extracted.Confidence
		}
		ae, be := a.o.OutcomeBasis == "explicit", b.o.OutcomeBasis == "explicit"
		if ae != be {
			return ae
		}
		return deref(a.o.Source.Date) > deref(b.o.Source.Date)
	})
	perModel := map[string]int{}
	var picked []Observation
	for _, c := range cands {
		if len(picked) >= MaxObservationsInPrompt {
			break
		}
		if perModel[*c.o.Model] >= MaxPerModel {
			continue
		}
		perModel[*c.o.Model]++
		picked = append(picked, c.o)
	}
	picked = append(picked, pickBenchmarks(benches)...)
	for _, o := range picked {
		who := o.Source.System
		if o.Source.Author != nil && *o.Source.Author != "" {
			who = *o.Source.Author + " (" + o.Source.System + ")"
		}
		sel.views = append(sel.views, obsView{
			ID: o.ID, Model: models[*o.Model], Kind: viewKind(o), Outcome: o.Outcome, OutcomeBasis: o.OutcomeBasis,
			Who: who, Date: deref(o.Source.Date), Summary: o.Task.Summary, Note: o.Note,
			Types: o.Task.Types, Confidence: o.Extracted.Confidence,
		})
		sel.byID[o.ID] = o
		if o.Visibility == "private" {
			sel.private[o.ID] = true
		}
		sel.used++
	}
	for _, a := range aggs {
		id := "agg:private:" + a.model + ":" + a.typ
		sel.aggIDs[id] = true
		sel.aggCounts[id] = [3]int{a.s, a.p, a.f}
		sel.aggs = append(sel.aggs, aggView{ID: id, Text: fmt.Sprintf("%s on %s: %d private sessions/notes, %d success, %d partial, %d failure",
			models[a.model], a.typ, a.n, a.s, a.p, a.f)})
		if a.s > 0 && a.f > 0 && contains(types, a.typ) {
			sel.aggConflicts = append(sel.aggConflicts, Conflict{
				Text: fmt.Sprintf("Mixed results in your own use of %s on %s: %d success, %d failure.", models[a.model], a.typ, a.s, a.f),
				Refs: []string{id},
			})
		}
	}
	sort.Slice(sel.aggConflicts, func(i, j int) bool { return sel.aggConflicts[i].Text < sel.aggConflicts[j].Text })
	sort.Slice(sel.aggs, func(i, j int) bool { return sel.aggs[i].ID < sel.aggs[j].ID })
	for _, c := range counts {
		sel.counts = append(sel.counts, *c)
	}
	sort.Slice(sel.counts, func(i, j int) bool {
		if sel.counts[i].Model != sel.counts[j].Model {
			return sel.counts[i].Model < sel.counts[j].Model
		}
		return sel.counts[i].Type < sel.counts[j].Type
	})
	return sel
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

type cand struct {
	o     Observation
	match bool
}

// pickBenchmarks keeps one score per model and metric, independent
// sources first, at most MaxBenchmarksPerModel per model.
func pickBenchmarks(in []cand) []Observation {
	sort.SliceStable(in, func(i, j int) bool {
		return in[i].o.Extracted.Confidence > in[j].o.Extracted.Confidence
	})
	seen := map[string]bool{}
	perModel := map[string]int{}
	var out []Observation
	for _, c := range in {
		o := c.o
		k := *o.Model + "|" + o.Task.Summary // summary = metric name
		if seen[k] || perModel[*o.Model] >= MaxBenchmarksPerModel {
			continue
		}
		seen[k] = true
		perModel[*o.Model]++
		out = append(out, o)
		if len(out) >= MaxBenchmarksInPrompt {
			break
		}
	}
	return out
}

// passesPlansFor adds the team gateway to passesPlans: an API-capable
// offering of a model the gateway serves passes when PlanTFY is listed.
func passesPlansFor(o Offering, r Request) bool {
	if o.Access.API && r.gateway[o.Model.ID] && contains(r.OnlyPlans, PlanTFY) {
		return true
	}
	return passesPlans(o, r.OnlyPlans)
}

// viewKind is the kind the ranker sees: relayed items say so.
func viewKind(o Observation) string {
	if Relayed(o) {
		return "relayed " + o.Kind + " (a teammate passing on someone else's claim; cite as relayed)"
	}
	return o.Kind
}
