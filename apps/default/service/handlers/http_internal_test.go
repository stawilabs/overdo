package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/business"
)

func TestRequestsWithoutSubjectAreRejected(t *testing.T) {
	mux := http.NewServeMux()
	NewGoalHandler(nil, nil).RegisterRoutes(mux)
	NewCoachHandler(nil).RegisterRoutes(mux)
	NewPreferencesHandler(nil).RegisterRoutes(mux)

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/goals"},
		{http.MethodPost, "/api/v1/goals"},
		{http.MethodGet, "/api/v1/goals/x/dashboard"},
		{http.MethodPost, "/api/v1/goals/x/propose"},
		{http.MethodGet, "/api/v1/preferences"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}")))
		require.Equal(t, http.StatusUnauthorized, rec.Code, tc.path)
	}
}

func TestServiceErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{
		{business.ErrNotFound, http.StatusNotFound},
		{business.ErrInvalidState, http.StatusBadRequest},
		{business.ErrRateLimited, http.StatusTooManyRequests},
		{business.ErrUnavailable, http.StatusServiceUnavailable},
		{http.ErrAbortHandler, http.StatusInternalServerError},
	} {
		rec := httptest.NewRecorder()
		writeServiceError(rec, httptest.NewRequest(http.MethodGet, "/", nil), tc.err)
		require.Equal(t, tc.status, rec.Code, tc.err.Error())
	}
}

func TestBodyLimit(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(
		http.MethodPost,
		"/",
		strings.NewReader(`{"title":"`+strings.Repeat("a", maxBodyBytes)+`"}`),
	)
	var v map[string]any
	require.False(t, decodeBody(rec, req, &v, false))
	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
}
