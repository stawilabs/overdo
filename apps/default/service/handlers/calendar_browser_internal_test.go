package handlers

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/pitabwire/frame/v3/security"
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
	// during runs while a code is exchanged.
	during func()
}

func (f *fakeAccount) GetAuthURL(state, redirectURI string) string {
	return "https://provider.test/auth?" + url.Values{"state": {state}, "redirect_uri": {redirectURI}}.Encode()
}

func (f *fakeAccount) ExchangeCode(_ context.Context, code, redirectURI string) (*calendar.OAuthTokens, error) {
	f.codes = append(f.codes, code+" "+redirectURI)
	if f.during != nil {
		f.during()
	}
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

// opsQueue keeps what is published.
type opsQueue struct {
	err    error
	bodies [][]byte
}

func (q *opsQueue) Publish(_ context.Context, _ string, payload any, _ ...map[string]string) error {
	if q.err != nil {
		return q.err
	}
	raw, err := json.Marshal(payload)
	q.bodies = append(q.bodies, raw)
	return err
}

// hookedConnections runs a hook around storing a connection.
type hookedConnections struct {
	repository.OAuthTokenRepository

	before func() error
	after  func()
}

func (c *hookedConnections) Connect(ctx context.Context, token *models.OAuthToken) (bool, error) {
	if c.before != nil {
		if err := c.before(); err != nil {
			return false, err
		}
	}
	ok, err := c.OAuthTokenRepository.Connect(ctx, token)
	if c.after != nil {
		c.after()
	}
	return ok, err
}

// hookedLinks calls a hook before and after each step of using a link.
type hookedLinks struct {
	repository.CalendarStartTokenRepository

	step func(name string)
}

func (l *hookedLinks) at(name string) {
	if l.step != nil {
		l.step(name)
	}
}

func (l *hookedLinks) GetUsable(ctx context.Context, hash string, now time.Time) (*models.CalendarStartToken, error) {
	link, err := l.CalendarStartTokenRepository.GetUsable(ctx, hash, now)
	l.at("read")
	return link, err
}

func (l *hookedLinks) Claim(ctx context.Context, link *models.CalendarStartToken, now time.Time) (bool, error) {
	ok, err := l.CalendarStartTokenRepository.Claim(ctx, link, now)
	l.at("claimed")
	return ok, err
}

func (l *hookedLinks) EndAll(ctx context.Context, userID string, now time.Time) error {
	err := l.CalendarStartTokenRepository.EndAll(ctx, userID, now)
	l.at("others ended")
	return err
}

// browserEnv is alice's conversation and the pages that connect her calendar.
type browserEnv struct {
	t         *testing.T
	ctx       context.Context
	repos     *repository.Repositories
	provider  *fakeAccount
	messenger *fakeMessenger
	queue     *opsQueue
	conns     *hookedConnections
	links     *hookedLinks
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
			queue: &opsQueue{},
			repos: repository.NewRepositories(ctx, dbPool, svc.WorkManager()),
			mux:   http.NewServeMux(), now: time.Now(),
		}
		e.conns = &hookedConnections{OAuthTokenRepository: e.repos.OAuthToken}
		e.links = &hookedLinks{CalendarStartTokenRepository: e.repos.StartToken}
		e.cal = business.NewCalendarService(business.CalendarDeps{
			Connections: e.conns,
			Queue:       e.queue,
			Work:        e.repos.CalendarWork,
			Preferences: e.repos.UserPreferences,
			StartTokens: e.links,
			Providers: map[models.CalendarProvider]calendar.Provider{ //nolint:exhaustive // one will do
				models.CalendarProviderGoogle: e.provider,
			},
			EncryptionKey: bytes.Repeat([]byte{7}, 32),
			PublicURL:     publicURL,
			StateSigner:   business.NewOAuthStateSigner(bytes.Repeat([]byte{9}, 32), time.Hour),
			Now:           func() time.Time { return e.now },
		})
		conv := &models.Conversation{UserID: "alice", Channel: "chat", Status: models.ConversationActive}
		conv.TenantID, conv.PartitionID = "tenant", "partition"
		require.NoError(t, e.repos.Conversation.Upsert(ctx, conv))
		pages, err := NewCalendarBrowserHandler(&conversation.CalendarConnector{CalendarService: e.cal}, publicURL)
		require.NoError(t, err)
		pages.RegisterRoutes(e.mux)
		fn(t, e)
	})
}

