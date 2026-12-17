package handlers

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/pitabwire/frame/v2/security"
	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
)

// GoalHandler handles goal-related HTTP endpoints.
type GoalHandler struct {
	goalSvc  *business.GoalService
	coachSvc *business.CoachService
}

// NewGoalHandler creates a goal handler.
func NewGoalHandler(goalSvc *business.GoalService, coachSvc *business.CoachService) *GoalHandler {
	return &GoalHandler{goalSvc: goalSvc, coachSvc: coachSvc}
}

// RegisterRoutes registers goal routes on the given mux.
func (h *GoalHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/goals", h.CreateGoal)
	mux.HandleFunc("GET /api/v1/goals", h.ListGoals)
	mux.HandleFunc("GET /api/v1/goals/{id}", h.GetGoal)
	mux.HandleFunc("PUT /api/v1/goals/{id}", h.UpdateGoal)
	mux.HandleFunc("POST /api/v1/goals/{id}/pause", h.PauseGoal)
	mux.HandleFunc("POST /api/v1/goals/{id}/resume", h.ResumeGoal)
	mux.HandleFunc("POST /api/v1/goals/{id}/complete", h.CompleteGoal)
	mux.HandleFunc("POST /api/v1/goals/{id}/abandon", h.AbandonGoal)
	mux.HandleFunc("GET /api/v1/goals/{id}/dashboard", h.GetDashboard)
}

func (h *GoalHandler) CreateGoal(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := getUserID(ctx)

	var req struct {
		Title       string `json:"title"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Title == "" {
		writeError(w, http.StatusBadRequest, "title is required")
		return
	}

	goal, err := h.goalSvc.CreateGoal(ctx, userID, req.Title, req.Description)
	if err != nil {
		util.Log(ctx).WithError(err).Error("create goal failed")
		writeError(w, http.StatusInternalServerError, "failed to create goal")
		return
	}

	writeJSON(w, http.StatusCreated, goal)
}

func (h *GoalHandler) ListGoals(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := getUserID(ctx)
	status := r.URL.Query().Get("status")

	goals, err := h.goalSvc.ListGoals(ctx, userID, status)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list goals")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"goals": goals})
}

func (h *GoalHandler) GetGoal(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	goalID := r.PathValue("id")

	goal, err := h.goalSvc.GetGoal(ctx, goalID)
	if err != nil {
		writeError(w, http.StatusNotFound, "goal not found")
		return
	}

	writeJSON(w, http.StatusOK, goal)
}

func (h *GoalHandler) UpdateGoal(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := getUserID(ctx)
	goalID := r.PathValue("id")

	var req struct {
		Title       string `json:"title"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	goal, err := h.goalSvc.UpdateGoal(ctx, userID, goalID, req.Title, req.Description)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update goal")
		return
	}

	writeJSON(w, http.StatusOK, goal)
}

func (h *GoalHandler) PauseGoal(w http.ResponseWriter, r *http.Request) {
	h.transitionGoal(w, r, models.GoalStatusPaused)
}

func (h *GoalHandler) ResumeGoal(w http.ResponseWriter, r *http.Request) {
	h.transitionGoal(w, r, models.GoalStatusActive)
}

func (h *GoalHandler) CompleteGoal(w http.ResponseWriter, r *http.Request) {
	h.transitionGoal(w, r, models.GoalStatusCompleted)
}

func (h *GoalHandler) AbandonGoal(w http.ResponseWriter, r *http.Request) {
	h.transitionGoal(w, r, models.GoalStatusAbandoned)
}

func (h *GoalHandler) transitionGoal(w http.ResponseWriter, r *http.Request, status models.GoalStatus) {
	ctx := r.Context()
	userID := getUserID(ctx)
	goalID := r.PathValue("id")

	var req struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	goal, err := h.goalSvc.TransitionGoal(ctx, userID, goalID, status, req.Reason)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to transition goal")
		return
	}

	writeJSON(w, http.StatusOK, goal)
}

func (h *GoalHandler) GetDashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	goalID := r.PathValue("id")

	dashboard, err := h.coachSvc.GetGoalDashboard(ctx, goalID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get dashboard")
		return
	}

	writeJSON(w, http.StatusOK, dashboard)
}

func getUserID(ctx context.Context) string {
	claims := security.ClaimsFromContext(ctx)
	if claims != nil {
		sub, _ := claims.GetSubject()
		return sub
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		// Headers already sent; best-effort log only.
		util.Log(context.Background()).WithError(err).Debug("failed to encode JSON response")
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
