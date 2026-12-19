package trustage_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	eventv1 "github.com/antinvestor/service-trustage/gen/go/event/v1"
	"github.com/antinvestor/service-trustage/gen/go/event/v1/eventv1connect"
	"github.com/pitabwire/frame/v3/config"
	"github.com/pitabwire/frame/v3/security"
	"github.com/pitabwire/util"
	"github.com/stretchr/testify/require"

	"stawi.org/overdo/pkg/trustage"
)

type fakeTrustage struct {
	eventv1connect.UnimplementedEventServiceHandler

	code connect.Code
	got  *eventv1.IngestEventRequest
}

func (f *fakeTrustage) IngestEvent(
	_ context.Context, req *eventv1.IngestEventRequest,
) (*eventv1.IngestEventResponse, error) {
	f.got = req
	if f.code != 0 {
		return nil, connect.NewError(f.code, "no")
	}
	return &eventv1.IngestEventResponse{}, nil
}

// The workflow is registered by this service, so its events have to come from
// this service too, also when the work at hand is for a person elsewhere.
func TestIngestRunsAsTheService(t *testing.T) {
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"for ` + r.PostForm.Get("audience") +
			`","token_type":"Bearer","expires_in":3600}`))
	}))
	t.Cleanup(tokens.Close)

	fake := &fakeTrustage{}
	mux := http.NewServeMux()
	server := connect.NewServer()
	eventv1connect.RegisterEventServiceHandler(server, fake)
	connecthttp.Mount(mux, server)
	var headers http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers = r.Header.Clone()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	t.Setenv("OAUTH2_TOKEN_ENDPOINT_AUTH_METHOD", "client_secret_post")
	t.Setenv("OAUTH2_SERVICE_CLIENT_ID", "overdo")
	t.Setenv("OAUTH2_SERVICE_CLIENT_SECRET", "secret")
	t.Setenv("OAUTH2_AUDIENCE_BASE_URL", "https://api.example.org")
	cfg, err := config.FromEnv[config.ConfigurationDefault]()
	require.NoError(t, err)
	cfg.SetOIDCValue("token_endpoint", tokens.URL)
	events, err := trustage.NewEvents(t.Context(), &cfg, srv.URL, 5*time.Second)
	require.NoError(t, err)

	// As Frame's queue consumer leaves it: the person who set this off.
	person := &security.AuthenticationClaims{TenantID: "tenant-a", PartitionID: "partition-a", ProfileID: "alice"}
	ctx := util.SetTenancy(person.ClaimsToContext(t.Context()), person)
	payload := map[string]any{"checkin_id": "c1", "version": uint(2), "due_at": "2026-12-21T06:00:00Z"}
	require.NoError(t, events.Ingest(ctx, "overdo.checkin.scheduled", "c1:2", payload))

	require.Equal(t, "overdo.checkin.scheduled", fake.got.GetEventType())
	require.Equal(t, "overdo", fake.got.GetSource())
	require.Equal(t, "c1:2", fake.got.GetIdempotencyKey())
	require.Equal(t, map[string]any{"checkin_id": "c1", "version": 2.0, "due_at": "2026-12-21T06:00:00Z"},
		fake.got.GetPayload().AsMap())
	require.Equal(t, []string{"Bearer for https://api.example.org/trustage"}, headers.Values("Authorization"))
	require.Empty(t, headers.Get("X-Tenant-Id"))
	require.Empty(t, headers.Get("X-Partition-Id"))

	fake.code = connect.CodeResourceExhausted
	require.Error(t, events.Ingest(ctx, "overdo.checkin.scheduled", "c1:2", payload))
	require.Error(t, events.Ingest(ctx, "x", "k", map[string]any{"bad": struct{}{}}))
}
