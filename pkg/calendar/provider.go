package calendar

import (
	"context"
	"time"
)

// TimeSlot represents an available time window.
type TimeSlot struct {
	Start time.Time
	End   time.Time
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

	// FindFreeSlots finds available time slots in the user's calendar.
	FindFreeSlots(ctx context.Context, tokens *OAuthTokens, calendarID string,
		durationMinutes int, searchStart time.Time, searchEnd time.Time) ([]TimeSlot, error)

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
