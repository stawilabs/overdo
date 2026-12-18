package business

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"time"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

const (
	// StartLinkTTL is how long a link that connects a calendar works.
	StartLinkTTL = 10 * time.Minute

	// connectPatience is how long a person may be on the way back from a provider's
	// page to a stored connection. After that the attempt is stopped.
	connectPatience = 2 * time.Minute

	secretBytes     = 32
	maxAccountRunes = 100
)

// ErrLinkUnusable means a link that connects a calendar is unknown, used or too
// old, or was opened in another browser, or that a disconnect came in between.
var ErrLinkUnusable = fmt.Errorf("%w: the calendar link cannot be used", ErrInvalidState)

// ErrConnecting means that a calendar is just being connected.
var ErrConnecting = errors.New("the calendar is still being connected")

// LinkProviders returns the providers that a link can connect, in a fixed order.
func (s *CalendarService) LinkProviders() []models.CalendarProvider {
	if s.PublicURL == "" {
		return nil
	}
	var names []models.CalendarProvider
	for name := range s.Providers {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// CreateStartLink returns a link that connects a calendar to userID, once, in the
// next ten minutes.
func (s *CalendarService) CreateStartLink(
	ctx context.Context,
	userID string,
	provider models.CalendarProvider,
) (string, error) {
	if !slices.Contains(s.LinkProviders(), provider) {
		return "", invalidf("calendar provider %q is not available", provider)
	}
	token := newSecret()
	if err := s.StartTokens.Create(ctx, &models.CalendarStartToken{
		TokenHash: hashOf(token), UserID: userID, Provider: provider, ExpiresAt: s.Now().Add(StartLinkTTL),
	}); err != nil {
		return "", err
	}
	return s.PublicURL + "/start?t=" + url.QueryEscape(token), nil
}

// StartLink returns the link that token is from, or ErrLinkUnusable. It changes
// nothing: chat apps and scanners open links too.
func (s *CalendarService) StartLink(ctx context.Context, token string) (*models.CalendarStartToken, error) {
	link, err := s.StartTokens.GetUsable(ctx, hashOf(token), s.Now())
	if repository.IsNotFound(err) {
		return nil, ErrLinkUnusable
	}
	return link, err
}

// BeginLink returns where the person authorizes Overdo, and a secret that their
// browser has to bring back.
func (s *CalendarService) BeginLink(ctx context.Context, token string) (string, string, error) {
	link, err := s.StartLink(ctx, token)
	if err != nil {
		return "", "", err
	}
	p, ok := s.Providers[link.Provider]
	if !ok {
		return "", "", ErrLinkUnusable
	}
	secret := newSecret()
	// The state passes through other hands, so it has only hashes.
	state, err := s.StateSigner.sign(oauthState{
		UserID: link.UserID, Provider: string(link.Provider), Link: link.TokenHash, Browser: hashOf(secret),
	})
	if err != nil {
		return "", "", err
	}
	return p.GetAuthURL(state, s.linkCallback()), secret, nil
}

// ClaimLink uses up the link that state is from, if secret is from the browser that
// began with it, and returns it. It ends the person's other links too.
//
// The attempt to connect is made the pending one before the link is claimed. Whoever
// disconnects ends the links first and the pending attempts after that, so a claim
// that succeeded is always among those.
func (s *CalendarService) ClaimLink(ctx context.Context, state, secret string) (*models.CalendarStartToken, error) {
	st, err := s.StateSigner.verify(state)
	if err != nil || st.Link == "" || !hmac.Equal([]byte(st.Browser), []byte(hashOf(secret))) {
		return nil, ErrLinkUnusable
	}
	now := s.Now()
	link, err := s.StartTokens.GetUsable(ctx, st.Link, now)
	if repository.IsNotFound(err) {
		return nil, ErrLinkUnusable
	}
	if err != nil {
		return nil, err
	}
	if link.UserID != st.UserID || string(link.Provider) != st.Provider {
		return nil, ErrLinkUnusable
	}
	if err = s.Connections.Prepare(ctx, link.UserID, link.Provider, link.GetID()); err != nil {
		return nil, err
	}
	claimed, err := s.StartTokens.Claim(ctx, st.Link, now)
	if err != nil {
		return nil, err
	}
	if !claimed {
		return nil, ErrLinkUnusable
	}
	return link, s.StartTokens.EndAll(ctx, link.UserID, now)
}

// ConnectLink exchanges code for the person that the claimed link is for, and
// returns what the provider calls the calendar, or "" when it does not say.
//
// What tells the person is queued before anything is stored, so a connection without
// a notice to come cannot exist, whatever happens to the browser or to this process.
func (s *CalendarService) ConnectLink(
	ctx context.Context,
	link *models.CalendarStartToken,
	code string,
) (string, error) {
	p, ok := s.Providers[link.Provider]
	if !ok {
		return "", ErrLinkUnusable
	}
	if err := s.Requeue(ctx, CalendarOp{UserID: link.UserID, LinkID: link.GetID()}); err != nil {
		return "", err
	}
	return s.connect(ctx, &models.OAuthToken{
		UserID: link.UserID, Provider: link.Provider, ConnectID: link.GetID(),
	}, p, code, s.linkCallback())
}

// Link returns a link by its id, used or not.
func (s *CalendarService) Link(ctx context.Context, id string) (*models.CalendarStartToken, error) {
	return s.StartTokens.GetByID(ctx, id)
}

// LinkOutcome returns the connection that link made, or nil when there is none and
// there will not be. ErrConnecting means that it may still come.
func (s *CalendarService) LinkOutcome(
	ctx context.Context,
	link *models.CalendarStartToken,
) (*models.OAuthToken, error) {
	for stopped := false; ; stopped = true {
		conn, err := s.Connections.GetByUserAndProvider(ctx, link.UserID, link.Provider)
		if err != nil && !repository.IsNotFound(err) {
			return nil, err
		}
		if err == nil && conn.ConnectID == link.GetID() {
			return conn, nil
		}
		if stopped {
			return nil, nil //nolint:nilnil // it came to nothing
		}
		if link.UsedAt != nil && s.Now().Before(link.UsedAt.Add(connectPatience)) {
			return nil, ErrConnecting
		}
		// From here on it cannot come any more, so one more look settles it.
		if _, err = s.Connections.Abandon(ctx, link.UserID, link.GetID()); err != nil {
			return nil, err
		}
	}
}

// DisconnectAll forgets every calendar of the person.
func (s *CalendarService) DisconnectAll(ctx context.Context, userID string) error {
	for provider := range s.Providers {
		if err := s.Disconnect(ctx, userID, provider); err != nil {
			return err
		}
	}
	return nil
}

// linkCallback is where a provider sends people back to who came with a link.
func (s *CalendarService) linkCallback() string { return s.PublicURL + "/callback" }

func newSecret() string {
	b := make([]byte, secretBytes)
	_, _ = rand.Read(b) // never fails
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashOf(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}
