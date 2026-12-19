package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pitabwire/frame/v3/security"
	"github.com/stretchr/testify/require"
)

type fakeStarter struct{ user, timezone, channel string }

func (f *fakeStarter) Start(_ context.Context, userID, timezone, channel string) error {
	f.user, f.timezone, f.channel = userID, timezone, channel
	return nil
}

func TestStartConversationHandler(t *testing.T) {
	starter := &fakeStarter{}
	mux := http.NewServeMux()
	NewConversationHandler(starter).RegisterRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/conversations/start", strings.NewReader("{}")))
	require.Equal(t, http.StatusUnauthorized, rec.Code)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/start",
		strings.NewReader(`{"timezone":"Africa/Nairobi","channel":"chat"}`))
	claims := &security.AuthenticationClaims{}
	claims.Subject = "alice"
	req = req.WithContext(claims.ClaimsToContext(req.Context()))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.JSONEq(t, `{"status":"started"}`, rec.Body.String())
	require.Equal(t, fakeStarter{"alice", "Africa/Nairobi", "chat"}, *starter)

	empty := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/start", nil)
	empty = empty.WithContext(req.Context())
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, empty)
	require.Equal(t, http.StatusOK, rec.Code, "the body is optional")
}
