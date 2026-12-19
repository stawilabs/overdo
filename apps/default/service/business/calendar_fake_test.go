package business_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/pkg/calendar"
)

// googleEvent is an event in a fakeGoogle calendar.
type googleEvent struct {
	Summary    string
	Start, End time.Time
	Removed    bool
}

type eventTime struct {
	DateTime time.Time `json:"dateTime"`
}

// fakeGoogle answers the requests of the real Google provider: one person's
// calendar, and the tokens for it.
type fakeGoogle struct {
	ranges []time.Duration // how much each look-up of free time asked for
	mu     sync.Mutex
	events map[string]*googleEvent
	busy   []calendar.TimeSlot
	// access is the access token that counts, unless revoked.
	access  string
	revoked bool
	issued  int
	// delay is how long each request takes.
	delay time.Duration
	// answer, when it returns something, replaces the normal answer.
	answer func(method, path string) *http.Response

	requests     []string // "POST /token"
	began        []time.Time
	active, most int
}

func newFakeGoogle() *fakeGoogle { return &fakeGoogle{events: map[string]*googleEvent{}} }

// status is an answer without much of a body.
func status(code int, header ...string) *http.Response {
	resp := reply(code, map[string]any{})
	for i := 0; i+1 < len(header); i += 2 {
		resp.Header.Set(header[i], header[i+1])
	}
	return resp
}

func reply(code int, body any) *http.Response {
	raw, _ := json.Marshal(body) //nolint:errchkjson // only plain maps
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(raw))}
}

func (f *fakeGoogle) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	f.mu.Lock()
	path := strings.TrimPrefix(req.URL.Path, "/calendar/v3")
	f.requests = append(f.requests, req.Method+" "+path)
	f.began = append(f.began, time.Now())
	f.active++
	f.most = max(f.most, f.active)
	delay := f.delay
	f.mu.Unlock()

	time.Sleep(delay)

	f.mu.Lock()
	defer f.mu.Unlock()
	f.active--
	if f.answer != nil {
		if resp := f.answer(req.Method, path); resp != nil {
			return resp, nil
		}
	}
	if path == "/token" {
		return f.token(body), nil
	}
	if f.revoked || req.Header.Get("Authorization") != "Bearer "+f.access {
		return status(http.StatusUnauthorized), nil
	}
	return f.serve(req.Method, path, body), nil
}

func (f *fakeGoogle) token(body []byte) *http.Response {
	form, _ := url.ParseQuery(string(body))
	if f.revoked || form.Get("code") == "bad-code" {
		return reply(http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	}
	f.issued++
	f.access = "access-" + strconv.Itoa(f.issued)
	return reply(http.StatusOK, map[string]any{
		"access_token": f.access, "refresh_token": "refresh-" + strconv.Itoa(f.issued),
		"token_type": "Bearer", "expires_in": 3600,
	})
}

func (f *fakeGoogle) serve(method, path string, body []byte) *http.Response {
	if path == "/freeBusy" {
		var in struct {
			TimeMin time.Time `json:"timeMin"`
			TimeMax time.Time `json:"timeMax"`
		}
		_ = json.Unmarshal(body, &in)
		f.ranges = append(f.ranges, in.TimeMax.Sub(in.TimeMin))
		busy := append([]calendar.TimeSlot{}, f.busy...)
		for _, ev := range f.events {
			if !ev.Removed {
				busy = append(busy, calendar.TimeSlot{Start: ev.Start, End: ev.End})
			}
		}
		primary := map[string]any{"busy": busy}
		return reply(http.StatusOK, map[string]any{"calendars": map[string]any{"primary": primary}})
	}
	if method == http.MethodPost {
		var in struct {
			ID      string    `json:"id"`
			Summary string    `json:"summary"`
			Start   eventTime `json:"start"`
			End     eventTime `json:"end"`
		}
		_ = json.Unmarshal(body, &in)
		if f.events[in.ID] != nil {
			return status(http.StatusConflict)
		}
		f.events[in.ID] = &googleEvent{Summary: in.Summary, Start: in.Start.DateTime, End: in.End.DateTime}
		return reply(http.StatusOK, map[string]any{"id": in.ID})
	}
	ev := f.events[path[strings.LastIndex(path, "/")+1:]]
	switch {
	case ev == nil:
		return status(http.StatusNotFound)
	case method == http.MethodDelete && ev.Removed:
		return status(http.StatusGone)
	case method == http.MethodDelete:
		ev.Removed = true
		return status(http.StatusNoContent)
	case ev.Removed:
		return reply(http.StatusOK, map[string]any{"status": "cancelled"})
	}
	return reply(http.StatusOK, map[string]any{"status": "confirmed"})
}

// live returns the events that are in the calendar.
func (f *fakeGoogle) live() []*googleEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*googleEvent
	for _, ev := range f.events {
		if !ev.Removed {
			out = append(out, ev)
		}
	}
	return out
}

