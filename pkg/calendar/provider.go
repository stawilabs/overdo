package calendar

import (
	"context"
	"errors"
	"slices"
	"time"
)

// TimeSlot represents an available time window.
type TimeSlot struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// Event represents an event to create in an external calendar.
type Event struct {
	// IdempotencyKey names the event: created again with the same key, it is the
	// same event. It is required.
	IdempotencyKey string
	Title          string
	Description    string
	Start          time.Time
	End            time.Time
}

// ErrEventRemoved means an event with the same key was created before and the
// person has deleted it since.
var ErrEventRemoved = errors.New("the calendar event was removed by its owner")

// errNoKey means an event could be created twice.
var errNoKey = errors.New("calendar event without an idempotency key")

// OAuthTokens holds the tokens needed for calendar API access.
type OAuthTokens struct {
	AccessToken  string
	RefreshToken string
	TokenType    string
	ExpiresAt    time.Time
}

// Provider defines the interface for calendar integrations. All calls that take a
// context need one from WithGate, and fail with a ThrottledError when they have to
// be made later.
type Provider interface {
	// Name returns the provider identifier (google, microsoft).
	Name() string

	// GetAuthURL returns the OAuth2 authorization URL, which sends people back to
	// redirectURI, or to the configured one when that is empty.
	GetAuthURL(state, redirectURI string) string

	// ExchangeCode exchanges an authorization code for tokens. redirectURI is what
	// the code was asked for with.
	ExchangeCode(ctx context.Context, code, redirectURI string) (*OAuthTokens, error)

	// RefreshToken obtains new tokens using a refresh token. ErrRevoked means that
	// it is not valid any more.
	RefreshToken(ctx context.Context, refreshToken string) (*OAuthTokens, error)

	// BusyPeriods returns the busy intervals of the calendar within [start, end).
	BusyPeriods(ctx context.Context, tokens *OAuthTokens, calendarID string,
		start time.Time, end time.Time) ([]TimeSlot, error)

	// CreateEvent creates event and returns its external id, or that of the event
	// that was created with the same key before. It returns ErrEventRemoved when
	// that one was deleted.
	CreateEvent(ctx context.Context, tokens *OAuthTokens, calendarID string,
		event *Event) (string, error)

	// FindEvent returns the external id of the event that CreateEvent created for
	// event, "" when there is none, or ErrEventRemoved.
	FindEvent(ctx context.Context, tokens *OAuthTokens, calendarID string,
		event *Event) (string, error)

	// Account returns what the provider calls the calendar that tokens are for,
	// usually an email address.
	Account(ctx context.Context, tokens *OAuthTokens) (string, error)

	// DeleteEvent removes a calendar event. One that is gone already is fine.
	DeleteEvent(ctx context.Context, tokens *OAuthTokens, calendarID string,
		externalEventID string) error
}

// FirstFreeSlot returns the earliest slot of the given duration that lies
// inside one of windows and overlaps none of busy. windows must be sorted and
// non-overlapping; busy may be in any order.
func FirstFreeSlot(windows, busy []TimeSlot, duration time.Duration) (TimeSlot, bool) {
	sorted := slices.Clone(busy)
	slices.SortFunc(sorted, func(a, b TimeSlot) int { return a.Start.Compare(b.Start) })

	for _, w := range windows {
		cursor := w.Start
		for _, b := range sorted {
			if !b.End.After(cursor) {
				continue
			}
			if !b.Start.Before(w.End) {
				break
			}
			if b.Start.Sub(cursor) >= duration {
				return TimeSlot{Start: cursor, End: cursor.Add(duration)}, true
			}
			cursor = b.End
		}
		if w.End.Sub(cursor) >= duration {
			return TimeSlot{Start: cursor, End: cursor.Add(duration)}, true
		}
	}
	return TimeSlot{}, false
}
