package handlers

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/frametests"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/frametests/deps/testpostgres"
	"github.com/pitabwire/util"
	"github.com/rs/xid"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	appconfig "stawi.org/overdo/apps/default/config"
	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/conversation"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
	"stawi.org/overdo/pkg/calendar"
)

const publicURL = "https://overdo.test/overdo/calendar"

// fakeAccount is a provider that people can only connect to.
type fakeAccount struct {
	calendar.Provider

	name  string
	codes []string
	fail  error
}

func (f *fakeAccount) GetAuthURL(state, redirectURI string) string {
	return "https://provider.test/auth?" + url.Values{"state": {state}, "redirect_uri": {redirectURI}}.Encode()
}

func (f *fakeAccount) ExchangeCode(_ context.Context, code, redirectURI string) (*calendar.OAuthTokens, error) {
	f.codes = append(f.codes, code+" "+redirectURI)
	return &calendar.OAuthTokens{AccessToken: "a", RefreshToken: "r", ExpiresAt: time.Now().Add(time.Hour)}, f.fail
}

func (f *fakeAccount) Account(context.Context, *calendar.OAuthTokens) (string, error) {
	if f.name == "" {
		return "", errors.New("no name")
	}
	return f.name, nil
}

type sentText struct{ user, channel, id, text string }

type fakeMessenger struct {
	mu       sync.Mutex
	failures int
	sent     []sentText
}

func (m *fakeMessenger) Send(_ context.Context, userID, channel, messageID, _, text string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failures > 0 {
		m.failures--
		return errors.New("notification unavailable")
	}
	m.sent = append(m.sent, sentText{userID, channel, messageID, text})
	return nil
}

func (m *fakeMessenger) SendTemplate(context.Context, string, string, string, string, map[string]string) error {
	return errors.New("not expected")
}

// browserEnv is alice's conversation and the pages that connect her calendar.
type browserEnv struct {
	t         *testing.T
	ctx       context.Context
	repos     *repository.Repositories
	provider  *fakeAccount
	messenger *fakeMessenger
	cal       *business.CalendarService
	mux       *http.ServeMux
	now       time.Time
}

type BrowserSuite struct {
	frametests.FrameBaseTestSuite
}

func TestCalendarBrowser(t *testing.T) { suite.Run(t, new(BrowserSuite)) }

func (s *BrowserSuite) SetupSuite() {
	s.InitResourceFunc = func(context.Context) []definition.TestResource {
		return []definition.TestResource{testpostgres.NewWithOpts("overdo_test", definition.WithUserName("overdo"))}
	}
	s.FrameBaseTestSuite.SetupSuite()
}