// link returns the token of a new link for alice.
func (e *browserEnv) link() string {
	e.t.Helper()
	// The inbound worker acts for her in the same way.
	claims := &security.AuthenticationClaims{TenantID: "tenant", PartitionID: "partition"}
	link, err := e.cal.CreateStartLink(claims.ClaimsToContext(e.ctx), "alice", models.CalendarProviderGoogle)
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

// work delivers what is queued; what fails stays there.
func (e *browserEnv) work() error {
	e.t.Helper()
	worker := conversation.NewBookingWorker(conversation.BookingDeps{
		Calendar: e.cal, Goals: e.repos.Goal, Conversations: e.repos.Conversation, States: e.repos.State,
		Messenger: e.messenger, RetryFor: time.Nanosecond,
	})
	for len(e.queue.bodies) > 0 {
		if err := worker.Handle(e.ctx, nil, e.queue.bodies[0]); err != nil {
			return err
		}
		e.queue.bodies = e.queue.bodies[1:]
	}
	return nil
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
		state, cookie := e.begin(e.link())
		resp := e.callback(state, cookie)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		html := bodyOf(t, resp)
		require.Contains(t, html, "alice@example.com is now connected")
		require.Contains(t, html, "To undo this, say “disconnect”")
		require.Empty(t, e.messenger.sent, "nobody waits for the notification service")
		e.messenger.failures = 2
		op := e.queue.bodies[0]
		require.Error(t, e.work())
		require.Error(t, e.work())
		require.NoError(t, e.work())
		require.Len(t, e.messenger.sent, 1)
		sent := e.messenger.sent[0]
		require.Equal(t, "Connected alice@example.com — reply 'disconnect' if that wasn't you.", sent.text)
		require.Equal(t, "alice", sent.user)
		require.Equal(t, "chat", sent.channel)
		_, err := xid.FromString(sent.id)
		require.NoError(t, err)
		e.queue.bodies = [][]byte{op}
		require.NoError(t, e.work())
		require.Equal(t, sent, e.messenger.sent[1], "the same message, which is delivered once")
		e.messenger.sent = e.messenger.sent[:1]

		e.provider.name = "<script>alert(1)</script>\nConnected\tto"
		state, cookie = e.begin(e.link())
		html = bodyOf(t, e.callback(state, cookie))
		require.NotContains(t, html, "<script>")
		require.Contains(t, html, "&lt;script&gt;")
		require.NoError(t, e.work())
		require.NotContains(t, e.messenger.sent[1].text, "\n")

		e.provider.name = ""
		state, cookie = e.begin(e.link())
		require.Equal(t, http.StatusOK, e.callback(state, cookie).StatusCode)
		require.NoError(t, e.work())
		require.Equal(t, "Connected your Google calendar — reply 'disconnect' if that wasn't you.",
			e.messenger.sent[2].text)

		require.NoError(t, e.cal.DisconnectAll(e.ctx, "alice"))
		e.provider.fail = errors.New("away")
		state, cookie = e.begin(e.link())
		require.Equal(t, http.StatusServiceUnavailable, e.callback(state, cookie).StatusCode)
		require.Error(t, e.work(), "it may still come")
		e.now = e.now.Add(3 * time.Minute)
		require.NoError(t, e.work())
		require.Len(t, e.messenger.sent, 3, "nothing was connected, nothing to say")

		declined := e.serve(httptest.NewRequest(http.MethodGet, "/calendar/callback?error=access_denied", nil))
		require.Contains(t, bodyOf(t, declined), "No calendar was connected")
	})
}

// Whoever connects a calendar cannot keep the person from learning of it.
func (s *BrowserSuite) TestNoticeDoesNotNeedTheBrowser() {
	s.run(func(t *testing.T, e *browserEnv) {
		background := e.ctx
		state, cookie := e.begin(e.link())
		var closePage context.CancelFunc
		e.ctx, closePage = context.WithCancel(background)
		e.conns.after = closePage
		e.callback(state, cookie)
		e.ctx, e.conns.after = background, nil
		require.True(t, e.connected())
		require.NoError(t, e.work())
		require.Len(t, e.messenger.sent, 1)
		require.NoError(t, e.cal.DisconnectAll(e.ctx, "alice"))

		// Without a notice to come, nothing is connected.
		e.queue.err = errors.New("broker down")
		state, cookie = e.begin(e.link())
		require.Equal(t, http.StatusServiceUnavailable, e.callback(state, cookie).StatusCode)
		require.False(t, e.connected())
		e.queue.err = nil

		// Once the notice is given up, storing the connection is too late.
		state, cookie = e.begin(e.link())
		e.conns.before = func() error {
			require.Error(t, e.work())
			e.now = e.now.Add(3 * time.Minute)
			return e.work()
		}
		require.Equal(t, http.StatusBadRequest, e.callback(state, cookie).StatusCode)
		require.False(t, e.connected())
		require.Len(t, e.messenger.sent, 1)
	})
}

