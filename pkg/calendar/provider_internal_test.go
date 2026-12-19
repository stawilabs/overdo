package calendar

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func at(h, m int) time.Time { return time.Date(2026, 3, 2, h, m, 0, 0, time.UTC) }

func TestFirstFreeSlot(t *testing.T) {
	windows := []TimeSlot{{at(9, 0), at(12, 0)}, {at(13, 0), at(17, 0)}}
	hour := time.Hour

	slot, ok := FirstFreeSlot(windows, nil, hour)
	require.True(t, ok)
	require.Equal(t, at(9, 0), slot.Start)

	// Unsorted, overlapping busy periods; the morning gap is only 30 minutes.
	busy := []TimeSlot{{at(10, 30), at(12, 30)}, {at(8, 0), at(9, 30)}, {at(9, 45), at(10, 45)}}
	slot, ok = FirstFreeSlot(windows, busy, hour)
	require.True(t, ok)
	require.Equal(t, at(13, 0), slot.Start, "skips gaps that are too short and the lunch break")
	require.Equal(t, at(14, 0), slot.End)

	_, ok = FirstFreeSlot(windows, []TimeSlot{{at(0, 0), at(23, 0)}}, hour)
	require.False(t, ok)
}

func TestGraphDateTime(t *testing.T) {
	got, err := graphDateTime{DateTime: "2026-03-02T09:15:00.0000000", TimeZone: "UTC"}.UTC()
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 3, 2, 9, 15, 0, 0, time.UTC), got)

	_, err = graphDateTime{DateTime: "2026-03-02T09:15:00", TimeZone: "Pacific Standard Time"}.UTC()
	require.Error(t, err)
}

// request is what a fake provider was asked.
type request struct {
	method, path, auth string
	query              url.Values
	body               map[string]any
}

// answer is what it says.
type answer struct {
	status int
	header map[string]string
	body   string
}

// fakeProvider answers requests in order, the last answer again and again.
type fakeProvider struct {
	t       *testing.T
	mu      sync.Mutex
	answers []answer
	got     []request
	waits   []time.Duration // what each request left at the gate
}

func (f *fakeProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, _ := io.ReadAll(r.Body)
	in := request{
		method: r.Method, path: r.URL.EscapedPath(), auth: r.Header.Get("Authorization"), query: r.URL.Query(),
	}
	_ = json.Unmarshal(raw, &in.body)
	f.got = append(f.got, in)
	out := f.answers[0]
	if len(f.answers) > 1 {
		f.answers = f.answers[1:]
	}
	for k, v := range out.header {
		w.Header().Set(k, v)
	}
	w.WriteHeader(out.status)
	_, _ = io.WriteString(w, out.body)
}

// script has the provider say answers from now on, and forgets what it was asked.
func (f *fakeProvider) script(answers ...answer) { f.answers, f.got, f.waits = answers, nil, nil }

func (f *fakeProvider) ctx() context.Context { return f.as("alice") }

// as returns a context for calls on behalf of person.
func (f *fakeProvider) as(person string) context.Context {
	return WithGate(f.t.Context(), person, func(context.Context) (func(time.Time, time.Duration), error) {
		return func(_ time.Time, wait time.Duration) { f.waits = append(f.waits, wait) }, nil
	})
}

// newFake returns both providers talking to one fake, with limits out of the way.
func newFake(t *testing.T) (*fakeProvider, *GoogleProvider, *MicrosoftProvider) {
	t.Helper()
	f := &fakeProvider{t: t}
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	g := NewGoogleProvider("id", "secret", "https://app/cb", server.Client(), NewLimiter(1e6, 1))
	g.apiURL, g.tokenURL = server.URL, server.URL+"/token"
	m := NewMicrosoftProvider("id", "secret", "https://app/cb", server.Client(), NewLimiter(1e6, 1))
	m.apiURL, m.tokenURL = server.URL, server.URL+"/token"
	return f, g, m
}

var (
	tokens = &OAuthTokens{AccessToken: "access"}
	block  = &Event{IdempotencyKey: "d4c7o2k:1772442000", Title: "Run", Start: at(9, 0), End: at(9, 30)}
)

func googleError(status int, reason string) answer {
	return answer{status: status, body: `{"error":{"code":409,"errors":[{"reason":"` + reason + `"}]}}`}
}

