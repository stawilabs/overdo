package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pitabwire/frame/v3/security"
	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/conversation"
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

func TestAcceptScheduledAtInThePastIs400(t *testing.T) {
	mux := http.NewServeMux()
	NewCoachHandler(nil).RegisterRoutes(mux)

	claims := &security.AuthenticationClaims{}
	claims.Subject = "alice"
	ctx := claims.ClaimsToContext(t.Context())

	for name, body := range map[string]string{
		"scheduled_at in the past": `{"scheduled_at":"2000-01-01T09:00:00Z"}`,
		"scheduled_at malformed":   `{"scheduled_at":"tomorrow"}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/goals/x/accept", strings.NewReader(body)).WithContext(ctx)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code, name)
	}
}

// fakeJobs records what Trustage asked for.
type fakeJobs struct {
	id      string
	version uint
	runs    int
	err     error
}

func (f *fakeJobs) QueueFire(_ context.Context, id string, version uint) error {
	f.id, f.version = id, version
	return f.err
}

func (f *fakeJobs) Run(context.Context) (conversation.Report, error) {
	f.runs++
	return conversation.Report{Deleted: 3, Republished: 2, Replanned: 1, Remaining: 9}, f.err
}

func callJob(jobs *fakeJobs, claims *security.AuthenticationClaims, path, body string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	NewJobsHandler(jobs, jobs, []string{"service_trustage"}).RegisterRoutes(mux)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if claims != nil {
		req = req.WithContext(claims.ClaimsToContext(req.Context()))
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestJobsRequireTrustage(t *testing.T) {
	const fire = `{"checkin_id":"c1","version":"2"}`
	for name, tt := range map[string]struct {
		claims *security.AuthenticationClaims
		want   int
	}{
		"nobody":         {nil, http.StatusForbidden},
		"a person":       {&security.AuthenticationClaims{ProfileID: "alice"}, http.StatusForbidden},
		"a root owner":   {&security.AuthenticationClaims{ProfileID: "o", Roles: []string{"owner", "internal"}}, http.StatusForbidden},
		"other services": {&security.AuthenticationClaims{ServiceName: "service_chat"}, http.StatusForbidden},
		"trustage":       {&security.AuthenticationClaims{ServiceName: "service_trustage"}, http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			jobs := &fakeJobs{}
			require.Equal(t, tt.want, callJob(jobs, tt.claims, "/internal/checkins/fire", fire).Code)
			require.Equal(t, tt.want, callJob(jobs, tt.claims, "/internal/jobs/maintenance", "{}").Code)
			require.Equal(t, tt.want == http.StatusOK, jobs.id == "c1" && jobs.version == 2 && jobs.runs == 1)
		})
	}
}

func TestJobRequestsAndReplies(t *testing.T) {
	trustage := &security.AuthenticationClaims{ServiceName: "service_trustage"}
	for body, want := range map[string]int{
		`{"checkin_id":"c1","version":7}`:   http.StatusOK,
		`{"checkin_id":"c1","version":"7"}`: http.StatusOK,
		`{"checkin_id":"c1","version":"x"}`: http.StatusBadRequest,
		`{"checkin_id":"c1","version":-1}`:  http.StatusBadRequest,
		`{"checkin_id":"c1"}`:               http.StatusBadRequest,
		`{"version":7}`:                     http.StatusBadRequest,
	} {
		jobs := &fakeJobs{}
		rec := callJob(jobs, trustage, "/internal/checkins/fire", body)
		require.Equal(t, want, rec.Code, body)
		if want == http.StatusOK {
			require.JSONEq(t, `{"result":"queued"}`, rec.Body.String())
			require.EqualValues(t, 7, jobs.version)
		}
	}
	rec := callJob(&fakeJobs{}, trustage, "/internal/jobs/maintenance", "")
	require.JSONEq(t, `{"deleted":3,"republished":2,"replanned":1}`, rec.Body.String())

	// Trustage repeats a call at once only when it got a 502, 503 or 504.
	for _, err := range []error{business.ErrNotFound, business.ErrConflict, errors.New("secret detail")} {
		for _, path := range []string{"/internal/checkins/fire", "/internal/jobs/maintenance"} {
			rec = callJob(&fakeJobs{err: err}, trustage, path, `{"checkin_id":"c1","version":7}`)
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			require.NotContains(t, rec.Body.String(), "secret")
		}
	}
}
