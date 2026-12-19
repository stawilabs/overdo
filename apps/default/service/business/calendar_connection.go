package business

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
	"stawi.org/overdo/pkg/calendar"
)

const (
	tokenRefreshBuffer = 5 * time.Minute
	// callMargin is what a call may take beside waiting for the limiter and for the
	// provider.
	callMargin = 5 * time.Second
	// gatePatience is how long a call waits for another one for the same person.
	gatePatience = 5 * time.Second
	gatePoll     = 250 * time.Millisecond
	// releasePause is how long after a failure a call is released again.
	releasePause = 500 * time.Millisecond
)

// ErrCalendarNotConnected means the user has no usable calendar connection.
var ErrCalendarNotConnected = errors.New("calendar not connected")

// errRevokedBefore means that it was known already that the connection is over.
var errRevokedBefore = fmt.Errorf("%w before", calendar.ErrRevoked)

// errConnectionChanged means someone else replaced the tokens that were in use.
var errConnectionChanged = errors.New("the calendar connection changed meanwhile")

// gated returns a context for calls to provider on behalf of userID. They are made
// one at a time on all replicas, sent at least MinInterval apart, and not before the
// provider allows it. What a call leaves is stored under ctx, even when a context
// derived from it has ended.
func (s *CalendarService) gated(
	ctx context.Context,
	userID string,
	provider models.CalendarProvider,
) context.Context {
	name := string(provider)
	lease := s.CallTimeout + calendar.LimiterPatience + callMargin
	return calendar.WithGate(ctx, userID, func(callCtx context.Context) (func(time.Time, time.Duration), error) {
		giveUpAt := time.Now().Add(gatePatience + s.MinInterval)
		for {
			// As precise as the database keeps it, since the release has to match it.
			began := time.Now().UTC().Truncate(time.Microsecond)
			ok, err := s.Connections.ReserveCall(callCtx, userID, name, began, lease)
			if err != nil {
				return nil, err
			}
			if ok {
				return func(sent time.Time, retryAfter time.Duration) {
					s.release(ctx, userID, name, began.Add(lease), sent, retryAfter)
				}, nil
			}
			row, err := s.Connections.Get(callCtx, userID, provider)
			if repository.IsNotFound(err) {
				return nil, ErrCalendarNotConnected
			}
			if err != nil {
				return nil, err
			}
			wait := time.Until(row.NextAllowedAt)
			// The margin is for replicas whose clocks differ.
			if wait > lease+callMargin || time.Now().After(giveUpAt) {
				return nil, &calendar.ThrottledError{RetryAfter: max(wait, gatePoll)}
			}
			// A call that is being made usually ends long before its lease.
			if err = calendar.Pause(callCtx, max(min(wait, gatePoll), time.Millisecond)); err != nil {
				return nil, err
			}
		}
	})
}

// release lets the next call for the person go ahead MinInterval after this one was
// sent, or when the provider allows it again. Nobody else calls until reservedUntil
// if that cannot be stored, which is only too short when the provider asked for
// more: then it is tried until that time.
func (s *CalendarService) release(
	ctx context.Context,
	userID, provider string,
	reservedUntil, sent time.Time,
	retryAfter time.Duration,
) {
	now := time.Now()
	next := now
	if !sent.IsZero() {
		next = sent.Add(s.MinInterval)
	}
	if asked := now.Add(retryAfter); retryAfter > 0 && asked.After(next) {
		next = asked
	}
	for {
		err := s.Connections.ReleaseCall(ctx, userID, provider, reservedUntil, next)
		if err == nil {
			return
		}
		util.Log(ctx).WithError(err).Warn("could not release a calendar call")
		if !next.After(reservedUntil) || time.Now().After(reservedUntil) || calendar.Pause(ctx, releasePause) != nil {
			return
		}
	}
}

