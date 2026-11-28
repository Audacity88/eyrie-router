package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"github.com/Audacity88/eyrie-router/internal/picker"
)

// registerPickerRoutes adds the model picker API (docs/picker/README.md
// section 3). The /picker page itself is served by the SPA fallback.
func (s *Server) registerPickerRoutes() {
	s.registerPickerWorkerRoutes()
	s.mux.HandleFunc("POST /api/picker/recommend", s.handlePickerRecommend)
	s.mux.HandleFunc("POST /api/picker/preview", s.handlePickerPreview)
	s.mux.HandleFunc("GET /api/picker/catalog", s.handlePickerCatalog)
}

// pickerEngine is swapped in tests.
var pickerEngine = picker.Default

func (s *Server) currentPickerEngine() (*picker.Engine, error) {
	if s.vault == nil {
		return pickerEngine()
	}
	return picker.RuntimeEngine(s.vault)
}

func (s *Server) handlePickerRecommend(w http.ResponseWriter, r *http.Request) {
	s.handlePicker(w, r, false)
}

// handlePickerPreview returns Jev's quick estimate (same request body).
func (s *Server) handlePickerPreview(w http.ResponseWriter, r *http.Request) {
	s.handlePicker(w, r, true)
}

func (s *Server) handlePicker(w http.ResponseWriter, r *http.Request, preview bool) {
	if !s.allowPickerLivePeer(w, r) {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 512<<10))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot read body"})
		return
	}
	var req picker.Request
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	if err := picker.ValidateRequest(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	eng, err := s.currentPickerEngine()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "picker unavailable: " + err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	live, err := eng.RecommendWithLive(ctx, req, s.pickerLiveSource(), preview)
	if err != nil {
		if picker.IsRequestError(err) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, picker.ErrRankerUnavailable) {
			// No key for the ranking model: say so plainly; the page keeps
			// the quick estimate it already has (PK-D7).
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error": picker.ConfigurationHint() + " Only the quick estimate is available.",
				"code":  "ranker_unavailable",
			})
			return
		}
		slog.Warn("picker: recommend failed", "error", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, pickerLiveAnswer{Response: live.Response, LiveAgents: live.LiveAgents, Offerings: live.Offerings})
}

// pickerCatalogView is what the "using" popover needs: surfaces, plans,
// models, and the offerings themselves (for names in results).
type pickerCatalogView struct {
	Updated    string                `json:"updated"`
	LiveAgents []picker.LiveAgent    `json:"live_agents,omitempty"`
	Surfaces   []string              `json:"surfaces"`
	Plans      []string              `json:"plans"`
	Models     []pickerModelView     `json:"models"`
	Offerings  []picker.LiveOffering `json:"offerings"`
	// Rankers: models the page may choose to write the full answer
	// (default first); empty when the ranker is pinned.
	Rankers []picker.RankerOption `json:"rankers"`
}

type pickerModelView struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Maker    string   `json:"maker"`
	Surfaces []string `json:"surfaces"`
}

func (s *Server) handlePickerCatalog(w http.ResponseWriter, r *http.Request) {
	if !s.allowPickerLivePeer(w, r) {
		return
	}
	eng, err := s.currentPickerEngine()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "picker unavailable: " + err.Error()})
		return
	}
	live, err := eng.LoadLiveCatalog(r.Context(), s.pickerLiveSource())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	v := buildPickerCatalogView(live.Catalog)
	v.LiveAgents = live.LiveAgents
	for i := range v.Offerings {
		v.Offerings[i].LiveAgents = live.Offerings[i].LiveAgents
	}
	v.Rankers = eng.Rankers()
	if v.Rankers == nil {
		v.Rankers = []picker.RankerOption{}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, v)
}

func buildPickerCatalogView(cat *picker.Catalog) pickerCatalogView {
	// The catalog page is a team view: local offerings lose machine details
	// (picker.ProjectOffering), as in recommendation responses.
	offs := make([]picker.LiveOffering, len(cat.Offerings))
	for i, o := range cat.Offerings {
		offs[i] = picker.LiveOffering{Offering: picker.ProjectOffering(o)}
	}
	v := pickerCatalogView{Updated: cat.Updated, Offerings: offs}
	surf := map[string]bool{}
	plans := map[string]bool{}
	models := map[string]*pickerModelView{}
	var order []string
	for _, o := range cat.Offerings {
		surf[o.Surface] = true
		for _, p := range o.Access.Plans {
			plans[p] = true
		}
		if len(o.Access.Plans) == 0 && o.Access.API {
			plans[picker.PlanAPI] = true
		}
		m := models[o.Model.ID]
		if m == nil {
			m = &pickerModelView{ID: o.Model.ID, Name: o.Model.Name, Maker: o.Model.Maker}
			models[o.Model.ID] = m
			order = append(order, o.Model.ID)
		}
		if !containsStr(m.Surfaces, o.Surface) {
			m.Surfaces = append(m.Surfaces, o.Surface)
		}
	}
	for _, s := range picker.Surfaces {
		if surf[s] {
			v.Surfaces = append(v.Surfaces, s)
		}
	}
	for p := range plans {
		v.Plans = append(v.Plans, p)
	}
	sort.Strings(v.Plans)
	// The team reaches most cloud models through its TrueFoundry gateway.
	v.Plans = append([]string{picker.PlanTFY}, v.Plans...)
	for _, id := range order {
		v.Models = append(v.Models, *models[id])
	}
	return v
}

func containsStr(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}
