package picker

import (
	"regexp"
	"strings"
)

// Team-audience output gate (PK-D6).
//
// Input filtering already keeps private observation text away from the
// ranker for audience "team" (quotable, selectObservations: private
// evidence reaches the prompt only as counts). This is the output side, one
// projection every response passes through (Engine.finish), so whatever the
// ranker writes, and whatever local inventory adds, a team-audience response
// carries only:
//
//   - refs to team/public observations, benchmarks, catalog source URLs,
//     gateway usage ids and the private *aggregates* (counts, no text);
//     a raw private observation id is removed;
//   - basis text from the ranker only when the basis isn't own_data (own_data
//     text becomes the aggregate's count line, which the code wrote, not
//     the ranker);
//   - local offerings without machine details: base_url, route, served_id,
//     mode and health error text are dropped (health keeps healthy or
//     unhealthy);
//   - validator notes (meta.dropped, meta.relabelled) reduced to a count: they
//     quote the ranker's text and refs;
//   - no ranker text (read_as.summary, why, watch_out, basis, conflicts)
//     that quotes a private note or summary verbatim, names a private
//     observation's id or source ref/link, or contains a private-scheme id
//     (zeroclaw-acp:..., codex-sessions:..., ...). The private observations
//     are the ones the request itself loaded (Engine.project).
//
// Audience "operator" passes through unchanged: it is Operator's own view.
//
// Limits, stated: a paraphrase of a private note isn't detectable by text
// matching. The real guard against that is that the ranker never sees
// private text for a team audience; this gate is the second layer.

// localPublicKeys are the access.local fields a team audience may see.
var localPublicKeys = map[string]bool{
	"runtime": true, "host": true, "installed": true, "health": true,
	"served_quant": true, "quantization": true, "speed": true, "fit": true,
}

// ProjectForAudience applies the team-audience rules to resp in place.
// private holds the private observations that were loaded for this request
// (used only to detect verbatim quotes); it may be nil.
func ProjectForAudience(resp *Response, audience string, private []Observation) {
	if resp == nil || audience == "operator" {
		return
	}
	g := newPrivateGate(private)
	// Every free-text field the ranker writes goes through g.leaks: the
	// summary, why, watch_out, basis text and conflict text (Codex #405).
	if g.leaks(resp.ReadAs.Summary) {
		resp.ReadAs.Summary = "(summary withheld: it quoted private notes)"
	}
	for key, picks := range resp.Rankings {
		out := picks[:0]
		for _, p := range picks {
			p.Basis = projectBasis(p.Basis, g)
			if g.leaks(p.Why) {
				p.Why = "(reason withheld: it quoted private notes)"
			}
			if p.WatchOut != nil && g.leaks(*p.WatchOut) {
				p.WatchOut = nil
			}
			kept := p.Basis[:0]
			for _, b := range p.Basis {
				if !g.leaks(b.Text) {
					kept = append(kept, b)
				}
			}
			p.Basis = kept
			out = append(out, p)
		}
		resp.Rankings[key] = out
	}
	conf := resp.Conflicts[:0]
	for _, c := range resp.Conflicts {
		c.Refs = g.publicRefs(c.Refs)
		if len(c.Refs) == 0 || g.leaks(c.Text) {
			continue
		}
		conf = append(conf, c)
	}
	resp.Conflicts = conf
	for id, o := range resp.Offerings {
		resp.Offerings[id] = ProjectOffering(o)
	}
	// The validator's notes quote the ranker's text and refs (for debugging);
	// a team view keeps only how many there were, which is all the page shows.
	resp.Meta.Dropped = countOnly(resp.Meta.Dropped, "unsupported pick or conflict dropped")
	resp.Meta.Relabelled = countOnly(resp.Meta.Relabelled, "claim relabelled as judgement")
}