func (s *BrowserSuite) run(fn func(t *testing.T, e *browserEnv)) {
	deps := []*definition.DependencyOption{
		definition.NewDependancyOption("pg", util.RandomAlphaNumericString(6), s.Resources()),
	}
	frametests.WithTestDependencies(s.T(), deps, func(t *testing.T, dep *definition.DependencyOption) {
		t.Setenv("OTEL_TRACES_EXPORTER", "none")
		ds, cleanup, err := dep.ByIsDatabase(t.Context()).GetRandomisedDS(t.Context(), dep.Prefix())
		require.NoError(t, err)
		t.Cleanup(func() { cleanup(context.Background()) })
		var cfg appconfig.Config
		cfg.DatabasePrimaryURL = []string{ds.String()}
		cfg.DatabaseMaxOpenConnections = 5
		ctx, svc := frame.NewServiceWithContext(t.Context(), frame.WithName("overdo-test"), frame.WithConfig(&cfg),
			frametests.WithNoopDriver(), frame.WithDatastore())
		t.Cleanup(func() { svc.Stop(context.Background()) })
		require.NoError(t, repository.Migrate(ctx, svc.DatastoreManager(), "../../migrations/0001"))
		dbPool := svc.DatastoreManager().GetPool(ctx, datastore.DefaultPoolName)
		db, err := dbPool.DB(ctx, false).DB()
		require.NoError(t, err)
		db.SetMaxOpenConns(1) // nothing may need two at a time

		e := &browserEnv{
			t: t, ctx: ctx, provider: &fakeAccount{name: "alice@example.com"}, messenger: &fakeMessenger{},
			repos: repository.NewRepositories(ctx, dbPool, svc.WorkManager()),
			mux:   http.NewServeMux(), now: time.Now(),
		}
		e.cal = business.NewCalendarService(business.CalendarDeps{
			Connections: e.repos.OAuthToken, Preferences: e.repos.UserPreferences, StartTokens: e.repos.StartToken,
			Providers: map[models.CalendarProvider]calendar.Provider{ //nolint:exhaustive // one will do
				models.CalendarProviderGoogle: e.provider,
			},
			EncryptionKey: bytes.Repeat([]byte{7}, 32), PublicURL: publicURL,
			StateSigner: business.NewOAuthStateSigner(bytes.Repeat([]byte{9}, 32), time.Hour),
			Now:         func() time.Time { return e.now },
		})
		conv := &models.Conversation{UserID: "alice", Channel: "chat", Status: models.ConversationActive}
		conv.TenantID, conv.PartitionID = "tenant", "partition"
		require.NoError(t, e.repos.Conversation.Upsert(ctx, conv))
		pages, err := NewCalendarBrowserHandler(&conversation.CalendarConnector{
			CalendarService: e.cal, Conversations: e.repos.Conversation, Messenger: e.messenger,
		}, publicURL)
		require.NoError(t, err)
		pages.RegisterRoutes(e.mux)
		fn(t, e)
	})
}

// link returns the token of a new link for alice.
func (e *browserEnv) link() string {
	e.t.Helper()
	link, err := e.cal.CreateStartLink(e.ctx, "alice", models.CalendarProviderGoogle)
	require.NoError(e.t, err)
	token, ok := strings.CutPrefix(link, publicURL+"/start?t=")
	require.True(e.t, ok, link)
	require.Len(e.t, token, 43, "32 bytes")
	return token
}

func (e *browserEnv) serve(req *http.Request) *http.Response {
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req.WithContext(e.ctx))
	return rec.Result()
}

func (e *browserEnv) open(token string) *http.Response {
	return e.serve(httptest.NewRequest(http.MethodGet, "/calendar/start?t="+token, nil))
}

func (e *browserEnv) press(token, site string) *http.Response {
	req := httptest.NewRequest(http.MethodPost, "/calendar/start", strings.NewReader("t="+token))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "null") // as the referrer policy has it
	req.Header.Set("Sec-Fetch-Site", site)
	return e.serve(req)
}

// begin presses the button and returns the state and the cookie.
func (e *browserEnv) begin(token string) (string, *http.Cookie) {
	e.t.Helper()
	resp := e.press(token, "same-origin")
	require.Equal(e.t, http.StatusSeeOther, resp.StatusCode)
	to, err := resp.Location()
	require.NoError(e.t, err)
	require.Equal(e.t, "provider.test", to.Host)
	require.Equal(e.t, publicURL+"/callback", to.Query().Get("redirect_uri"))
	require.Len(e.t, resp.Cookies(), 1)
	return to.Query().Get("state"), resp.Cookies()[0]
}

