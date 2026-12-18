package business

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pitabwire/util"
)

const stateNonceLength = 16

// ErrInvalidState means an OAuth callback carried a forged, altered or expired state.
var ErrInvalidState = errors.New("invalid oauth state")

// OAuthStateSigner binds a calendar OAuth flow to the user who started it.
// The state is HMAC-signed and expires, so a callback cannot be replayed or
// crafted to attach an attacker's calendar to another account.
type OAuthStateSigner struct {
	secret []byte
	ttl    time.Duration
	now    func() time.Time
}

type oauthState struct {
	UserID   string `json:"u"`
	Provider string `json:"p"`
	Expires  int64  `json:"e"`
	Nonce    string `json:"n"`
	// Link and Browser are for a flow that a link in a conversation started: the
	// hashes of the link's token and of the secret in the browser's cookie.
	Link    string `json:"l,omitempty"`
	Browser string `json:"b,omitempty"`
}

// NewOAuthStateSigner creates a signer.
func NewOAuthStateSigner(secret []byte, ttl time.Duration) *OAuthStateSigner {
	return &OAuthStateSigner{secret: secret, ttl: ttl, now: time.Now}
}

// Sign returns a state value for userID and provider.
func (s *OAuthStateSigner) Sign(userID, provider string) (string, error) {
	return s.sign(oauthState{UserID: userID, Provider: provider})
}

func (s *OAuthStateSigner) sign(st oauthState) (string, error) {
	st.Expires = s.now().Add(s.ttl).Unix()
	st.Nonce = util.RandomAlphaNumericString(stateNonceLength)
	payload, err := json.Marshal(st)
	if err != nil {
		return "", fmt.Errorf("encode oauth state: %w", err)
	}
	body := base64.RawURLEncoding.EncodeToString(payload)
	return body + "." + base64.RawURLEncoding.EncodeToString(s.mac(body)), nil
}

// Verify checks state and returns the user that started the flow. A state from a
// link is refused: that flow ends in the browser.
func (s *OAuthStateSigner) Verify(state, provider string) (string, error) {
	st, err := s.verify(state)
	if err != nil || st.Provider != provider || st.Link != "" {
		return "", ErrInvalidState
	}
	return st.UserID, nil
}

func (s *OAuthStateSigner) verify(state string) (*oauthState, error) {
	body, sig, ok := strings.Cut(state, ".")
	if !ok {
		return nil, ErrInvalidState
	}
	gotMAC, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(gotMAC, s.mac(body)) {
		return nil, ErrInvalidState
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return nil, ErrInvalidState
	}
	var st oauthState
	if json.Unmarshal(raw, &st) != nil || st.UserID == "" {
		return nil, ErrInvalidState
	}
	if s.now().Unix() > st.Expires {
		return nil, ErrInvalidState
	}
	return &st, nil
}

func (s *OAuthStateSigner) mac(body string) []byte {
	m := hmac.New(sha256.New, s.secret)
	m.Write([]byte(body))
	return m.Sum(nil)
}
