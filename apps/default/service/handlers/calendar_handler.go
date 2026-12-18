package handlers

import (
	"net/http"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
)

const upcomingEventsLimit = 10

// CalendarHandler handles calendar connection and listing.
type CalendarHandler struct {
	calSvc *business.CalendarService
}

// NewCalendarHandler creates a calendar handler.
func NewCalendarHandler(calSvc *business.CalendarService) *CalendarHandler {
	return &CalendarHandler{calSvc: calSvc}
}

// RegisterRoutes registers calendar routes on mux.
func (h *CalendarHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/calendar/connect", h.ConnectCalendar)
	mux.HandleFunc("POST /api/v1/calendar/disconnect", h.DisconnectCalendar)
	mux.HandleFunc("GET /api/v1/calendar/upcoming", h.ListUpcoming)
	mux.HandleFunc("POST /api/v1/calendar/callback", h.CompleteConnection)
}

type providerRequest struct {
	Provider string `json:"provider"`
}

// ConnectCalendar returns the provider authorization URL for the caller.
func (h *CalendarHandler) ConnectCalendar(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	var req providerRequest
	if !decodeBody(w, r, &req, false) {
		return
	}
	authURL, err := h.calSvc.GetAuthURL(uid, models.CalendarProvider(req.Provider))
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"auth_url": authURL})
}

// DisconnectCalendar forgets the caller's tokens for a provider.
func (h *CalendarHandler) DisconnectCalendar(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	var req providerRequest
	if !decodeBody(w, r, &req, false) {
		return
	}
	if err := h.calSvc.Disconnect(r.Context(), uid, models.CalendarProvider(req.Provider)); err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"disconnected": true})
}

// ListUpcoming lists the caller's scheduled work blocks.
func (h *CalendarHandler) ListUpcoming(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	entries, err := h.calSvc.ListUpcoming(r.Context(), uid, upcomingEventsLimit)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

type callbackRequest struct {
	Provider string `json:"provider"`
	Code     string `json:"code"`
	State    string `json:"state"`
}

// CompleteConnection finishes the OAuth flow. The provider redirects the
// browser to the client app, which posts code and state here with the user's
// token; the state must belong to that same user, so a link started by
// someone else cannot attach the caller's calendar to their account.
func (h *CalendarHandler) CompleteConnection(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	var req callbackRequest
	if !decodeBody(w, r, &req, false) {
		return
	}
	if req.Code == "" || req.State == "" {
		writeError(w, http.StatusBadRequest, "code and state are required")
		return
	}
	err := h.calSvc.HandleOAuthCallback(r.Context(), uid, models.CalendarProvider(req.Provider), req.State, req.Code)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"connected": true})
}