// count returns how many of these requests were made.
func (f *fakeGoogle) count(request string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if strings.HasPrefix(r, request) {
			n++
		}
	}
	return n
}

// opsQueue keeps what was put on the calendar queue.
type opsQueue struct {
	mu  sync.Mutex
	err error
	// during runs before anything is published.
	during func()
	ops    []business.CalendarOp
}

func (q *opsQueue) Publish(ctx context.Context, ref string, payload any, _ ...map[string]string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.during != nil {
		q.during()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if op, ok := payload.(business.CalendarOp); ok && ref == business.CalendarQueue && q.err == nil {
		q.ops = append(q.ops, op)
	}
	return q.err
}

// take returns what is on the queue, and empties it.
func (q *opsQueue) take() []business.CalendarOp {
	q.mu.Lock()
	defer q.mu.Unlock()
	ops := q.ops
	q.ops = nil
	return ops
}

// replica returns a calendar service as one more replica would have it: it shares
// only the database with the others.
func (e *env) replica(google *fakeGoogle, minInterval time.Duration) *business.CalendarService {
	return e.limitedReplica(google, minInterval, calendar.NewLimiter(1000, 1))
}

func (e *env) limitedReplica(
	google *fakeGoogle,
	minInterval time.Duration,
	limiter *calendar.Limiter,
) *business.CalendarService {
	return business.NewCalendarService(business.CalendarDeps{
		Entries: e.repos.CalendarEntry, Connections: e.repos.OAuthToken, Preferences: e.repos.UserPreferences,
		Goals: e.repos.Goal, Events: e.repos.Event, Queue: e.queue, Work: e.repos.CalendarWork,
		StartTokens: e.repos.StartToken, PublicURL: "https://overdo.test/overdo/calendar",
		Providers: map[models.CalendarProvider]calendar.Provider{ //nolint:exhaustive // one will do
			models.CalendarProviderGoogle: calendar.NewGoogleProvider("id", "secret", "https://overdo.test/cb",
				&http.Client{Transport: google, Timeout: 5 * time.Second}, limiter),
		},
		EncryptionKey: bytes.Repeat([]byte{7}, 32),
		StateSigner:   business.NewOAuthStateSigner(bytes.Repeat([]byte{9}, 32), time.Minute),
		SearchDays:    14, MinInterval: minInterval, CallTimeout: 5 * time.Second,
	})
}

// authorize connects alice's calendar the way a browser would.
func authorize(t *testing.T, cal *business.CalendarService) {
	t.Helper()
	require.NoError(t, cal.HandleOAuthCallback(t.Context(), "alice", models.CalendarProviderGoogle,
		stateFor(t, cal, "alice"), "good-code"))
}

func stateFor(t *testing.T, cal *business.CalendarService, userID string) string {
	t.Helper()
	authURL, err := cal.GetAuthURL(userID, models.CalendarProviderGoogle)
	require.NoError(t, err)
	parsed, err := url.Parse(authURL)
	require.NoError(t, err)
	return parsed.Query().Get("state")
}
