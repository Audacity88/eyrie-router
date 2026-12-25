package picker

import (
	"bufio"
	"os"
	"strings"
	"testing"
)

// Review (picker P2): the Nessie extractor emits "setup" for multi-agent
// runs, and the schema allows it, but parseObservation rejected it as an
// unknown field, so those evidence rows were dropped. The fixture is
// synthetic (no private evidence).
func TestObservationsWithSetupLoadAndKeepSetup(t *testing.T) {
	f, err := os.Open("testdata/observations-setup.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var got []Observation
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		o, err := parseObservation(sc.Bytes())
		if err != nil {
			t.Fatalf("setup-bearing record rejected: %v", err)
		}
		got = append(got, o)
	}
	if len(got) != 3 {
		t.Fatalf("loaded %d records, want 3", len(got))
	}
	s := got[0].Setup
	if s == nil || s.Role != "planner" || strings.Join(s.With, ",") != "gpt-6-astra,grok-4.7-fast" || s.Pattern != "planner-workers" {
		t.Fatalf("setup not retained: %+v", s)
	}
	if got[1].Setup != nil {
		t.Fatalf("null setup should load as nil, got %+v", got[1].Setup)
	}
	if got[2].Setup == nil || got[2].Setup.Role != "worker" || got[2].Setup.With != nil {
		t.Fatalf("role-only setup: %+v", got[2].Setup)
	}
}

func TestObservationSetupValidation(t *testing.T) {
	base := `{"id":"synthetic:x","kind":"opinion","model":null,"model_raw":"X","task":{"summary":"s","types":["coding.spec"]},"outcome":"success","outcome_basis":"explicit","source":{"system":"manual","ref":"r"},"visibility":"public","extracted":{"by":"f","at":"2026-10-08T00:00:00Z","confidence":0.5}`
	bad := map[string]string{
		"unknown role":         `,"setup":{"role":"captain"}}`,
		"missing role":         `,"setup":{"with":["a"]}}`,
		"unknown key in setup": `,"setup":{"role":"worker","extra":1}}`,
	}
	for name, tail := range bad {
		if _, err := parseObservation([]byte(base + tail)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := parseObservation([]byte(base + `}`)); err != nil {
		t.Fatalf("record without setup rejected: %v", err)
	}
}

// The same, against a record produced by the extractor's own mk_obs
// (testdata/gen_setup_from_extractor.py), so the two can't drift apart.
func TestExtractorSetupRecordLoads(t *testing.T) {
	b, err := os.ReadFile("testdata/observations-setup-extractor.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	o, err := parseObservation([]byte(strings.TrimSpace(string(b))))
	if err != nil {
		t.Fatalf("extractor-shaped record rejected: %v", err)
	}
	if o.Setup == nil || o.Setup.Role != "planner" || len(o.Setup.With) != 2 || o.Setup.Pattern != "planner-workers" {
		t.Fatalf("setup not retained: %+v", o.Setup)
	}
}
