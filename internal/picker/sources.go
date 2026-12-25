package picker

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Task source index (picker).
//
// One demo task (a Workbench ask and the picker request made for it) is
// worked by several agents in different harnesses. Their native sessions
// are already in Nessie; this index only names them, per task, so the page
// can list them beside the pick and open each one in Nessie. It stores
// references, never content: no second trace store.
//
// File: <SourcesDir>/<task_id>.json, written by whoever ran the task (by
// hand or a later card). Never committed. Rules, applied by LoadTaskSources:
//
//   - Correlation is explicit: every entry repeats the index's task_id, and
//     an entry with another task_id is rejected, not guessed at.
//   - kind is "run_trace" (the native session of an agent working this
//     task) or "evidence" (a note, post-mortem or opinion the pick cited).
//     Evidence is never relabelled as a run trace.
//   - A run trace from a harness Nessie doesn't ingest is "unsupported".
//   - Duplicate refs collapse to one entry (first wins; agents merged).
//   - state is "ingested", "pending", "unsupported" or "denied". Only an
//     ingested, permitted entry gets a Nessie link; the others stay listed
//     with their state and no content.

// SourceKinds and SourceStates are the allowed values.
var (
	SourceKinds  = []string{"run_trace", "evidence"}
	SourceStates = []string{"ingested", "pending", "unsupported", "denied"}
)

// NessieHarnesses are the session sources Nessie ingests natively (the
// lane 5 extractor's HARNESS map, tools/picker-evidence/nessie/extract.py).
var NessieHarnesses = []string{"codex", "claude-code", "cursor", "claude-ai", "chatgpt", "gemini", "perplexity", "claude-cowork"}

// nessieNodeURL is the app's own share link form. Opening it does not grant
// access: Nessie checks the viewer's account (shared or not) itself.
const nessieNodeURL = "https://nessielabs.com/n/"

type TaskSources struct {
	TaskID    string       `json:"task_id"`
	RequestID string       `json:"request_id,omitempty"` // picker request made for the task
	Title     string       `json:"title,omitempty"`
	Sources   []TaskSource `json:"sources"`
	Rejected  []string     `json:"rejected,omitempty"` // why entries were dropped (set by the loader)
	Fixture   bool         `json:"fixture,omitempty"`  // synthetic: proves the wiring, not live coverage
}

type TaskSource struct {
	TaskID     string   `json:"task_id"`
	Ref        string   `json:"ref"`               // nessie:<node-id>[#n]
	Kind       string   `json:"kind"`              // run_trace | evidence
	Agents     []string `json:"agents"`            // agent name(s) that produced it
	Harness    string   `json:"harness,omitempty"` // Nessie harness id; required for run_trace
	State      string   `json:"state"`             // ingested | pending | unsupported | denied
	Visibility string   `json:"visibility"`        // team | private
	Note       string   `json:"note,omitempty"`    // short label, e.g. "planner"; no transcript text
	Link       string   `json:"link,omitempty"`    // set by Project, never read from the file
}

var (
	taskIDRE  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	nessieRef = regexp.MustCompile(`^nessie:([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})(#[0-9]+)?$`)

	ErrNoTaskSources  = errors.New("no source index for this task")
	ErrBadTaskID      = errors.New("bad task id")
	ErrBadTaskSources = errors.New("task source index is invalid")
)

// SourcesDir is where task indexes live.
func SourcesDir() string {
	if d := os.Getenv("EYRIE_PICKER_SOURCES"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".eyrie", "picker", "sources")
}

// LoadTaskSources reads and normalises <dir>/<taskID>.json.
func LoadTaskSources(dir, taskID string) (*TaskSources, error) {
	if !taskIDRE.MatchString(taskID) {
		return nil, fmt.Errorf("%w: must be 1-64 letters, digits, - or _", ErrBadTaskID)
	}
	b, err := os.ReadFile(filepath.Join(dir, taskID+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoTaskSources
	}
	if err != nil {
		return nil, err
	}
	var ts TaskSources
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	// Errors wrap ErrBadTaskSources; their detail (which may name another
	// task or quote the file) is for the local log, not the response.
	if err := dec.Decode(&ts); err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrBadTaskSources, taskID, err)
	}
	if ts.TaskID != taskID {
		return nil, fmt.Errorf("%w: file %s.json names task %q", ErrBadTaskSources, taskID, ts.TaskID)
	}
	normaliseTaskSources(&ts)
	return &ts, nil
}

