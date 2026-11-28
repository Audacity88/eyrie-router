package picker

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// rankReply is the ranker's JSON: each candidate assessed once; code
// builds the four rankings from the scores.
type rankReply struct {
	ReadAsSummary string        `json:"read_as_summary"`
	Candidates    []rankPickRaw `json:"candidates"`
	// LocalPick: the best local offering, asked for in its own field
	// because the ranker leaves local options out of candidates when they
	// are weak for the task. Appended to candidates in check.
	LocalPick *rankPickRaw `json:"local_pick"`
	Conflicts []Conflict   `json:"conflicts"`
}

type rankPickRaw struct {
	Offering string         `json:"offering"`
	Why      string         `json:"why"`
	Basis    []Basis        `json:"basis"`
	WatchOut *string        `json:"watch_out"`
	Scores   map[string]int `json:"scores"`
}

type validator struct {
	req       Request
	offerings map[string]Offering
	sel       selection
	urls      map[string]string
	usage     map[string]bool // usage:tfy:<model> refs offered to the ranker
}

// check parses the reply and lists every problem a retry could fix. A nil
// reply means the JSON itself was unusable.
func (v *validator) check(out string) (*rankReply, []string) {
	var r rankReply
	if err := json.Unmarshal([]byte(extractJSON(out)), &r); err != nil {
		return nil, []string{"the reply was not valid JSON: " + err.Error()}
	}
	if r.LocalPick != nil && r.LocalPick.Offering != "" {
		dup := false
		for _, c := range r.Candidates {
			dup = dup || c.Offering == r.LocalPick.Offering
		}
		if !dup {
			r.Candidates = append(r.Candidates, *r.LocalPick)
		}
		r.LocalPick = nil
	}
	var probs []string
	if len(r.Candidates) == 0 {
		probs = append(probs, "candidates is missing or empty")
	}
	for i, p := range r.Candidates {
		for _, e := range v.pickErrors(p) {
			probs = append(probs, fmt.Sprintf("candidates[%d] (%s): %s", i, p.Offering, e))
		}
	}
	for i, c := range r.Conflicts {
		for _, ref := range c.Refs {
			if !v.refExists(ref) {
				probs = append(probs, fmt.Sprintf("conflicts[%d]: ref %q does not exist", i, ref))
			}
		}
	}
	return &r, probs
}

// pickErrors: offering must be a survivor, there must be a why and at
// least one basis, and every non-judgement basis needs refs that exist
// and suit its kind.
func (v *validator) pickErrors(p rankPickRaw) []string {
	errs := v.hardErrors(p)
	for j, b := range p.Basis {
		if e := v.basisError(b); e != "" {
			errs = append(errs, fmt.Sprintf("basis[%d]: %s", j, e))
		}
	}
	return errs
}

// hardErrors are the problems that remove a pick after the retry: an
// offering that does not exist, no reason, no basis. Bad refs are not
// among them; finalize relabels those claims as judgement (Operator,
// 2026-10-07: keep the pick, say honestly that it is the picker's view).
func (v *validator) hardErrors(p rankPickRaw) []string {
	var errs []string
	if _, ok := v.offerings[p.Offering]; !ok {
		errs = append(errs, fmt.Sprintf("offering id %q is not in the list of offerings you may pick from", p.Offering))
	}
	if strings.TrimSpace(p.Why) == "" {
		errs = append(errs, "why is empty")
	}
	if len(p.Basis) == 0 {
		errs = append(errs, "basis is empty")
	}
	return errs
}

func (v *validator) basisError(b Basis) string {
	switch b.Kind {
	case "judgement":
		return ""
	case "team_note", "relayed", "own_data", "team_usage", "benchmark":
	default:
		return fmt.Sprintf("kind %q is not one of team_note, relayed, own_data, team_usage, benchmark, judgement", b.Kind)
	}
	if len(b.Refs) == 0 {
		return b.Kind + " has no refs; a claim without an evidence id must be a judgement"
	}
	for _, ref := range b.Refs {
		if !v.refExists(ref) {
			return fmt.Sprintf("ref %q does not exist", ref)
		}
		if e := v.refSuitsKind(b.Kind, ref); e != "" {
			return e
		}
	}
	return ""
}

func (v *validator) refExists(ref string) bool {
	if _, ok := v.sel.byID[ref]; ok {
		return true
	}
	if v.sel.aggIDs[ref] || v.usage[ref] {
		return true
	}
	_, ok := v.urls[ref]
	return ok
}