// HandleOAuthCallback verifies that callerID started the flow named by state,
// exchanges the code and stores the encrypted tokens for that user.
func (s *CalendarService) HandleOAuthCallback(
	ctx context.Context,
	callerID string,
	provider models.CalendarProvider,
	state, code string,
) error {
	p, ok := s.Providers[provider]
	if !ok {
		return invalidf("calendar provider %q is not available", provider)
	}
	userID, err := s.StateSigner.Verify(state, string(provider))
	if err != nil {
		return err
	}
	if userID != callerID {
		return ErrInvalidState
	}
	connectID := util.IDString()
	if err = s.Connections.Prepare(ctx, userID, provider, connectID); err != nil {
		return err
	}
	_, err = s.connect(ctx, &models.OAuthToken{UserID: userID, Provider: provider, ConnectID: connectID}, p, code, "")
	return err
}

// connect exchanges code and makes the result the calendar of conn's person, if
// the attempt that conn names is still the pending one. It returns what the provider
// calls the calendar, or "" when it does not say.
func (s *CalendarService) connect(
	ctx context.Context,
	conn *models.OAuthToken,
	p calendar.Provider,
	code, redirectURI string,
) (string, error) {
	if _, err := getOrCreatePreferences(ctx, s.Preferences, conn.UserID); err != nil {
		return "", err
	}
	gated := s.gated(ctx, conn.UserID, conn.Provider)
	tokens, err := p.ExchangeCode(gated, code, redirectURI)
	if err != nil {
		return "", fmt.Errorf("%w: exchange code: %w", ErrUnavailable, err)
	}
	if tokens.RefreshToken == "" {
		// Without a refresh token the connection dies within the hour.
		return "", fmt.Errorf("%w: provider returned no refresh token", ErrUnavailable)
	}
	account, err := p.Account(gated, tokens)
	if err != nil {
		// It can be connected all the same.
		util.Log(ctx).WithError(err).Warn("could not read whose calendar is connected")
	}
	// One line: it goes into a message.
	conn.Account = truncateRunes(strings.Join(strings.Fields(account), " "), maxAccountRunes)
	if conn.AccessToken, err = s.seal(tokens.AccessToken); err != nil {
		return "", fmt.Errorf("encrypt access token: %w", err)
	}
	if conn.RefreshToken, err = s.seal(tokens.RefreshToken); err != nil {
		return "", fmt.Errorf("encrypt refresh token: %w", err)
	}
	conn.TokenType, conn.ExpiresAt = tokens.TokenType, tokens.ExpiresAt
	connected, err := s.Connections.Connect(ctx, conn)
	if err != nil {
		return "", err
	}
	if !connected {
		return "", ErrLinkUnusable // disconnected, or connected anew, meanwhile
	}
	util.Log(ctx).Info("calendar connected", "provider", string(conn.Provider))
	return conn.Account, nil
}

// Disconnect forgets the user's stored tokens for provider. Links that were not used
// and attempts to connect that are under way, with any provider, come to nothing.
func (s *CalendarService) Disconnect(ctx context.Context, userID string, provider models.CalendarProvider) error {
	// In this order nobody gets past: a link that is not used yet cannot be any more,
	// and one that is used became the pending attempt with that.
	if err := s.StartTokens.EndAll(ctx, userID, s.Now()); err != nil {
		return err
	}
	if _, err := s.Connections.Abandon(ctx, userID, ""); err != nil {
		return err
	}
	if _, err := s.Connections.End(ctx, userID, provider, models.ConnectionDisconnected, ""); err != nil {
		return err
	}
	prefs, err := s.Preferences.GetByUserID(ctx, userID)
	if repository.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get preferences: %w", err)
	}
	if prefs.CalendarProvider != string(provider) {
		return nil
	}
	prefs.CalendarProvider = ""
	if _, err = s.Preferences.Update(ctx, prefs, "calendar_provider"); err != nil {
		return fmt.Errorf("clear calendar provider: %w", err)
	}
	return nil
}

