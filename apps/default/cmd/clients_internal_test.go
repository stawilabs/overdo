package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pitabwire/frame/v3/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	appconfig "stawi.org/overdo/apps/default/config"
)

// The service has OAuth2 credentials of its own, for the notification service.
// They must never reach a third party, nor replace the credentials sent to it.
func TestExternalClientsKeepTheirOwnAuthorization(t *testing.T) {
	var tokenCalls atomic.Int32
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tokenCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"platform-token","token_type":"Bearer","expires_in":3600}`))
	}))
	defer tokenServer.Close()

	var got atomic.Value
	external := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got.Store(r.Header.Values("Authorization"))
	}))
	defer external.Close()

	for _, method := range []string{"client_secret_post", "client_secret_basic"} {
		t.Setenv("OAUTH2_TOKEN_ENDPOINT_AUTH_METHOD", method)
		t.Setenv("OAUTH2_SERVICE_CLIENT_ID", "overdo")
		t.Setenv("OAUTH2_SERVICE_CLIENT_SECRET", "secret")
		cfg, err := config.FromEnv[appconfig.Config]()
		require.NoError(t, err)
		cfg.SetOIDCValue("token_endpoint", tokenServer.URL)
		cfg.LLMRequestTimeout = 5 * time.Second
		cfg.CalendarHTTPTimeout = 7 * time.Second
		ctx := config.ToContext(context.Background(), &cfg)

		for name, tc := range map[string]struct {
			client  *http.Client
			timeout time.Duration
		}{
			"llm":      {newLLMHTTPClient(ctx, &cfg), cfg.LLMRequestTimeout},
			"calendar": {newCalendarHTTPClient(ctx, &cfg), cfg.CalendarHTTPTimeout},
		} {
			t.Run(method+"/"+name, func(t *testing.T) {
				req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, external.URL, nil)
				require.NoError(t, reqErr)
				req.Header.Set("Authorization", "Bearer own-key")
				resp, doErr := tc.client.Do(req)
				require.NoError(t, doErr)
				require.NoError(t, resp.Body.Close())

				assert.Equal(t, []string{"Bearer own-key"}, got.Load())
				assert.Equal(t, tc.timeout, tc.client.Timeout)
			})
		}
	}
	assert.Zero(t, tokenCalls.Load(), "no platform token may be requested for a third party")
}

// Frame's clients try three times by themselves, which a provider's limits would
// not see.
func TestCalendarClientDoesNotRetry(t *testing.T) {
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		conn, _, err := http.NewResponseController(w).Hijack() // no answer at all
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer provider.Close()

	cl := newCalendarHTTPClient(t.Context(), &appconfig.Config{CalendarHTTPTimeout: 5 * time.Second})
	resp, err := cl.Post(provider.URL, "", nil)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	resp, err = cl.Post(provider.URL, "", nil)
	if err == nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	require.EqualValues(t, 2, calls.Load())
}
