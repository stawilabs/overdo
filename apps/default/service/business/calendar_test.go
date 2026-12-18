package business_test

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
	"stawi.org/overdo/pkg/calendar"
)

// connect stores a connection of userID's with Google.
func (e *env) connect(ctx context.Context, t *testing.T, userID string) {
	t.Helper()
	require.NoError(t, e.repos.OAuthToken.Prepare(ctx, userID, models.CalendarProviderGoogle))
}

func (s *Suite) TestCalendarConnectScheduleCancel() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		google := newFakeGoogle()
		cal := e.replica(google, time.Millisecond)
		coach := business.NewCoachService(e.repos.Event, e.repos.Goal, e.repos.LLMUsage, e.llm, cal, 0)

		err := cal.HandleOAuthCallback(ctx, "alice", models.CalendarProviderGoogle,
			stateFor(t, cal, "mallory"), "good-code")
		require.ErrorIs(t, err, business.ErrInvalidState, "a link started by someone else is refused")
		_, err = e.repos.OAuthToken.GetByUserAndProvider(ctx, "mallory", models.CalendarProviderGoogle)
		require.True(t, repository.IsNotFound(err), "nothing was attached to mallory")

		authorize(t, cal)
		stored, err := e.repos.OAuthToken.GetByUserAndProvider(ctx, "alice", models.CalendarProviderGoogle)
		require.NoError(t, err)
		require.NotContains(t, stored.AccessToken, "access-1", "tokens are encrypted at rest")

		goal, err := e.goals.CreateGoal(ctx, "alice", "Run a marathon", "")
		require.NoError(t, err)
		_, err = coach.ProposeNextAction(ctx, "alice", goal.GetID(), "")
		require.NoError(t, err)
		accepted, err := coach.AcceptProposal(ctx, "alice", goal.GetID(), "", 30, nil)
		require.NoError(t, err)
		require.Empty(t, accepted.ScheduleError)
		require.NotNil(t, accepted.Scheduled)
		require.Equal(t, 30*time.Minute, accepted.Scheduled.EndsAt.Sub(accepted.Scheduled.StartsAt))
		require.Len(t, google.live(), 1)

		upcoming, err := cal.ListUpcoming(ctx, "alice", 10)
		require.NoError(t, err)
		require.Len(t, upcoming, 1)

		require.NoError(t, coach.RejectProposal(ctx, "alice", goal.GetID(), "", "plans changed"))
		require.Empty(t, google.live(), "the calendar block is removed")
		upcoming, err = cal.ListUpcoming(ctx, "alice", 10)
		require.NoError(t, err)
		require.Empty(t, upcoming)

		require.NoError(t, cal.Disconnect(ctx, "alice", models.CalendarProviderGoogle))
		_, err = e.repos.OAuthToken.GetByUserAndProvider(ctx, "alice", models.CalendarProviderGoogle)
		require.True(t, repository.IsNotFound(err))
	})
}

// Every request for a person, whatever it is for and whichever replica makes it,
// waits for the one before it and keeps its distance.
func (s *Suite) TestCallsForOnePersonAreSpaced() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		const interval = 100 * time.Millisecond
		google := newFakeGoogle()
		google.delay = 20 * time.Millisecond
		authorize(t, e.replica(google, interval))

		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				_, err := e.replica(google, interval).SuggestSlot(ctx, "alice", 30)
				assert.NoError(t, err)
			})
		}
		wg.Wait()
		require.Len(t, google.began, 5, "the code exchange counts too")
		require.Equal(t, 1, google.most, "one request at a time")
		for i := 1; i < len(google.began); i++ {
			// Less the time between taking the turn and sending.
			require.Greater(t, google.began[i].Sub(google.began[i-1]), interval/2)
		}
	})
}

// What a provider asks one replica to wait for, the others keep to as well, also
// when the person connects again.
func (s *Suite) TestRetryAfterHoldsOnAllReplicas() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		google := newFakeGoogle()
		one, other := e.replica(google, time.Millisecond), e.replica(google, time.Millisecond)
		authorize(t, one)
		google.answer = func(string, string) *http.Response {
			return status(http.StatusTooManyRequests, "Retry-After", "120")
		}
		var throttled *calendar.ThrottledError
		_, err := one.SuggestSlot(ctx, "alice", 30)
		require.ErrorAs(t, err, &throttled)
		require.Equal(t, 2*time.Minute, throttled.RetryAfter)

		google.answer = nil
		made := len(google.requests)
		_, err = other.SuggestSlot(ctx, "alice", 30)
		require.ErrorAs(t, err, &throttled)
		require.InDelta(t, 120, throttled.RetryAfter.Seconds(), 5)
		require.NoError(t, other.Disconnect(ctx, "alice", models.CalendarProviderGoogle))
		err = other.HandleOAuthCallback(ctx, "alice", models.CalendarProviderGoogle,
			stateFor(t, other, "alice"), "good-code")
		require.ErrorAs(t, err, &throttled)
		require.Len(t, google.requests, made)
	})
}