// connection is a person's calendar, ready to be called.
type connection struct {
	service    *CalendarService
	userID     string
	name       models.CalendarProvider
	provider   calendar.Provider
	prefs      *models.UserPreferences // nil when only events are dealt with
	calendarID string
}

// connection returns the calendar the person uses now, or ErrCalendarNotConnected.
func (s *CalendarService) connection(ctx context.Context, userID string) (*connection, error) {
	prefs, err := s.Preferences.GetByUserID(ctx, userID)
	if repository.IsNotFound(err) {
		return nil, ErrCalendarNotConnected
	}
	if err != nil {
		return nil, fmt.Errorf("get preferences: %w", err)
	}
	name := models.CalendarProvider(prefs.CalendarProvider)
	p, ok := s.Providers[name]
	if !ok {
		return nil, ErrCalendarNotConnected
	}
	if _, err = s.Connections.GetByUserAndProvider(ctx, userID, name); err != nil {
		if repository.IsNotFound(err) {
			return nil, ErrCalendarNotConnected
		}
		return nil, err
	}
	conn := &connection{service: s, userID: userID, name: name, provider: p, prefs: prefs, calendarID: "primary"}
	if prefs.CalendarID != "" {
		conn.calendarID = prefs.CalendarID
	}
	return conn, nil
}

// connectionOf returns the calendar that entry is in, which may not be connected any
// more. It reports false when its provider is not configured.
func (s *CalendarService) connectionOf(
	entry *models.CalendarEntry,
	prefs *models.UserPreferences,
) (*connection, bool) {
	p, ok := s.Providers[entry.Provider]
	return &connection{
		service: s, userID: entry.UserID, name: entry.Provider, provider: p, prefs: prefs,
		calendarID: entry.CalendarID,
	}, ok
}

func (c *connection) gated(ctx context.Context) context.Context {
	return c.service.gated(ctx, c.userID, c.name)
}

// call runs do with a valid access token, and once more with a new one when the
// provider does not accept it. calendar.ErrRevoked means the person has to connect
// again; their tokens are deleted then. ctx is from gated, or derived from that.
func (c *connection) call(
	ctx context.Context,
	do func(ctx context.Context, tokens *calendar.OAuthTokens) error,
) error {
	tokens, _, err := c.tokens(ctx, false)
	if err != nil {
		return err
	}
	err = do(ctx, tokens)
	if !errors.Is(err, calendar.ErrUnauthorized) {
		return err
	}
	tokens, sealed, err := c.tokens(ctx, true)
	if err != nil {
		return err
	}
	err = do(ctx, tokens)
	if errors.Is(err, calendar.ErrUnauthorized) {
		return c.revoked(ctx, sealed)
	}
	return err
}

// revoked ends the connection that uses the sealed refresh token.
func (c *connection) revoked(ctx context.Context, sealed string) error {
	ended, err := c.service.Connections.End(ctx, c.userID, c.name, models.ConnectionRevoked, sealed)
	if err != nil {
		return err
	}
	if !ended {
		return errConnectionChanged
	}
	util.Log(ctx).Info("calendar connection was revoked", "provider", string(c.name))
	return calendar.ErrRevoked
}

