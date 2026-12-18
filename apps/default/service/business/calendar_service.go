package business

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
	"stawi.org/overdo/pkg/calendar"
)

const (
	tokenRefreshBuffer = 5 * time.Minute
	slotAlignment      = 15 * time.Minute
	// schedulingLeadTime keeps a new block from starting the moment it is accepted.
	schedulingLeadTime = 15 * time.Minute
	maxEventTitleRunes = 200
	daysPerWeek        = 7
)

// ErrCalendarNotConnected means the user has no usable calendar connection.
var ErrCalendarNotConnected = errors.New("calendar not connected")

// CalendarService connects calendars and places accepted tasks on them.
type CalendarService struct {
	calEntryRepo  repository.CalendarEntryRepository
	oauthRepo     repository.OAuthTokenRepository
	prefsRepo     repository.UserPreferencesRepository
	providers     map[models.CalendarProvider]calendar.Provider
	encryptionKey []byte
	stateSigner   *OAuthStateSigner
	searchDays    int
	now           func() time.Time
}

// NewCalendarService creates a calendar service.
func NewCalendarService(
	calEntryRepo repository.CalendarEntryRepository,
	oauthRepo repository.OAuthTokenRepository,
	prefsRepo repository.UserPreferencesRepository,
	providers map[models.CalendarProvider]calendar.Provider,
	encryptionKey []byte,
	stateSigner *OAuthStateSigner,
	searchDays int,
) *CalendarService {
	return &CalendarService{
		calEntryRepo:  calEntryRepo,
		oauthRepo:     oauthRepo,
		prefsRepo:     prefsRepo,
		providers:     providers,
		encryptionKey: encryptionKey,
		stateSigner:   stateSigner,
		searchDays:    searchDays,
		now:           time.Now,
	}
}

// Enabled reports whether any calendar provider is configured.
func (s *CalendarService) Enabled() bool {
	return len(s.providers) > 0
}

// GetAuthURL starts the OAuth flow for userID.
func (s *CalendarService) GetAuthURL(userID string, provider models.CalendarProvider) (string, error) {
	p, ok := s.providers[provider]
	if !ok {
		return "", invalidf("calendar provider %q is not available", provider)
	}
	state, err := s.stateSigner.Sign(userID, string(provider))
	if err != nil {
		return "", err
	}
	return p.GetAuthURL(state), nil
}

// HandleOAuthCallback verifies that callerID started the flow named by state,
// exchanges the code and stores the encrypted tokens for that user.
func (s *CalendarService) HandleOAuthCallback(
	ctx context.Context,
	callerID string,
	provider models.CalendarProvider,
	state, code string,
) error {
	p, ok := s.providers[provider]
	if !ok {
		return invalidf("calendar provider %q is not available", provider)
	}
	userID, err := s.stateSigner.Verify(state, string(provider))
	if err != nil {
		return err
	}
	if userID != callerID {
		return ErrInvalidState
	}

	tokens, err := p.ExchangeCode(ctx, code)
	if err != nil {
		return fmt.Errorf("%w: exchange code: %w", ErrUnavailable, err)
	}
	if tokens.RefreshToken == "" {
		// Without a refresh token the connection dies within the hour.
		return fmt.Errorf("%w: provider returned no refresh token", ErrUnavailable)
	}

	encAccess, encRefresh, err := s.encryptTokens(tokens)
	if err != nil {
		return err
	}

	existing, err := s.oauthRepo.GetByUserAndProvider(ctx, userID, provider)
	switch {
	case err == nil:
		existing.AccessToken = encAccess
		existing.RefreshToken = encRefresh
		existing.TokenType = tokens.TokenType
		existing.ExpiresAt = tokens.ExpiresAt
		if _, updateErr := s.oauthRepo.Update(ctx, existing,
			"access_token", "refresh_token", "token_type", "expires_at"); updateErr != nil {
			return fmt.Errorf("update oauth token: %w", updateErr)
		}
	case repository.IsNotFound(err):
		if createErr := s.oauthRepo.Create(ctx, &models.OAuthToken{
			UserID:       userID,
			Provider:     provider,
			AccessToken:  encAccess,
			RefreshToken: encRefresh,
			TokenType:    tokens.TokenType,
			ExpiresAt:    tokens.ExpiresAt,
		}); createErr != nil {
			return fmt.Errorf("create oauth token: %w", createErr)
		}
	default:
		return fmt.Errorf("get oauth token: %w", err)
	}

	prefs, err := getOrCreatePreferences(ctx, s.prefsRepo, userID)
	if err != nil {
		return err
	}
	prefs.CalendarProvider = string(provider)
	if _, updateErr := s.prefsRepo.Update(ctx, prefs, "calendar_provider"); updateErr != nil {
		return fmt.Errorf("set calendar provider: %w", updateErr)
	}

	util.Log(ctx).Info("calendar connected", "provider", string(provider))
	return nil
}