// refSuitsKind enforces the labels: a team note cites what a teammate
// shared; own data cites the user's private evidence; a benchmark cites a
// benchmark item or a catalog source URL.
func (v *validator) refSuitsKind(kind, ref string) string {
	o, isObs := v.sel.byID[ref]
	switch kind {
	case "team_note":
		if !isObs || o.Kind == "benchmark" || o.Visibility == "private" {
			return fmt.Sprintf("team_note ref %q is not a teammate's shared note or session", ref)
		}
		if Relayed(o) {
			return fmt.Sprintf("ref %q is relayed (a teammate passing on someone else's claim): use kind relayed", ref)
		}
	case "relayed":
		if !isObs || !Relayed(o) {
			return fmt.Sprintf("relayed ref %q is not a relayed item", ref)
		}
	case "own_data":
		if !(v.sel.aggIDs[ref] || (isObs && o.Visibility == "private")) {
			return fmt.Sprintf("own_data ref %q is not the user's own usage", ref)
		}
	case "team_usage":
		if !v.usage[ref] {
			return fmt.Sprintf("team_usage ref %q is not a gateway usage id", ref)
		}
	case "benchmark":
		if _, isURL := v.urls[ref]; !isURL && !(isObs && o.Kind == "benchmark" && !Relayed(o)) {
			return fmt.Sprintf("benchmark ref %q is not a sourced benchmark item or source URL (relayed benchmarks are kind relayed)", ref)
		}
	}
	return ""
}

// finalize keeps valid picks (dropping any still invalid after the
// retry), fills status, dates and clamped scores in code, caps each
// ranking at 3, and keeps conflicts with at least one valid ref.
func (v *validator) finalize(r *rankReply) (*Response, []string, []string) {
	out := &Response{Rankings: map[string][]Pick{}, Conflicts: []Conflict{}}
	var dropped, relabelled []string
	var cands []Pick
	seen := map[string]bool{}
	for _, p := range r.Candidates {
		if errs := v.hardErrors(p); len(errs) > 0 {
			dropped = append(dropped, fmt.Sprintf("candidate %s: %s", p.Offering, strings.Join(errs, "; ")))
			continue
		}
		if seen[p.Offering] {
			continue
		}
		seen[p.Offering] = true
		cands = append(cands, Pick{
			Offering: p.Offering,
			Status:   Status(v.offerings[p.Offering], v.req),
			Why:      strings.TrimSpace(p.Why),
			Basis:    v.cleanBasis(p.Offering, p.Basis, &relabelled),
			WatchOut: nonEmpty(p.WatchOut),
			Scores:   clampScores(p.Scores),
		})
	}
	for _, pr := range RankingKeys {
		pool := cands
		if pr == "privacy" {
			// Only options that keep data on the user's machines. Ranking
			// cloud options by privacy just repeats the quality order.
			pool = nil
			for _, c := range cands {
				if c.Scores["privacy"] >= 4 {
					pool = append(pool, c)
				}
			}
		}
		out.Rankings[pr] = rankBy(pool, pr)
	}
	for _, c := range r.Conflicts {
		var refs []string
		for _, ref := range c.Refs {
			if v.refExists(ref) {
				refs = append(refs, ref)
			}
		}
		if len(refs) == 0 || strings.TrimSpace(c.Text) == "" {
			dropped = append(dropped, "conflict without valid refs: "+truncate(c.Text, 80))
			continue
		}
		if !v.realConflict(refs) {
			dropped = append(dropped, "conflict whose evidence does not disagree on one task type: "+truncate(c.Text, 80))
			continue
		}
		out.Conflicts = append(out.Conflicts, Conflict{Text: strings.TrimSpace(c.Text), Refs: refs})
	}
	return out, dropped, relabelled
}

// cleanBasis sets each basis date from its evidence (code, not the model),
// strips unknown refs from judgements, and relabels as judgement any claim
// whose refs are missing, unknown or of the wrong kind for its label.
func (v *validator) cleanBasis(offering string, in []Basis, relabelled *[]string) []Basis {
	out := make([]Basis, 0, len(in))
	for _, b := range in {
		if e := v.basisError(b); e != "" {
			*relabelled = append(*relabelled, fmt.Sprintf("%s: %s claim relabelled as judgement (%s): %s", offering, b.Kind, e, truncate(b.Text, 80)))
			out = append(out, Basis{Kind: "judgement", Text: strings.TrimSpace(b.Text), Refs: []string{}})
			continue
		}
		nb := Basis{Kind: b.Kind, Text: strings.TrimSpace(b.Text), Refs: []string{}}
		var date string
		for _, ref := range b.Refs {
			if !v.refExists(ref) {
				continue
			}
			nb.Refs = append(nb.Refs, ref)
			d := ""
			if o, ok := v.sel.byID[ref]; ok {
				d = deref(o.Source.Date)
			} else if u, ok := v.urls[ref]; ok {
				d = u
			}
			if d > date {
				date = d
			}
		}
		if date != "" {
			nb.Date = &date
		}
		out = append(out, nb)
	}
	return out
}