func (e *browserEnv) callback(state string, cookie *http.Cookie) *http.Response {
	query := url.Values{"state": {state}, "code": {"good-code"}}
	req := httptest.NewRequest(http.MethodGet, "/calendar/callback?"+query.Encode(), nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	return e.serve(req)
}

func (e *browserEnv) connected() bool {
	e.t.Helper()
	_, err := e.repos.OAuthToken.GetByUserAndProvider(e.ctx, "alice", models.CalendarProviderGoogle)
	if err != nil {
		require.True(e.t, repository.IsNotFound(err))
	}
	return err == nil
}

func bodyOf(t *testing.T, resp *http.Response) string {
	t.Helper()
	var b bytes.Buffer
	_, err := b.ReadFrom(resp.Body)
	require.NoError(t, err)
	return b.String()
}

func (s *BrowserSuite) TestStartLinkIsSingleUse() {
	s.run(func(t *testing.T, e *browserEnv) {
		token := e.link()
		for range 3 { // a chat app's preview, a scanner, the person
			resp := e.open(token)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Empty(t, resp.Cookies())
			html := bodyOf(t, resp)
			require.Contains(t, html, "connects your calendar to the Overdo chat where the link was created")
			require.Contains(t, html, "If you didn't ask Overdo for this link yourself, close this page.")
			require.Contains(t, html, `value="`+token+`"`)
		}
		first, firstCookie := e.begin(token)
		second, secondCookie := e.begin(token) // the back button
		require.Equal(t, http.StatusOK, e.callback(second, secondCookie).StatusCode)
		require.True(t, e.connected())
		require.Equal(t, http.StatusBadRequest, e.callback(first, firstCookie).StatusCode)
		require.Equal(t, http.StatusBadRequest, e.callback(second, secondCookie).StatusCode)
		require.Equal(t, []string{"good-code " + publicURL + "/callback"}, e.provider.codes)
		require.Equal(t, http.StatusBadRequest, e.open(token).StatusCode)
		require.Equal(t, http.StatusBadRequest, e.press(token, "same-origin").StatusCode)

		// Only one of those who come at once gets it.
		state, cookie := e.begin(e.link())
		results := make([]int, 4)
		var wg sync.WaitGroup
		for i := range results {
			wg.Go(func() {
				if _, err := e.cal.ClaimLink(e.ctx, state, cookie.Value); err == nil {
					results[i] = 1
				}
			})
		}
		wg.Wait()
		require.Equal(t, 1, results[0]+results[1]+results[2]+results[3])
	})
}

func (s *BrowserSuite) TestCallbackRequiresCookieNonce() {
	s.run(func(t *testing.T, e *browserEnv) {
		state, cookie := e.begin(e.link())
		require.Equal(t, "overdo_cal", cookie.Name)
		require.Equal(t, "/overdo/calendar", cookie.Path)
		require.True(t, cookie.HttpOnly)
		require.True(t, cookie.Secure)
		require.Equal(t, http.SameSiteLaxMode, cookie.SameSite)
		require.Equal(t, 600, cookie.MaxAge)
		require.NotContains(t, state, cookie.Value)

		_, other := e.begin(e.link())
		rest, err := e.cal.GetAuthURL("alice", models.CalendarProviderGoogle)
		require.NoError(t, err)
		restURL, err := url.Parse(rest)
		require.NoError(t, err)
		for name, resp := range map[string]*http.Response{
			"no cookie":          e.callback(state, nil),
			"another browser's":  e.callback(state, other),
			"a changed state":    e.callback(state+"x", cookie),
			"a state of the app": e.callback(restURL.Query().Get("state"), cookie),
		} {
			require.Equal(t, http.StatusBadRequest, resp.StatusCode, name)
		}
		require.ErrorIs(t, e.cal.HandleOAuthCallback(e.ctx, "alice", models.CalendarProviderGoogle, state, "c"),
			business.ErrInvalidState, "and the app cannot finish what a link began")
		require.Empty(t, e.provider.codes)
		require.False(t, e.connected())
		require.Equal(t, http.StatusOK, e.callback(state, cookie).StatusCode, "none of that used it up")

		resp := e.press(e.link(), "cross-site")
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, "the warning cannot be skipped")
		require.Empty(t, resp.Cookies())
	})
}