func countOnly(notes []string, what string) []string {
	out := make([]string, len(notes))
	for i := range notes {
		out[i] = what
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ProjectOffering strips machine details from a local offering (team view).
func ProjectOffering(o Offering) Offering {
	if o.Access.Local == nil {
		return o
	}
	l := map[string]any{}
	for k, v := range o.Access.Local {
		if !localPublicKeys[k] {
			continue
		}
		if k == "health" {
			if s, _ := v.(string); s != "healthy" && s != "" {
				v = "unhealthy"
			}
		}
		l[k] = v
	}
	o.Access.Local = l
	return o
}

func projectBasis(in []Basis, g privateGate) []Basis {
	out := make([]Basis, 0, len(in))
	for _, b := range in {
		b.Refs = g.publicRefs(b.Refs)
		if b.Kind == "own_data" {
			// The ranker's wording about private use is replaced; the counts
			// it cited remain via the aggregate refs.
			b.Text = "From the user's own usage (counts only)."
			if len(b.Refs) == 0 {
				continue
			}
		}
		out = append(out, b)
	}
	return out
}

// privateRefPrefixes are the id schemes of Operator's own sessions (README §2;
// tools/picker-evidence/own). Aggregates (agg:private:...) are counts and
// stay.
var privateRefPrefixes = []string{"zeroclaw-acp:", "zeroclaw-ledger:", "codex-sessions:", "claude-code:", "own:"}

// publicRefs drops refs in a private scheme and refs that are a known
// private observation's id or source ref, whatever their scheme (Codex
// #420 P1: a private benchmark with an external source id). Aggregates stay.
func (g privateGate) publicRefs(refs []string) []string {
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		if isPrivateRef(r) || g.exact[strings.ToLower(strings.TrimSpace(r))] {
			continue
		}
		out = append(out, r)
	}
	return out
}

func isPrivateRef(r string) bool {
	for _, p := range privateRefPrefixes {
		if strings.HasPrefix(r, p) {
			return true
		}
	}
	return false
}

var wordRE = regexp.MustCompile(`[A-Za-z0-9']+`)

// privatePhrases returns runs of 6 consecutive words from each private note
// and summary, lower-cased. Six words is long enough not to match ordinary
// phrasing, short enough to catch a quoted sentence.
func privatePhrases(private []Observation) map[string]bool {
	set := map[string]bool{}
	for _, o := range private {
		if o.Visibility != "private" {
			continue
		}
		for _, text := range []string{o.Note, o.Task.Summary} {
			w := wordRE.FindAllString(strings.ToLower(text), -1)
			for i := 0; i+6 <= len(w); i++ {
				set[strings.Join(w[i:i+6], " ")] = true
			}
		}
	}
	return set
}

func quotesPrivate(text string, phrases map[string]bool) bool {
	if len(phrases) == 0 || text == "" {
		return false
	}
	w := wordRE.FindAllString(strings.ToLower(text), -1)
	for i := 0; i+6 <= len(w); i++ {
		if phrases[strings.Join(w[i:i+6], " ")] {
			return true
		}
	}
	return false
}

// privateGate holds what a team-audience text must not contain.
type privateGate struct {
	phrases map[string]bool
	ids     []string        // lower-cased private observation ids and source refs
	exact   map[string]bool // the same, for exact ref matching
}

// privateSchemeRE finds a private-scheme id written into free text. The
// scheme must be followed directly by an id character, so ordinary prose
// ("on its own: ...") does not match.
var privateSchemeRE = regexp.MustCompile(`(?i)\b(?:zeroclaw-acp|zeroclaw-ledger|codex-sessions|claude-code|own):[A-Za-z0-9]`)

// substringIDLen: ids at least this long are matched anywhere in free
// text. Shorter ones (the parser allows 3+) are matched as whole tokens, so
// "pv42" is caught in "see pv42." but not inside "pv421" (Codex #420 P2).
// A short id that is also an ordinary word fails closed: the text is
// withheld.
const substringIDLen = 8

func newPrivateGate(private []Observation) privateGate {
	g := privateGate{phrases: privatePhrases(private), exact: map[string]bool{}}
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" && !g.exact[s] {
			g.exact[s] = true
			g.ids = append(g.ids, s)
		}
	}
	for _, o := range private {
		if o.Visibility != "private" {
			continue
		}
		add(o.ID)
		add(o.Source.Ref)
	}
	return g
}

// addID adds one more id the gate must catch in text.
func (g *privateGate) addID(id string) {
	id = strings.ToLower(strings.TrimSpace(id))
	if id != "" && !g.exact[id] {
		g.exact[id] = true
		g.ids = append(g.ids, id)
	}
}

func (g privateGate) leaks(text string) bool {
	if text == "" {
		return false
	}
	if quotesPrivate(text, g.phrases) || privateSchemeRE.MatchString(text) {
		return true
	}
	lt := strings.ToLower(text)
	for _, id := range g.ids {
		if len(id) >= substringIDLen {
			if strings.Contains(lt, id) {
				return true
			}
		} else if containsToken(lt, id) {
			return true
		}
	}
	return false
}

// containsToken reports whether id occurs in text with no id character
// directly before it and none directly after it. Trailing punctuation
// that ends a sentence (". " or "." at the end) counts as a boundary.
func containsToken(text, id string) bool {
	for i := 0; ; {
		j := strings.Index(text[i:], id)
		if j < 0 {
			return false
		}
		start, end := i+j, i+j+len(id)
		if (start == 0 || !isIDByte(text[start-1])) && tokenEnds(text, end) {
			return true
		}
		i = start + 1
	}
}

func isIDByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		strings.IndexByte("_-:#./@", c) >= 0
}

func tokenEnds(text string, end int) bool {
	if end == len(text) {
		return true
	}
	c := text[end]
	if !isIDByte(c) {
		return true
	}
	// Separator punctuation is a boundary when what follows is not an id
	// character ("pv42." or "pv42: ..."), not when it continues the id
	// ("pv42.v2", "pv42#3").
	if strings.IndexByte(":#./@", c) >= 0 {
		return end+1 == len(text) || !isIDByte(text[end+1]) || text[end+1] == '.'
	}
	return false
}
