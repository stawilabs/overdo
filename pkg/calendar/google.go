package calendar

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

const (
	googleAuthURL       = "https://accounts.google.com/o/oauth2/v2/auth"
	googleOAuthExchange = "https://oauth2.googleapis.com/token"
	googleCalendarAPI   = "https://www.googleapis.com/calendar/v3"
	googleScopes        = "https://www.googleapis.com/auth/calendar.events https://www.googleapis.com/auth/calendar.readonly"
)

// GoogleProvider implements the Provider interface for Google Calendar.
type GoogleProvider struct {
	clientID     string
	clientSecret string
	redirectURI  string
	httpClient   *http.Client
}

// NewGoogleProvider creates a Google Calendar provider.
func NewGoogleProvider(clientID, clientSecret, redirectURI string, httpClient *http.Client) *GoogleProvider {
	return &GoogleProvider{
		clientID:     clientID,
		clientSecret: clientSecret,
		redirectURI:  redirectURI,
		httpClient:   httpClient,
	}
}

func (g *GoogleProvider) Name() string {
	return "google"
}

func (g *GoogleProvider) GetAuthURL(state string) string {
	params := url.Values{
		formKeyClientID:     {g.clientID},
		formKeyRedirectURI:  {g.redirectURI},
		formKeyResponseType: {responseTypeCode},
		formKeyScope:        {googleScopes},
		"access_type":       {"offline"},
		"prompt":            {"consent"},
		"state":             {state},
	}
	return googleAuthURL + "?" + params.Encode()
}

func (g *GoogleProvider) ExchangeCode(ctx context.Context, code string) (*OAuthTokens, error) {
	data := url.Values{
		formKeyCode:         {code},
		formKeyClientID:     {g.clientID},
		formKeyClientSecret: {g.clientSecret},
		formKeyRedirectURI:  {g.redirectURI},
		formKeyGrantType:    {grantTypeAuthCode},
	}

	return exchangeOAuthToken(ctx, g.httpClient, googleOAuthExchange, data)
}

func (g *GoogleProvider) RefreshToken(ctx context.Context, refreshToken string) (*OAuthTokens, error) {
	data := url.Values{
		formKeyRefreshToken: {refreshToken},
		formKeyClientID:     {g.clientID},
		formKeyClientSecret: {g.clientSecret},
		formKeyGrantType:    {grantTypeRefreshToken},
	}

	tokens, err := exchangeOAuthToken(ctx, g.httpClient, googleOAuthExchange, data)
	if err != nil {
		return nil, err
	}

	// Google may not return a new refresh token on refresh.
	if tokens.RefreshToken == "" {
		tokens.RefreshToken = refreshToken
	}

	return tokens, nil
}

func (g *GoogleProvider) ListCalendars(ctx context.Context, tokens *OAuthTokens) ([]ExternalCalendar, error) {
	body, err := authorizedGET(ctx, g.httpClient, googleCalendarAPI+"/users/me/calendarList", tokens.AccessToken)
	if err != nil {
		return nil, fmt.Errorf("list calendars: %w", err)
	}

	var result struct {
		Items []struct {
			ID      string `json:"id"`
			Summary string `json:"summary"`
		} `json:"items"`
	}
	if decodeErr := json.Unmarshal(body, &result); decodeErr != nil {
		return nil, fmt.Errorf("decode calendars: %w", decodeErr)
	}

	calendars := make([]ExternalCalendar, 0, len(result.Items))
	for _, item := range result.Items {
		calendars = append(calendars, ExternalCalendar{ID: item.ID, Name: item.Summary})
	}

	return calendars, nil
}

