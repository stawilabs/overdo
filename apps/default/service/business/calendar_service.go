package business

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
	"stawi.org/overdo/pkg/calendar"
)

const (
	slotSearchDaysAhead = 7
	defaultWorkHour     = 9
	timeStrHourLen      = 2
	timeStrMinuteEnd    = 5
	decimalBase         = 10
	tokenRefreshBuffer  = 5 * time.Minute
)

// CalendarService manages calendar integration.
type CalendarService struct {
	calEntryRepo  repository.CalendarEntryRepository
	oauthRepo     repository.OAuthTokenRepository
	prefsRepo     repository.UserPreferencesRepository
	providers     map[models.CalendarProvider]calendar.Provider
	encryptionKey []byte
}

// NewCalendarService creates a calendar service.
func NewCalendarService(
	calEntryRepo repository.CalendarEntryRepository,
	oauthRepo repository.OAuthTokenRepository,
	prefsRepo repository.UserPreferencesRepository,
	providers map[models.CalendarProvider]calendar.Provider,
	encryptionKey []byte,
) *CalendarService {
	return &CalendarService{
		calEntryRepo:  calEntryRepo,
		oauthRepo:     oauthRepo,
		prefsRepo:     prefsRepo,
		providers:     providers,
		encryptionKey: encryptionKey,
	}
}

// GetAuthURL returns the OAuth authorization URL for the given provider.
func (s *CalendarService) GetAuthURL(provider models.CalendarProvider, state string) (string, error) {
	p, ok := s.providers[provider]
	if !ok {
		return "", fmt.Errorf("unsupported calendar provider: %s", provider)
	}
	return p.GetAuthURL(state), nil
}

// HandleOAuthCallback exchanges the authorization code for tokens and stores them.
func (s *CalendarService) HandleOAuthCallback(
	ctx context.Context,
	userID string,
	provider models.CalendarProvider,
	code string,
) error {
	log := util.Log(ctx)

	p, ok := s.providers[provider]
	if !ok {
		return fmt.Errorf("unsupported calendar provider: %s", provider)
	}

	tokens, err := p.ExchangeCode(ctx, code)
	if err != nil {
		return fmt.Errorf("exchange code: %w", err)
	}

	// Encrypt tokens before storage.
	encAccess, err := util.EncryptValue(s.encryptionKey, []byte(tokens.AccessToken))
	if err != nil {
		return fmt.Errorf("encrypt access token: %w", err)
	}
	encRefresh, err := util.EncryptValue(s.encryptionKey, []byte(tokens.RefreshToken))
	if err != nil {
		return fmt.Errorf("encrypt refresh token: %w", err)
	}

	// Upsert token.
	existing, err := s.oauthRepo.GetByUserAndProvider(ctx, userID, provider)
	if err == nil && existing != nil {
		existing.AccessToken = string(encAccess)
		existing.RefreshToken = string(encRefresh)
		existing.TokenType = tokens.TokenType
		existing.ExpiresAt = tokens.ExpiresAt
		if _, updateErr := s.oauthRepo.Update(ctx, existing); updateErr != nil {
			return fmt.Errorf("update oauth token: %w", updateErr)
		}
	} else {
		oauthToken := &models.OAuthToken{
			UserID:       userID,
			Provider:     provider,
			AccessToken:  string(encAccess),
			RefreshToken: string(encRefresh),
			TokenType:    tokens.TokenType,
			ExpiresAt:    tokens.ExpiresAt,
		}
		if createErr := s.oauthRepo.Create(ctx, oauthToken); createErr != nil {
			return fmt.Errorf("create oauth token: %w", createErr)
		}
	}

	log.Info("calendar connected", "user_id", userID, "provider", string(provider))

	return nil
}

// ScheduleWorkSession finds a free slot and creates a calendar event.
func (s *CalendarService) ScheduleWorkSession(ctx context.Context, userID, goalID, goalTitle, taskEventID string,
	durationMinutes int) (*models.CalendarEntry, error) {
	log := util.Log(ctx)

	prefs, err := s.prefsRepo.GetByUserID(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("get preferences: %w", err)
	}

	provider := models.CalendarProvider(prefs.CalendarProvider)
	if provider == "" {
		return nil, fmt.Errorf("no calendar provider configured for user %s", userID)
	}

	calProvider, ok := s.providers[provider]
	if !ok {
		return nil, fmt.Errorf("unsupported calendar provider: %s", provider)
	}

	tokens, err := s.getDecryptedTokens(ctx, userID, provider, calProvider)
	if err != nil {
		return nil, err
	}

	// Find free slot starting tomorrow.
	loc, err := time.LoadLocation(prefs.Timezone)
	if err != nil {
		loc = time.UTC
	}

	now := time.Now().In(loc)
	searchStart := time.Date(now.Year(), now.Month(), now.Day()+1,
		parseHour(prefs.WorkingHoursStart), parseMinute(prefs.WorkingHoursStart), 0, 0, loc)
	searchEnd := searchStart.AddDate(0, 0, slotSearchDaysAhead)

	calendarID := prefs.CalendarID
	if calendarID == "" {
		calendarID = "primary"
	}

	slots, err := calProvider.FindFreeSlots(ctx, tokens, calendarID, durationMinutes, searchStart, searchEnd)
	if err != nil {
		return nil, fmt.Errorf("find free slots: %w", err)
	}

	if len(slots) == 0 {
		return nil, errors.New("no available slots found in the next 7 days")
	}

	slot := slots[0]

	// Create calendar event.
	event := &calendar.Event{
		Title:       fmt.Sprintf("Work on %s", goalTitle),
		Description: fmt.Sprintf("goal_id:%s task_event_id:%s", goalID, taskEventID),
		Start:       slot.Start,
		End:         slot.Start.Add(time.Duration(durationMinutes) * time.Minute),
	}

	externalID, err := calProvider.CreateEvent(ctx, tokens, calendarID, event)
	if err != nil {
		return nil, fmt.Errorf("create calendar event: %w", err)
	}

	// Persist reference.
	entry := &models.CalendarEntry{
		UserID:          userID,
		GoalID:          goalID,
		TaskEventID:     taskEventID,
		Provider:        provider,
		ExternalEventID: externalID,
		CalendarID:      calendarID,
		StartsAt:        event.Start,
		EndsAt:          event.End,
		Status:          models.CalendarStatusScheduled,
	}

	if createErr := s.calEntryRepo.Create(ctx, entry); createErr != nil {
		return nil, fmt.Errorf("persist calendar entry: %w", createErr)
	}

	log.Info("work session scheduled",
		"goal_id", goalID,
		"starts_at", event.Start.Format(time.RFC3339),
		"duration", durationMinutes,
	)

	return entry, nil
}

