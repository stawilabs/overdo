package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/pitabwire/frame/v3/security"
	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/business"
)

// maxBodyBytes caps request bodies; every request type is a few KB at most.
const maxBodyBytes = 64 << 10

// userID returns the authenticated subject, or "" when there is none.
func userID(ctx context.Context) string {
	claims := security.ClaimsFromContext(ctx)
	if claims == nil {
		return ""
	}
	sub, err := claims.GetSubject()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(sub)
}

// requireUser writes 401 and returns false when the request has no subject.
// Authentication middleware runs first; this guards against a token without a sub.
func requireUser(w http.ResponseWriter, r *http.Request) (string, bool) {
	uid := userID(r.Context())
	if uid == "" {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return "", false
	}
	return uid, true
}

// decodeBody decodes a JSON body into v. An empty body leaves v unchanged
// when optional is true.
func decodeBody(w http.ResponseWriter, r *http.Request, v any, optional bool) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	err := json.NewDecoder(r.Body).Decode(v)
	switch {
	case err == nil:
		return true
	case optional && errors.Is(err, io.EOF):
		return true
	default:
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
}

// writeServiceError maps business errors to HTTP statuses. Unexpected errors
// are logged and reported as 500 without internal detail.
func writeServiceError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, business.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, business.ErrInvalidArgument), errors.Is(err, business.ErrInvalidState):
		writeError(w, http.StatusBadRequest, publicMessage(err))
	case errors.Is(err, business.ErrConflict):
		writeError(w, http.StatusConflict, publicMessage(err))
	case errors.Is(err, business.ErrRateLimited):
		writeError(w, http.StatusTooManyRequests, publicMessage(err))
	case errors.Is(err, business.ErrTryAgain):
		util.Log(r.Context()).WithError(err).Warn("request not finished")
		writeError(w, http.StatusServiceUnavailable, "that is not finished yet, please retry")
	case errors.Is(err, business.ErrUnavailable):
		util.Log(r.Context()).WithError(err).Warn("dependency unavailable")
		writeError(w, http.StatusServiceUnavailable, "the coach is temporarily unavailable, please retry")
	default:
		util.Log(r.Context()).WithError(err).Error("request failed")
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

// publicMessage returns the user-safe part of a business error ("kind: detail").
func publicMessage(err error) string {
	msg := err.Error()
	if _, detail, ok := strings.Cut(msg, ": "); ok {
		return detail
	}
	return msg
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		util.Log(context.Background()).WithError(err).Debug("failed to encode JSON response")
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
