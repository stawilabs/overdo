package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"

	"github.com/pitabwire/frame/v3/security"
	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/conversation"
)

// JobQueue takes the work that a request starts.
type JobQueue interface {
	// QueueFire has one version of a check-in fired.
	QueueFire(ctx context.Context, checkinID string, version uint) error
}

// MaintenanceRunner makes one maintenance pass.
type MaintenanceRunner interface {
	Run(ctx context.Context) (conversation.Report, error)
}

// JobsHandler serves what Trustage calls. Trustage calls once. Only its HTTP
// client repeats a request, at once and for a 502, 503 or 504, so any failure of
// ours is a 503.
type JobsHandler struct {
	jobs    JobQueue
	upkeep  MaintenanceRunner
	callers []string
}

// NewJobsHandler creates a jobs handler for the services named in callers.
func NewJobsHandler(jobs JobQueue, upkeep MaintenanceRunner, callers []string) *JobsHandler {
	return &JobsHandler{jobs: jobs, upkeep: upkeep, callers: callers}
}

// RegisterRoutes registers the job routes on mux.
func (h *JobsHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /internal/checkins/fire", h.Fire)
	mux.HandleFunc("POST /internal/jobs/maintenance", h.Maintain)
}

type fireRequest struct {
	CheckinID string `json:"checkin_id"`
	// Version is a number or, as workflow templates write it, a string.
	Version json.Number `json:"version"`
}

// Fire queues a check-in whose time has come.
func (h *JobsHandler) Fire(w http.ResponseWriter, r *http.Request) {
	if !h.allowed(w, r) {
		return
	}
	var req fireRequest
	if !decodeBody(w, r, &req, false) {
		return
	}
	version, err := strconv.ParseUint(req.Version.String(), 10, 0)
	if err != nil || req.CheckinID == "" {
		writeError(w, http.StatusBadRequest, "checkin_id and version are required")
		return
	}
	if err = h.jobs.QueueFire(r.Context(), req.CheckinID, uint(version)); err != nil {
		util.Log(r.Context()).WithError(err).Error("could not queue a check-in", "checkin_id", req.CheckinID)
		writeError(w, http.StatusServiceUnavailable, "try again")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"result": "queued"})
}

// Maintain makes one maintenance pass.
func (h *JobsHandler) Maintain(w http.ResponseWriter, r *http.Request) {
	if !h.allowed(w, r) {
		return
	}
	report, err := h.upkeep.Run(r.Context())
	if err != nil {
		util.Log(r.Context()).WithError(err).Error("maintenance failed")
		writeError(w, http.StatusServiceUnavailable, "try again")
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// allowed answers 403 to anyone but the configured services. The internal role
// is not enough: owners and admins of the root partition hold it too.
func (h *JobsHandler) allowed(w http.ResponseWriter, r *http.Request) bool {
	claims := security.ClaimsFromContext(r.Context())
	if claims != nil {
		if name := claims.GetServiceName(); name != "" && slices.Contains(h.callers, name) {
			return true
		}
	}
	writeError(w, http.StatusForbidden, "only for services that run jobs")
	return false
}
