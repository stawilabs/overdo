package handlers

import (
	"encoding/json"
	"net/http"

	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/business"
)

// CoachHandler handles coach-related HTTP endpoints.
type CoachHandler struct {
	coachSvc *business.CoachService
}

// NewCoachHandler creates a coach handler.
func NewCoachHandler(coachSvc *business.CoachService) *CoachHandler {
	return &CoachHandler{coachSvc: coachSvc}
}

// RegisterRoutes registers coach routes on the given mux.
func (h *CoachHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/goals/{id}/propose", h.ProposeNextAction)
	mux.HandleFunc("POST /api/v1/goals/{id}/accept", h.AcceptProposal)
	mux.HandleFunc("POST /api/v1/goals/{id}/reject", h.RejectProposal)
	mux.HandleFunc("GET /api/v1/goals/{id}/encourage", h.GetEncouragement)
}

func (h *CoachHandler) ProposeNextAction(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := getUserID(ctx)
	goalID := r.PathValue("id")

	var req struct {
		Message string `json:"message"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	proposal, err := h.coachSvc.ProposeNextAction(ctx, userID, goalID, req.Message)
	if err != nil {
		util.Log(ctx).WithError(err).Error("propose next action failed")
		writeError(w, http.StatusInternalServerError, "failed to propose action")
		return
	}

	writeJSON(w, http.StatusOK, proposal)
}

func (h *CoachHandler) AcceptProposal(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := getUserID(ctx)
	goalID := r.PathValue("id")

	var req struct {
		DurationMinutes int `json:"duration_minutes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if err := h.coachSvc.AcceptProposal(ctx, userID, goalID, req.DurationMinutes); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to accept proposal")
		return
	}

	writeJSON(w, http.StatusOK, map[string]bool{"accepted": true})
}

func (h *CoachHandler) RejectProposal(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := getUserID(ctx)
	goalID := r.PathValue("id")

	var req struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	if err := h.coachSvc.RejectProposal(ctx, userID, goalID, req.Reason); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to reject proposal")
		return
	}

	writeJSON(w, http.StatusOK, map[string]bool{"rejected": true})
}

func (h *CoachHandler) GetEncouragement(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	goalID := r.PathValue("id")

	encouragement, err := h.coachSvc.GetEncouragement(ctx, goalID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to generate encouragement")
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"encouragement": encouragement})
}
