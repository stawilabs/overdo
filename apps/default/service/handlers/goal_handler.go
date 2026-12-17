package handlers

import (
	"net/http"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
)

// GoalHandler handles goal endpoints.
type GoalHandler struct {
	goalSvc  *business.GoalService
	coachSvc *business.CoachService
}

// NewGoalHandler creates a goal handler.
func NewGoalHandler(goalSvc *business.GoalService, coachSvc *business.CoachService) *GoalHandler {
	return &GoalHandler{goalSvc: goalSvc, coachSvc: coachSvc}
}

// RegisterRoutes registers goal routes on mux.
func (h *GoalHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/goals", h.CreateGoal)
	mux.HandleFunc("GET /api/v1/goals", h.ListGoals)
	mux.HandleFunc("GET /api/v1/goals/{id}", h.GetGoal)
	mux.HandleFunc("PUT /api/v1/goals/{id}", h.UpdateGoal)
	mux.HandleFunc("POST /api/v1/goals/{id}/pause", h.transition(models.GoalStatusPaused))
	mux.HandleFunc("POST /api/v1/goals/{id}/resume", h.transition(models.GoalStatusActive))
	mux.HandleFunc("POST /api/v1/goals/{id}/complete", h.transition(models.GoalStatusCompleted))
	mux.HandleFunc("POST /api/v1/goals/{id}/abandon", h.transition(models.GoalStatusAbandoned))
	mux.HandleFunc("GET /api/v1/goals/{id}/dashboard", h.GetDashboard)
}

type goalRequest struct {
	Title       string `json:"title"`
	Description string `json:"description"`
}

// CreateGoal creates a goal.
func (h *GoalHandler) CreateGoal(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	var req goalRequest
	if !decodeBody(w, r, &req, false) {
		return
	}
	goal, err := h.goalSvc.CreateGoal(r.Context(), uid, req.Title, req.Description)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, goal)
}

// ListGoals lists the caller's goals.
func (h *GoalHandler) ListGoals(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	goals, err := h.goalSvc.ListGoals(r.Context(), uid, r.URL.Query().Get("status"))
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"goals": goals})
}

// GetGoal returns one of the caller's goals.
func (h *GoalHandler) GetGoal(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	goal, err := h.goalSvc.GetGoal(r.Context(), uid, r.PathValue("id"))
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, goal)
}

// UpdateGoal changes title and/or description.
func (h *GoalHandler) UpdateGoal(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	var req goalRequest
	if !decodeBody(w, r, &req, false) {
		return
	}
	goal, err := h.goalSvc.UpdateGoal(r.Context(), uid, r.PathValue("id"), req.Title, req.Description)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, goal)
}

func (h *GoalHandler) transition(status models.GoalStatus) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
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
		goal, err := h.goalSvc.TransitionGoal(r.Context(), uid, r.PathValue("id"), status, req.Reason)
		if err != nil {
			writeServiceError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, goal)
	}
}

// GetDashboard returns progress, effort, signals and the current task.
func (h *GoalHandler) GetDashboard(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	dashboard, err := h.coachSvc.GetGoalDashboard(r.Context(), uid, r.PathValue("id"))
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, dashboard)
}
