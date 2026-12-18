package calendar

import (
	"cmp"
	"context"
	"encoding/base32"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	googleAuthURL       = "https://accounts.google.com/o/oauth2/v2/auth"
	googleOAuthExchange = "https://oauth2.googleapis.com/token"
	googleCalendarAPI   = "https://www.googleapis.com/calendar/v3"
	googleScopes        = "https://www.googleapis.com/auth/calendar.events https://www.googleapis.com/auth/calendar.freebusy"
)

// GoogleProvider implements the Provider interface for Google Calendar.
type GoogleProvider struct {
	clientID     string
	clientSecret string
	redirectURI  string
	tokenURL     string
	apiURL       string
	api          *api
}

// NewGoogleProvider creates a Google Calendar provider. All its requests go
// through limiter. httpClient must not retry by itself.
func NewGoogleProvider(
	clientID, clientSecret, redirectURI string,
	httpClient *http.Client,
	limiter *Limiter,
) *GoogleProvider {
	return &GoogleProvider{
		clientID:     clientID,
		clientSecret: clientSecret,
		redirectURI:  redirectURI,
		tokenURL:     googleOAuthExchange,
		apiURL:       googleCalendarAPI,
		api:          newAPI(httpClient, limiter),
	}
}

func (g *GoogleProvider) Name() string {
	return "google"
}

func (g *GoogleProvider) GetAuthURL(state, redirectURI string) string {
	params := url.Values{
		formKeyClientID:     {g.clientID},
		formKeyRedirectURI:  {cmp.Or(redirectURI, g.redirectURI)},
		formKeyResponseType: {responseTypeCode},
		formKeyScope:        {googleScopes},
		"access_type":       {"offline"},
		"prompt":            {"consent"},
		"state":             {state},
	}
	return googleAuthURL + "?" + params.Encode()
}

func (g *GoogleProvider) ExchangeCode(ctx context.Context, code, redirectURI string) (*OAuthTokens, error) {
	data := url.Values{
		formKeyCode:         {code},
		formKeyClientID:     {g.clientID},
		formKeyClientSecret: {g.clientSecret},
		formKeyRedirectURI:  {cmp.Or(redirectURI, g.redirectURI)},
		formKeyGrantType:    {grantTypeAuthCode},
	}

	return g.api.token(ctx, g.tokenURL, data)
}

func (g *GoogleProvider) RefreshToken(ctx context.Context, refreshToken string) (*OAuthTokens, error) {
	data := url.Values{
		formKeyRefreshToken: {refreshToken},
		formKeyClientID:     {g.clientID},
		formKeyClientSecret: {g.clientSecret},
		formKeyGrantType:    {grantTypeRefreshToken},
	}

	return g.api.refresh(ctx, g.tokenURL, data)
}

// BusyPeriods queries Google's free/busy API.
func (g *GoogleProvider) BusyPeriods(ctx context.Context, tokens *OAuthTokens, calendarID string,
	start time.Time, end time.Time) ([]TimeSlot, error) {
	payload := map[string]any{
		"timeMin": start.UTC().Format(time.RFC3339),
		"timeMax": end.UTC().Format(time.RFC3339),
		"items":   []map[string]string{{"id": calendarID}},
	}
	var result struct {
		Calendars map[string]struct {
			Busy   []TimeSlot `json:"busy"`
			Errors []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
		} `json:"calendars"`
	}
	err := g.api.call(ctx, http.MethodPost, g.apiURL+"/freeBusy", tokens.AccessToken, payload, &result, http.StatusOK)
	if err != nil {
		return nil, fmt.Errorf("freebusy query: %w", err)
	}
	cal, ok := result.Calendars[calendarID]
	if !ok {
		return nil, fmt.Errorf("%w: freebusy does not know it", ErrUnusable)
	}
	if len(cal.Errors) > 0 {
		if cal.Errors[0].Reason == "notFound" {
			return nil, fmt.Errorf("%w: freebusy did not find it", ErrUnusable)
		}
		return nil, fmt.Errorf("freebusy: %s", cal.Errors[0].Reason)
	}
	return cal.Busy, nil
}

// CreateEvent implements Provider. The event's id is made from its key, and Google
// answers 409 to an id that was used before, also by an event that was deleted.
func (g *GoogleProvider) CreateEvent(ctx context.Context, tokens *OAuthTokens, calendarID string,
	event *Event) (string, error) {
	if event.IdempotencyKey == "" {
		return "", errNoKey
	}
	id := googleEventID(event.IdempotencyKey)
	err := g.api.call(ctx, http.MethodPost, g.eventsURL(calendarID), tokens.AccessToken, map[string]any{
		"id":          id,
		"summary":     event.Title,
		"description": event.Description,
		jsonKeyStart:  map[string]string{jsonKeyDateTime: event.Start.Format(time.RFC3339)},
		jsonKeyEnd:    map[string]string{jsonKeyDateTime: event.End.Format(time.RFC3339)},
	}, nil, http.StatusOK, http.StatusCreated)
	if hasStatus(err, http.StatusConflict) {
		found, findErr := g.FindEvent(ctx, tokens, calendarID, event)
		if findErr != nil {
			return "", findErr
		}
		if found != "" {
			return found, nil
		}
	}
	if err != nil {
		return "", fmt.Errorf("create event: %w", err)
	}
	return id, nil
}

// FindEvent implements Provider.
func (g *GoogleProvider) FindEvent(ctx context.Context, tokens *OAuthTokens, calendarID string,
	event *Event) (string, error) {
	id := googleEventID(event.IdempotencyKey)
	var result struct {
		Status string `json:"status"`
	}
	err := g.api.call(ctx, http.MethodGet, g.eventsURL(calendarID)+"/"+id, tokens.AccessToken, nil, &result,
		http.StatusOK)
	switch {
	case hasStatus(err, http.StatusNotFound):
		return "", nil
	case hasStatus(err, http.StatusGone), err == nil && result.Status == "cancelled":
		return "", ErrEventRemoved
	case err != nil:
		return "", fmt.Errorf("find event: %w", err)
	}
	return id, nil
}

// Account implements Provider. The scopes do not include the calendar itself, but a
// list of its events has its title, which is the address unless the owner changed it.
func (g *GoogleProvider) Account(ctx context.Context, tokens *OAuthTokens) (string, error) {
	var result struct {
		Summary string `json:"summary"`
	}
	err := g.api.call(ctx, http.MethodGet, g.eventsURL("primary")+"?maxResults=1&fields=summary",
		tokens.AccessToken, nil, &result, http.StatusOK)
	if err != nil {
		return "", fmt.Errorf("get account: %w", err)
	}
	return result.Summary, nil
}

// DeleteEvent implements Provider.
func (g *GoogleProvider) DeleteEvent(ctx context.Context, tokens *OAuthTokens, calendarID string,
	externalEventID string) error {
	err := g.api.call(ctx, http.MethodDelete, g.eventsURL(calendarID)+"/"+url.PathEscape(externalEventID),
		tokens.AccessToken, nil, nil,
		http.StatusNoContent, http.StatusOK, http.StatusNotFound, http.StatusGone)
	if err != nil {
		return fmt.Errorf("delete event: %w", err)
	}
	return nil
}

func (g *GoogleProvider) eventsURL(calendarID string) string {
	return g.apiURL + "/calendars/" + url.PathEscape(calendarID) + "/events"
}

// googleEventID turns a key into an id Google accepts: 5 to 1024 of the characters
// 0-9 and a-v.
func googleEventID(key string) string {
	return strings.ToLower(base32.HexEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte("overdo:" + key)))
}
