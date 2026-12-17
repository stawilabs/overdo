package handlers

import (
	"net/http"

	"stawi.org/overdo/apps/default/service/business"
)

// PreferencesHandler handles user preferences.
type PreferencesHandler struct {
	prefSvc *business.PreferencesService
}

// NewPreferencesHandler creates a preferences handler.
func NewPreferencesHandler(prefSvc *business.PreferencesService) *PreferencesHandler {
	return &PreferencesHandler{prefSvc: prefSvc}
}

// RegisterRoutes registers preference routes on mux.
func (h *PreferencesHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/preferences", h.GetPreferences)
	mux.HandleFunc("PUT /api/v1/preferences", h.UpdatePreferences)
}

// GetPreferences returns the caller's preferences.
func (h *PreferencesHandler) GetPreferences(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	prefs, err := h.prefSvc.GetOrCreate(r.Context(), uid)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, prefs)
}

// UpdatePreferences applies a partial update.
func (h *PreferencesHandler) UpdatePreferences(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	var req business.PreferencesUpdate
	if !decodeBody(w, r, &req, false) {
		return
	}
	prefs, err := h.prefSvc.Update(r.Context(), uid, &req)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, prefs)
}
