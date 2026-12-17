package calendar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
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

// BusyPeriods lists the user's non-free events through Graph's calendarView.
// Graph returns times as zone-less local strings in the zone named by the
// Prefer header, so UTC is requested explicitly.
func (m *MicrosoftProvider) BusyPeriods(ctx context.Context, tokens *OAuthTokens, _ string,
	start time.Time, end time.Time) ([]TimeSlot, error) {
	query := url.Values{
		"startDateTime": {start.UTC().Format(time.RFC3339)},
		"endDateTime":   {end.UTC().Format(time.RFC3339)},
		"$select":       {"start,end,showAs,isCancelled"},
		"$top":          {"500"},
	}
	apiURL := microsoftGraphAPI + "/me/calendarView?" + query.Encode()

	var busy []TimeSlot
	for apiURL != "" {
		body, err := authorizedGETWithHeaders(ctx, m.httpClient, apiURL, tokens.AccessToken,
			map[string]string{"Prefer": `outlook.timezone="UTC"`})
		if err != nil {
			return nil, fmt.Errorf("calendar view: %w", err)
		}

		var page struct {
			Value []struct {
				ShowAs      string        `json:"showAs"`
				IsCancelled bool          `json:"isCancelled"`
				Start       graphDateTime `json:"start"`
				End         graphDateTime `json:"end"`
			} `json:"value"`
			NextLink string `json:"@odata.nextLink"`
		}
		if decodeErr := json.Unmarshal(body, &page); decodeErr != nil {
			return nil, fmt.Errorf("decode calendar view: %w", decodeErr)
		}

		for _, item := range page.Value {
			if item.IsCancelled || item.ShowAs == "free" {
				continue
			}
			s, sErr := item.Start.UTC()
			e, eErr := item.End.UTC()
			if sErr != nil || eErr != nil {
				return nil, fmt.Errorf("parse event time: %w", errors.Join(sErr, eErr))
			}
			busy = append(busy, TimeSlot{Start: s, End: e})
		}
		apiURL = page.NextLink
	}

	return busy, nil
}

// graphDateTime is Graph's dateTimeTimeZone resource.
type graphDateTime struct {
	DateTime string `json:"dateTime"`
	TimeZone string `json:"timeZone"`
}

// graphLayout is the zone-less layout Graph uses (up to 7 fractional digits).
const graphLayout = "2006-01-02T15:04:05.9999999"

// UTC parses the value, which must be expressed in UTC.
func (d graphDateTime) UTC() (time.Time, error) {
	if d.TimeZone != "" && !strings.EqualFold(d.TimeZone, timeZoneUTC) {
		return time.Time{}, fmt.Errorf("unexpected time zone %q", d.TimeZone)
	}
	return time.ParseInLocation(graphLayout, d.DateTime, time.UTC)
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
			jsonKeyDateTime: event.Start.UTC().Format(graphLayout),
			jsonKeyTimeZone: timeZoneUTC,
		},
		jsonKeyEnd: map[string]string{
			jsonKeyDateTime: event.End.UTC().Format(graphLayout),
			jsonKeyTimeZone: timeZoneUTC,
		},
	}
}