func TestGoogleCreateUsesDeterministicID(t *testing.T) {
	f, g, _ := newFake(t)
	f.script(answer{status: 200, body: `{"id":"ignored"}`})
	id, err := g.CreateEvent(f.ctx(), tokens, "primary", block)
	require.NoError(t, err)
	require.Equal(t, id, f.got[0].body["id"])
	require.Regexp(t, `^[0-9a-v]{5,}$`, id)
	require.Less(t, len(id), 1024)
	require.Equal(t, "Bearer access", f.got[0].auth)

	again, err := g.CreateEvent(f.ctx(), tokens, "primary", block)
	require.NoError(t, err)
	require.Equal(t, id, again)
	other := *block
	other.IdempotencyKey = "d4c7o2k:1772445600"
	later, err := g.CreateEvent(f.ctx(), tokens, "primary", &other)
	require.NoError(t, err)
	require.NotEqual(t, id, later)

	f.script(answer{status: 200, body: `{}`})
	_, err = g.CreateEvent(f.ctx(), tokens, "primary", &Event{Title: "no key"})
	require.Error(t, err)
	require.Empty(t, f.got, "it could be created twice")
}

// Google says duplicate also for an event that was deleted: its id stays taken.
func TestGoogleDuplicateIsSuccess(t *testing.T) {
	f, g, _ := newFake(t)
	for name, tc := range map[string]struct {
		found   answer
		success bool
		err     error
	}{
		"live":      {found: answer{status: 200, body: `{"status":"confirmed"}`}, success: true},
		"cancelled": {found: answer{status: 200, body: `{"status":"cancelled"}`}, err: ErrEventRemoved},
		"gone":      {found: googleError(410, "deleted"), err: ErrEventRemoved},
		"unknown":   {found: googleError(404, "notFound")},
	} {
		t.Run(name, func(t *testing.T) {
			f.script(googleError(409, "duplicate"), tc.found)
			id, err := g.CreateEvent(f.ctx(), tokens, "primary", block)
			require.Len(t, f.got, 2)
			require.Equal(t, "/calendars/primary/events/"+googleEventID(block.IdempotencyKey), f.got[1].path)
			if tc.success {
				require.NoError(t, err)
				require.Equal(t, googleEventID(block.IdempotencyKey), id)
				return
			}
			require.Error(t, err)
			require.Empty(t, id)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			}
		})
	}
}

func TestMicrosoftCreateSetsTransactionID(t *testing.T) {
	f, _, m := newFake(t)
	f.script(answer{status: 201, body: `{"id":"AAMk="}`})
	id, err := m.CreateEvent(f.ctx(), tokens, "", block)
	require.NoError(t, err)
	require.Equal(t, "AAMk=", id)
	require.Equal(t, block.IdempotencyKey, f.got[0].body["transactionId"])

	conflict := answer{status: 409, body: `{"error":{"code":"ErrorDuplicateTransactionId"}}`}
	f.script(conflict, answer{status: 200, body: `{"value":[{"id":"other"},{"id":"AAMk=","transactionId":"` +
		block.IdempotencyKey + `"}]}`})
	id, err = m.CreateEvent(f.ctx(), tokens, "", block)
	require.NoError(t, err)
	require.Equal(t, "AAMk=", id)
	f.script(conflict, answer{status: 200, body: `{"value":[{"id":"other"}]}`})
	_, err = m.CreateEvent(f.ctx(), tokens, "", block)
	require.ErrorIs(t, err, ErrEventRemoved)
}

func TestFindEvent(t *testing.T) {
	f, g, m := newFake(t)
	f.script(googleError(404, "notFound"))
	id, err := g.FindEvent(f.ctx(), tokens, "primary", block)
	require.NoError(t, err)
	require.Empty(t, id)
	f.script(answer{status: 200, body: `{"value":[{"id":"x","transactionId":"` + block.IdempotencyKey +
		`","isCancelled":true}]}`})
	id, err = m.FindEvent(f.ctx(), tokens, "", block)
	require.NoError(t, err)
	require.Empty(t, id)
}

// What stays refused is told apart from what may pass.
func TestPermanentAnswers(t *testing.T) {
	f, g, m := newFake(t)
	for _, p := range []Provider{g, m} {
		for code, reason := range map[int]string{400: "invalid", 403: "forbidden", 404: "notFound", 410: "gone"} {
			f.script(googleError(code, reason))
			_, err := p.BusyPeriods(f.ctx(), tokens, "primary", block.Start, block.End)
			require.ErrorIs(t, err, ErrUnusable, code)
			require.Len(t, f.got, 1)
		}
		for code, reason := range map[int]string{
			401: "authError", 403: "quotaExceeded", 408: "timeout", 409: "conflict", 429: "", 500: "backendError", 503: "",
		} {
			f.script(googleError(code, reason))
			_, err := p.BusyPeriods(f.as(reason), tokens, "primary", block.Start, block.End)
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrUnusable, code)
		}
	}
	for _, body := range []string{`{"calendars":{}}`, `{"calendars":{"primary":{"errors":[{"reason":"notFound"}]}}}`} {
		f.script(answer{status: 200, body: body})
		_, err := g.BusyPeriods(f.ctx(), tokens, "primary", block.Start, block.End)
		require.ErrorIs(t, err, ErrUnusable)
	}

	// They hold up nobody, however many there are.
	f, g, _ = newFake(t)
	f.script(googleError(403, "forbidden"))
	for i := range 20 {
		_, err := g.BusyPeriods(f.as(strconv.Itoa(i)), tokens, "primary", block.Start, block.End)
		require.ErrorIs(t, err, ErrUnusable)
	}
	require.Len(t, f.got, 20)
}

