package server

import (
	"net/http"
	"slices"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

type workerUsageTotal struct {
	Kind         harness.UsageKind `json:"kind"`
	USD          *float64          `json:"usd"`
	InputTokens  int64             `json:"input_tokens"`
	OutputTokens int64             `json:"output_tokens"`
	Count        int               `json:"count"`
}

// One latest receipt per attempt, including unresolved and in-flight attempts.
// Lifecycle steps are snapshots, not additional charges. Retries retain the
// original request ID and are never folded into the most recent attempt.
func (s *Server) handleCodexWorkerRequest(w http.ResponseWriter, r *http.Request) {
	requestID := r.PathValue("request")
	s.codexWorkerMu.Lock()
	var records []codexWorkerRecord
	for _, job := range s.codexWorkers {
		record := job.recorder.snapshot()
		if record.RequestID == requestID {
			records = append(records, record)
		}
	}
	s.codexWorkerMu.Unlock()
	if len(records) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "request unavailable"})
		return
	}
	slices.SortFunc(records, func(a, b codexWorkerRecord) int {
		if a.AttemptID < b.AttemptID {
			return -1
		}
		if a.AttemptID > b.AttemptID {
			return 1
		}
		return 0
	})
	attempts := make([]harness.Receipt, 0, len(records))
	byKind := make(map[harness.UsageKind]*workerUsageTotal)
	for _, record := range records {
		last := harness.Receipt{RequestID: record.RequestID, TaskID: record.TaskID,
			AttemptID: record.AttemptID, Harness: record.Preflight.Harness,
			Model: record.Preflight.Model, State: harness.StateDispatching}
		if len(record.Receipts) > 0 {
			last = record.Receipts[len(record.Receipts)-1]
		}
		last.Usage = harness.NormalizeUsage(last.Usage)
		attempts = append(attempts, last)
		u := last.Usage
		total := byKind[u.Kind]
		if total == nil {
			total = &workerUsageTotal{Kind: u.Kind}
			byKind[u.Kind] = total
		}
		total.Count++
		total.InputTokens += u.InputTokens
		total.OutputTokens += u.OutputTokens
		if u.CostUSD != nil {
			if total.USD == nil {
				total.USD = new(float64)
			}
			*total.USD += *u.CostUSD
		}
	}
	totals := make([]workerUsageTotal, 0, len(byKind))
	for _, kind := range []harness.UsageKind{harness.UsageReported, harness.UsageEstimated, harness.UsageQuota, harness.UsageUnknown} {
		if total := byKind[kind]; total != nil {
			totals = append(totals, *total)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"request_id": requestID, "attempts": attempts, "usage_total": totals})
}
