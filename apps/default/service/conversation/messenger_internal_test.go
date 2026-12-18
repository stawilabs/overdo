package conversation_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/pitabwire/frame/v3/config"
	"github.com/pitabwire/util"
	"github.com/stretchr/testify/require"

	appconfig "stawi.org/overdo/apps/default/config"
	"stawi.org/overdo/apps/default/service/conversation"
	"stawi.org/overdo/pkg/peer"
)

var (
	msgOne = util.IDString()
	msgTwo = util.IDString()
)

var testRoutes = map[string]string{"chat": "overdo-chat", "sms": "overdo-sms"}

func TestMessengerBuildsNotification(t *testing.T) {
	fake, client := newFakeNotifier(t)
	m := conversation.NewMessenger(client, testRoutes, "chat")

	require.NoError(t, m.Send(t.Context(), "user-1", "sms", msgOne, "", "hello there"))

	sent := fake.Sent()
	require.Len(t, sent, 1)
	n := sent[0]
	require.Equal(t, msgOne, n.GetId())
	require.Equal(t, "user-1", n.GetRecipient().GetProfileId())
	require.Equal(t, "overdo-sms", n.GetRouteId())
	require.Equal(t, "sms", n.GetType())
	require.Equal(t, "hello there", n.GetData())
	require.True(t, n.GetAutoRelease())
	require.True(t, n.GetOutBound())
}

func TestMessengerSendsTemplate(t *testing.T) {
	fake, client := newFakeNotifier(t)
	m := conversation.NewMessenger(client, testRoutes, "chat")

	vars := map[string]string{"goal": "Run", "step": ""}
	require.NoError(t, m.SendTemplate(t.Context(), "user-1", "sms", msgOne, "overdo_stalled", vars))

	sent := fake.Sent()
	require.Len(t, sent, 1)
	n := sent[0]
	require.Equal(t, msgOne, n.GetId())
	require.Equal(t, "user-1", n.GetRecipient().GetProfileId())
	require.Equal(t, "overdo-sms", n.GetRouteId())
	require.Equal(t, "overdo_stalled", n.GetTemplate())
	require.Equal(t, map[string]any{"goal": "Run", "step": ""}, n.GetPayload().AsMap())
	require.Empty(t, n.GetData(), "data would be sent instead of the template")
	require.True(t, n.GetAutoRelease())
	require.True(t, n.GetOutBound())
	require.ErrorIs(t, m.SendTemplate(t.Context(), "user-1", "sms", "m-1", "overdo_stalled", vars),
		conversation.ErrInvalidMessageID)
}

func TestUnknownChannelUsesDefault(t *testing.T) {
	fake, client := newFakeNotifier(t)
	m := conversation.NewMessenger(client, testRoutes, "chat")

	require.NoError(t, m.Send(t.Context(), "user-1", "carrier-pigeon", msgTwo, "", "hi"))

	sent := fake.Sent()
	require.Len(t, sent, 1)
	require.Equal(t, "overdo-chat", sent[0].GetRouteId())
	require.Equal(t, "chat", sent[0].GetType())
}

func TestReplyNamesTheMessageItAnswers(t *testing.T) {
	fake, client := newFakeNotifier(t)
	m := conversation.NewMessenger(client, testRoutes, "chat")
	for _, tt := range []struct{ parent, want string }{{msgTwo, msgTwo}, {"", ""}, {"not-an-xid", ""}} {
		require.NoError(t, m.Send(t.Context(), "user-1", "chat", msgOne, tt.parent, "hi"))
		sent := fake.Sent()
		require.Equal(t, tt.want, sent[len(sent)-1].GetParentId())
	}
}

func TestSendRejectsInvalidMessageID(t *testing.T) {
	fake, client := newFakeNotifier(t)
	m := conversation.NewMessenger(client, testRoutes, "chat")

	for _, id := range []string{"", "msg-1", "not-an-xid", "zzzzzzzzzzzzzzzzzzzz"} {
		err := m.Send(t.Context(), "user-1", "chat", id, "", "hi")
		require.ErrorIs(t, err, conversation.ErrInvalidMessageID, id)
	}
	require.Empty(t, fake.Sent(), "nothing reaches the notification service")
}

func TestSendTellsRefusalsFromOutages(t *testing.T) {
	fake, client := newFakeNotifier(t)
	m := conversation.NewMessenger(client, testRoutes, "chat")
	// Anything but the message itself, such as a missing permission or route, is
	// ours to fix, after which the send works.
	for code := connect.CodeCanceled; code <= connect.CodeUnauthenticated; code++ {
		fake.code = code
		err := m.Send(t.Context(), "user-1", "chat", msgOne, "", "hi")
		require.Error(t, err)
		require.Equal(t, code == connect.CodeInvalidArgument, errors.Is(err, conversation.ErrRefused), code.String())
	}
}