// CancelCalendarEntry removes a scheduled calendar event.
func (s *CalendarService) CancelCalendarEntry(ctx context.Context, userID, taskEventID string) error {
	entry, err := s.calEntryRepo.GetByTaskEventID(ctx, taskEventID)
	if err != nil {
		return fmt.Errorf("get calendar entry: %w", err)
	}

	calProvider, ok := s.providers[entry.Provider]
	if !ok {
		return fmt.Errorf("unsupported provider: %s", entry.Provider)
	}

	tokens, err := s.getDecryptedTokens(ctx, userID, entry.Provider, calProvider)
	if err != nil {
		return err
	}

	if delErr := calProvider.DeleteEvent(ctx, tokens, entry.CalendarID, entry.ExternalEventID); delErr != nil {
		util.Log(ctx).WithError(delErr).Warn("failed to delete calendar event", "external_id", entry.ExternalEventID)
	}

	entry.Status = models.CalendarStatusCancelled
	if _, updateErr := s.calEntryRepo.Update(ctx, entry, "status"); updateErr != nil {
		return fmt.Errorf("update calendar entry: %w", updateErr)
	}

	return nil
}

// ListUpcoming returns upcoming scheduled events for a user.
func (s *CalendarService) ListUpcoming(ctx context.Context, userID string, limit int) ([]*models.CalendarEntry, error) {
	return s.calEntryRepo.ListUpcomingByUser(ctx, userID, limit)
}

func (s *CalendarService) getDecryptedTokens(ctx context.Context, userID string,
	provider models.CalendarProvider, calProvider calendar.Provider) (*calendar.OAuthTokens, error) {
	stored, err := s.oauthRepo.GetByUserAndProvider(ctx, userID, provider)
	if err != nil {
		return nil, fmt.Errorf("get oauth token: %w", err)
	}

	decAccess, err := util.DecryptValue(s.encryptionKey, []byte(stored.AccessToken))
	if err != nil {
		return nil, fmt.Errorf("decrypt access token: %w", err)
	}
	decRefresh, err := util.DecryptValue(s.encryptionKey, []byte(stored.RefreshToken))
	if err != nil {
		return nil, fmt.Errorf("decrypt refresh token: %w", err)
	}

	tokens := &calendar.OAuthTokens{
		AccessToken:  string(decAccess),
		RefreshToken: string(decRefresh),
		TokenType:    stored.TokenType,
		ExpiresAt:    stored.ExpiresAt,
	}

	// Refresh if expired or about to expire.
	if time.Now().Add(tokenRefreshBuffer).After(tokens.ExpiresAt) {
		refreshed, refreshErr := calProvider.RefreshToken(ctx, tokens.RefreshToken)
		if refreshErr != nil {
			return nil, fmt.Errorf("refresh token: %w", refreshErr)
		}

		encAccess, _ := util.EncryptValue(s.encryptionKey, []byte(refreshed.AccessToken))
		encRefresh, _ := util.EncryptValue(s.encryptionKey, []byte(refreshed.RefreshToken))

		stored.AccessToken = string(encAccess)
		stored.RefreshToken = string(encRefresh)
		stored.ExpiresAt = refreshed.ExpiresAt
		if _, updateErr := s.oauthRepo.Update(ctx, stored); updateErr != nil {
			util.Log(ctx).WithError(updateErr).Warn("failed to update refreshed token")
		}

		tokens = refreshed
	}

	return tokens, nil
}

func parseHour(timeStr string) int {
	if len(timeStr) >= timeStrHourLen {
		h := 0
		for _, c := range timeStr[:timeStrHourLen] {
			h = h*decimalBase + int(c-'0')
		}
		return h
	}
	return defaultWorkHour
}

func parseMinute(timeStr string) int {
	if len(timeStr) >= timeStrMinuteEnd {
		m := 0
		for _, c := range timeStr[3:timeStrMinuteEnd] {
			m = m*decimalBase + int(c-'0')
		}
		return m
	}
	return 0
}