func TestAccount(t *testing.T) {
	f, g, m := newFake(t)
	f.script(answer{status: 200, body: `{"summary":"alice@example.com"}`})
	name, err := g.Account(f.ctx(), tokens)
	require.NoError(t, err)
	require.Equal(t, "alice@example.com", name)
	require.Equal(t, "/calendars/primary/events", f.got[0].path)
	require.Equal(t, "1", f.got[0].query.Get("maxResults"))
	f.script(answer{status: 200, body: `{"owner":{"name":"Alice","address":"alice@example.org"}}`})
	name, err = m.Account(f.ctx(), tokens)
	require.NoError(t, err)
	require.Equal(t, "alice@example.org", name)
	require.Equal(t, "/me/calendar", f.got[0].path)
}

func TestRedirectOfEachFlow(t *testing.T) {
	_, g, m := newFake(t)
	for _, p := range []Provider{g, m} {
		require.Contains(t, p.GetAuthURL("s", ""), "redirect_uri="+url.QueryEscape("https://app/cb"))
		require.Contains(t, p.GetAuthURL("s", "https://page/cb"), "redirect_uri="+url.QueryEscape("https://page/cb"))
	}
}

// One throttled answer is one request, and what it asked to wait reaches both the
// caller and the person's gate.
func TestThrottleMapsRetryAfter(t *testing.T) {
	seven := map[string]string{"Retry-After": "7"}
	for name, tc := range map[string]struct {
		say   answer
		exact bool
	}{
		"429":                  {answer{status: 429, header: seven}, true},
		"503":                  {answer{status: 503, header: seven}, true},
		"google 403":           {googleError(403, "rateLimitExceeded"), false},
		"google 403 per user":  {googleError(403, "userRateLimitExceeded"), false},
		"google 403 quota":     {googleError(403, "quotaExceeded"), false},
		"429 without a header": {answer{status: 429}, false},
		"429 nonsense":         {answer{status: 429, header: map[string]string{"Retry-After": "-1"}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f, g, m := newFake(t)
			f.script(tc.say)
			for call, err := range map[string]error{
				"create":  second(g.CreateEvent(f.ctx(), tokens, "primary", block)),
				"busy":    second(m.BusyPeriods(f.ctx(), tokens, "", at(9, 0), at(10, 0))),
				"refresh": second(m.RefreshToken(f.ctx(), "r")),
				"delete":  g.DeleteEvent(f.ctx(), tokens, "primary", "e"),
			} {
				var throttledErr *ThrottledError
				require.ErrorAs(t, err, &throttledErr, call)
				if tc.exact {
					require.Equal(t, 7*time.Second, throttledErr.RetryAfter)
				}
				require.Positive(t, throttledErr.RetryAfter)
				require.Contains(t, f.waits, throttledErr.RetryAfter, call)
			}
			require.Len(t, f.got, 4, "each was one request")
		})
	}

	f, g, _ := newFake(t)
	f.script(googleError(403, "forbiddenForNonOrganizer"))
	err := g.DeleteEvent(f.ctx(), tokens, "primary", "e")
	var refused *StatusError
	require.ErrorAs(t, err, &refused, "not every 403 is a throttle")
}

func second[T any](_ T, err error) error { return err }

