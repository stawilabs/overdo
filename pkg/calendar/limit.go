package calendar

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"slices"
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
	// breakerPeople is how many different people the provider has to refuse before
	// that counts as refusing everyone.
	breakerPeople = 3
	// breakerMaxPause is the longest that answers keep everyone waiting before one
	// call finds out again, whatever they ask for.
	breakerMaxPause = 5 * time.Minute
	// refusalsKept is how long a person's refusals count for their backoff.
	refusalsKept = 2 * backoffCap
)

// scope says whom a refusal is about.
type scope int

const (
	// scopeUnclear is a refusal that does not say whether others are refused too.
	scopeUnclear scope = iota
	// scopePerson is about the limits of one person's calendar.
	scopePerson
	// scopeApp is about all of Overdo's calls.
	scopeApp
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
// after 5 failures in a row within a minute, not all for the same person, when 3
// different people were refused
// within a minute, or when the provider says that it refuses the whole app. A
// minute later, or up to 5 when the provider asked for longer, it lets one call
// through, which closes it if it succeeds. What is about one person only counts for
// their backoff.
type Breaker struct {
	mu        sync.Mutex
	failures  []failure // the latest ones in a row, at most breakerFailures
	openUntil time.Time // zero while closed
	openedAt  time.Time
	people    map[string]refusals
}

// failure is a call for a person that failed on the provider's side.
type failure struct {
	at     time.Time
	person string
}

// refusals are those of one person.
type refusals struct {
	count   int
	last    time.Time
	unclear time.Time // the last of unclear scope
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
	// This call finds out. Another does if it stays without a clear answer.
	b.openUntil = now.Add(breakerPause)
	return 0
}

// Open reports whether the provider last turned out to refuse or fail everyone.
func (b *Breaker) Open() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.openUntil.IsZero()
}

// Success reports that the provider did what person's call asked for, which was sent
// at sent. It closes the breaker unless it was sent before that opened.
func (b *Breaker) Success(person string, sent time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.people, person)
	if b.openUntil.IsZero() {
		b.failures = nil
		return
	}
	if sent.After(b.openedAt) {
		b.openUntil, b.failures, b.people = time.Time{}, nil, nil
	}
}

// Failure reports a call for person that failed on the provider's side, and what it
// asked to wait if it did.
func (b *Breaker) Failure(now time.Time, person string, retryAfter time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.failures) == breakerFailures {
		b.failures = b.failures[1:]
	}
	b.failures = append(b.failures, failure{now, person})
	several := slices.ContainsFunc(b.failures, func(f failure) bool { return f.person != person })
	if !b.openUntil.IsZero() ||
		(len(b.failures) == breakerFailures && several && now.Sub(b.failures[0].at) <= breakerWindow) {
		b.open(now, retryAfter)
	}
}

// Refused reports that person's call was throttled, and what the provider asked to
// wait if it did. It returns how many of theirs were in a row.
func (b *Breaker) Refused(now time.Time, person string, about scope, retryAfter time.Duration) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.people == nil {
		b.people = map[string]refusals{}
	}
	maps.DeleteFunc(b.people, func(_ string, r refusals) bool { return now.Sub(r.last) > refusalsKept })
	r := b.people[person]
	r.count, r.last = r.count+1, now
	if about == scopeUnclear {
		r.unclear = now
	}
	b.people[person] = r

	switch about {
	case scopeApp:
		b.open(now, retryAfter)
	case scopeUnclear:
		different := 0
		for _, other := range b.people {
			if !other.unclear.IsZero() && now.Sub(other.unclear) <= breakerWindow {
				different++
			}
		}
		if different >= breakerPeople {
			b.open(now, retryAfter)
		}
	case scopePerson:
	}
	return r.count
}

// open has everyone wait.
func (b *Breaker) open(now time.Time, retryAfter time.Duration) {
	b.openedAt = now
	until := now.Add(min(max(breakerPause, retryAfter), breakerMaxPause))
	if until.After(b.openUntil) {
		b.openUntil = until
	}
}
