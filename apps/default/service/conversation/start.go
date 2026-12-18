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
	// cannot be told apart from a chosen UTC there, so the conversation's
	// timezone_set flag records the choice.
	defaultTimezone = "UTC"
	maxTimezoneLen  = 64
	stateSaveTries  = 3
)

// Starter opens a person's conversation and sends the welcome.
type Starter struct {
	convs          repository.ConversationRepository
	planner        *Planner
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
	planner *Planner,
	states repository.StateRepository,
	prefs *business.PreferencesService,
	messenger Messenger,
	routes map[string]string,
	defaultChannel string,
) *Starter {
	return &Starter{
		convs: convs, planner: planner, states: states, prefs: prefs, messenger: messenger,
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
	conv, err := openConversation(ctx, s.convs, s.planner, s.defaultChannel, userID, knownChannel(s.routes, channel))
	if err != nil {
		return err
	}

	known, err := s.saveTimezone(ctx, conv, timezone)
	if err != nil {
		return err
	}
	if conv.WelcomeSentAt != nil {
		// Delivered already: send nothing. The question the welcome asked stays
		// open until the timezone is known, so a late answer is still understood.
		if !known {
			return nil
		}
		return s.setAwaitingTimezone(ctx, userID, false)
	}
	if err = s.setAwaitingTimezone(ctx, userID, !known); err != nil {
		return err
	}

	welcomeID, err := s.convs.ClaimWelcomeMessageID(ctx, userID, util.IDString())
	if err != nil {
		return fmt.Errorf("start conversation: %w", err)
	}
	text := welcomeText
	if !known {
		text += askTimezoneText
	}
	if err = s.messenger.Send(ctx, userID, conv.Channel, welcomeID, "", text); err != nil {
		return fmt.Errorf("send welcome: %w", err)
	}
	if err = s.convs.MarkWelcomeSent(ctx, userID); err != nil {
		return fmt.Errorf("start conversation: %w", err)
	}
	return nil
}

// openConversation creates userID's conversation or records the channel they
// now write on. An empty channel keeps the stored one, or else defaultChannel.
// The first time it plans check-ins for the goals the person has already: while
// there was no conversation, their timers ended.
func openConversation(
	ctx context.Context,
	convs repository.ConversationRepository,
	planner *Planner,
	defaultChannel, userID, channel string,
) (*models.Conversation, error) {
	conv := &models.Conversation{UserID: userID, Channel: channel}
	if err := convs.Upsert(ctx, conv); err != nil {
		return nil, fmt.Errorf("open conversation: %w", err)
	}
	if conv.Channel == "" {
		if err := convs.SetChannel(ctx, userID, defaultChannel); err != nil {
			return nil, fmt.Errorf("open conversation: %w", err)
		}
		conv.Channel = defaultChannel
	}
	if conv.CheckinsPlannedAt == nil {
		err := planner.PlanPerson(ctx, userID)
		if err == nil {
			err = convs.MarkCheckinsPlanned(ctx, userID)
		}
		if err != nil {
			// No reason to keep them from talking; the next opening or message tries again.
			util.Log(ctx).WithError(err).Error("could not plan check-ins for a new conversation")
		}
	}
	return conv, nil
}

// knownChannel returns channel when Overdo can send on it, "" otherwise.
func knownChannel(routes map[string]string, channel string) string {
	if _, ok := routes[channel]; ok {
		return channel
	}
	return ""
}

// timezoneKnown reports whether the person's timezone was ever chosen: the
// conversation says so (Start or set_timezone saved it, UTC included), or the
// stored zone is not the default, which covers the preferences API.
func timezoneKnown(conv *models.Conversation, prefs *models.UserPreferences) bool {
	return conv.TimezoneSet || (prefs.Timezone != "" && prefs.Timezone != defaultTimezone)
}

// saveTimezone saves timezone when it is valid and the person has not chosen
// one, and reports whether the person's timezone is known.
func (s *Starter) saveTimezone(ctx context.Context, conv *models.Conversation, timezone string) (bool, error) {
	prefs, err := s.prefs.GetOrCreate(ctx, conv.UserID)
	if err != nil {
		return false, fmt.Errorf("start conversation: %w", err)
	}
	if timezoneKnown(conv, prefs) {
		return true, nil
	}
	if !validTimezone(timezone) {
		return false, nil
	}
	if _, err = s.prefs.Update(ctx, conv.UserID, &business.PreferencesUpdate{Timezone: timezone}); err != nil {
		return false, fmt.Errorf("start conversation: %w", err)
	}
	if err = s.convs.MarkTimezoneSet(ctx, conv.UserID); err != nil {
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
