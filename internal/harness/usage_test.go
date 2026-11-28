package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"
)

func TestUsageContractFixtures(t *testing.T) {
	data, err := os.ReadFile("testdata/usage.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures []struct {
		Name  string
		Input *Usage
		Want  *Usage
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&fixtures); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range fixtures {
		t.Run(fixture.Name, func(t *testing.T) {
			got := NormalizeUsage(fixture.Input)
			if !reflect.DeepEqual(got, fixture.Want) {
				t.Fatalf("usage = %+v, want %+v", got, fixture.Want)
			}
			encoded, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			var roundTrip Usage
			if err := json.Unmarshal(encoded, &roundTrip); err != nil || !reflect.DeepEqual(got, &roundTrip) {
				t.Fatalf("round trip = %+v, err = %v", roundTrip, err)
			}
			wantCost := []byte(`"CostUSD":null`)
			if got.CostUSD != nil && *got.CostUSD == 0 {
				wantCost = []byte(`"CostUSD":0`)
			}
			if (got.CostUSD == nil || *got.CostUSD == 0) && !bytes.Contains(encoded, wantCost) {
				t.Fatalf("cost presence lost: %s", encoded)
			}
		})
	}
}

func TestUsageRetainedOnFailedAndCancelledAttempts(t *testing.T) {
	for _, state := range []State{StateFailed, StateCancelled} {
		t.Run(string(state), func(t *testing.T) {
			req := goodRequest("usage-" + string(state))
			req.Limits.Timeout = 10 * time.Millisecond
			f := &Fake{NameValue: "fake", Caps: fullCaps(), Script: FakeScript{
				Hang: state == StateCancelled,
				Result: Result{State: state, Usage: &Usage{Kind: UsageQuota,
					InputTokens: 12, Provider: "cursor", Model: "fixture-model"}},
			}}
			r, err := Run(context.Background(), f, &MemoryRecorder{}, nil, req)
			if err != nil || r.State != state || r.Usage.Kind != UsageQuota || r.Usage.InputTokens != 12 ||
				r.Usage.CostUSD != nil || r.Usage.Provider != "cursor" || r.Usage.Model != "fixture-model" {
				t.Fatalf("receipt = %+v, usage = %+v, err = %v", r, r.Usage, err)
			}
		})
	}
}

func TestUsageSurvivesTerminalContainmentMetadata(t *testing.T) {
	for _, price := range []string{"missing", "reported", "zero"} {
		for _, containment := range []string{"contained", "escape suspected"} {
			t.Run(price+"/"+containment, func(t *testing.T) {
				u := &Usage{InputTokens: 12, OutputTokens: 4, Provider: "cursor", Model: "fixture-model"}
				if price != "missing" {
					cost := 0.0
					if price == "reported" {
						cost = 0.12
					}
					u.CostUSD = &cost
				}
				base := resultMetadata(Receipt{}, Result{Model: "fixture-model", Usage: u})
				rec := &MemoryRecorder{}
				// Cleanup can return only containment and an empty usage snapshot.
				// That cannot replace consumption or invent runtime provenance.
				r, err := finishResult(context.Background(), rec, base, goodRequest("usage-containment"),
					Result{State: StateFailed, Containment: containment, Usage: &Usage{}}, nil, "")
				wantState := StateFailed
				if containment == "escape suspected" {
					wantState = StateUnknown
				}
				if err != nil || r.State != wantState || r.Containment != containment ||
					r.ActualModel != "fixture-model" || !reflect.DeepEqual(r.Usage, NormalizeUsage(u)) {
					t.Fatalf("terminal metadata lost: %+v, err = %v", r, err)
				}
				stored := rec.Receipts()
				if len(stored) != 1 || !reflect.DeepEqual(stored[0], r) {
					t.Fatalf("stored terminal metadata = %+v, want %+v", stored, r)
				}
			})
		}
	}
}
