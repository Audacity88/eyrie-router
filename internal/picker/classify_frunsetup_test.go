package picker

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

type frunSetupLLM struct {
	budgets  []int
	systems  []string
	prompts  []string
	err      error
	always   bool
	unpriced bool
}

func (*frunSetupLLM) ModelName() string { return "fake-reasoning-model" }

func (f *frunSetupLLM) Complete(_ context.Context, system, prompt string, budget int) (string, CallStat, error) {
	f.budgets = append(f.budgets, budget)
	f.systems = append(f.systems, system)
	f.prompts = append(f.prompts, prompt)
	cost := 0.001
	st := CallStat{Model: f.ModelName(), InputTokens: 20, OutputTokens: budget, LatencyMS: 10, CostUSD: &cost}
	if f.unpriced {
		st.CostUSD = nil
	}
	if f.err != nil && (len(f.budgets) == 1 || f.always) {
		return `{"types":`, st, f.err
	}
	return `{"types":["coding.debug"]}`, st, nil
}

func TestFRUNSetupClassifierBudget(t *testing.T) {
	f := &frunSetupLLM{}
	types, st, err := NewLLMClassifier(f).Classify(context.Background(), "Fix a Go panic")
	if err != nil || !reflect.DeepEqual(types, []string{"coding.debug"}) {
		t.Fatalf("classification = %v, %v", types, err)
	}
	if !reflect.DeepEqual(f.budgets, []int{1024}) || st.Purpose != "classify" {
		t.Fatalf("budgets = %v; purpose = %s", f.budgets, st.Purpose)
	}
	if !reflect.DeepEqual(f.systems, []string{"You classify tasks. Reply with JSON only."}) {
		t.Fatalf("system prompts = %q", f.systems)
	}
}

func TestFRUNSetupClassifierRetriesTokenLimit(t *testing.T) {
	for _, unpriced := range []bool{false, true} {
		f := &frunSetupLLM{err: errors.New("fake-reasoning-model hit max_tokens (1024)"), unpriced: unpriced}
		types, st, err := NewLLMClassifier(f).Classify(context.Background(), "Fix a Go panic")
		if err != nil || !reflect.DeepEqual(types, []string{"coding.debug"}) {
			t.Fatalf("classification = %v, %v", types, err)
		}
		if !reflect.DeepEqual(f.budgets, []int{1024, 4096}) {
			t.Fatalf("budgets = %v", f.budgets)
		}
		if !reflect.DeepEqual(f.systems, []string{"You classify tasks. Reply with JSON only.", "You classify tasks. Reply with JSON only."}) || f.prompts[0] != f.prompts[1] {
			t.Fatalf("retry changed classifier prompts: systems = %q; prompts = %q", f.systems, f.prompts)
		}
		if st.InputTokens != 40 || st.OutputTokens != 5120 || st.LatencyMS != 20 || st.Purpose != "classify" {
			t.Fatalf("retry statistics = %+v", st)
		}
		if unpriced && st.CostUSD != nil || !unpriced && (st.CostUSD == nil || *st.CostUSD != 0.002) {
			t.Fatalf("retry cost = %v, unpriced = %v", st.CostUSD, unpriced)
		}
	}
}

func TestFRUNSetupClassifierRetryBounded(t *testing.T) {
	f := &frunSetupLLM{err: errors.New("fake-reasoning-model hit max_tokens (4096)"), always: true}
	_, _, err := NewLLMClassifier(f).Classify(context.Background(), "Fix a Go panic")
	if !errors.Is(err, f.err) || !reflect.DeepEqual(f.budgets, []int{1024, 4096}) {
		t.Fatalf("budgets = %v; error = %v", f.budgets, err)
	}
}

func TestFRUNSetupClassifierDoesNotRetryOtherErrors(t *testing.T) {
	f := &frunSetupLLM{err: errors.New("fake-reasoning-model returned 401")}
	_, _, err := NewLLMClassifier(f).Classify(context.Background(), "Fix a Go panic")
	if !errors.Is(err, f.err) || len(f.budgets) != 1 {
		t.Fatalf("budgets = %v; error = %v", f.budgets, err)
	}
}

func TestFRUNSetupClassifierDoesNotRetryCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := &frunSetupLLM{err: errors.New("fake-reasoning-model hit max_tokens (1024)")}
	_, _, err := NewLLMClassifier(f).Classify(ctx, "Fix a Go panic")
	if !errors.Is(err, f.err) || len(f.budgets) != 1 {
		t.Fatalf("budgets = %v; error = %v", f.budgets, err)
	}
}
