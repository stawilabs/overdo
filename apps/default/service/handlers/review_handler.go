package handlers

import (
	"encoding/json"
	"net/http"

	"stawi.org/overdo/apps/default/service/business"
)

// ReviewHandler handles review loop endpoints.
type ReviewHandler struct {
	reviewSvc *business.ReviewService
}

// NewReviewHandler creates a review handler.
func NewReviewHandler(reviewSvc *business.ReviewService) *ReviewHandler {
	return &ReviewHandler{reviewSvc: reviewSvc}
}

// RegisterRoutes registers review routes on the given mux.
func (h *ReviewHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/goals/{id}/reviews/start", h.StartReview)
	mux.HandleFunc("POST /api/v1/goals/{id}/reviews/submit", h.SubmitReview)
}

func (h *ReviewHandler) StartReview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := getUserID(ctx)
	goalID := r.PathValue("id")

	if err := h.reviewSvc.StartReview(ctx, userID, goalID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start review")
		return
	}

	writeJSON(w, http.StatusOK, map[string]bool{"started": true})
}

func (h *ReviewHandler) SubmitReview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := getUserID(ctx)
	goalID := r.PathValue("id")

	var req struct {
		WhatWentWell string `json:"what_went_well"`
		WhatWasHard  string `json:"what_was_hard"`
		WhatToChange string `json:"what_to_change"`
		Confidence   int    `json:"confidence"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	answers := &business.ReviewAnswers{
		WhatWentWell: req.WhatWentWell,
		WhatWasHard:  req.WhatWasHard,
		WhatToChange: req.WhatToChange,
		Confidence:   req.Confidence,
	}

	improvement, err := h.reviewSvc.SubmitReview(ctx, userID, goalID, answers)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to submit review")
		return
	}

	writeJSON(w, http.StatusOK, improvement)
}