// After five failures in a row for several people nothing is sent, whatever the call and the person.
func TestBreakerStopsRequests(t *testing.T) {
	f, g, _ := newFake(t)
	f.script(answer{status: 500})
	for range 8 {
		require.Error(t, g.DeleteEvent(f.ctx(), tokens, "primary", "e"))
	}
	require.Len(t, f.got, 8, "it may be about one person's calendar")
	require.Error(t, g.DeleteEvent(f.as("bob"), tokens, "primary", "e"))
	_, err := g.RefreshToken(f.ctx(), "r")
	var throttledErr *ThrottledError
	require.ErrorAs(t, err, &throttledErr)
	require.InDelta(t, time.Minute, throttledErr.RetryAfter, float64(5*time.Second))
	require.Len(t, f.got, 9)

	probe := func(say answer) {
		g.api.breaker.openUntil = time.Now()
		f.script(say)
		_ = g.DeleteEvent(f.ctx(), tokens, "primary", "e")
		_ = g.DeleteEvent(f.ctx(), tokens, "primary", "e")
	}
	probe(answer{status: 401})
	require.Len(t, f.got, 1, "a refused token does not tell that the provider is back")
	probe(answer{status: 204})
	require.Len(t, f.got, 2)
}

// One person's limits and lost authorizations hold up nobody else, whatever their
// call; being refused for several different people, or as an app, holds up everyone.
func TestWhoseThrottleItIs(t *testing.T) {
	long := map[string]string{"Retry-After": "80000"}
	scoped := func(s string) answer {
		return answer{status: 429, header: map[string]string{"Retry-After": "80000", "X-Ms-Throttle-Scope": s}}
	}
	for name, tc := range map[string]struct {
		say   answer
		holds int // how many different people it takes to hold up everyone; 0 for never
	}{
		"google user":           {googleError(403, "userRateLimitExceeded"), 0},
		"google user by 429":    {googleError(429, "userRateLimitExceeded"), 0},
		"google calendar usage": {googleError(403, "quotaExceeded"), 0},
		"google unclear":        {googleError(403, "rateLimitExceeded"), 3},
		"google 429":            {googleError(429, "rateLimitExceeded"), 3},
		"google daily":          {googleError(403, "dailyLimitExceeded"), 1},
		"microsoft 429":         {answer{status: 429, header: long, body: `{"error":{"code":"TooManyRequests"}}`}, 3},
		"microsoft app":         {scoped("Application/ReadWrite/app/tenant"), 1},
		"microsoft tenant":      {scoped("Tenant_Application/ReadWrite/app/tenant"), 3},
		"revoked":               {answer{status: 400, body: `{"error":"invalid_grant"}`}, 0},
		"refused token":         {answer{status: 401}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f, g, m := newFake(t)
			for _, p := range []Provider{g, m} {
				f.script(tc.say)
				for range 10 { // of the same person
					_ = second(p.RefreshToken(f.ctx(), "r"))
					_ = second(p.ExchangeCode(f.ctx(), "c", ""))
					_ = second(p.BusyPeriods(f.ctx(), tokens, "primary", at(9, 0), at(10, 0)))
				}
				if tc.holds != 1 {
					require.Len(t, f.got, 30)
				}
				for i := 2; i <= 5; i++ {
					before := len(f.got)
					err := p.DeleteEvent(f.as(strconv.Itoa(i)), tokens, "primary", "e")
					held := tc.holds != 0 && i > tc.holds
					require.Equal(t, held, len(f.got) == before, "person %d", i)
					var throttledErr *ThrottledError
					if held && errors.As(err, &throttledErr) {
						require.LessOrEqual(t, throttledErr.RetryAfter, 5*time.Minute)
					}
				}
			}
		})
	}
}

// What a person was asked to wait stays theirs in full.
func TestLongRetryAfterIsThePersons(t *testing.T) {
	f, g, _ := newFake(t)
	f.script(answer{status: 429, header: map[string]string{"Retry-After": "80000"}}, answer{status: 204})
	var throttledErr *ThrottledError
	require.ErrorAs(t, g.DeleteEvent(f.ctx(), tokens, "primary", "e"), &throttledErr)
	require.Equal(t, 80000*time.Second, throttledErr.RetryAfter)
	require.Equal(t, []time.Duration{80000 * time.Second}, f.waits)
	require.NoError(t, g.DeleteEvent(f.as("bob"), tokens, "primary", "e"))
}

