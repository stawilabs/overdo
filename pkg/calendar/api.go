package calendar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"time"
)

// ErrUnauthorized means the provider did not accept the access token. A new one
// may do; when it does not either, the authorization is gone.
var ErrUnauthorized = errors.New("calendar provider refused the access token")

// Gate admits one request for one person's calendar and waits for its turn. Leave
// ends the request; retryAfter is what the provider asked to wait, 0 for nothing.
type Gate func(ctx context.Context) (leave func(retryAfter time.Duration), err error)

type gateKey struct{}

// WithGate returns a context for calls to a provider on behalf of one person.
// Every request they make goes through gate, and none is made without one.
func WithGate(ctx context.Context, gate Gate) context.Context {
	return context.WithValue(ctx, gateKey{}, gate)
}

// maxResponseBytes caps provider response bodies read into memory.
const maxResponseBytes = 4 << 20

// maxReasonChars caps what of a provider's error code goes into our errors.
const maxReasonChars = 60

// api makes the requests to one provider. All of them go through send, which is
// where its limits are kept.
type api struct {
	client  *http.Client
	limiter *Limiter
	breaker *Breaker
}

// newAPI uses client, which must not retry by itself: the limits here would not
// see that. It does not follow redirects, for the same reason.
func newAPI(client *http.Client, limiter *Limiter) *api {
	direct := *client
	direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &api{client: &direct, limiter: limiter, breaker: &Breaker{}}
}

// send makes one request, once the person's gate, the limiter and the breaker let
// it, and returns the status and body of an answer that is no failure. One that
// was throttled is a ThrottledError.
func (a *api) send(req *http.Request) (int, []byte, error) {
	ctx := req.Context()
	gate, ok := ctx.Value(gateKey{}).(Gate)
	if !ok {
		return 0, nil, errors.New("calendar request outside of a person's gate")
	}
	leave, err := gate(ctx)
	if err != nil {
		return 0, nil, err
	}
	var retryAfter time.Duration
	defer func() { leave(retryAfter) }()
	if err = a.limiter.Wait(ctx); err != nil {
		return 0, nil, err
	}
	if wait := a.breaker.Allow(time.Now()); wait > 0 {
		return 0, nil, &ThrottledError{RetryAfter: wait}
	}

	status, header, body, err := a.roundTrip(req)
	now := time.Now()
	switch {
	case err != nil:
		if ctx.Err() == nil {
			a.breaker.Failure(now, 0)
		}
		return 0, nil, err
	case throttled(status, body):
		wait, asked := RetryAfter(header, now)
		inARow := a.breaker.Failure(now, wait)
		if !asked {
			wait = Backoff(inARow)
		}
		retryAfter = wait
		return status, nil, &ThrottledError{RetryAfter: wait}
	case status >= http.StatusInternalServerError:
		a.breaker.Failure(now, 0)
		return status, nil, statusError(status, body)
	}
	a.breaker.Success()
	return status, body, nil
}

func (a *api) roundTrip(req *http.Request) (int, http.Header, []byte, error) {
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("calendar request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return 0, nil, nil, fmt.Errorf("read calendar response: %w", err)
	}
	return resp.StatusCode, resp.Header, body, nil
}

// throttled reports whether an answer means "not now". Google says so with 403 too,
// and 503 is how services shed load.
func throttled(status int, body []byte) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return true
	case http.StatusForbidden:
		return slices.Contains([]string{
			"rateLimitExceeded", "userRateLimitExceeded", "quotaExceeded", "dailyLimitExceeded",
		}, reason(body))
	}
	return false
}

// call makes a request with the person's access token and a JSON body, unless
// payload is nil. It decodes an answer that has one of the statuses in want into
// out, unless that is nil; other answers are a StatusError.
func (a *api) call(
	ctx context.Context,
	method, apiURL, accessToken string,
	payload, out any,
	want ...int,
) error {
	var content io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("encode calendar request: %w", err)
		}
		content = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, apiURL, content)
	if err != nil {
		return fmt.Errorf("create calendar request: %w", err)
	}
	req.Header.Set(headerAuthorization, bearerPrefix+accessToken)
	// Graph then returns times in UTC; Google ignores it.
	req.Header.Set("Prefer", `outlook.timezone="UTC"`)
	if payload != nil {
		req.Header.Set(headerContentType, contentTypeJSON)
	}

	status, body, err := a.send(req)
	switch {
	case err != nil:
		return err
	case status == http.StatusUnauthorized:
		return ErrUnauthorized
	case !slices.Contains(want, status):
		return statusError(status, body)
	case out == nil:
		return nil
	}
	if err = json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode calendar response: %w", err)
	}
	return nil
}

// token requests tokens from endpoint.
func (a *api) token(ctx context.Context, endpoint string, form url.Values) (*OAuthTokens, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewBufferString(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("create token request: %w", err)
	}
	req.Header.Set(headerContentType, contentTypeForm)
	status, body, err := a.send(req)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, statusError(status, body)
	}
	var answer struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err = json.Unmarshal(body, &answer); err != nil || answer.AccessToken == "" {
		return nil, errors.New("calendar provider returned no access token")
	}
	return &OAuthTokens{
		AccessToken:  answer.AccessToken,
		RefreshToken: answer.RefreshToken,
		TokenType:    answer.TokenType,
		ExpiresAt:    time.Now().Add(time.Duration(answer.ExpiresIn) * time.Second),
	}, nil
}

// refresh gets new tokens for form's refresh token, which it keeps when the
// provider does not replace it. ErrRevoked means the person has to connect again.
func (a *api) refresh(ctx context.Context, endpoint string, form url.Values) (*OAuthTokens, error) {
	tokens, err := a.token(ctx, endpoint, form)
	var refused *StatusError
	if errors.As(err, &refused) &&
		slices.Contains([]string{"invalid_grant", "interaction_required", "consent_required"}, refused.Reason) {
		return nil, ErrRevoked
	}
	if err != nil {
		return nil, err
	}
	if tokens.RefreshToken == "" {
		tokens.RefreshToken = form.Get(formKeyRefreshToken)
	}
	return tokens, nil
}

// StatusError is an answer that a call cannot use. It leaves out the provider's
// message, which may quote what was sent.
type StatusError struct {
	Status int
	Reason string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("calendar provider answered %d %s", e.Status, e.Reason)
}

func statusError(status int, body []byte) error {
	return &StatusError{Status: status, Reason: reason(body)}
}

func hasStatus(err error, statuses ...int) bool {
	var answer *StatusError
	return errors.As(err, &answer) && slices.Contains(statuses, answer.Status)
}

// reason returns the code in an error body: OAuth's error, Google's first reason,
// or Graph's code.
func reason(body []byte) string {
	var answer struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &answer) != nil {
		return ""
	}
	var code string
	if json.Unmarshal(answer.Error, &code) != nil {
		var detail struct {
			Code   any `json:"code"` // a number at Google
			Errors []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
		}
		_ = json.Unmarshal(answer.Error, &detail)
		code, _ = detail.Code.(string)
		if len(detail.Errors) > 0 {
			code = detail.Errors[0].Reason
		}
	}
	return code[:min(len(code), maxReasonChars)]
}
