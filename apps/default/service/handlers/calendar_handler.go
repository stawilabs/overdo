package handlers

import (
	"html"
	"net/http"

	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
)

const upcomingEventsLimit = 10

// OAuthCallbackPrefix is the path prefix of the provider redirects. These are
// browser redirects without a bearer token; the signed state authenticates them.
const OAuthCallbackPrefix = "/auth/"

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
	mux.HandleFunc("GET "+OAuthCallbackPrefix+"google/callback", h.callback(models.CalendarProviderGoogle))
	mux.HandleFunc("GET "+OAuthCallbackPrefix+"microsoft/callback", h.callback(models.CalendarProviderMicrosoft))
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

func (h *CalendarHandler) callback(provider models.CalendarProvider) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if providerErr := q.Get("error"); providerErr != "" {
			writeCallbackPage(w, http.StatusBadRequest, "Calendar not connected: "+providerErr)
			return
		}
		code, state := q.Get("code"), q.Get("state")
		if code == "" || state == "" {
			writeCallbackPage(w, http.StatusBadRequest, "Calendar not connected: the link is incomplete.")
			return
		}
		if err := h.calSvc.HandleOAuthCallback(r.Context(), provider, state, code); err != nil {
			util.Log(r.Context()).WithError(err).Warn("oauth callback failed", "provider", string(provider))
			writeCallbackPage(w, http.StatusBadRequest,
				"Calendar not connected. The link may have expired; start again from the app.")
			return
		}
		writeCallbackPage(w, http.StatusOK, "Calendar connected. You can close this window.")
	}
}

func writeCallbackPage(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'")
	w.WriteHeader(status)
	_, _ = w.Write([]byte("<!DOCTYPE html><html><body><p>" + html.EscapeString(msg) + "</p></body></html>"))
}
