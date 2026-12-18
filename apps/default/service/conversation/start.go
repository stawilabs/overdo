package conversation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

const (
	welcomeText      = "Hi! I'm Overdo. What's one goal you want real progress on?"
	askTimezoneText  = " Where are you? I'll keep reminders to your daytime."
	awaitingTimezone = "timezone"
	// defaultTimezone is what preferences hold until a person sets one. It
	// cannot be told apart from a person who chose UTC, so Start treats it as unset.
	defaultTimezone = "UTC"
	maxTimezoneLen  = 64
	stateSaveTries  = 3
)

// Starter opens a person's conversation and sends the welcome.
type Starter struct {
	convs          repository.ConversationRepository
	states         repository.StateRepository
	prefs          *business.PreferencesService
	messenger      Messenger
	routes         map[string]string
	defaultChannel string
}

// NewStarter creates a Starter. routes lists the channels Overdo can send on
// (the keys are what Start accepts); any other channel becomes defaultChannel.
func NewStarter(
	convs repository.ConversationRepository,
	states repository.StateRepository,
	prefs *business.PreferencesService,
	messenger Messenger,
	routes map[string]string,
	defaultChannel string,
) *Starter {
	return &Starter{
		convs: convs, states: states, prefs: prefs, messenger: messenger,
		routes: routes, defaultChannel: defaultChannel,
	}
}

// Start opens userID's conversation and sends the welcome. timezone is saved
// when it is valid and the person has not set one; channel defaults to the
// stored channel, then to the default channel.
//
// Start is idempotent. The welcome message id is stored before the first send
// and reused by every later call, so a send that failed is retried under the
// same id, and the notification service, which dedupes on the id, shows the
// person one welcome however many times Start runs.
func (s *Starter) Start(ctx context.Context, userID, timezone, channel string) error {
	conv := &models.Conversation{UserID: userID, Channel: s.knownChannel(channel)}
	if err := s.convs.Upsert(ctx, conv); err != nil {
		return fmt.Errorf("start conversation: %w", err)
	}
	if conv.Channel == "" {
		if err := s.convs.SetChannel(ctx, userID, s.defaultChannel); err != nil {
			return fmt.Errorf("start conversation: %w", err)
		}
		conv.Channel = s.defaultChannel
	}

	timezoneKnown, err := s.saveTimezone(ctx, userID, timezone)
	if err != nil {
		return err
	}
	if err = s.setAwaitingTimezone(ctx, userID, !timezoneKnown); err != nil {
		return err
	}

	welcomeID, err := s.convs.ClaimWelcomeMessageID(ctx, userID, util.IDString())
	if err != nil {
		return fmt.Errorf("start conversation: %w", err)
	}
	text := welcomeText
	if !timezoneKnown {
		text += askTimezoneText
	}
	if err = s.messenger.Send(ctx, userID, conv.Channel, welcomeID, text); err != nil {
		return fmt.Errorf("send welcome: %w", err)
	}
	return nil
}

// knownChannel returns channel when Overdo can send on it, "" otherwise.
func (s *Starter) knownChannel(channel string) string {
	if _, ok := s.routes[channel]; ok {
		return channel
	}
	return ""
}

// saveTimezone saves timezone when it is valid and the person has not set one,
// and reports whether the person's timezone is now known.
func (s *Starter) saveTimezone(ctx context.Context, userID, timezone string) (bool, error) {
	prefs, err := s.prefs.GetOrCreate(ctx, userID)
	if err != nil {
		return false, fmt.Errorf("start conversation: %w", err)
	}
	unset := prefs.Timezone == "" || prefs.Timezone == defaultTimezone
	if !unset {
		return true, nil
	}
	if !validTimezone(timezone) {
		return false, nil
	}
	if _, err = s.prefs.Update(ctx, userID, &business.PreferencesUpdate{Timezone: timezone}); err != nil {
		return false, fmt.Errorf("start conversation: %w", err)
	}
	return true, nil
}

// setAwaitingTimezone makes the coach wait for a timezone (ask) or stops
// waiting for one. It never replaces something else the coach is waiting for.
func (s *Starter) setAwaitingTimezone(ctx context.Context, userID string, ask bool) error {
	for range stateSaveTries {
		state, err := s.states.Get(ctx, userID)
		switch {
		case err == nil:
			switch {
			case ask && state.Awaiting == "":
				state.Awaiting = awaitingTimezone
			case !ask && state.Awaiting == awaitingTimezone:
				state.Awaiting = ""
			default:
				return nil
			}
		case repository.IsNotFound(err) && ask:
			state = &models.ConversationState{UserID: userID, Awaiting: awaitingTimezone}
		case repository.IsNotFound(err):
			return nil
		default:
			return fmt.Errorf("start conversation: %w", err)
		}
		saveErr := s.states.Save(ctx, state)
		if saveErr == nil {
			return nil
		}
		if !errors.Is(saveErr, repository.ErrConflict) {
			return fmt.Errorf("start conversation: %w", saveErr)
		}
	}
	return fmt.Errorf("start conversation: %w", repository.ErrConflict)
}

// validTimezone reports whether tz is an IANA zone name the server knows.
func validTimezone(tz string) bool {
	if tz == "" || tz == "Local" || len(tz) > maxTimezoneLen {
		return false
	}
	_, err := time.LoadLocation(tz)
	return err == nil
}
