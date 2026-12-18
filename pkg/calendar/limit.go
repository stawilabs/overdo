package calendar

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	// LimiterPatience is the longest a call waits for its turn at the limiter.
	LimiterPatience = 10 * time.Second

	maxRetryAfter = 24 * time.Hour
	backoffBase   = 2 * time.Second
	backoffCap    = 5 * time.Minute

	breakerFailures = 5
	breakerWindow   = time.Minute
	breakerPause    = time.Minute
)

// ErrRevoked means the provider no longer accepts the person's authorization:
// only they can give it again.
var ErrRevoked = errors.New("calendar authorization was revoked")

// ThrottledError means a call was refused for now, by the provider or on its
// behalf by the limits here, and may be made again after RetryAfter.
type ThrottledError struct{ RetryAfter time.Duration }

func (e *ThrottledError) Error() string {
	return fmt.Sprintf("calendar provider is throttled, retry after %s", e.RetryAfter)
}

// Limiter keeps one replica to its share of a provider's quota.
type Limiter struct{ bucket *rate.Limiter }

// NewLimiter returns a limiter for a quota of qps requests a second that
// maxReplicas share. It allows no bursts: the providers count in sliding
// windows, and all replicas could burst at once.
func NewLimiter(qps float64, maxReplicas int) *Limiter {
	return &Limiter{rate.NewLimiter(rate.Limit(qps/float64(maxReplicas)), 1)}
}

// Wait returns when the next request may be made. When that takes longer than
// LimiterPatience it returns a ThrottledError at once.
func (l *Limiter) Wait(ctx context.Context) error {
	turn := l.bucket.Reserve()
	delay := turn.Delay()
	if delay > LimiterPatience {
		turn.Cancel()
		return &ThrottledError{RetryAfter: delay}
	}
	if err := Pause(ctx, delay); err != nil {
		turn.Cancel()
		return err
	}
	return nil
}

// Pause waits for d, or fails when ctx ends first.
func Pause(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// RetryAfter reads the Retry-After header, in seconds or as an HTTP date. It
// reports false when there is none that makes sense: not in the future, or more
// than a day away.
func RetryAfter(h http.Header, now time.Time) (time.Duration, bool) {
	value := strings.TrimSpace(h.Get("Retry-After"))
	var wait time.Duration
	if seconds, err := strconv.ParseInt(value, 10, 32); err == nil {
		wait = time.Duration(seconds) * time.Second
	} else if at, dateErr := http.ParseTime(value); dateErr == nil {
		wait = at.Sub(now)
	}
	if wait <= 0 || wait > maxRetryAfter {
		return 0, false
	}
	return wait, true
}

// Backoff is how long to wait after the attempt-th failure in a row: a random
// part of a limit that doubles each time, up to 5 minutes.
func Backoff(attempt int) time.Duration {
	limit := backoffBase
	for ; attempt > 1 && limit < backoffCap; attempt-- {
		limit *= 2
	}
	return 1 + rand.N(min(limit, backoffCap)) //nolint:gosec // retry jitter, not security
}

// Breaker stops calls to a provider that throttles or fails all of them. It opens
// after 5 failures in a row within a minute. A minute later, or when the provider
// asked for, it lets one call through, which closes it if it succeeds.
type Breaker struct {
	mu        sync.Mutex
	failures  []time.Time // the latest ones in a row, at most breakerFailures
	openUntil time.Time   // zero while closed
}

// Allow returns how long calls have to wait, 0 when one may be made now.
func (b *Breaker) Allow(now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.openUntil.IsZero() {
		return 0
	}
	if wait := b.openUntil.Sub(now); wait > 0 {
		return wait
	}
	// This call finds out. Another may if it never reports back.
	b.openUntil = now.Add(breakerPause)
	return 0
}

// Success reports that the provider answered a call.
func (b *Breaker) Success() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures, b.openUntil = nil, time.Time{}
}

// Failure reports a call that was throttled, with what the provider asked to
// wait if it did, or that failed on its side. It returns how many there were in
// a row.
func (b *Breaker) Failure(now time.Time, retryAfter time.Duration) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.failures) == breakerFailures {
		b.failures = b.failures[1:]
	}
	b.failures = append(b.failures, now)
	if !b.openUntil.IsZero() ||
		(len(b.failures) == breakerFailures && now.Sub(b.failures[0]) <= breakerWindow) {
		if until := now.Add(max(breakerPause, retryAfter)); until.After(b.openUntil) {
			b.openUntil = until
		}
	}
	return len(b.failures)
}
