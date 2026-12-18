package business_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/models"
)

// connect stores a connection of userID's with Google.
func (e *env) connect(ctx context.Context, t *testing.T, userID string) {
	t.Helper()
	require.NoError(t, e.repos.OAuthToken.Create(ctx, &models.OAuthToken{
		UserID: userID, Provider: models.CalendarProviderGoogle,
		AccessToken: "x", RefreshToken: "x", ExpiresAt: time.Now().Add(time.Hour),
	}))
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