// The service config must satisfy what the clients of other services need.
var _ peer.Config = (*appconfig.Config)(nil)

// Notification only accepts tokens issued for it, so the one token asked for
// must name its audience, and it must be the one the call carries.
func TestNotificationClientAuthenticatesOnceForNotification(t *testing.T) {
	var (
		mu            sync.Mutex
		tokenRequests []url.Values
		authHeaders   [][]string
	)
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_ = r.ParseForm()
		tokenRequests = append(tokenRequests, r.PostForm)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"for ` + r.PostForm.Get("audience") +
			`","token_type":"Bearer","expires_in":3600}`))
	}))
	t.Cleanup(tokens.Close)

	fake := &fakeNotifier{}
	inner := notifierHandler(fake)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authHeaders = append(authHeaders, r.Header.Values("Authorization"))
		mu.Unlock()
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	t.Setenv("OAUTH2_TOKEN_ENDPOINT_AUTH_METHOD", "client_secret_post")
	t.Setenv("OAUTH2_SERVICE_CLIENT_ID", "overdo")
	t.Setenv("OAUTH2_SERVICE_CLIENT_SECRET", "secret")
	t.Setenv("OAUTH2_AUDIENCE_BASE_URL", "https://api.example.org")
	cfg, err := config.FromEnv[appconfig.Config]()
	require.NoError(t, err)
	cfg.SetOIDCValue("token_endpoint", tokens.URL)
	ctx := config.ToContext(t.Context(), &cfg)

	client, err := conversation.NewNotificationClient(ctx, &cfg, srv.URL, 5*time.Second)
	require.NoError(t, err)
	m := conversation.NewMessenger(client, testRoutes, "chat")
	require.NoError(t, m.Send(ctx, "user-1", "chat", msgOne, "", "hello"))
	require.NoError(t, m.Send(ctx, "user-1", "chat", msgTwo, "", "again"))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, fake.Sent(), 2)
	require.Len(t, tokenRequests, 1, "one token, reused")
	require.Equal(t, "https://api.example.org/notification", tokenRequests[0].Get("audience"))
	require.Equal(t, "overdo", tokenRequests[0].Get("client_id"))
	require.Equal(t, [][]string{
		{"Bearer for https://api.example.org/notification"},
		{"Bearer for https://api.example.org/notification"},
	}, authHeaders)
}

// Production authenticates with a signed assertion and has no client secret.
func TestNotificationClientNeedsNoSecretWithPrivateKeyJWT(t *testing.T) {
	t.Setenv("OAUTH2_TOKEN_ENDPOINT_AUTH_METHOD", "private_key_jwt")
	t.Setenv("OAUTH2_PRIVATE_JWT_KEY", `{"source":"url","signer_url":"https://signer.example.org/sign"}`)
	t.Setenv("OAUTH2_SIGNER_API_KEY", "signer-key")
	t.Setenv("OAUTH2_SERVICE_CLIENT_ID", "overdo")
	t.Setenv("OAUTH2_SERVICE_CLIENT_SECRET", "")
	t.Setenv("OAUTH2_AUDIENCE_BASE_URL", "https://api.example.org")
	cfg, err := config.FromEnv[appconfig.Config]()
	require.NoError(t, err)
	cfg.SetOIDCValue("token_endpoint", "https://auth.example.org/token")

	_, err = conversation.NewNotificationClient(t.Context(), &cfg, "https://notification.example.org", time.Second)
	require.NoError(t, err)
}

func TestNotificationClientTimesOut(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"t","token_type":"Bearer","expires_in":3600}`))
	}))
	t.Cleanup(tokens.Close)

	t.Setenv("OAUTH2_SERVICE_CLIENT_ID", "overdo")
	t.Setenv("OAUTH2_SERVICE_CLIENT_SECRET", "secret")
	t.Setenv("OAUTH2_AUDIENCE_BASE_URL", "https://api.example.org")
	cfg, err := config.FromEnv[appconfig.Config]()
	require.NoError(t, err)
	cfg.SetOIDCValue("token_endpoint", tokens.URL)

	client, err := conversation.NewNotificationClient(t.Context(), &cfg, srv.URL, 200*time.Millisecond)
	require.NoError(t, err)
	started := time.Now()
	require.Error(t, conversation.NewMessenger(client, testRoutes, "chat").
		Send(t.Context(), "user-1", "chat", msgOne, "", "hello"))
	require.Less(t, time.Since(started), 5*time.Second)
}