// BusyPeriods queries Google's free/busy API.
func (g *GoogleProvider) BusyPeriods(ctx context.Context, tokens *OAuthTokens, calendarID string,
	start time.Time, end time.Time) ([]TimeSlot, error) {
	payload := map[string]any{
		"timeMin": start.UTC().Format(time.RFC3339),
		"timeMax": end.UTC().Format(time.RFC3339),
		"items":   []map[string]string{{"id": calendarID}},
	}

	status, body, err := authorizedJSONRequest(
		ctx, g.httpClient, http.MethodPost, googleCalendarAPI+"/freeBusy", tokens.AccessToken, payload,
	)
	if err != nil {
		return nil, fmt.Errorf("freebusy query: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("freebusy failed (%d): %s", status, body)
	}

	var result struct {
		Calendars map[string]struct {
			Busy   []TimeSlot `json:"busy"`
			Errors []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
		} `json:"calendars"`
	}
	if decodeErr := json.Unmarshal(body, &result); decodeErr != nil {
		return nil, fmt.Errorf("decode freebusy: %w", decodeErr)
	}

	cal, ok := result.Calendars[calendarID]
	if !ok {
		return nil, fmt.Errorf("freebusy returned no data for calendar %q", calendarID)
	}
	if len(cal.Errors) > 0 {
		return nil, fmt.Errorf("freebusy error for calendar %q: %s", calendarID, cal.Errors[0].Reason)
	}
	return cal.Busy, nil
}

func (g *GoogleProvider) CreateEvent(ctx context.Context, tokens *OAuthTokens, calendarID string,
	event *Event) (string, error) {
	payload := googleEventBody(event)

	apiURL := fmt.Sprintf("%s/calendars/%s/events", googleCalendarAPI, url.PathEscape(calendarID))
	status, body, err := authorizedJSONRequest(
		ctx, g.httpClient, http.MethodPost, apiURL, tokens.AccessToken, payload,
	)
	if err != nil {
		return "", fmt.Errorf("create event: %w", err)
	}
	if status != http.StatusOK && status != http.StatusCreated {
		return "", fmt.Errorf("create event failed (%d): %s", status, body)
	}

	var result struct {
		ID string `json:"id"`
	}
	if decodeErr := json.Unmarshal(body, &result); decodeErr != nil {
		return "", fmt.Errorf("decode created event: %w", decodeErr)
	}

	return result.ID, nil
}

func (g *GoogleProvider) UpdateEvent(ctx context.Context, tokens *OAuthTokens, calendarID string,
	externalEventID string, event *Event) error {
	payload := googleEventBody(event)

	apiURL := fmt.Sprintf("%s/calendars/%s/events/%s", googleCalendarAPI,
		url.PathEscape(calendarID), url.PathEscape(externalEventID))
	status, body, err := authorizedJSONRequest(
		ctx, g.httpClient, http.MethodPut, apiURL, tokens.AccessToken, payload,
	)
	if err != nil {
		return fmt.Errorf("update event: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("update event failed (%d): %s", status, body)
	}

	return nil
}

func (g *GoogleProvider) DeleteEvent(ctx context.Context, tokens *OAuthTokens, calendarID string,
	externalEventID string) error {
	apiURL := fmt.Sprintf("%s/calendars/%s/events/%s", googleCalendarAPI,
		url.PathEscape(calendarID), url.PathEscape(externalEventID))
	status, body, err := authorizedJSONRequest(
		ctx, g.httpClient, http.MethodDelete, apiURL, tokens.AccessToken, nil,
	)
	if err != nil {
		return fmt.Errorf("delete event: %w", err)
	}

	if status != http.StatusNoContent && status != http.StatusOK {
		return fmt.Errorf("delete event failed (%d): %s", status, body)
	}

	return nil
}

func googleEventBody(event *Event) map[string]any {
	return map[string]any{
		"summary":     event.Title,
		"description": event.Description,
		jsonKeyStart:  map[string]string{jsonKeyDateTime: event.Start.Format(time.RFC3339)},
		jsonKeyEnd:    map[string]string{jsonKeyDateTime: event.End.Format(time.RFC3339)},
	}
}
