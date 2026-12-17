package calendar

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// exchangeOAuthToken POSTs form-encoded OAuth token request data and parses the response.
func exchangeOAuthToken(
	ctx context.Context,
	client *http.Client,
	endpoint string,
	data url.Values,
) (*OAuthTokens, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewBufferString(data.Encode()))
	if err != nil {
		return nil, fmt.Errorf("create token request: %w", err)
	}
	req.Header.Set(headerContentType, contentTypeForm)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("token request failed (%d): %s", resp.StatusCode, body)
	}

	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if decodeErr := json.NewDecoder(resp.Body).Decode(&tokenResp); decodeErr != nil {
		return nil, fmt.Errorf("decode token response: %w", decodeErr)
	}

	return &OAuthTokens{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		TokenType:    tokenResp.TokenType,
		ExpiresAt:    time.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second),
	}, nil
}

// authorizedGET performs an authenticated GET and returns the response body on success.
func authorizedGET(ctx context.Context, client *http.Client, apiURL, accessToken string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set(headerAuthorization, bearerPrefix+accessToken)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("request failed (%d): %s", resp.StatusCode, body)
	}
	return body, nil
}

// authorizedJSONRequest performs an authenticated JSON request and returns status and body.
func authorizedJSONRequest(
	ctx context.Context,
	client *http.Client,
	method, apiURL, accessToken string,
	payload any,
) (int, []byte, error) {
	var bodyReader io.Reader
	if payload != nil {
		bodyBytes, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(bodyBytes)
	}

	req, err := http.NewRequestWithContext(ctx, method, apiURL, bodyReader)
	if err != nil {
		return 0, nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set(headerAuthorization, bearerPrefix+accessToken)
	if payload != nil {
		req.Header.Set(headerContentType, contentTypeJSON)
	}

	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, fmt.Errorf("read response: %w", err)
	}
	return resp.StatusCode, body, nil
}

// busyPeriod is a time range when the calendar is busy.
type busyPeriod struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// findFreeWindows computes available slots between busy periods.
func findFreeWindows(start, end time.Time, busy []busyPeriod, durationMinutes int) []TimeSlot {
	duration := time.Duration(durationMinutes) * time.Minute
	var slots []TimeSlot

	cursor := start
	for _, b := range busy {
		if b.Start.After(cursor) && b.Start.Sub(cursor) >= duration {
			slots = append(slots, TimeSlot{Start: cursor, End: cursor.Add(duration)})
		}
		if b.End.After(cursor) {
			cursor = b.End
		}
	}

	if end.Sub(cursor) >= duration {
		slots = append(slots, TimeSlot{Start: cursor, End: cursor.Add(duration)})
	}

	return slots
}
