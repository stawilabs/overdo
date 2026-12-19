package calendar

import (
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// Each replica takes its share, so all of them together stay within the quota.
func TestLimiterShareNeverExceedsQuota(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := NewLimiter(10, 5)
		began, calls := time.Now(), 0
		for time.Since(began) < 10*time.Second {
			require.NoError(t, limiter.Wait(t.Context()))
			calls++
		}
		require.InDelta(t, 2*10, calls, 1, "two a second, with no burst")
	})
}

// A call that would wait too long is told when to come back instead.
func TestLimiterDoesNotQueueForLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := NewLimiter(1, 60) // one a minute
		require.NoError(t, limiter.Wait(t.Context()))
		began := time.Now()
		for range 3 {
			var throttled *ThrottledError
			require.ErrorAs(t, limiter.Wait(t.Context()), &throttled)
			require.Equal(t, time.Minute, throttled.RetryAfter, "a refused call takes no place")
		}
		require.Zero(t, time.Since(began))
	})
}

func TestRetryAfterForms(t *testing.T) {
	now := time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC)
	for value, want := range map[string]time.Duration{
		"7":     7 * time.Second,
		"86400": 24 * time.Hour,
		now.Add(30 * time.Second).Format(http.TimeFormat): 30 * time.Second,
		"":                     0,
		"0":                    0,
		"-5":                   0,
		"86401":                0,
		"99999999999999999999": 0,
		"soon":                 0,
		now.Add(-time.Minute).Format(http.TimeFormat):   0,
		now.Add(48 * time.Hour).Format(http.TimeFormat): 0,
	} {
		h := http.Header{}
		if value != "" {
			h.Set("Retry-After", value)
		}
		got, ok := RetryAfter(h, now)
		require.Equal(t, want > 0, ok, "%q", value)
		require.Equal(t, want, got, "%q", value)
	}
}

func TestBackoffBounds(t *testing.T) {
	for attempt, limit := range map[int]time.Duration{
		-1: 2 * time.Second, 0: 2 * time.Second, 1: 2 * time.Second, 2: 4 * time.Second, 5: 32 * time.Second,
		8: 256 * time.Second, 9: 5 * time.Minute, 100: 5 * time.Minute,
	} {
		var longest time.Duration
		for range 500 {
			got := Backoff(attempt)
			require.Positive(t, got)
			require.LessOrEqual(t, got, limit, "attempt %d", attempt)
			longest = max(longest, got)
		}
		require.Greater(t, longest, limit/2, "attempt %d spreads over all of it", attempt)
	}
}

func TestBreakerOpensAndRecovers(t *testing.T) {
	now := time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC)
	fail := func(b *Breaker, n int) {
		for i := range n {
			b.Failure(now, string(rune('a'+i%2)), 0)
		}
	}
	allowed := func(b *Breaker) bool { return b.Allow(now) == 0 }

	b := &Breaker{}
	fail(b, 4)
	require.True(t, allowed(b))
	b.Success("a", now)
	fail(b, 4)
	require.True(t, allowed(b), "only failures in a row count")
	now = now.Add(61 * time.Second)
	fail(b, 1)
	require.True(t, allowed(b), "and only those of the last minute")

	fail(b, 4)
	require.Equal(t, time.Minute, b.Allow(now))
	now = now.Add(59 * time.Second)
	require.Equal(t, time.Second, b.Allow(now))

	now = now.Add(time.Second)
	require.True(t, allowed(b), "one call finds out")
	require.False(t, allowed(b), "and no other")
	fail(b, 1)
	require.Equal(t, time.Minute, b.Allow(now), "still down")

	b.Success("a", now.Add(-time.Second))
	require.False(t, allowed(b), "a call from before it opened tells nothing")
	now = now.Add(time.Minute)
	require.True(t, allowed(b))
	now = now.Add(time.Minute)
	require.True(t, allowed(b), "a probe that never reported is followed by another")
	b.Success("a", now)
	require.True(t, allowed(b))
	require.True(t, allowed(b), "recovered")

	fail(b, 4)
	b.Failure(now, "a", 4*time.Minute)
	require.Equal(t, 4*time.Minute, b.Allow(now), "the provider may ask for longer")
	b.Failure(now, "a", 20*time.Hour)
	require.Equal(t, 5*time.Minute, b.Allow(now), "but everyone waits for 5 minutes at most")
	now = now.Add(5 * time.Minute)
	require.True(t, allowed(b), "then one call finds out")
	require.False(t, allowed(b))
}

// Refusals of one person never hold up others; those of several different ones do.
func TestBreakerTellsPeopleApart(t *testing.T) {
	now := time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC)
	b := &Breaker{}
	for n := 1; n <= 20; n++ {
		require.Equal(t, n, b.Refused(now, "a", scopeUnclear, 23*time.Hour), "their own backoff grows")
	}
	b.Refused(now, "b", scopeUnclear, 0)
	for _, person := range []string{"c", "d", "e", "f"} {
		b.Refused(now, person, scopePerson, 0)
	}
	require.Zero(t, b.Allow(now))
	now = now.Add(61 * time.Second)
	b.Refused(now, "c", scopeUnclear, 0)
	require.Zero(t, b.Allow(now), "the others were refused too long ago")
	b.Refused(now, "d", scopeUnclear, 0)
	b.Success("x", now)
	b.Refused(now, "e", scopeUnclear, 23*time.Hour)
	require.Equal(t, 5*time.Minute, b.Allow(now), "three people within a minute")

	now = now.Add(5 * time.Minute)
	require.Zero(t, b.Allow(now))
	b.Refused(now, "f", scopePerson, 0)
	require.Equal(t, time.Minute, b.Allow(now), "that does not tell how the provider is")
	now = now.Add(time.Minute)
	require.Zero(t, b.Allow(now))
	b.Success("g", now)
	b.Refused(now, "h", scopeUnclear, 0)
	require.Zero(t, b.Allow(now), "recovered, and counted anew")

	b.Refused(now, "h", scopeApp, 0)
	require.Equal(t, time.Minute, b.Allow(now), "the whole app is refused at once")
	require.Len(t, b.people, 1)
	b.Refused(now.Add(time.Hour), "i", scopePerson, 0)
	require.Len(t, b.people, 1, "old ones are forgotten")
}
