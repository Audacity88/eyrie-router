package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/Audacity88/eyrie-router/internal/picker"
)

var pickerFeedbackDir = picker.FeedbackDir

func pickerFeedbackStore() (*picker.FeedbackStore, error) {
	eng, err := pickerEngine()
	if err != nil {
		return nil, err
	}
	return &picker.FeedbackStore{Dir: pickerFeedbackDir(), Engine: eng, Sources: pickerSourcesDir()}, nil
}

func feedbackError(w http.ResponseWriter, err error) {
	status, msg := http.StatusInternalServerError, "could not read or save feedback"
	switch {
	case errors.Is(err, picker.ErrFeedbackBadRequest):
		status, msg = http.StatusBadRequest, "choose a different eligible offering from this saved answer, and enter an author and reason"
	case errors.Is(err, picker.ErrFeedbackPrivate):
		status, msg = http.StatusForbidden, "this feedback cannot be shared with the team; choose private visibility"
	case errors.Is(err, picker.ErrFeedbackPreview):
		status, msg = http.StatusConflict, "feedback changed; preview again before saving"
	case errors.Is(err, picker.ErrFeedbackConflict):
		status, msg = http.StatusConflict, "this author already saved different feedback for this answer and ranking"
	}
	writeJSON(w, status, map[string]string{"error": msg})
}

func (s *Server) handlePickerFeedbackPreview(w http.ResponseWriter, r *http.Request) {
	s.handlePickerFeedback(w, r, false)
}
func (s *Server) handlePickerFeedbackSave(w http.ResponseWriter, r *http.Request) {
	s.handlePickerFeedback(w, r, true)
}

func (s *Server) handlePickerFeedback(w http.ResponseWriter, r *http.Request, save bool) {
	var req picker.FeedbackRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		feedbackError(w, picker.ErrFeedbackBadRequest)
		return
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		feedbackError(w, picker.ErrFeedbackBadRequest)
		return
	}
	store, err := pickerFeedbackStore()
	if err != nil {
		feedbackError(w, err)
		return
	}
	if save {
		rec, err := store.Save(r.Context(), req)
		if err != nil {
			feedbackError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, rec)
	} else {
		p, err := store.Preview(r.Context(), req)
		if err != nil {
			feedbackError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, p)
	}
}

func (s *Server) handlePickerFeedbackList(w http.ResponseWriter, r *http.Request) {
	store, err := pickerFeedbackStore()
	if err != nil {
		feedbackError(w, err)
		return
	}
	audience := "team"
	if r.URL.Query().Get("audience") == "dan" {
		audience = "dan"
	}
	items, err := store.List(r.Context(), r.PathValue("answer"), audience)
	if err != nil {
		feedbackError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}
