package handlers

import (
	"encoding/json"
	"net/http"

	"stawi.org/overdo/apps/default/service/business"
)

// SessionHandler handles work session endpoints.
type SessionHandler struct {
	coachSvc *business.CoachService
}

// NewSessionHandler creates a session handler.
func NewSessionHandler(coachSvc *business.CoachService) *SessionHandler {
	return &SessionHandler{coachSvc: coachSvc}
}

// RegisterRoutes registers session routes on the given mux.
func (h *SessionHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/goals/{id}/sessions/complete", h.CompleteSession)
	mux.HandleFunc("POST /api/v1/goals/{id}/blocked", h.ReportBlocked)
}

func (h *SessionHandler) CompleteSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := getUserID(ctx)
	goalID := r.PathValue("id")

	var req struct {
		DurationMinutes int    `json:"duration_minutes"`
		Notes           string `json:"notes"`
		TaskCompleted   bool   `json:"task_completed"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.DurationMinutes <= 0 {
		writeError(w, http.StatusBadRequest, "duration_minutes must be positive")
		return
	}

	if err := h.coachSvc.CompleteSession(
		ctx,
		userID,
		goalID,
		req.DurationMinutes,
		req.Notes,
		req.TaskCompleted,
	); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to complete session")
		return
	}

	writeJSON(w, http.StatusOK, map[string]bool{"completed": true})
}

func (h *SessionHandler) ReportBlocked(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := getUserID(ctx)
	goalID := r.PathValue("id")

	var req struct {
		Description string `json:"description"`
		Category    string `json:"category"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Description == "" {
		writeError(w, http.StatusBadRequest, "description is required")
		return
	}

	if err := h.coachSvc.ReportBlocked(ctx, userID, goalID, req.Description, req.Category); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to report blocker")
		return
	}

	writeJSON(w, http.StatusOK, map[string]bool{"reported": true})
}