func (s *BrowserSuite) TestExpiredStartLink() {
	s.run(func(t *testing.T, e *browserEnv) {
		token := e.link()
		state, cookie := e.begin(token)
		e.now = e.now.Add(10*time.Minute - time.Second)
		require.Equal(t, http.StatusOK, e.open(token).StatusCode)
		e.now = e.now.Add(time.Second)
		require.Equal(t, http.StatusBadRequest, e.open(token).StatusCode)
		require.Equal(t, http.StatusBadRequest, e.press(token, "same-origin").StatusCode)
		require.Equal(t, http.StatusBadRequest, e.callback(state, cookie).StatusCode)
		require.Equal(t, http.StatusBadRequest, e.open("").StatusCode)
		require.False(t, e.connected())
	})
}

func (s *BrowserSuite) TestConnectedMessageSent() {
	s.run(func(t *testing.T, e *browserEnv) {
		e.messenger.failures = 1
		state, cookie := e.begin(e.link())
		resp := e.callback(state, cookie)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		html := bodyOf(t, resp)
		require.Contains(t, html, "alice@example.com is now connected")
		require.Contains(t, html, "To undo this, say “disconnect”")
		require.Len(t, e.messenger.sent, 1)
		sent := e.messenger.sent[0]
		require.Equal(t, "Connected alice@example.com — reply 'disconnect' if that wasn't you.", sent.text)
		require.Equal(t, "alice", sent.user)
		require.Equal(t, "chat", sent.channel)
		_, err := xid.FromString(sent.id)
		require.NoError(t, err)

		e.provider.name = "<script>alert(1)</script>\nConnected\tto"
		state, cookie = e.begin(e.link())
		html = bodyOf(t, e.callback(state, cookie))
		require.NotContains(t, html, "<script>")
		require.Contains(t, html, "&lt;script&gt;")
		require.NotContains(t, e.messenger.sent[1].text, "\n")

		e.provider.name = ""
		state, cookie = e.begin(e.link())
		require.Equal(t, http.StatusOK, e.callback(state, cookie).StatusCode)
		require.Equal(t, "Connected your Google calendar — reply 'disconnect' if that wasn't you.",
			e.messenger.sent[2].text)

		e.provider.fail = errors.New("away")
		state, cookie = e.begin(e.link())
		require.Equal(t, http.StatusServiceUnavailable, e.callback(state, cookie).StatusCode)
		require.Len(t, e.messenger.sent, 3)

		declined := e.serve(httptest.NewRequest(http.MethodGet, "/calendar/callback?error=access_denied", nil))
		require.Contains(t, bodyOf(t, declined), "No calendar was connected")
	})
}

// Nothing that could be used to connect a calendar is stored, traced or cached.
func (s *BrowserSuite) TestLinksStaySecret() {
	s.run(func(t *testing.T, e *browserEnv) {
		token := e.link()
		for _, resp := range []*http.Response{e.open(token), e.press(token, "same-origin"), e.open("x"), e.callback("x", nil)} {
			require.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
			require.Equal(t, "no-referrer", resp.Header.Get("Referrer-Policy"))
			policy := resp.Header.Get("Content-Security-Policy")
			require.Contains(t, policy, "default-src 'none'")
			require.Contains(t, policy, "frame-ancestors 'none'")
			require.NotRegexp(t, `script-src|\*`, policy)
		}
		_, err := e.repos.StartToken.GetUsable(e.ctx, token, e.now)
		require.True(t, repository.IsNotFound(err), "only its hash is stored")

		recorder := tracetest.NewSpanRecorder()
		provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
		ctx, span := provider.Tracer("test").Start(e.ctx, "request")
		rec := httptest.NewRecorder()
		e.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/calendar/start?t="+token, nil).WithContext(ctx))
		span.End()
		attributes := recorder.Ended()[0].Attributes()
		require.Len(t, attributes, 1)
		require.Equal(t, "url.query", string(attributes[0].Key), "what otelhttp sets is replaced")
		require.Equal(t, "REDACTED", attributes[0].Value.AsString())
	})
}
