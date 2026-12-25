package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// PickerRecommender is the only picker capability available to the bridge.
// Implementations must honor context cancellation, validate with the local
// picker API, and run Recommend with audience "team" through picker before
// extracting rankings. Reasons and refs must come from that projected result,
// never from raw observations, local inventory or ranker output. There is no
// dispatch, source-content fetch or management proxy in this interface.
// The real adapter waits until the private picker stack lands on main.
type PickerRecommender interface {
	Recommend(context.Context, PickerRequest) (*PickerRecommendation, error)
}

// PickerRequest matches the local recommendation input. The bridge only
// permits the team audience, regardless of URL query parameters.
type PickerRequest struct {
	Task       string   `json:"task"`
	FullPrompt *string  `json:"full_prompt"`
	Surfaces   []string `json:"surfaces"`
	OnlyPlans  []string `json:"only_plans"`
	HavePlans  []string `json:"have_plans,omitempty"`
	Ranker     string   `json:"ranker,omitempty"`
	Models     []string `json:"models"`
	Priority   string   `json:"priority"`
	Audience   string   `json:"audience"`
}

// PickerRecommendation deliberately excludes catalog/access data, evidence
// text, debug metadata and dispatch details. TeamProjected is an adapter
// assertion that picker has run; absent confirmation fails closed. It is never
// serialized and is not a substitute for the picker's audience gate.
type PickerRecommendation struct {
	TeamProjected bool                    `json:"-"`
	Rankings      map[string][]PickerPick `json:"rankings"`
}

type PickerPick struct {
	Offering string   `json:"offering"`
	TiedWith []string `json:"tied_with,omitempty"`
	Why      string   `json:"why"`
	Refs     []string `json:"refs"`
}

// ErrPickerUnavailable lets an adapter report missing picker configuration
// without disclosing file paths, credentials or provider error details.
var ErrPickerUnavailable = errors.New("picker unavailable")

// ErrPickerBadRequest reports local picker validation failures using a fixed
// bridge response rather than exposing the adapter's error text.
var ErrPickerBadRequest = errors.New("invalid picker request")

func (s *Server) handlePickerRecommend(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body) // wrap has already applied the 64 KB cap
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "too_large"})
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_body"})
		}
		return
	}
	var req PickerRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.Decode(new(any)) != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_json"})
		return
	}
	if req.Audience != "" && req.Audience != "team" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_audience"})
		return
	}
	req.Audience = "team"
	req.Task = strings.TrimSpace(req.Task)
	if req.FullPrompt != nil {
		prompt := strings.TrimSpace(*req.FullPrompt)
		req.FullPrompt = &prompt
		if prompt == "" {
			req.FullPrompt = nil
		}
	}
	if req.Task == "" && req.FullPrompt == nil || len(req.Task) > 4000 || req.Models != nil && len(req.Models) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request"})
		return
	}
	if req.Priority == "" {
		req.Priority = "balanced"
	}
	switch req.Priority {
	case "balanced", "quality", "price", "speed", "privacy":
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request"})
		return
	}
	if s.picker == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "picker_unavailable"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.pickerTimeout)
	defer cancel()
	resp, err := s.picker.Recommend(ctx, req)
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "picker_timeout"})
	case errors.Is(ctx.Err(), context.Canceled), errors.Is(err, context.Canceled):
		writeJSON(w, http.StatusRequestTimeout, map[string]string{"error": "picker_canceled"})
	case errors.Is(err, ErrPickerUnavailable):
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "picker_unavailable"})
	case errors.Is(err, ErrPickerBadRequest):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request"})
	case err != nil:
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "picker_failed"})
	case resp == nil || !resp.TeamProjected:
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "picker_unprojected"})
	default:
		writeJSON(w, http.StatusOK, resp)
	}
}
