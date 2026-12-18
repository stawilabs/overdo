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

// CheckinFirer handles the timer of one version of a check-in.
type CheckinFirer interface {
	Fire(ctx context.Context, checkinID string, version uint) (string, error)
}

// MaintenanceRunner makes one maintenance pass.
type MaintenanceRunner interface {
	Run(ctx context.Context) (conversation.Report, error)
}

// JobsHandler serves what Trustage calls. Trustage gives up on a 4xx and tries
// again after a 5xx, so any failure of ours is a 500.
type JobsHandler struct {
	firer   CheckinFirer
	upkeep  MaintenanceRunner
	callers []string
}

// NewJobsHandler creates a jobs handler for the services named in callers.
func NewJobsHandler(firer CheckinFirer, upkeep MaintenanceRunner, callers []string) *JobsHandler {
	return &JobsHandler{firer: firer, upkeep: upkeep, callers: callers}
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

// Fire handles a check-in whose time has come.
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
	result, err := h.firer.Fire(r.Context(), req.CheckinID, uint(version))
	if err != nil {
		util.Log(r.Context()).WithError(err).Error("could not fire a check-in", "checkin_id", req.CheckinID)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	util.Log(r.Context()).Info("check-in fired", "checkin_id", req.CheckinID, "version", version, "result", result)
	writeJSON(w, http.StatusOK, map[string]string{"result": result})
}

// Maintain makes one maintenance pass.
func (h *JobsHandler) Maintain(w http.ResponseWriter, r *http.Request) {
	if !h.allowed(w, r) {
		return
	}
	report, err := h.upkeep.Run(r.Context())
	if err != nil {
		util.Log(r.Context()).WithError(err).Error("maintenance failed")
		writeError(w, http.StatusInternalServerError, "internal error")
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
