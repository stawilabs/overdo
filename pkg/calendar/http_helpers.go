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
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		return nil, fmt.Errorf("token request failed (%d): %s", resp.StatusCode, truncate(body))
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
	return authorizedGETWithHeaders(ctx, client, apiURL, accessToken, nil)
}

// authorizedGETWithHeaders is authorizedGET with extra request headers.
func authorizedGETWithHeaders(
	ctx context.Context,
	client *http.Client,
	apiURL, accessToken string,
	headers map[string]string,
) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set(headerAuthorization, bearerPrefix+accessToken)
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("request failed (%d): %s", resp.StatusCode, truncate(body))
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

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return 0, nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		body = truncate(body)
	}
	return resp.StatusCode, body, nil
}

// maxResponseBytes caps provider response bodies read into memory.
const maxResponseBytes = 4 << 20

// maxErrorBodyBytes caps provider error bodies kept in error messages.
const maxErrorBodyBytes = 512

func truncate(body []byte) []byte {
	if len(body) > maxErrorBodyBytes {
		return body[:maxErrorBodyBytes]
	}
	return body
}