// Every request passes the gate and the limiter: pages, look-ups and tokens too.
func TestEveryRequestIsLimited(t *testing.T) {
	f, g, m := newFake(t)
	server := m.apiURL
	f.script(answer{status: 200, body: `{"value":[],"@odata.nextLink":"` + server + `/next"}`},
		answer{status: 200, body: `{"value":[]}`})
	_, err := m.BusyPeriods(f.ctx(), tokens, "", at(9, 0), at(10, 0))
	require.NoError(t, err)
	require.Len(t, f.got, 2)
	require.Len(t, f.waits, 2)

	f.script(answer{status: 302, header: map[string]string{"Location": server + "/elsewhere"}})
	require.Error(t, g.DeleteEvent(f.ctx(), tokens, "primary", "e"))
	require.Len(t, f.got, 1, "a redirect would be a request of its own")

	shut := errors.New("not now")
	refuse := WithGate(
		t.Context(),
		"alice",
		func(context.Context) (func(time.Time, time.Duration), error) { return nil, shut },
	)
	f.script(answer{status: 200, body: `{"access_token":"a"}`})
	for _, p := range []Provider{g, m} {
		require.ErrorIs(t, second(p.ExchangeCode(refuse, "c", "")), shut)
		require.ErrorIs(t, second(p.RefreshToken(refuse, "r")), shut)
		require.ErrorIs(t, second(p.BusyPeriods(refuse, tokens, "primary", at(9, 0), at(10, 0))), shut)
		require.ErrorIs(t, second(p.CreateEvent(refuse, tokens, "primary", block)), shut)
		require.ErrorIs(t, second(p.FindEvent(refuse, tokens, "primary", block)), shut)
		require.ErrorIs(t, p.DeleteEvent(refuse, tokens, "primary", "e"), shut)
		require.Error(t, second(p.RefreshToken(t.Context(), "r")), "no gate, no request")
	}
	g.api.limiter = NewLimiter(1, 60)
	require.NoError(t, g.api.limiter.Wait(t.Context()))
	var throttledErr *ThrottledError
	require.ErrorAs(t, second(g.ExchangeCode(f.ctx(), "c", "")), &throttledErr)
	require.Empty(t, f.got)
}

// A calendar with more events than are read stays that way.
func TestEndlessCalendarIsUnusable(t *testing.T) {
	f, _, m := newFake(t)
	pages := make([]answer, maxGraphPages)
	for i := range pages {
		pages[i] = answer{status: 200, body: `{"@odata.nextLink":"` + m.apiURL + `/me/calendarView?page=next"}`}
	}
	f.script(pages...)
	_, err := m.BusyPeriods(f.ctx(), tokens, "", at(9, 0), at(10, 0))
	require.ErrorIs(t, err, ErrUnusable)
}

func TestInvalidGrantIsRevoked(t *testing.T) {
	f, g, m := newFake(t)
	for _, p := range []Provider{g, m} {
		f.script(answer{status: 400, body: `{"error":"invalid_grant","error_description":"secret-code"}`})
		_, err := p.RefreshToken(f.ctx(), "r")
		require.ErrorIs(t, err, ErrRevoked)

		// A bad code says nothing about a connection that exists.
		_, err = p.ExchangeCode(f.ctx(), "secret-code", "")
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrRevoked)
		require.NotContains(t, err.Error(), "secret-code")

		f.script(answer{status: 401, body: `{"error":"invalid_client"}`})
		_, err = p.RefreshToken(f.ctx(), "r")
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrRevoked, "that is ours to fix")
		require.NotErrorIs(t, err, ErrUnusable)

		f.script(answer{status: 400, body: `{"error":"invalid_scope"}`})
		_, err = p.RefreshToken(f.ctx(), "r")
		require.ErrorIs(t, err, ErrUnusable)
		require.NotErrorIs(t, err, ErrRevoked, "the tokens may be good")

		f.script(answer{status: 401, body: `{"error":{"code":"InvalidAuthenticationToken"}}`})
		_, err = p.BusyPeriods(f.ctx(), tokens, "primary", at(9, 0), at(10, 0))
		require.ErrorIs(t, err, ErrUnauthorized)

		f.script(answer{status: 200, body: `{"access_token":"new","expires_in":3600}`})
		refreshed, err := p.RefreshToken(f.ctx(), "old")
		require.NoError(t, err)
		require.Equal(t, "old", refreshed.RefreshToken, "kept when it is not replaced")
	}
}

func TestDeleteOfMissingEventIsFine(t *testing.T) {
	f, g, m := newFake(t)
	for _, status := range []int{204, 404, 410} {
		f.script(answer{status: status})
		require.NoError(t, g.DeleteEvent(f.ctx(), tokens, "primary", "e"))
		require.NoError(t, m.DeleteEvent(f.ctx(), tokens, "", "e"))
	}
}

func TestScopes(t *testing.T) {
	_, g, m := newFake(t)
	for _, tc := range []struct {
		p    Provider
		want string
	}{
		{g, "https://www.googleapis.com/auth/calendar.events https://www.googleapis.com/auth/calendar.freebusy"},
		{m, "Calendars.ReadWrite offline_access"},
	} {
		u, err := url.Parse(tc.p.GetAuthURL("s", ""))
		require.NoError(t, err)
		require.Equal(t, tc.want, u.Query().Get("scope"))
	}
}
