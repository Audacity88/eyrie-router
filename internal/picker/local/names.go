package local

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// dbModel is one entry of `llmfit --json list` (llmfit's model database).
type dbModel struct {
	Name           string   `json:"name"`
	Provider       string   `json:"provider"`
	ParameterCount string   `json:"parameter_count"`
	ReleaseDate    string   `json:"release_date"`
	ContextLength  int64    `json:"context_length"`
	Capabilities   []string `json:"capabilities"`
}

// nameIndex looks llmfit names up by normalized basename. Built from
// `llmfit --json list`: `llmfit search` has no JSON output and its help
// says to filter `list --json` client-side, which is what this does.
type nameIndex struct {
	exact map[string]dbModel   // lower(name)
	base  map[string][]dbModel // norm(basename)
	bare  map[string][]dbModel // norm(stripQuant(basename))
}

func buildIndex(models []dbModel) *nameIndex {
	ix := &nameIndex{exact: map[string]dbModel{}, base: map[string][]dbModel{}, bare: map[string][]dbModel{}}
	for _, m := range models {
		ix.exact[strings.ToLower(m.Name)] = m
		b := path.Base(m.Name)
		ix.base[norm(b)] = append(ix.base[norm(b)], m)
		if s := norm(stripQuant(b)); s != norm(b) {
			ix.bare[s] = append(ix.bare[s], m)
		}
	}
	return ix
}

// llmfitDB loads llmfit's model list on this machine (same llmfit version
// as the mini's: 1.1.16 on both, 2026-10-07), cached for TTL.
func (s *Source) llmfitDB(ctx context.Context) (*nameIndex, error) {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	if s.db != nil && s.Now().Sub(s.dbAt) < s.TTL {
		return s.db, nil
	}
	lctx, cancel := context.WithTimeout(ctx, s.LLMFitTimeout)
	defer cancel()
	out, err := s.Run(lctx, "", []string{s.LLMFit, "--json", "list", "--no-dashboard"})
	if err != nil {
		return nil, fmt.Errorf("llmfit list: %w", err)
	}
	var models []dbModel
	if err := json.Unmarshal(out, &models); err != nil {
		// some versions wrap the list
		var doc struct {
			Models []dbModel `json:"models"`
		}
		if err2 := json.Unmarshal(out, &doc); err2 != nil {
			return nil, fmt.Errorf("llmfit list: %w", err)
		}
		models = doc.Models
	}
	s.db, s.dbAt = buildIndex(models), s.Now()
	return s.db, nil
}

var (
	normRE  = regexp.MustCompile(`[-_:/ ]+`)
	quantRE = regexp.MustCompile(`(?i)[-_](mlx|gguf|awq|gptq|fp8|fp16|bf16|int4|int8|nvfp4|mxfp4|mxfp8|dwq|optiq|exl2|\d+(\.\d+)?bpw|\d+bit|q\d[a-z0-9_]*|iq\d[a-z0-9_]*|ptq\d[a-z0-9_]*|tq\d[a-z0-9_]*|w\d+a\d+|qat)([-_].*)?$`)
)

// norm lowercases and drops separators, keeping dots: "qwen3.5:9b" and
// "Qwen3.5-9B" both become "qwen3.59b".
func norm(s string) string { return normRE.ReplaceAllString(strings.ToLower(s), "") }

// stripQuant drops a quantization/format suffix: "Qwen3.8-27B-MLX-6bit"
// -> "Qwen3.8-27B", "Ternary-Bonsai-2-27B-PTQ1_0" -> "Ternary-Bonsai-2-27B".
func stripQuant(s string) string {
	s = strings.TrimSuffix(s, ".gguf")
	return quantRE.ReplaceAllString(s, "")
}

// Resolution says how a served model was mapped to an llmfit name.
type Resolution struct {
	Name  string // llmfit name ("" = unmatched)
	Match string // "exact" (served repo), "alias" (DefaultLLMFitNames), "name", "base" (same model, other build), "ollama-tag"
	Tried []string
	Notes string // ambiguity details
}

