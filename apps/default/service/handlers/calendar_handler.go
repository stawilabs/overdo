package handlers

import (
	"encoding/json"
	"net/http"

	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
)

const upcomingEventsLimit = 10

// CalendarHandler handles calendar integration endpoints.
type CalendarHandler struct {
	calSvc  *business.CalendarService
	prefSvc *business.PreferencesService
}

// NewCalendarHandler creates a calendar handler.
func NewCalendarHandler(calSvc *business.CalendarService, prefSvc *business.PreferencesService) *CalendarHandler {
	return &CalendarHandler{calSvc: calSvc, prefSvc: prefSvc}
}

// RegisterRoutes registers calendar routes on the given mux.
func (h *CalendarHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/calendar/connect", h.ConnectCalendar)
	mux.HandleFunc("GET /api/v1/calendar/upcoming", h.ListUpcoming)
	mux.HandleFunc("GET /auth/google/callback", h.GoogleCallback)
	mux.HandleFunc("GET /auth/microsoft/callback", h.MicrosoftCallback)
}

func (h *CalendarHandler) ConnectCalendar(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Provider string `json:"provider"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	provider := models.CalendarProvider(req.Provider)
	if provider != models.CalendarProviderGoogle && provider != models.CalendarProviderMicrosoft {
		writeError(w, http.StatusBadRequest, "provider must be 'google' or 'microsoft'")
		return
	}

	userID := getUserID(r.Context())
	state := userID + ":" + req.Provider

	authURL, err := h.calSvc.GetAuthURL(provider, state)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get auth URL")
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"auth_url": authURL})
}

func (h *CalendarHandler) GoogleCallback(w http.ResponseWriter, r *http.Request) {
	h.handleCallback(w, r, models.CalendarProviderGoogle)
}

func (h *CalendarHandler) MicrosoftCallback(w http.ResponseWriter, r *http.Request) {
	h.handleCallback(w, r, models.CalendarProviderMicrosoft)
}

func (h *CalendarHandler) handleCallback(w http.ResponseWriter, r *http.Request, provider models.CalendarProvider) {
	ctx := r.Context()
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")

	if code == "" {
		writeError(w, http.StatusBadRequest, "missing authorization code")
		return
	}

	// Extract userID from state (format: "userID:provider").
	userID := state
	for i, c := range state {
		if c == ':' {
			userID = state[:i]
			break
		}
	}

	if err := h.calSvc.HandleOAuthCallback(ctx, userID, provider, code); err != nil {
		util.Log(ctx).WithError(err).Error("oauth callback failed", "provider", string(provider))
		writeError(w, http.StatusInternalServerError, "failed to connect calendar")
		return
	}

	// Update user preferences with the connected provider.
	if _, err := h.prefSvc.Update(ctx, userID, &business.PreferencesUpdate{
		CalendarProvider: string(provider),
	}); err != nil {
		util.Log(ctx).WithError(err).Warn("failed to update calendar preference")
	}

	w.Header().Set("Content-Type", "text/html")
	w.WriteHeader(http.StatusOK)
	if _, writeErr := w.Write(
		[]byte("<html><body><h1>Calendar connected!</h1><p>You can close this window.</p></body></html>"),
	); writeErr != nil {
		util.Log(ctx).WithError(writeErr).Debug("oauth success page write failed")
	}
}

func (h *CalendarHandler) ListUpcoming(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := getUserID(ctx)

	entries, err := h.calSvc.ListUpcoming(ctx, userID, upcomingEventsLimit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list upcoming")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}