func normaliseTaskSources(ts *TaskSources) {
	ts.Rejected = nil
	byRef := map[string]int{}
	var out []TaskSource
	for _, s := range ts.Sources {
		s.Link = ""
		s.Ref = strings.ToLower(strings.TrimSpace(s.Ref))
		reject := func(why string) { ts.Rejected = append(ts.Rejected, fmt.Sprintf("%s: %s", s.Ref, why)) }
		switch {
		case s.TaskID != ts.TaskID:
			reject(fmt.Sprintf("belongs to task %q, not %q (correlation must be explicit)", s.TaskID, ts.TaskID))
			continue
		case !nessieRef.MatchString(s.Ref):
			reject("not a nessie:<node-id> ref")
			continue
		case !contains(SourceKinds, s.Kind):
			reject(fmt.Sprintf("kind %q is not run_trace or evidence", s.Kind))
			continue
		case !contains(SourceStates, s.State):
			reject(fmt.Sprintf("state %q unknown", s.State))
			continue
		case s.Visibility != "team" && s.Visibility != "private":
			reject(fmt.Sprintf("visibility %q unknown", s.Visibility))
			continue
		}
		if s.Kind == "run_trace" && !contains(NessieHarnesses, s.Harness) {
			// A trace Nessie can't ingest stays listed, honestly.
			s.State = "unsupported"
		}
		if i, ok := byRef[s.Ref]; ok {
			out[i] = mergeSource(out[i], s)
			continue
		}
		byRef[s.Ref] = len(out)
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind == "run_trace" // traces first, evidence after
		}
		return false
	})
	ts.Sources = out
}

// stateRank orders states from least to most restrictive; a merged
// duplicate takes the most restrictive one, so a later "denied" or
// "pending" is never hidden behind an earlier "ingested" (Codex #490 P1).
var stateRank = map[string]int{"ingested": 0, "pending": 1, "unsupported": 2, "denied": 3}

// mergeSource combines two entries for one ref conservatively: private
// wins over team, the most restrictive state wins, agents are united. A
// kind conflict (run trace vs evidence) keeps evidence: the weaker claim.
func mergeSource(a, b TaskSource) TaskSource {
	for _, x := range b.Agents {
		if !contains(a.Agents, x) {
			a.Agents = append(a.Agents, x)
		}
	}
	if b.Visibility == "private" {
		a.Visibility = "private"
	}
	if stateRank[b.State] > stateRank[a.State] {
		a.State = b.State
	}
	if a.Kind != b.Kind {
		a.Kind = "evidence"
		a.Harness = ""
	} else if a.Harness == "" {
		a.Harness = b.Harness
	}
	return a
}

// ProjectTaskSources returns the view for an audience. Team: a private
// source keeps its kind, harness and state but loses its ref, link, agents
// and note, and is marked denied for the team; nothing private is named.
// Every audience: only an ingested, permitted entry gets a Nessie link.
func ProjectTaskSources(ts *TaskSources, audience string) *TaskSources {
	cp := *ts
	cp.Sources = make([]TaskSource, len(ts.Sources))
	for i, s := range ts.Sources {
		if audience != "dan" && (s.Visibility == "private" || isPrivateRef(s.Ref)) {
			s = TaskSource{TaskID: s.TaskID, Kind: s.Kind, Harness: s.Harness, State: "denied", Visibility: "private",
				Note: "not shared with the team"}
		}
		if s.State == "ingested" && s.Ref != "" {
			m := nessieRef.FindStringSubmatch(s.Ref)
			s.Link = nessieNodeURL + m[1]
		}
		cp.Sources[i] = s
	}
	if audience != "dan" {
		// Rejection reasons quote refs; the team sees how many, not which.
		if n := len(ts.Rejected); n > 0 {
			cp.Rejected = []string{fmt.Sprintf("%d entr%s dropped by validation", n, map[bool]string{true: "y", false: "ies"}[n == 1])}
		}
	}
	return &cp
}
