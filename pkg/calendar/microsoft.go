package calendar

import (
	"cmp"
	"context"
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

	// maxGraphPages bounds how much of a calendar is read for one question.
	maxGraphPages = 10
)

// MicrosoftProvider implements the Provider interface for Microsoft 365 Calendar.
type MicrosoftProvider struct {
	clientID     string
	clientSecret string
	redirectURI  string
	tokenURL     string
	apiURL       string
	api          *api
}

// NewMicrosoftProvider creates a Microsoft Calendar provider. All its requests go
// through limiter. httpClient must not retry by itself.
func NewMicrosoftProvider(
	clientID, clientSecret, redirectURI string,
	httpClient *http.Client,
	limiter *Limiter,
) *MicrosoftProvider {
	return &MicrosoftProvider{
		clientID:     clientID,
		clientSecret: clientSecret,
		redirectURI:  redirectURI,
		tokenURL:     microsoftOAuthExchange,
		apiURL:       microsoftGraphAPI,
		api:          newAPI(httpClient, limiter),
	}
}

func (m *MicrosoftProvider) Name() string {
	return "microsoft"
}

func (m *MicrosoftProvider) GetAuthURL(state, redirectURI string) string {
	params := url.Values{
		formKeyClientID:     {m.clientID},
		formKeyRedirectURI:  {cmp.Or(redirectURI, m.redirectURI)},
		formKeyResponseType: {responseTypeCode},
		formKeyScope:        {microsoftScopes},
		"state":             {state},
	}
	return microsoftAuthURL + "?" + params.Encode()
}

func (m *MicrosoftProvider) ExchangeCode(ctx context.Context, code, redirectURI string) (*OAuthTokens, error) {
	data := url.Values{
		formKeyCode:         {code},
		formKeyClientID:     {m.clientID},
		formKeyClientSecret: {m.clientSecret},
		formKeyRedirectURI:  {cmp.Or(redirectURI, m.redirectURI)},
		formKeyGrantType:    {grantTypeAuthCode},
	}
	return m.api.token(ctx, m.tokenURL, data)
}

func (m *MicrosoftProvider) RefreshToken(ctx context.Context, refreshToken string) (*OAuthTokens, error) {
	data := url.Values{
		formKeyRefreshToken: {refreshToken},
		formKeyClientID:     {m.clientID},
		formKeyClientSecret: {m.clientSecret},
		formKeyGrantType:    {grantTypeRefreshToken},
		formKeyScope:        {microsoftScopes},
	}
	return m.api.refresh(ctx, m.tokenURL, data)
}

// graphEvent is the part of Graph's event that is read here.
type graphEvent struct {
	ID            string        `json:"id"`
	TransactionID string        `json:"transactionId"`
	ShowAs        string        `json:"showAs"`
	IsCancelled   bool          `json:"isCancelled"`
	Start         graphDateTime `json:"start"`
	End           graphDateTime `json:"end"`
}

// BusyPeriods lists the user's non-free events.
func (m *MicrosoftProvider) BusyPeriods(ctx context.Context, tokens *OAuthTokens, _ string,
	start time.Time, end time.Time) ([]TimeSlot, error) {
	events, err := m.view(ctx, tokens, start, end)
	if err != nil {
		return nil, err
	}
	var busy []TimeSlot
	for _, item := range events {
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
	return busy, nil
}

// view lists the user's events in a range through Graph's calendarView, each
// occurrence of a recurring one by itself.
func (m *MicrosoftProvider) view(ctx context.Context, tokens *OAuthTokens, start, end time.Time) ([]graphEvent, error) {
	query := url.Values{
		"startDateTime": {start.UTC().Format(time.RFC3339)},
		"endDateTime":   {end.UTC().Format(time.RFC3339)},
		"$select":       {"id,transactionId,start,end,showAs,isCancelled"},
		"$top":          {"500"},
	}
	var events []graphEvent
	next := m.apiURL + "/me/calendarView?" + query.Encode()
	for range maxGraphPages {
		var page struct {
			Value    []graphEvent `json:"value"`
			NextLink string       `json:"@odata.nextLink"`
		}
		if err := m.api.call(ctx, http.MethodGet, next, tokens.AccessToken, nil, &page, http.StatusOK); err != nil {
			return nil, fmt.Errorf("calendar view: %w", err)
		}
		events = append(events, page.Value...)
		if page.NextLink == "" {
			return events, nil
		}
		next = page.NextLink
	}
	return nil, fmt.Errorf("%w: calendar view has too many events", ErrUnusable)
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

// CreateEvent implements Provider. Graph drops a repeated request with the same
// transactionId. Its documentation does not say what it answers then, so a conflict
// is looked into.
func (m *MicrosoftProvider) CreateEvent(ctx context.Context, tokens *OAuthTokens, calendarID string,
	event *Event) (string, error) {
	if event.IdempotencyKey == "" {
		return "", errNoKey
	}
	var created graphEvent
	err := m.api.call(ctx, http.MethodPost, m.apiURL+"/me/events", tokens.AccessToken, map[string]any{
		"transactionId": event.IdempotencyKey,
		"subject":       event.Title,
		"body":          map[string]string{"contentType": "text", "content": event.Description},
		jsonKeyStart:    inUTC(event.Start),
		jsonKeyEnd:      inUTC(event.End),
	}, &created, http.StatusCreated, http.StatusOK)
	if hasStatus(err, http.StatusConflict) {
		found, findErr := m.FindEvent(ctx, tokens, calendarID, event)
		if findErr != nil {
			return "", findErr
		}
		if found == "" {
			return "", ErrEventRemoved
		}
		return found, nil
	}
	if err != nil {
		return "", fmt.Errorf("create event: %w", err)
	}
	if created.ID == "" {
		return "", errors.New("create event: the answer has no id")
	}
	return created.ID, nil
}

// FindEvent implements Provider. Graph does not document a filter on transactionId,
// so this looks at what is there at the time of the event.
func (m *MicrosoftProvider) FindEvent(ctx context.Context, tokens *OAuthTokens, _ string,
	event *Event) (string, error) {
	events, err := m.view(ctx, tokens, event.Start, event.End)
	if err != nil {
		return "", err
	}
	for _, item := range events {
		if item.TransactionID == event.IdempotencyKey && !item.IsCancelled {
			return item.ID, nil
		}
	}
	return "", nil
}

// Account implements Provider.
func (m *MicrosoftProvider) Account(ctx context.Context, tokens *OAuthTokens) (string, error) {
	var result struct {
		Owner struct {
			Address string `json:"address"`
		} `json:"owner"`
	}
	err := m.api.call(ctx, http.MethodGet, m.apiURL+"/me/calendar?$select=owner", tokens.AccessToken, nil, &result,
		http.StatusOK)
	if err != nil {
		return "", fmt.Errorf("get account: %w", err)
	}
	return result.Owner.Address, nil
}

// DeleteEvent implements Provider.
func (m *MicrosoftProvider) DeleteEvent(ctx context.Context, tokens *OAuthTokens, _ string,
	externalEventID string) error {
	err := m.api.call(ctx, http.MethodDelete, m.apiURL+"/me/events/"+url.PathEscape(externalEventID),
		tokens.AccessToken, nil, nil,
		http.StatusNoContent, http.StatusOK, http.StatusNotFound, http.StatusGone)
	if err != nil {
		return fmt.Errorf("delete event: %w", err)
	}
	return nil
}

func inUTC(t time.Time) map[string]string {
	return map[string]string{jsonKeyDateTime: t.UTC().Format(graphLayout), jsonKeyTimeZone: timeZoneUTC}
}
