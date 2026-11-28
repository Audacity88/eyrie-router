package local

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Candidate is one curated local model (data/picker/local-candidates.json).
type Candidate struct {
	ID            string   `json:"id"`
	Family        string   `json:"family"`
	Maker         string   `json:"maker"`
	Params        string   `json:"params"`
	ActiveParamsB *float64 `json:"active_params_b"`
	ContextTokens *int64   `json:"context_tokens"`
	Released      *string  `json:"released"`
	License       string   `json:"license"`
	Tools         *bool    `json:"tools"`
	ToolsBasis    string   `json:"tools_basis"`
	ToolsSource   string   `json:"tools_source"`
	LLMFitNames   []string `json:"llmfit_names"`
	Source        string   `json:"source"`
	Note          string   `json:"note"`
}

type candidateFile struct {
	Updated    string      `json:"updated"`
	Orgs       []string    `json:"orgs"`
	Candidates []Candidate `json:"candidates"`
}

// dataDir finds the repo's data/picker directory the same way the picker
// core does (internal/picker DataDir, lane 3): $EYRIE_PICKER_DATA, then
// data/picker under the working directory or a parent, then next to the
// executable.
func dataDir() (string, error) {
	if d := os.Getenv("EYRIE_PICKER_DATA"); d != "" {
		return d, nil
	}
	var starts []string
	if wd, err := os.Getwd(); err == nil {
		starts = append(starts, wd)
	}
	if exe, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		starts = append(starts, filepath.Dir(exe))
	}
	for _, s := range starts {
		for dir := s; ; dir = filepath.Dir(dir) {
			cand := filepath.Join(dir, "data", "picker")
			if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
				return cand, nil
			}
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	return "", errors.New("data/picker not found (set EYRIE_PICKER_DATA)")
}

func (s *Source) loadCandidates() (*candidateFile, error) {
	p := s.CandidatesPath
	if p == "" {
		d, err := dataDir()
		if err != nil {
			return nil, err
		}
		p = filepath.Join(d, "local-candidates.json")
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var f candidateFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, err
	}
	return &f, nil
}

// officialOrgs is the candidate file's org list, lowercased: ties in name
// resolution go to these.
func (f *candidateFile) officialOrgs() map[string]bool {
	m := map[string]bool{}
	if f == nil {
		return m
	}
	for _, o := range f.Orgs {
		m[strings.ToLower(o)] = true
	}
	return m
}

// needsTools: task types where a model without tool calling is no use.
func needsTools(taskType string) bool {
	t := strings.ToLower(strings.TrimSpace(taskType))
	return t == "coding" || strings.HasPrefix(t, "coding.") || strings.HasPrefix(t, "agent.") ||
		strings.HasPrefix(t, "ops.") || t == "design.ui"
}
