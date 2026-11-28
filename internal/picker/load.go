package picker

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// DataDir finds the repo's data/picker directory: $EYRIE_PICKER_DATA,
// then data/picker under the working directory or any parent, then the
// same next to the executable (bin/eyrie -> ../data/picker).
func DataDir() (string, error) {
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
	return "", errors.New("picker: data/picker not found (set EYRIE_PICKER_DATA)")
}

// ObservationsDir is where the evidence extractors write: never the repo.
func ObservationsDir() string {
	if d := os.Getenv("EYRIE_PICKER_OBSERVATIONS"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".eyrie", "picker", "observations")
}

// LoadCatalog reads catalog.json if present, else catalog.stub.json.
func LoadCatalog(dataDir string) (*Catalog, string, error) {
	for _, name := range []string{"catalog.json", "catalog.stub.json"} {
		p := filepath.Join(dataDir, name)
		b, err := os.ReadFile(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, p, err
		}
		var c Catalog
		if err := json.Unmarshal(b, &c); err != nil {
			return nil, p, fmt.Errorf("parse %s: %w", p, err)
		}
		c.Offerings = validOfferings(c.Offerings, p)
		return &c, p, nil
	}
	return nil, "", fmt.Errorf("no catalog.json or catalog.stub.json in %s", dataDir)
}

// validOfferings drops offerings that would break the core (missing id,
// unknown surface, duplicate id) with a logged reason.
func validOfferings(in []Offering, origin string) []Offering {
	seen := map[string]bool{}
	out := in[:0]
	for _, o := range in {
		reason := ""
		switch {
		case o.ID == "" || o.Model.ID == "":
			reason = "missing id or model.id"
		case !contains(Surfaces, o.Surface):
			reason = "unknown surface " + o.Surface
		case seen[o.ID]:
			reason = "duplicate id"
		}
		if reason != "" {
			slog.Warn("picker: skipping catalog offering", "origin", origin, "id", o.ID, "reason", reason)
			continue
		}
		seen[o.ID] = true
		if why := normaliseDispatch(&o); why != "" {
			slog.Warn("picker: catalog dispatch corrected", "origin", origin, "id", o.ID, "reason", why)
		}
		out = append(out, o)
	}
	return out
}

// notObservationsAfter: consecutive invalid lines at the top of a file
// after which the file is treated as not-observations.
const notObservationsAfter = 50

// LoadObservations reads every *.jsonl in dirs (missing dirs are fine)
// plus any extra files. Invalid lines are skipped with a logged reason;
// one bad line never fails the load. Later duplicates of an id are
// dropped.
func LoadObservations(dirs []string, files []string) ([]Observation, []string) {
	var paths []string
	for _, d := range dirs {
		m, _ := filepath.Glob(filepath.Join(d, "*.jsonl"))
		sort.Strings(m)
		paths = append(paths, m...)
	}
	paths = append(paths, files...)
	var out []Observation
	var skipped []string
	seen := map[string]bool{}
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				slog.Warn("picker: cannot read observations", "path", p, "error", err)
			}
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		n, good, bad := 0, 0, 0
		first := ""
		for sc.Scan() {
			n++
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			o, err := parseObservation([]byte(line))
			if err == nil && seen[o.ID] {
				err = errors.New("duplicate id " + o.ID)
			}
			if err != nil {
				msg := fmt.Sprintf("%s:%d: %v", filepath.Base(p), n, err)
				skipped = append(skipped, msg)
				bad++
				if first == "" {
					first = msg
				}
				// A file whose first lines are all invalid is not an
				// observations file (e.g. an extractor's working index):
				// stop reading it rather than parse megabytes per request.
				if good == 0 && bad >= notObservationsAfter {
					slog.Warn("picker: not an observations file; ignoring the rest", "path", p, "first_error", first)
					break
				}
				continue
			}
			good++
			seen[o.ID] = true
			out = append(out, o)
		}
		if err := sc.Err(); err != nil {
			slog.Warn("picker: observation file read stopped", "path", p, "error", err)
		}
		if bad > 0 && good > 0 {
			slog.Warn("picker: skipped invalid observation lines", "path", p, "skipped", bad, "kept", good, "first_error", first)
		}
		f.Close()
	}
	return out, skipped
}

var (
	obsKinds      = []string{"session", "opinion", "post_mortem", "benchmark"}
	outcomes      = []string{"success", "partial", "failure", "abandoned", "unknown"}
	outcomeBases  = []string{"explicit", "inferred", "none"}
	visibilities  = []string{"private", "team", "public"}
	setupRoles    = []string{"solo", "planner", "worker", "judge", "reviewer"}
	sourceSystems = []string{"external", "zeroclaw-ledger", "zeroclaw-acp", "codex-sessions", "claude-code", "web", "manual"}
)

// parseObservation decodes one line and checks the fields the core relies
// on against observation.schema.json (required fields, enums, ranges).
func parseObservation(b []byte) (Observation, error) {
	var o Observation
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&o); err != nil {
		return o, fmt.Errorf("bad json: %w", err)
	}
	switch {
	case len(o.ID) < 3:
		return o, errors.New("id missing or shorter than 3")
	case !contains(obsKinds, o.Kind):
		return o, fmt.Errorf("kind %q not allowed", o.Kind)
	case o.ModelRaw == "":
		return o, errors.New("model_raw missing")
	case o.Task.Summary == "":
		return o, errors.New("task.summary missing")
	case len(o.Task.Types) < 1 || len(o.Task.Types) > 3:
		return o, fmt.Errorf("task.types must have 1-3 entries, has %d", len(o.Task.Types))
	case !contains(outcomes, o.Outcome):
		return o, fmt.Errorf("outcome %q not allowed", o.Outcome)
	case !contains(outcomeBases, o.OutcomeBasis):
		return o, fmt.Errorf("outcome_basis %q not allowed", o.OutcomeBasis)
	case !contains(visibilities, o.Visibility):
		return o, fmt.Errorf("visibility %q not allowed", o.Visibility)
	case !contains(sourceSystems, o.Source.System):
		return o, fmt.Errorf("source.system %q not allowed", o.Source.System)
	case o.Source.Ref == "":
		return o, errors.New("source.ref missing")
	case o.Extracted.By == "" || o.Extracted.At == "":
		return o, errors.New("extracted.by/at missing")
	case o.Extracted.Confidence < 0 || o.Extracted.Confidence > 1:
		return o, errors.New("extracted.confidence outside 0..1")
	}
	for _, t := range o.Task.Types {
		if !contains(TaskTypes, t) {
			return o, fmt.Errorf("task type %q not in the v0 list", t)
		}
	}
	if o.Surface != nil && !contains(Surfaces, *o.Surface) {
		return o, fmt.Errorf("surface %q not allowed", *o.Surface)
	}
	if o.Setup != nil && !contains(setupRoles, o.Setup.Role) {
		// Unknown keys inside setup are already refused by
		// DisallowUnknownFields, matching the schema's additionalProperties.
		return o, fmt.Errorf("setup.role %q not allowed", o.Setup.Role)
	}
	return o, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