// An access token that is refused is replaced once; when that does not help the
// connection is over and its tokens are gone.
func (s *Suite) TestRefusedTokens() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		google := newFakeGoogle()
		cal := e.replica(google, time.Millisecond)
		authorize(t, cal)
		google.access = "another"
		_, err := cal.SuggestSlot(ctx, "alice", 30)
		require.NoError(t, err)
		require.Equal(t, 2, google.count("POST /token"), "the code, and one refresh")

		google.answer = func(_, path string) *http.Response {
			if path == "/token" {
				return nil
			}
			return status(http.StatusUnauthorized)
		}
		_, err = cal.SuggestSlot(ctx, "alice", 30)
		require.ErrorIs(t, err, calendar.ErrRevoked)
		require.Equal(t, 3, google.count("POST /token"))
		var row models.OAuthToken
		require.NoError(t, e.pool.DB(ctx, false).Where("user_id = ?", "alice").First(&row).Error)
		require.Equal(t, models.ConnectionRevoked, row.Status)
		require.Empty(t, row.AccessToken+row.RefreshToken)

		google.answer = nil
		authorize(t, cal)
		_, err = cal.SuggestSlot(ctx, "alice", 30)
		require.NoError(t, err, "connecting again makes it work")
	})
}

// A refresh that ends late leaves the tokens of a newer connection alone.
func (s *Suite) TestLateRefreshKeepsNewerTokens() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		e.connect(ctx, t, "alice")
		save := func(refresh, replaces string) bool {
			t.Helper()
			saved, err := e.repos.OAuthToken.SaveTokens(ctx, &models.OAuthToken{
				UserID: "alice", Provider: models.CalendarProviderGoogle, AccessToken: "a", RefreshToken: refresh,
				ExpiresAt: time.Now().Add(time.Hour),
			}, replaces)
			require.NoError(t, err)
			return saved
		}
		require.True(t, save("first", ""))
		require.True(t, save("newer", ""))
		require.False(t, save("late", "first"))
		ended, err := e.repos.OAuthToken.End(ctx, "alice", models.CalendarProviderGoogle,
			models.ConnectionRevoked, "first")
		require.NoError(t, err)
		require.False(t, ended)
		stored, err := e.repos.OAuthToken.GetByUserAndProvider(ctx, "alice", models.CalendarProviderGoogle)
		require.NoError(t, err)
		require.Equal(t, "newer", stored.RefreshToken)
	})
}

// Only one replica at a time may call a provider for a person, and not again
// before the interval is over or the provider allows it.
func (s *Suite) TestReserveCallSpacing() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		google := string(models.CalendarProviderGoogle)
		now := time.Now().UTC().Truncate(time.Microsecond)
		reserve := func(userID string, at time.Time) bool {
			t.Helper()
			ok, err := e.repos.OAuthToken.ReserveCall(ctx, userID, google, at, time.Second)
			require.NoError(t, err)
			return ok
		}
		require.False(t, reserve("alice", now), "there is no connection")
		e.connect(ctx, t, "alice")
		e.connect(ctx, t, "bob")

		var won atomic.Int32
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if ok, err := e.repos.OAuthToken.ReserveCall(ctx, "alice", google, now, time.Second); err == nil && ok {
					won.Add(1)
				}
			})
		}
		wg.Wait()
		require.EqualValues(t, 1, won.Load())
		require.True(t, reserve("bob", now), "another person is not affected")
		require.False(t, reserve("alice", now.Add(999*time.Millisecond)))
		require.True(t, reserve("alice", now.Add(time.Second)))

		release := func(reservedUntil, next time.Time) {
			t.Helper()
			require.NoError(t, e.repos.OAuthToken.ReleaseCall(ctx, "alice", google, reservedUntil, next))
		}
		release(now, now)
		require.False(t, reserve("alice", now.Add(time.Second)), "a call that lost its turn frees nobody else's")
		release(now.Add(2*time.Second), now.Add(1500*time.Millisecond))
		require.True(t, reserve("alice", now.Add(1500*time.Millisecond)))
		release(now, now.Add(time.Hour))
		require.False(t, reserve("alice", now.Add(59*time.Minute)), "but what the provider asked for counts")
		require.True(t, reserve("alice", now.Add(time.Hour)))
	})
}