// ScheduleWorkSession books the first free slot inside the user's working
// hours, or the agreed scheduledAt when one is given. It returns ErrCalendarNotConnected when the user has no calendar
// connected, and the existing entry when the task was already scheduled.
func (s *CalendarService) ScheduleWorkSession(
	ctx context.Context,
	userID, goalID, goalTitle, taskEventID, taskTitle string,
	durationMinutes int,
	scheduledAt *time.Time,
) (*models.CalendarEntry, error) {
	if existing, err := s.calEntryRepo.GetByTaskEventID(ctx, userID, taskEventID); err == nil {
		if existing.Status == models.CalendarStatusScheduled {
			return existing, nil
		}
	} else if !repository.IsNotFound(err) {
		return nil, fmt.Errorf("get calendar entry: %w", err)
	}

	prefs, err := s.prefsRepo.GetByUserID(ctx, userID)
	if err != nil {
		if repository.IsNotFound(err) {
			return nil, ErrCalendarNotConnected
		}
		return nil, fmt.Errorf("get preferences: %w", err)
	}
	provider := models.CalendarProvider(prefs.CalendarProvider)
	calProvider, ok := s.providers[provider]
	if !ok {
		return nil, ErrCalendarNotConnected
	}

	tokens, err := s.getDecryptedTokens(ctx, userID, provider, calProvider)
	if err != nil {
		if repository.IsNotFound(err) {
			return nil, ErrCalendarNotConnected
		}
		return nil, err
	}

	calendarID := prefs.CalendarID
	if calendarID == "" {
		calendarID = "primary"
	}

	duration := time.Duration(durationMinutes) * time.Minute
	var slot calendar.TimeSlot
	if scheduledAt != nil {
		slot = calendar.TimeSlot{Start: *scheduledAt, End: scheduledAt.Add(duration)}
	} else {
		var slotErr error
		slot, slotErr = s.firstFreeSlot(ctx, prefs, calProvider, tokens, calendarID, duration)
		if slotErr != nil {
			return nil, slotErr
		}
	}

	title := taskTitle
	if title == "" {
		title = "Work on " + goalTitle
	}
	event := &calendar.Event{
		Title:       truncateRunes(title, maxEventTitleRunes),
		Description: fmt.Sprintf("Overdo: %s", goalTitle),
		Start:       slot.Start,
		End:         slot.End,
	}

	externalID, err := calProvider.CreateEvent(ctx, tokens, calendarID, event)
	if err != nil {
		return nil, fmt.Errorf("create calendar event: %w", err)
	}

	entry := &models.CalendarEntry{
		UserID:          userID,
		GoalID:          goalID,
		TaskEventID:     taskEventID,
		Provider:        provider,
		ExternalEventID: externalID,
		CalendarID:      calendarID,
		StartsAt:        slot.Start,
		EndsAt:          slot.End,
		Status:          models.CalendarStatusScheduled,
	}
	if createErr := s.calEntryRepo.Create(ctx, entry); createErr != nil {
		// Do not leave an untracked event behind.
		if delErr := calProvider.DeleteEvent(ctx, tokens, calendarID, externalID); delErr != nil {
			util.Log(ctx).WithError(delErr).Warn("failed to roll back calendar event")
		}
		if repository.IsUniqueViolation(createErr) {
			return s.calEntryRepo.GetByTaskEventID(ctx, userID, taskEventID)
		}
		return nil, fmt.Errorf("persist calendar entry: %w", createErr)
	}

	util.Log(ctx).Info("work session scheduled", "goal_id", goalID, "starts_at", slot.Start.Format(time.RFC3339))
	return entry, nil
}

