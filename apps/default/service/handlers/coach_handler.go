package handlers

import (
	"net/http"
	"time"

	"stawi.org/overdo/apps/default/service/business"
)

// CoachHandler handles proposals, sessions, blockers and encouragement.
type CoachHandler struct {
	coachSvc *business.CoachService
}

// NewCoachHandler creates a coach handler.
func NewCoachHandler(coachSvc *business.CoachService) *CoachHandler {
	return &CoachHandler{coachSvc: coachSvc}
}

// RegisterRoutes registers coach routes on mux.
func (h *CoachHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/goals/{id}/propose", h.ProposeNextAction)
	mux.HandleFunc("POST /api/v1/goals/{id}/accept", h.AcceptProposal)
	mux.HandleFunc("POST /api/v1/goals/{id}/reject", h.RejectProposal)
	mux.HandleFunc("GET /api/v1/goals/{id}/encourage", h.GetEncouragement)
	mux.HandleFunc("POST /api/v1/goals/{id}/sessions/complete", h.CompleteSession)
	mux.HandleFunc("POST /api/v1/goals/{id}/blocked", h.ReportBlocked)
}

// ProposeNextAction asks the coach for the next action.
func (h *CoachHandler) ProposeNextAction(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		Message string `json:"message"`
	}
	if !decodeBody(w, r, &req, true) {
		return
	}
	proposal, err := h.coachSvc.ProposeNextAction(r.Context(), uid, r.PathValue("id"), req.Message)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, proposal)
}

// AcceptProposal accepts the open proposal and schedules it when a calendar is connected.
func (h *CoachHandler) AcceptProposal(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		DurationMinutes int        `json:"duration_minutes"`
		ScheduledAt     *time.Time `json:"scheduled_at"` // RFC 3339, optional
	}
	if !decodeBody(w, r, &req, true) {
		return
	}
	if req.ScheduledAt != nil && !req.ScheduledAt.After(time.Now()) {
		writeError(w, http.StatusBadRequest, "scheduled_at must be in the future")
		return
	}
	result, err := h.coachSvc.AcceptProposal(
		r.Context(), uid, r.PathValue("id"), "", req.DurationMinutes, req.ScheduledAt)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// RejectProposal rejects the open proposal.
func (h *CoachHandler) RejectProposal(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if !decodeBody(w, r, &req, true) {
		return
	}
	if err := h.coachSvc.RejectProposal(r.Context(), uid, r.PathValue("id"), "", req.Reason); err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"rejected": true})
}

// GetEncouragement returns effort-based recognition.
func (h *CoachHandler) GetEncouragement(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	text, err := h.coachSvc.GetEncouragement(r.Context(), uid, r.PathValue("id"))
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"encouragement": text})
}

// CompleteSession records a work session.
func (h *CoachHandler) CompleteSession(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		DurationMinutes int    `json:"duration_minutes"`
		Notes           string `json:"notes"`
		TaskCompleted   bool   `json:"task_completed"`
	}
	if !decodeBody(w, r, &req, false) {
		return
	}
	if err := h.coachSvc.CompleteSession(r.Context(), uid, r.PathValue("id"), "",
		req.DurationMinutes, req.Notes, req.TaskCompleted); err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"completed": true})
}

// ReportBlocked records a blocker.
func (h *CoachHandler) ReportBlocked(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		Description string `json:"description"`
		Category    string `json:"category"`
	}
	if !decodeBody(w, r, &req, false) {
		return
	}
	if err := h.coachSvc.ReportBlocked(r.Context(), uid, r.PathValue("id"), req.Description, req.Category); err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"reported": true})
}