// resolve maps a served model to llmfit's name. Order: the served build's
// exact repository; the exceptions table; normalized names (route alias,
// backing id, served id, GGUF file); the same with quantization suffixes
// stripped (another build of the same model); Ollama "family:latest" plus
// parameter size. Ties go to the official org (local-candidates.json
// orgs); ties among others are reported, not guessed.
func (s *Source) resolve(ix *nameIndex, official map[string]bool, rt Route, m servedModel) Resolution {
	var r Resolution
	if m.Repository != "" {
		r.Tried = append(r.Tried, m.Repository)
		if e, ok := ix.exact[strings.ToLower(m.Repository)]; ok {
			r.Name, r.Match = e.Name, "exact"
			return r
		}
	}
	if n := s.LLMFitNames[m.ServedID]; n != "" {
		r.Tried = append(r.Tried, n)
		if e, ok := ix.exact[strings.ToLower(n)]; ok {
			r.Name, r.Match = e.Name, "alias"
			return r
		}
	}
	var keys []string
	add := func(k string) {
		if k = strings.TrimSpace(k); k != "" && k != "." && k != "/" {
			keys = append(keys, k)
		}
	}
	if rt.Config != nil {
		for _, a := range rt.Config.ModelAliases[m.ServedID] {
			add(path.Base(a))
		}
	}
	add(path.Base(m.BackingID))
	if m.Repository != "" {
		add(path.Base(m.Repository))
	}
	add(m.ServedID)
	for _, cs := range rt.Config.configStrings() {
		if strings.HasSuffix(strings.ToLower(cs), ".gguf") {
			add(strings.TrimSuffix(path.Base(cs), ".gguf"))
		}
	}
	for _, k := range keys {
		r.Tried = append(r.Tried, k)
		if e, note := pick(ix.base[norm(k)], official); e != "" {
			r.Name, r.Match = e, "name"
			return r
		} else if note != "" {
			r.Notes = note
		}
	}
	for _, k := range keys {
		sk := norm(stripQuant(k))
		if e, note := pick(append(append([]dbModel{}, ix.base[sk]...), ix.bare[sk]...), official); e != "" {
			r.Name, r.Match = e, "base"
			return r
		} else if note != "" {
			r.Notes = note
		}
	}
	if rt.Kind == "ollama" {
		if fam, tag, ok := strings.Cut(m.ServedID, ":"); ok && !sizeTag.MatchString(tag) && m.ParamSize != "" {
			if b, err := strconv.ParseFloat(strings.TrimSuffix(strings.ToUpper(m.ParamSize), "B"), 64); err == nil {
				k := norm(fam) + strconv.Itoa(int(math.Floor(b))) + "b"
				for _, suffix := range []string{"instruct", "it", "chat", ""} {
					r.Tried = append(r.Tried, k+suffix)
					if e, _ := pick(ix.base[k+suffix], official); e != "" {
						r.Name, r.Match = e, "ollama-tag"
						return r
					}
				}
			}
		}
	}
	return r
}

var sizeTag = regexp.MustCompile(`(?i)^\d+(\.\d+)?[bm]`)

// pick chooses among same-named entries: the only one, or the only one
// from an official org. Otherwise returns "" and the candidates.
func pick(es []dbModel, official map[string]bool) (string, string) {
	if len(es) == 0 {
		return "", ""
	}
	uniqNames := map[string]bool{}
	var names []string
	for _, e := range es {
		if !uniqNames[e.Name] {
			uniqNames[e.Name] = true
			names = append(names, e.Name)
		}
	}
	if len(names) == 1 {
		return names[0], ""
	}
	var off []string
	for _, n := range names {
		org, _, _ := strings.Cut(n, "/")
		if official[strings.ToLower(org)] {
			off = append(off, n)
		}
	}
	if len(off) == 1 {
		return off[0], ""
	}
	sort.Strings(names)
	if len(names) > 6 {
		names = append(names[:6], fmt.Sprintf("... %d more", len(names)-6))
	}
	return "", "ambiguous: " + strings.Join(names, ", ")
}

// Unmatched is a served model with no llmfit name: listed, never dropped.
type Unmatched struct {
	Route    string   `json:"route"`
	ServedID string   `json:"served_id"`
	Tried    []string `json:"tried"`
	Note     string   `json:"note,omitempty"`
}
