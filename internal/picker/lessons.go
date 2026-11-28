package picker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// WorkflowLesson is model-independent context, never ranking evidence.
// Records follow docs/picker/workflow-lesson.schema.json.
type WorkflowLesson struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind"`
	Lesson     string   `json:"lesson"`
	Evidence   string   `json:"evidence"`
	Date       string   `json:"date"`
	SourceRef  string   `json:"source_ref"`
	AppliesTo  []string `json:"applies_to"`
	Visibility string   `json:"visibility"`
}

func parseWorkflowLesson(b []byte) (WorkflowLesson, error) {
	var l WorkflowLesson
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		return l, errors.New("invalid lesson JSON or unknown field")
	}
	if dec.Decode(new(any)) != io.EOF {
		return l, errors.New("trailing lesson JSON")
	}
	if len(strings.TrimSpace(l.ID)) < 3 || l.Kind != "workflow_lesson" {
		return l, errors.New("lesson needs an id of at least 3 characters and kind workflow_lesson")
	}
	if strings.TrimSpace(l.Lesson) == "" || strings.TrimSpace(l.Evidence) == "" || strings.TrimSpace(l.SourceRef) == "" {
		return l, errors.New("lesson, evidence and source_ref are required")
	}
	if _, err := time.Parse(time.DateOnly, l.Date); err != nil {
		return l, errors.New("lesson date must be YYYY-MM-DD")
	}
	if !contains(visibilities, l.Visibility) {
		return l, errors.New("lesson visibility must be private, team or public")
	}
	if len(l.AppliesTo) == 0 || len(l.AppliesTo) > len(TaskTypes) {
		return l, errors.New("lesson applies_to must name task types")
	}
	seen := map[string]bool{}
	for _, typ := range l.AppliesTo {
		if !contains(TaskTypes, typ) || seen[typ] {
			return l, errors.New("lesson applies_to has an unknown or duplicate task type")
		}
		seen[typ] = true
	}
	return l, nil
}

// LoadWorkflowLessons reads *.jsonl in dedicated lesson dirs and explicit
// files. Missing files are fine; invalid lines and later duplicate ids are
// skipped. Diagnostics never include lesson text or source refs.
func LoadWorkflowLessons(dirs, files []string) ([]WorkflowLesson, []string) {
	var paths []string
	for _, dir := range dirs {
		matches, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
		sort.Strings(matches)
		paths = append(paths, matches...)
	}
	paths = append(paths, files...)
	var lessons []WorkflowLesson
	var skipped []string
	seen := map[string]bool{}
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				slog.Warn("picker: cannot read workflow lessons", "path", path)
			}
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		line := 0
		for sc.Scan() {
			line++
			if strings.TrimSpace(sc.Text()) == "" {
				continue
			}
			l, err := parseWorkflowLesson(sc.Bytes())
			if err == nil && seen[l.ID] {
				err = errors.New("duplicate lesson id")
			}
			if err != nil {
				skipped = append(skipped, fmt.Sprintf("%s:%d: %v", filepath.Base(path), line, err))
				continue
			}
			seen[l.ID] = true
			lessons = append(lessons, l)
		}
		if sc.Err() != nil {
			skipped = append(skipped, fmt.Sprintf("%s: lesson file read stopped", filepath.Base(path)))
		}
		f.Close()
	}
	return lessons, skipped
}

// RecommendWithLessons adds task-matched workflow context after ranking,
// then projects the whole response for its audience. Recommend remains the
// frozen evaluation entry point, with its inputs and behavior unchanged.
func (e *Engine) RecommendWithLessons(ctx context.Context, req Request) (*Response, error) {
	var snap obsSnapshot
	resp, err := e.recommend(ctx, req, &snap)
	if err != nil {
		return resp, err
	}
	lessons := e.workflowLessons()
	addWorkflowContext(resp, lessons, req.Audience)
	e.project(resp, req, &snap)
	return resp, nil
}

// workflowLessons is used by recommendations.
func (e *Engine) workflowLessons() []WorkflowLesson {
	var dirs []string
	for _, dir := range e.ObsDirs {
		dirs = append(dirs, filepath.Join(dir, "lessons"))
	}
	lessons, skipped := LoadWorkflowLessons(dirs, []string{filepath.Join(e.DataDir, "workflow-lessons.jsonl")})
	if len(skipped) > 0 {
		slog.Warn("picker: skipped invalid workflow lessons", "count", len(skipped))
	}
	return lessons
}

// addPrivateWorkflowLessons applies the current lesson restrictions so a
// private lesson's text and references are never quoted to a team audience.
func (g *privateGate) addPrivateWorkflowLessons(lessons []WorkflowLesson) {
	var private []Observation
	for _, l := range lessons {
		if l.Visibility != "private" {
			continue
		}
		private = append(private, Observation{Visibility: "private", Task: ObsTask{Summary: l.Lesson}, Note: l.Evidence})
		for _, ref := range []string{l.ID, l.SourceRef} {
			g.addID(ref)
			g.addID(externalNode(ref))
		}
		// Full short quotes also need protection below the six-word rule.
		g.addID(l.Lesson)
		g.addID(l.Evidence)
	}
	for phrase := range privatePhrases(private) {
		g.phrases[phrase] = true
	}
}

// leaksAny applies the gate to every text and reference of the final value.
func (g privateGate) leaksAny(values ...string) bool {
	for _, value := range values {
		if g.leaks(value) {
			return true
		}
	}
	return false
}

func addWorkflowContext(resp *Response, lessons []WorkflowLesson, audience string) {
	g := newPrivateGate(nil)
	g.addPrivateWorkflowLessons(lessons)
	var context []Basis
	for _, l := range lessons {
		if l.Visibility == "private" && audience != "operator" {
			continue
		}
		b := workflowBasis(l)
		if audience != "operator" && g.leaksAny(append([]string{b.Text}, b.Refs...)...) {
			continue
		}
		for _, typ := range l.AppliesTo {
			if contains(resp.ReadAs.Types, typ) {
				context = append(context, b)
				break
			}
		}
	}
	for key, picks := range resp.Rankings {
		for i := range picks {
			picks[i].Basis = append(picks[i].Basis, context...)
		}
		resp.Rankings[key] = picks
	}
}

func workflowBasis(l WorkflowLesson) Basis {
	b := Basis{Kind: "workflow_lesson", Text: l.Lesson + " Evidence: " + l.Evidence,
		Refs: []string{l.SourceRef, l.ID}, Date: &l.Date}
	if l.Visibility == "private" {
		// Preserve the existing private-data classification so even the
		// legacy builder withholds a private lesson from an operator pick.
		b.Kind = "own_data"
		b.Refs = append(b.Refs, "own:workflow:"+l.ID)
	}
	return b
}

var externalRef = regexp.MustCompile(`^external:([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})(#[0-9]+)?$`)

// externalNode returns the node id inside an external source ref, so that a
// private lesson also restricts every other fragment of the same source.
func externalNode(ref string) string {
	if m := externalRef.FindStringSubmatch(strings.ToLower(strings.TrimSpace(ref))); m != nil {
		return m[1]
	}
	return ""
}