// After a disconnect, nothing that was begun before connects a calendar.
func (s *BrowserSuite) TestDisconnectEndsLinks() {
	s.run(func(t *testing.T, e *browserEnv) {
		for name, disconnect := range map[string]func() error{
			"chat": func() error { return e.cal.DisconnectAll(e.ctx, "alice") },
			"API":  func() error { return e.cal.Disconnect(e.ctx, "alice", models.CalendarProviderGoogle) },
			"API, another provider": func() error {
				return e.cal.Disconnect(e.ctx, "alice", models.CalendarProviderMicrosoft)
			},
		} {
			unused, opened := e.link(), e.link()
			state, cookie := e.begin(opened)
			require.NoError(t, disconnect(), name)
			require.Equal(t, http.StatusBadRequest, e.open(unused).StatusCode, name)
			require.Equal(t, http.StatusBadRequest, e.callback(state, cookie).StatusCode, name)

			state, cookie = e.begin(e.link())
			e.provider.during = func() { require.NoError(t, disconnect(), name) }
			require.Equal(t, http.StatusBadRequest, e.callback(state, cookie).StatusCode, name)
			e.provider.during = nil
			require.False(t, e.connected(), name)
			e.now = e.now.Add(3 * time.Minute)
			require.NoError(t, e.work())
			require.Empty(t, e.messenger.sent, name)
		}

		sibling := e.link()
		state, cookie := e.begin(e.link())
		siblingState, siblingCookie := e.begin(sibling)
		require.Equal(t, http.StatusOK, e.callback(state, cookie).StatusCode, "a new link works")
		require.Equal(t, http.StatusBadRequest, e.open(sibling).StatusCode)
		require.Equal(t, http.StatusBadRequest, e.callback(siblingState, siblingCookie).StatusCode)
		require.True(t, e.connected())
		require.NoError(t, e.work())
		require.Len(t, e.messenger.sent, 1)
	})
}

// Whoever comes second with a link does not bring back the attempt of who came first.
func (s *BrowserSuite) TestLosingCallbackChangesNothing() {
	s.run(func(t *testing.T, e *browserEnv) {
		token := e.link()
		state, cookie := e.begin(token)
		secondState, secondCookie := e.begin(token)

		read, goOn, second := make(chan struct{}), make(chan struct{}), make(chan int, 1)
		e.links.step = func(string) {
			e.links.step = nil
			close(read)
			<-goOn
		}
		go func() { second <- e.callback(secondState, secondCookie).StatusCode }()
		<-read
		e.provider.during = func() {
			require.NoError(t, e.cal.DisconnectAll(e.ctx, "alice"))
			close(goOn)
			require.Equal(t, http.StatusBadRequest, <-second)
		}
		require.Equal(t, http.StatusBadRequest, e.callback(state, cookie).StatusCode)
		require.False(t, e.connected(), "she had disconnected")
	})
}

// A disconnect between any two steps of connecting wins.
func (s *BrowserSuite) TestDisconnectBetweenSteps() {
	s.run(func(t *testing.T, e *browserEnv) {
		var steps []string
		for reached := true; reached; {
			state, cookie := e.begin(e.link())
			reached = false
			seen := 0
			step := func(name string) {
				if seen++; reached || seen <= len(steps) {
					return
				}
				reached = true
				steps = append(steps, name)
				require.NoError(t, e.cal.DisconnectAll(e.ctx, "alice"))
			}
			e.links.step = step
			e.provider.during = func() { step("exchanged") }
			e.conns.before = func() error { step("about to store"); return nil }
			e.conns.after = func() { step("stored") }
			resp := e.callback(state, cookie)
			e.links.step, e.provider.during, e.conns.before, e.conns.after = nil, nil, nil, nil
			require.Equal(t, !reached, e.connected(), steps)
			if !reached {
				require.Equal(t, http.StatusOK, resp.StatusCode)
			}
		}
		require.Equal(t, []string{"read", "claimed", "others ended", "exchanged", "about to store", "stored"}, steps)
	})
}

// A connection belongs to the tenant and partition of the conversation the link is
// from, as the browser brings neither.
func (s *BrowserSuite) TestConnectionKeepsThePartition() {
	s.run(func(t *testing.T, e *browserEnv) {
		state, cookie := e.begin(e.link())
		require.Equal(t, http.StatusOK, e.callback(state, cookie).StatusCode)
		stored, err := e.repos.OAuthToken.GetByUserAndProvider(e.ctx, "alice", models.CalendarProviderGoogle)
		require.NoError(t, err)
		require.Equal(t, "tenant", stored.TenantID)
		require.Equal(t, "partition", stored.PartitionID)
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
