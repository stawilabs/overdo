package handlers

import (
	"net/http"

	"stawi.org/overdo/apps/default/service/business"
)

// ReviewHandler handles the review loop.
type ReviewHandler struct {
	reviewSvc *business.ReviewService
}

// NewReviewHandler creates a review handler.
func NewReviewHandler(reviewSvc *business.ReviewService) *ReviewHandler {
	return &ReviewHandler{reviewSvc: reviewSvc}
}

// RegisterRoutes registers review routes on mux.
func (h *ReviewHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/goals/{id}/reviews/start", h.StartReview)
	mux.HandleFunc("POST /api/v1/goals/{id}/reviews/submit", h.SubmitReview)
}

// StartReview records that a review began.
func (h *ReviewHandler) StartReview(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	if err := h.reviewSvc.StartReview(r.Context(), uid, r.PathValue("id")); err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"started": true})
}

// SubmitReview submits answers and returns one improvement.
func (h *ReviewHandler) SubmitReview(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	var req business.ReviewAnswers
	if !decodeBody(w, r, &req, false) {
		return
	}
	improvement, err := h.reviewSvc.SubmitReview(r.Context(), uid, r.PathValue("id"), &req)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, improvement)
}
