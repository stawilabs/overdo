package handlers

import (
	"encoding/json"
	"net/http"

	"stawi.org/overdo/apps/default/service/business"
)

// PreferencesHandler handles user preferences endpoints.
type PreferencesHandler struct {
	prefSvc *business.PreferencesService
}

// NewPreferencesHandler creates a preferences handler.
func NewPreferencesHandler(prefSvc *business.PreferencesService) *PreferencesHandler {
	return &PreferencesHandler{prefSvc: prefSvc}
}

// RegisterRoutes registers preferences routes on the given mux.
func (h *PreferencesHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/preferences", h.GetPreferences)
	mux.HandleFunc("PUT /api/v1/preferences", h.UpdatePreferences)
}

func (h *PreferencesHandler) GetPreferences(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := getUserID(ctx)

	prefs, err := h.prefSvc.GetOrCreate(ctx, userID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get preferences")
		return
	}

	writeJSON(w, http.StatusOK, prefs)
}

func (h *PreferencesHandler) UpdatePreferences(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := getUserID(ctx)

	var req struct {
		Timezone           string `json:"timezone"`
		WorkingHoursStart  string `json:"working_hours_start"`
		WorkingHoursEnd    string `json:"working_hours_end"`
		CalendarProvider   string `json:"calendar_provider"`
		CalendarID         string `json:"calendar_id"`
		ReviewFrequency    string `json:"review_frequency"`
		ReviewSessionCount int    `json:"review_session_count"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	prefs, err := h.prefSvc.Update(ctx, userID, &business.PreferencesUpdate{
		Timezone:           req.Timezone,
		WorkingHoursStart:  req.WorkingHoursStart,
		WorkingHoursEnd:    req.WorkingHoursEnd,
		CalendarProvider:   req.CalendarProvider,
		CalendarID:         req.CalendarID,
		ReviewFrequency:    req.ReviewFrequency,
		ReviewSessionCount: req.ReviewSessionCount,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update preferences")
		return
	}

	writeJSON(w, http.StatusOK, prefs)
}
