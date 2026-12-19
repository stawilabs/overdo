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
	"strings"
	"time"

	"go.opentelemetry.io/otel/metric"
)

// ErrUnauthorized means the provider did not accept the access token. A new one
// may do; when it does not either, the authorization is gone.
var ErrUnauthorized = errors.New("calendar provider refused the access token")

// ErrUnusable means the provider will not do this, however often it is asked: the
// calendar is not there, or not the person's to use, or the request is refused.
var ErrUnusable = errors.New("the calendar cannot be used")

// Gate admits one request for one person's calendar and waits for its turn. Leave
// ends that; sent is when the request was sent, zero if it was not, and retryAfter
// what the provider asked to wait, 0 for nothing.
type Gate func(ctx context.Context) (leave func(sent time.Time, retryAfter time.Duration), err error)

type gateKey struct{}

// admission is the gate of one person.
type admission struct {
	person string
	gate   Gate
}

// WithGate returns a context for calls to a provider on behalf of person. Every
// request they make goes through gate, and none is made without one.
func WithGate(ctx context.Context, person string, gate Gate) context.Context {
	return context.WithValue(ctx, gateKey{}, admission{person, gate})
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
	label   metric.MeasurementOption // the provider, for metrics
}

// newAPI uses client, which must not retry by itself: the limits here would not
// see that. It does not follow redirects, for the same reason.
func newAPI(provider string, client *http.Client, limiter *Limiter) *api {
	direct := *client
	direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &api{client: &direct, limiter: limiter, breaker: &Breaker{}, label: providerLabel(provider)}
}

// send makes one request, once the person's gate, the limiter and the breaker let
// it, and returns the status and body of an answer that is no failure. One that
// was throttled is a ThrottledError.
func (a *api) send(req *http.Request) (int, []byte, error) {
	ctx := req.Context()
	admitted, ok := ctx.Value(gateKey{}).(admission)
	if !ok {
		return 0, nil, errors.New("calendar request outside of a person's gate")
	}
	leave, err := admitted.gate(ctx)
	if err != nil {
		return 0, nil, err
	}
	var sent time.Time
	var retryAfter time.Duration
	defer func() { leave(sent, retryAfter) }()
	if err = a.limiter.Wait(ctx); err != nil {
		return 0, nil, err
	}
	defer a.recordBreaker(ctx)
	if wait := a.breaker.Allow(time.Now()); wait > 0 {
		return 0, nil, &ThrottledError{RetryAfter: wait}
	}

	sent = time.Now()
	status, header, body, err := a.roundTrip(req)
	now := time.Now()
	switch {
	case err != nil:
		if ctx.Err() == nil {
			a.breaker.Failure(now, admitted.person, 0)
		}
		return 0, nil, err
	case status >= http.StatusInternalServerError && status != http.StatusServiceUnavailable:
		a.breaker.Failure(now, admitted.person, 0)
		return status, nil, statusError(status, body)
	}
	about, throttled := throttle(status, header, body)
	if throttled {
		metrics().throttled.Add(ctx, 1, a.label)
		wait, asked := RetryAfter(header, now)
		if status == http.StatusServiceUnavailable {
			a.breaker.Failure(now, admitted.person, wait)
		}
		inARow := a.breaker.Refused(now, admitted.person, about, wait)
		if !asked {
			wait = Backoff(inARow)
		}
		retryAfter = wait
		return status, nil, &ThrottledError{RetryAfter: wait}
	}
	if status < http.StatusBadRequest || slices.Contains(
		[]int{http.StatusNotFound, http.StatusConflict, http.StatusGone}, status) {
		a.breaker.Success(admitted.person, sent)
	}
	// Any other refusal is about this person or this request, and tells nothing of
	// how the provider is.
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

// throttle reports whether an answer means "not now", and to whom. 503 is how
// services shed load, and counts as a failure beside that.
//
// Google says so with 403 and 429. Its documentation ties userRateLimitExceeded and
// quotaExceeded to the user, but uses rateLimitExceeded for limits of a calendar, a
// user and the project alike. dailyLimitExceeded is the project's. At Microsoft a
// mailbox has limits of its own, which do not affect other mailboxes, and the app
// has one for all of them; only an x-ms-throttle-scope header tells them apart.
func throttle(status int, header http.Header, body []byte) (scope, bool) {
	switch status {
	case http.StatusServiceUnavailable:
		return scopePerson, true
	case http.StatusTooManyRequests, http.StatusForbidden:
	default:
		return 0, false
	}
	switch reason(body) {
	case "userRateLimitExceeded", "quotaExceeded":
		return scopePerson, true
	case "dailyLimitExceeded":
		return scopeApp, true
	case "rateLimitExceeded":
		return scopeUnclear, true
	}
	if strings.HasPrefix(header.Get("X-Ms-Throttle-Scope"), "Application/") {
		return scopeApp, true
	}
	return scopeUnclear, status == http.StatusTooManyRequests
}

// call makes a request with the person's access token and a JSON body, unless
// payload is nil. It decodes an answer that has one of the statuses in want into
// out, unless that is nil; other answers are a StatusError,
// and ErrUnusable as well when asking again is pointless.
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
		err = statusError(status, body)
		if permanent(status) {
			return fmt.Errorf("%w: %w", ErrUnusable, err)
		}
		return err
	case out == nil:
		return nil
	}
	if err = json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode calendar response: %w", err)
	}
	return nil
}

// permanent reports whether a status that is no throttling stays the same. A
// conflict is for the caller to look into.
func permanent(status int) bool {
	return status >= http.StatusBadRequest && status < http.StatusInternalServerError && !slices.Contains(
		[]int{http.StatusRequestTimeout, http.StatusConflict, http.StatusLocked, http.StatusTooEarly}, status)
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
// provider does not replace it. ErrRevoked means the person has to connect again, and
// ErrUnusable that asking again is pointless.
func (a *api) refresh(ctx context.Context, endpoint string, form url.Values) (*OAuthTokens, error) {
	tokens, err := a.token(ctx, endpoint, form)
	var refused *StatusError
	if errors.As(err, &refused) &&
		slices.Contains([]string{"invalid_grant", "interaction_required", "consent_required"}, refused.Reason) {
		return nil, ErrRevoked
	}
	// Our own credentials being refused is ours to fix.
	if refused != nil && permanent(refused.Status) && refused.Reason != "invalid_client" {
		return nil, fmt.Errorf("%w: %w", ErrUnusable, err)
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