func clampScores(in map[string]int) map[string]int {
	out := map[string]int{}
	for _, p := range Priorities {
		s := in[p]
		if s < 1 {
			s = 1
		}
		if s > 5 {
			s = 5
		}
		out[p] = s
	}
	return out
}

func nonEmpty(s *string) *string {
	if s == nil || strings.TrimSpace(*s) == "" || strings.EqualFold(strings.TrimSpace(*s), "null") {
		return nil
	}
	t := strings.TrimSpace(*s)
	return &t
}

// balancedScore weights quality three times price and speed. Privacy is
// left out: it is near-binary (cloud vs local), and counting it would push
// weak local models up for every task. It still breaks ties.
func balancedScore(p Pick) int {
	return 3*p.Scores["quality"] + p.Scores["price"] + p.Scores["speed"]
}

// rankBy orders candidates for one priority: its score, then quality,
// then the ranker's own order. Top 3.
func rankBy(cands []Pick, pr string) []Pick {
	idx := make([]int, len(cands))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		ca, cb := cands[idx[a]], cands[idx[b]]
		if pr == "balanced" {
			if x, y := balancedScore(ca), balancedScore(cb); x != y {
				return x > y
			}
			if ca.Scores["privacy"] != cb.Scores["privacy"] {
				return ca.Scores["privacy"] > cb.Scores["privacy"]
			}
			if r1, r2 := statusRank(ca.Status), statusRank(cb.Status); r1 != r2 {
				return r1 < r2 // tied: the one they can use now first
			}
		}
		if ca.Scores[pr] != cb.Scores[pr] {
			return ca.Scores[pr] > cb.Scores[pr]
		}
		if ca.Scores["quality"] != cb.Scores["quality"] {
			return ca.Scores["quality"] > cb.Scores["quality"]
		}
		// Tied: show the one they can use now first (still marked tied).
		return statusRank(ca.Status) < statusRank(cb.Status)
	})
	key := func(p Pick) [2]int {
		if pr == "balanced" {
			return [2]int{balancedScore(p), p.Scores["privacy"]}
		}
		return [2]int{p.Scores[pr], p.Scores["quality"]}
	}
	out := []Pick{}
	for _, i := range idx {
		if len(out) == 3 {
			break
		}
		p := cands[i]
		p.TiedWith = nil // per ranking; cands are shared across rankings
		out = append(out, p)
	}
	for i := range out {
		for j := range out {
			if i != j && key(out[i]) == key(out[j]) {
				out[i].TiedWith = append(out[i].TiedWith, out[j].Offering)
			}
		}
	}
	return out
}

// realConflict checks, in code, that the cited evidence can disagree:
// two refs share a task type and either name different models, or name
// one model with a success on one side and a failure/partial on the
// other. The ranker tends to call "general praise for X beside specific
// praise for Y" a conflict; this drops those.
func (v *validator) realConflict(refs []string) bool {
	type side struct {
		model     string
		good, bad bool // has a success; has a failure/abandoned
		types     []string
	}
	isBad := func(o string) bool { return o == "failure" || o == "abandoned" }
	var sides []side
	for _, ref := range refs {
		if o, ok := v.sel.byID[ref]; ok && o.Model != nil {
			if o.Kind == "benchmark" {
				continue // scores rank models; they do not disagree with each other
			}
			sides = append(sides, side{*o.Model, o.Outcome == "success", isBad(o.Outcome), o.Task.Types})
			continue
		}
		if c, ok := v.sel.aggCounts[ref]; ok {
			// agg:private:<model>:<type>
			parts := strings.SplitN(strings.TrimPrefix(ref, "agg:private:"), ":", 2)
			if len(parts) == 2 {
				sd := side{parts[0], c[0] > 0, c[2] > 0, []string{parts[1]}}
				if sd.good && sd.bad {
					return true // one aggregate with successes and failures
				}
				sides = append(sides, sd)
			}
		}
	}
	for i := range sides {
		for j := i + 1; j < len(sides); j++ {
			a, b := sides[i], sides[j]
			if !overlap(a.types, b.types) {
				continue
			}
			if a.model != b.model || (a.good && b.bad) || (a.bad && b.good) {
				return true
			}
		}
	}
	return false
}

func overlap(a, b []string) bool {
	for _, x := range a {
		if contains(b, x) {
			return true
		}
	}
	return false
}

func statusRank(s string) int {
	switch s {
	case "ready":
		return 0
	case "needs_setup":
		return 1
	case "unavailable":
		return 3 // after needs_plan (2): can't run now, nothing to buy or install
	}
	return 2
}