// CancelForTask removes the calendar block of a task, if one exists.
func (s *CalendarService) CancelForTask(ctx context.Context, userID, taskEventID string) error {
	entry, err := s.calEntryRepo.GetByTaskEventID(ctx, userID, taskEventID)
	if err != nil {
		if repository.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get calendar entry: %w", err)
	}
	if entry.Status != models.CalendarStatusScheduled {
		return nil
	}

	if calProvider, ok := s.providers[entry.Provider]; ok {
		tokens, tokErr := s.getDecryptedTokens(ctx, userID, entry.Provider, calProvider)
		if tokErr == nil {
			tokErr = calProvider.DeleteEvent(ctx, tokens, entry.CalendarID, entry.ExternalEventID)
		}
		if tokErr != nil {
			util.Log(ctx).WithError(tokErr).Warn("failed to delete calendar event")
		}
	}

	entry.Status = models.CalendarStatusCancelled
	if _, updateErr := s.calEntryRepo.Update(ctx, entry, "status"); updateErr != nil {
		return fmt.Errorf("update calendar entry: %w", updateErr)
	}
	return nil
}

// ListUpcoming returns the user's scheduled entries.
func (s *CalendarService) ListUpcoming(ctx context.Context, userID string, limit int) ([]*models.CalendarEntry, error) {
	return s.calEntryRepo.ListUpcomingByUser(ctx, userID, s.now(), limit)
}

// Disconnect forgets the user's stored tokens for provider.
func (s *CalendarService) Disconnect(ctx context.Context, userID string, provider models.CalendarProvider) error {
	token, err := s.oauthRepo.GetByUserAndProvider(ctx, userID, provider)
	if err != nil {
		if repository.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get oauth token: %w", err)
	}
	if delErr := s.oauthRepo.Delete(ctx, token.GetID()); delErr != nil {
		return fmt.Errorf("delete oauth token: %w", delErr)
	}

	prefs, err := s.prefsRepo.GetByUserID(ctx, userID)
	if err == nil && prefs.CalendarProvider == string(provider) {
		prefs.CalendarProvider = ""
		if _, updateErr := s.prefsRepo.Update(ctx, prefs, "calendar_provider"); updateErr != nil {
			return fmt.Errorf("clear calendar provider: %w", updateErr)
		}
	}
	return nil
}

func (s *CalendarService) encryptTokens(tokens *calendar.OAuthTokens) (string, string, error) {
	encAccess, err := s.seal(tokens.AccessToken)
	if err != nil {
		return "", "", fmt.Errorf("encrypt access token: %w", err)
	}
	encRefresh, err := s.seal(tokens.RefreshToken)
	if err != nil {
		return "", "", fmt.Errorf("encrypt refresh token: %w", err)
	}
	return encAccess, encRefresh, nil
}

