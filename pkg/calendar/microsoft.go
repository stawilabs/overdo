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
	microsoftAuthURL       = "https://login.microsoftonline.com/common/oauth2/v2.0/authorize"
	microsoftOAuthExchange = "https://login.microsoftonline.com/common/oauth2/v2.0/token"
	microsoftGraphAPI      = "https://graph.microsoft.com/v1.0"
	microsoftScopes        = "Calendars.ReadWrite offline_access"
)

// MicrosoftProvider implements the Provider interface for Microsoft 365 Calendar.
type MicrosoftProvider struct {
	clientID     string
	clientSecret string
	redirectURI  string
	httpClient   *http.Client
}

// NewMicrosoftProvider creates a Microsoft Calendar provider.
func NewMicrosoftProvider(clientID, clientSecret, redirectURI string, httpClient *http.Client) *MicrosoftProvider {
	return &MicrosoftProvider{
		clientID:     clientID,
		clientSecret: clientSecret,
		redirectURI:  redirectURI,
		httpClient:   httpClient,
	}
}

func (m *MicrosoftProvider) Name() string {
	return "microsoft"
}

func (m *MicrosoftProvider) GetAuthURL(state string) string {
	params := url.Values{
		formKeyClientID:     {m.clientID},
		formKeyRedirectURI:  {m.redirectURI},
		formKeyResponseType: {responseTypeCode},
		formKeyScope:        {microsoftScopes},
		"state":             {state},
	}
	return microsoftAuthURL + "?" + params.Encode()
}

func (m *MicrosoftProvider) ExchangeCode(ctx context.Context, code string) (*OAuthTokens, error) {
	data := url.Values{
		formKeyCode:         {code},
		formKeyClientID:     {m.clientID},
		formKeyClientSecret: {m.clientSecret},
		formKeyRedirectURI:  {m.redirectURI},
		formKeyGrantType:    {grantTypeAuthCode},
	}
	return exchangeOAuthToken(ctx, m.httpClient, microsoftOAuthExchange, data)
}

func (m *MicrosoftProvider) RefreshToken(ctx context.Context, refreshToken string) (*OAuthTokens, error) {
	data := url.Values{
		formKeyRefreshToken: {refreshToken},
		formKeyClientID:     {m.clientID},
		formKeyClientSecret: {m.clientSecret},
		formKeyGrantType:    {grantTypeRefreshToken},
		formKeyScope:        {microsoftScopes},
	}
	return exchangeOAuthToken(ctx, m.httpClient, microsoftOAuthExchange, data)
}

func (m *MicrosoftProvider) ListCalendars(ctx context.Context, tokens *OAuthTokens) ([]ExternalCalendar, error) {
	body, err := authorizedGET(ctx, m.httpClient, microsoftGraphAPI+"/me/calendars", tokens.AccessToken)
	if err != nil {
		return nil, fmt.Errorf("list calendars: %w", err)
	}

	var result struct {
		Value []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"value"`
	}
	if decodeErr := json.Unmarshal(body, &result); decodeErr != nil {
		return nil, fmt.Errorf("decode calendars: %w", decodeErr)
	}

	calendars := make([]ExternalCalendar, 0, len(result.Value))
	for _, item := range result.Value {
		calendars = append(calendars, ExternalCalendar{ID: item.ID, Name: item.Name})
	}

	return calendars, nil
}

func (m *MicrosoftProvider) FindFreeSlots(ctx context.Context, tokens *OAuthTokens, _ string,
	durationMinutes int, searchStart time.Time, searchEnd time.Time) ([]TimeSlot, error) {
	payload := map[string]any{
		"schedules": []string{"me"},
		"startTime": map[string]string{
			jsonKeyDateTime: searchStart.Format(time.RFC3339),
			jsonKeyTimeZone: timeZoneUTC,
		},
		"endTime": map[string]string{
			jsonKeyDateTime: searchEnd.Format(time.RFC3339),
			jsonKeyTimeZone: timeZoneUTC,
		},
		"availabilityViewInterval": durationMinutes,
	}

	status, body, err := authorizedJSONRequest(
		ctx, m.httpClient, http.MethodPost,
		microsoftGraphAPI+"/me/calendar/getSchedule", tokens.AccessToken, payload,
	)
	if err != nil {
		return nil, fmt.Errorf("schedule query: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("schedule query failed (%d): %s", status, body)
	}

	var result struct {
		Value []struct {
			ScheduleItems []struct {
				Start struct {
					DateTime string `json:"dateTime"`
				} `json:"start"`
				End struct {
					DateTime string `json:"dateTime"`
				} `json:"end"`
			} `json:"scheduleItems"`
		} `json:"value"`
	}
	if decodeErr := json.Unmarshal(body, &result); decodeErr != nil {
		return nil, fmt.Errorf("decode schedule: %w", decodeErr)
	}

	var busy []busyPeriod
	for _, sched := range result.Value {
		for _, item := range sched.ScheduleItems {
			start, _ := time.Parse(time.RFC3339, item.Start.DateTime)
			end, _ := time.Parse(time.RFC3339, item.End.DateTime)
			busy = append(busy, busyPeriod{Start: start, End: end})
		}
	}

	return findFreeWindows(searchStart, searchEnd, busy, durationMinutes), nil
}

func (m *MicrosoftProvider) CreateEvent(ctx context.Context, tokens *OAuthTokens, _ string,
	event *Event) (string, error) {
	payload := microsoftEventBody(event)

	status, body, err := authorizedJSONRequest(
		ctx, m.httpClient, http.MethodPost, microsoftGraphAPI+"/me/events", tokens.AccessToken, payload,
	)
	if err != nil {
		return "", fmt.Errorf("create event: %w", err)
	}
	if status != http.StatusCreated && status != http.StatusOK {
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

func (m *MicrosoftProvider) UpdateEvent(ctx context.Context, tokens *OAuthTokens, _ string,
	externalEventID string, event *Event) error {
	payload := microsoftEventBody(event)

	apiURL := fmt.Sprintf("%s/me/events/%s", microsoftGraphAPI, url.PathEscape(externalEventID))
	status, body, err := authorizedJSONRequest(
		ctx, m.httpClient, http.MethodPatch, apiURL, tokens.AccessToken, payload,
	)
	if err != nil {
		return fmt.Errorf("update event: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("update event failed (%d): %s", status, body)
	}

	return nil
}

func (m *MicrosoftProvider) DeleteEvent(ctx context.Context, tokens *OAuthTokens, _ string,
	externalEventID string) error {
	apiURL := fmt.Sprintf("%s/me/events/%s", microsoftGraphAPI, url.PathEscape(externalEventID))
	status, body, err := authorizedJSONRequest(
		ctx, m.httpClient, http.MethodDelete, apiURL, tokens.AccessToken, nil,
	)
	if err != nil {
		return fmt.Errorf("delete event: %w", err)
	}

	if status != http.StatusNoContent && status != http.StatusOK {
		return fmt.Errorf("delete event failed (%d): %s", status, body)
	}

	return nil
}

func microsoftEventBody(event *Event) map[string]any {
	return map[string]any{
		"subject": event.Title,
		"body":    map[string]string{"contentType": "text", "content": event.Description},
		jsonKeyStart: map[string]string{
			jsonKeyDateTime: event.Start.Format(time.RFC3339),
			jsonKeyTimeZone: timeZoneUTC,
		},
		jsonKeyEnd: map[string]string{
			jsonKeyDateTime: event.End.Format(time.RFC3339),
			jsonKeyTimeZone: timeZoneUTC,
		},
	}
}
