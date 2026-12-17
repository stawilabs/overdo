package calendar

import (
	"context"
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
	Title       string
	Description string
	Start       time.Time
	End         time.Time
}

// ExternalCalendar represents a user's calendar.
type ExternalCalendar struct {
	ID   string
	Name string
}

// OAuthTokens holds the tokens needed for calendar API access.
type OAuthTokens struct {
	AccessToken  string
	RefreshToken string
	TokenType    string
	ExpiresAt    time.Time
}

// Provider defines the interface for calendar integrations.
type Provider interface {
	// Name returns the provider identifier (google, microsoft).
	Name() string

	// GetAuthURL returns the OAuth2 authorization URL.
	GetAuthURL(state string) string

	// ExchangeCode exchanges an authorization code for tokens.
	ExchangeCode(ctx context.Context, code string) (*OAuthTokens, error)

	// RefreshToken obtains new tokens using a refresh token.
	RefreshToken(ctx context.Context, refreshToken string) (*OAuthTokens, error)

	// ListCalendars returns the user's available calendars.
	ListCalendars(ctx context.Context, tokens *OAuthTokens) ([]ExternalCalendar, error)

	// BusyPeriods returns the busy intervals of the calendar within [start, end).
	BusyPeriods(ctx context.Context, tokens *OAuthTokens, calendarID string,
		start time.Time, end time.Time) ([]TimeSlot, error)

	// CreateEvent creates a calendar event and returns the external event ID.
	CreateEvent(ctx context.Context, tokens *OAuthTokens, calendarID string,
		event *Event) (string, error)

	// UpdateEvent updates an existing calendar event.
	UpdateEvent(ctx context.Context, tokens *OAuthTokens, calendarID string,
		externalEventID string, event *Event) error

	// DeleteEvent removes a calendar event.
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