// seal encrypts value and base64-encodes it: the ciphertext is binary and the
// columns are text.
func (s *CalendarService) seal(value string) (string, error) {
	ciphertext, err := util.EncryptValue(s.encryptionKey, []byte(value))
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
	plain, err := util.DecryptValue(s.encryptionKey, ciphertext)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func (s *CalendarService) getDecryptedTokens(
	ctx context.Context,
	userID string,
	provider models.CalendarProvider,
	calProvider calendar.Provider,
) (*calendar.OAuthTokens, error) {
	stored, err := s.oauthRepo.GetByUserAndProvider(ctx, userID, provider)
	if err != nil {
		return nil, fmt.Errorf("get oauth token: %w", err)
	}

	decAccess, err := s.open(stored.AccessToken)
	if err != nil {
		return nil, fmt.Errorf("decrypt access token: %w", err)
	}
	decRefresh, err := s.open(stored.RefreshToken)
	if err != nil {
		return nil, fmt.Errorf("decrypt refresh token: %w", err)
	}

	tokens := &calendar.OAuthTokens{
		AccessToken:  decAccess,
		RefreshToken: decRefresh,
		TokenType:    stored.TokenType,
		ExpiresAt:    stored.ExpiresAt,
	}
	if s.now().Add(tokenRefreshBuffer).Before(tokens.ExpiresAt) {
		return tokens, nil
	}

	refreshed, err := calProvider.RefreshToken(ctx, tokens.RefreshToken)
	if err != nil {
		return nil, fmt.Errorf("refresh token: %w", err)
	}
	if refreshed.RefreshToken == "" {
		refreshed.RefreshToken = tokens.RefreshToken
	}

	encAccess, encRefresh, err := s.encryptTokens(refreshed)
	if err != nil {
		return nil, err
	}
	stored.AccessToken = encAccess
	stored.RefreshToken = encRefresh
	stored.ExpiresAt = refreshed.ExpiresAt
	if _, updateErr := s.oauthRepo.Update(
		ctx,
		stored,
		"access_token",
		"refresh_token",
		"expires_at",
	); updateErr != nil {
		// The refreshed token still works for this call; persisting is retried next time.
		util.Log(ctx).WithError(updateErr).Warn("failed to persist refreshed token")
	}

	return refreshed, nil
}

// WorkingWindows returns the user's working-hour intervals from now over the
// next `days` days, in ascending order, honouring timezone and working days.
func WorkingWindows(prefs *models.UserPreferences, now time.Time, days int) ([]calendar.TimeSlot, error) {
	loc, err := time.LoadLocation(prefs.Timezone)
	if err != nil {
		return nil, fmt.Errorf("load timezone %q: %w", prefs.Timezone, err)
	}
	startH, startM, err := parseClock(prefs.WorkingHoursStart)
	if err != nil {
		return nil, err
	}
	endH, endM, err := parseClock(prefs.WorkingHoursEnd)
	if err != nil {
		return nil, err
	}

	workdays := map[time.Weekday]bool{}
	for _, d := range prefs.WorkingDays {
		workdays[time.Weekday(d%daysPerWeek)] = true
	}

	earliest := now.Add(schedulingLeadTime).Truncate(slotAlignment)
	if earliest.Before(now.Add(schedulingLeadTime)) {
		earliest = earliest.Add(slotAlignment)
	}

	local := now.In(loc)
	var windows []calendar.TimeSlot
	for i := 0; i <= days; i++ {
		day := time.Date(local.Year(), local.Month(), local.Day()+i, 0, 0, 0, 0, loc)
		if !workdays[day.Weekday()] {
			continue
		}
		start := time.Date(day.Year(), day.Month(), day.Day(), startH, startM, 0, 0, loc)
		end := time.Date(day.Year(), day.Month(), day.Day(), endH, endM, 0, 0, loc)
		if start.Before(earliest) {
			start = earliest.In(loc)
		}
		if end.After(start) {
			windows = append(windows, calendar.TimeSlot{Start: start, End: end})
		}
	}
	return windows, nil
}

// NextWindowStart returns when a block of the given length can next start in the
// user's working windows: today, after the lead time that WorkingWindows leaves,
// when it still ends in the window, or else when the next one opens. It reports
// false when their preferences leave no working window in the coming week.
func NextWindowStart(prefs *models.UserPreferences, now time.Time, length time.Duration) (time.Time, bool) {
	windows, err := WorkingWindows(prefs, now, daysPerWeek)
	if err != nil {
		return time.Time{}, false
	}
	hour, minute, err := parseClock(prefs.WorkingHoursStart)
	if err != nil {
		return time.Time{}, false
	}
	for _, w := range windows {
		// No window is longer than one from its opening, so that will do for any block.
		opening := w.Start.Hour() == hour && w.Start.Minute() == minute
		if opening || !w.Start.Add(length).After(w.End) {
			return w.Start, true
		}
	}
	return time.Time{}, false
}

// parseClock parses "HH:MM" or "HH:MM:SS".
func parseClock(v string) (int, int, error) {
	if len(v) >= len("15:04:05") {
		v = v[:len("15:04")]
	}
	t, err := time.Parse("15:04", v)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid time of day %q: %w", v, err)
	}
	return t.Hour(), t.Minute(), nil
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// firstFreeSlot finds the first slot of the given duration inside the user's
// working hours that does not collide with a busy period.
func (s *CalendarService) firstFreeSlot(
	ctx context.Context,
	prefs *models.UserPreferences,
	calProvider calendar.Provider,
	tokens *calendar.OAuthTokens,
	calendarID string,
	duration time.Duration,
) (calendar.TimeSlot, error) {
	windows, err := WorkingWindows(prefs, s.now(), s.searchDays)
	if err != nil {
		return calendar.TimeSlot{}, err
	}
	if len(windows) == 0 {
		return calendar.TimeSlot{}, errors.New("no working hours configured")
	}

	busy, err := calProvider.BusyPeriods(ctx, tokens, calendarID, windows[0].Start, windows[len(windows)-1].End)
	if err != nil {
		return calendar.TimeSlot{}, fmt.Errorf("read busy periods: %w", err)
	}

	slot, found := calendar.FirstFreeSlot(windows, busy, duration)
	if !found {
		return calendar.TimeSlot{}, fmt.Errorf("no free %s slot in the next %d days", duration, s.searchDays)
	}
	return slot, nil
}
