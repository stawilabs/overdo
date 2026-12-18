package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/pitabwire/frame/v3/security"
	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/handlers"
)

type noAuth struct{ security.Authenticator }

func (noAuth) Authenticate(ctx context.Context, _ string, _ ...security.AuthOption) (context.Context, error) {
	return ctx, errors.New("refused")
}

// The pages that connect a calendar are all that opens without a token.
func TestOnlyCalendarPagesNeedNoToken(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	status := func(h http.Handler, path string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code
	}
	require.Equal(t, []string{"/calendar/start", "/calendar/callback"}, handlers.BrowserPaths())
	open := requireAuthentication(noAuth{}, handlers.BrowserPaths()...)(ok)
	closed := requireAuthentication(noAuth{})(ok)
	for _, path := range handlers.BrowserPaths() {
		require.Equal(t, http.StatusTeapot, status(open, path+"?t=x"), path)
		require.Equal(t, http.StatusUnauthorized, status(closed, path), "not without conversations")
	}
	for _, path := range []string{
		"/", "/calendar", "/calendar/", "/calendar/start/", "/calendar/start/x", "//calendar/start",
		"/calendar/callback/../../api/v1/goals", "/calendar/Start", "/api/v1/goals", "/api/v1/calendar/callback",
		"/api/v1/calendar/connect", "/api/v1/jobs/checkin", "/x/calendar/start", "/calendar/start%2f..%2fapi",
	} {
		require.Equal(t, http.StatusUnauthorized, status(open, path), path)
	}
}