// tokens returns the stored tokens, refreshed when they are about to expire or when
// renew is set, with the refresh token as it is stored.
func (c *connection) tokens(ctx context.Context, renew bool) (*calendar.OAuthTokens, string, error) {
	s := c.service
	stored, err := s.Connections.Get(ctx, c.userID, c.name)
	switch {
	case repository.IsNotFound(err):
		return nil, "", ErrCalendarNotConnected
	case err != nil:
		return nil, "", err
	case stored.Status == models.ConnectionRevoked:
		return nil, "", errRevokedBefore
	case stored.Status != models.ConnectionActive:
		return nil, "", ErrCalendarNotConnected
	}
	access, err := s.open(stored.AccessToken)
	if err != nil {
		return nil, "", fmt.Errorf("decrypt access token: %w", err)
	}
	refresh, err := s.open(stored.RefreshToken)
	if err != nil {
		return nil, "", fmt.Errorf("decrypt refresh token: %w", err)
	}
	if !renew && s.Now().Add(tokenRefreshBuffer).Before(stored.ExpiresAt) {
		return &calendar.OAuthTokens{
			AccessToken: access, RefreshToken: refresh, TokenType: stored.TokenType, ExpiresAt: stored.ExpiresAt,
		}, stored.RefreshToken, nil
	}

	refreshed, err := c.provider.RefreshToken(ctx, refresh)
	if errors.Is(err, calendar.ErrRevoked) {
		return nil, "", c.revoked(ctx, stored.RefreshToken)
	}
	if err != nil {
		return nil, "", fmt.Errorf("refresh token: %w", err)
	}
	sealed, err := s.saveTokens(ctx, c.userID, c.name, refreshed, stored.RefreshToken)
	if err != nil {
		return nil, "", err
	}
	return refreshed, sealed, nil
}

// saveTokens stores tokens encrypted, if replaces is still the stored refresh token,
// and returns the refresh token as it is stored.
func (s *CalendarService) saveTokens(
	ctx context.Context,
	userID string,
	provider models.CalendarProvider,
	tokens *calendar.OAuthTokens,
	replaces string,
) (string, error) {
	access, err := s.seal(tokens.AccessToken)
	if err != nil {
		return "", fmt.Errorf("encrypt access token: %w", err)
	}
	refresh, err := s.seal(tokens.RefreshToken)
	if err != nil {
		return "", fmt.Errorf("encrypt refresh token: %w", err)
	}
	saved, err := s.Connections.SaveTokens(ctx, &models.OAuthToken{
		UserID: userID, Provider: provider, AccessToken: access, RefreshToken: refresh,
		TokenType: tokens.TokenType, ExpiresAt: tokens.ExpiresAt,
	}, replaces)
	if err != nil {
		return "", err
	}
	if !saved {
		return "", errConnectionChanged
	}
	return refresh, nil
}

// seal encrypts value and base64-encodes it: the ciphertext is binary and the
// columns are text.
func (s *CalendarService) seal(value string) (string, error) {
	ciphertext, err := util.EncryptValue(s.EncryptionKey, []byte(value))
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(ciphertext), nil
}

func (s *CalendarService) open(sealed string) (string, error) {
	ciphertext, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return "", err
	}
	plain, err := util.DecryptValue(s.EncryptionKey, ciphertext)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func (c *connection) create(ctx context.Context, event *calendar.Event) (string, error) {
	var id string
	err := c.call(ctx, func(ctx context.Context, tokens *calendar.OAuthTokens) error {
		var createErr error
		id, createErr = c.provider.CreateEvent(ctx, tokens, c.calendarID, event)
		return createErr
	})
	return id, err
}

func (c *connection) find(ctx context.Context, event *calendar.Event) (string, error) {
	var id string
	err := c.call(ctx, func(ctx context.Context, tokens *calendar.OAuthTokens) error {
		var findErr error
		id, findErr = c.provider.FindEvent(ctx, tokens, c.calendarID, event)
		return findErr
	})
	return id, err
}

func (c *connection) delete(ctx context.Context, externalID string) error {
	return c.call(ctx, func(ctx context.Context, tokens *calendar.OAuthTokens) error {
		return c.provider.DeleteEvent(ctx, tokens, c.calendarID, externalID)
	})
}

// remove deletes the event of entry, if there is one.
func (c *connection) remove(ctx context.Context, entry *models.CalendarEntry) error {
	id := entry.ExternalEventID
	if id == "" {
		found, err := c.find(ctx, &calendar.Event{
			IdempotencyKey: eventKey(entry), Start: entry.StartsAt, End: entry.EndsAt,
		})
		if found == "" || err != nil {
			if errors.Is(err, calendar.ErrEventRemoved) {
				return nil
			}
			return err
		}
		id = found
	}
	return c.delete(ctx, id)
}
