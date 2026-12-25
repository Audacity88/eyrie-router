package picker

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// example is one row of docs/picker/examples.md.
type example struct {
	N          string
	Task       string
	Using      string
	Priority   string
	Expected   string
	Why        string
	FullPrompt string
	// LabelTypes is fable's own label for the classifier comparison
	// (not from examples.md; used only to score FastScorer vs Haiku).
	LabelTypes []string
	HavePlans  []string
}

// stories are extra user stories for the realism pass (fable,
// 2026-10-07), not from examples.md. Expected answers are fable's guesses.
var stories = []example{
	{N: "S1", Task: "Write a short, friendly email to parents about next week's field trip", Using: "web", Priority: "balanced",
		Expected: "(fable) a free or cheap web chat model; nothing fancy", Why: "Non-technical teammate, no plans named. Status should show free options as ready."},
	{N: "S2", Task: "Refactor a 50-file Go package to use a new storage interface, keeping all tests green", Using: "CLI", Priority: "quality",
		HavePlans: []string{"Claude Max 5x", "ChatGPT Plus"},
		Expected:  "(fable) Fable 5.1 or Opus 5.5 in Claude Code; mention Fable's usage cap on Max", Why: "Has Claude Max 5x and ChatGPT Plus; both CLIs are ready."},
	{N: "S3", Task: "Turn a 90-minute meeting transcript into a list of decisions and action items", Using: "anything", Priority: "balanced",
		HavePlans: []string{"Claude Team Standard"},
		Expected:  "(fable) whatever is on their Claude Team plan (Sonnet or Opus on claude.ai)", Why: "Has Claude Team; a ready option should win on balance."},
	{N: "S4", Task: "Leave a coding agent running overnight on a backlog of small bug tickets", Using: "CLI", Priority: "balanced",
		HavePlans: []string{"ChatGPT Pro $200"},
		Expected:  "(fable) Codex (GPT-6.1 Sol or Luna) on their Pro plan, or Grok Fast for sub-agents", Why: "Long unattended run; plan limits matter."},
	{N: "S5", Task: "Answer quick factual questions while I browse", Using: "web", Priority: "speed",
		Expected: "(fable) a fast flash-class model on the web", Why: "Speed priority, trivial task."},
}

var exampleLabels = map[string][]string{
	"1": {"coding.spec"}, "2": {"coding.subagent"}, "3": {"design.ui"},
	"4": {"agent.computer-use"}, "5": {"reasoning.programmatic"}, "6": {"research.long"},
	"7": {"research.short"}, "8": {"other"}, "9": {"writing.edit"},
	"10": {"data.extraction"}, "11": {"writing.long"}, "12": {"writing.edit", "support.triage"},
	"13": {"coding.review"}, "14": {"data.bulk-generation"}, "15": {"research.long", "writing.long"},
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, _ := os.Getwd()
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		if filepath.Dir(dir) == dir {
			t.Fatal("go.mod not found")
		}
		dir = filepath.Dir(dir)
	}
}

func loadExamples(t *testing.T) []example {
	t.Helper()
	root := repoRoot(t)
	f, err := os.Open(filepath.Join(root, "docs", "picker", "examples.md"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	full, err := os.ReadFile(filepath.Join(root, "internal", "picker", "testdata", "example15_full_prompt.md"))
	if err != nil {
		t.Fatal(err)
	}
	var out []example
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "| ") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		if len(cells) != 6 {
			continue
		}
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		if cells[0] == "#" || strings.HasPrefix(cells[0], "-") {
			continue
		}
		ex := example{N: cells[0], Task: cells[1], Using: cells[2], Priority: cells[3], Expected: cells[4], Why: cells[5], LabelTypes: exampleLabels[cells[0]]}
		if strings.HasPrefix(ex.Task, "(full prompt pasted)") {
			ex.FullPrompt = string(full)
		}
		out = append(out, ex)
	}
	if len(out) != 15 {
		t.Fatalf("parsed %d example rows, want 15", len(out))
	}
	return out
}

// classifyText is what the classifier sees for an example.
func (e example) classifyText() string {
	if e.FullPrompt != "" {
		return e.FullPrompt
	}
	return e.Task
}

// request maps an example row onto a recommend request.
func (e example) request() Request {
	// The page ticks the team gateway by default; the eval does the same.
	r := Request{Task: e.Task, Priority: e.Priority, Audience: "team", HavePlans: append([]string{PlanGateway}, e.HavePlans...)}
	if e.FullPrompt != "" {
		fp := e.FullPrompt
		r.FullPrompt = &fp
		r.Task = ""
	}
	switch strings.ToLower(e.Using) {
	case "cli":
		r.Surfaces = []string{"cli"}
	case "web":
		r.Surfaces = []string{"web"}
	case "desktop":
		r.Surfaces = []string{"desktop"}
	case "on my machine":
		r.Surfaces = []string{"local"}
	default:
		r.Surfaces = []string{"web", "desktop", "cli", "local"}
	}
	return r
}
