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
	slotAlignment = 15 * time.Minute
	// schedulingLeadTime keeps a new block from starting the moment it is accepted.
	schedulingLeadTime = 15 * time.Minute
	maxEventTitleRunes = 200
	daysPerWeek        = 7
)

// CalendarDeps is what the calendar service works with.
type CalendarDeps struct {
	Entries     repository.CalendarEntryRepository
	Connections repository.OAuthTokenRepository
	Preferences repository.UserPreferencesRepository
	Providers   map[models.CalendarProvider]calendar.Provider
	// EncryptionKey seals the stored tokens.
	EncryptionKey []byte
	StateSigner   *OAuthStateSigner
	// SearchDays is how many days ahead to look for a free slot.
	SearchDays int
	// MinInterval is the least time between two calls for one person.
	MinInterval time.Duration
	// CallTimeout is the timeout of the providers' HTTP client.
	CallTimeout time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// CalendarService connects calendars and places accepted tasks on them.
type CalendarService struct{ CalendarDeps }

// NewCalendarService creates a calendar service.
func NewCalendarService(deps CalendarDeps) *CalendarService {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	return &CalendarService{deps}
}

// Enabled reports whether any calendar provider is configured.
func (s *CalendarService) Enabled() bool {
	return len(s.Providers) > 0
}

// GetAuthURL starts the OAuth flow for userID.
func (s *CalendarService) GetAuthURL(userID string, provider models.CalendarProvider) (string, error) {
	p, ok := s.Providers[provider]
	if !ok {
		return "", invalidf("calendar provider %q is not available", provider)
	}
	state, err := s.StateSigner.Sign(userID, string(provider))
	if err != nil {
		return "", err
	}
	return p.GetAuthURL(state), nil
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
	if existing, err := s.Entries.GetByTaskEventID(ctx, userID, taskEventID); err == nil {
		if existing.Status == models.CalendarStatusScheduled {
			return existing, nil
		}
	} else if !repository.IsNotFound(err) {
		return nil, fmt.Errorf("get calendar entry: %w", err)
	}

	conn, err := s.connection(ctx, userID)
	if err != nil {
		return nil, err
	}

	duration := time.Duration(durationMinutes) * time.Minute
	var slot calendar.TimeSlot
	if scheduledAt != nil {
		slot = calendar.TimeSlot{Start: *scheduledAt, End: scheduledAt.Add(duration)}
	} else if slot, err = conn.firstFreeSlot(ctx, duration); err != nil {
		return nil, err
	}

	title := taskTitle
	if title == "" {
		title = "Work on " + goalTitle
	}
	event := &calendar.Event{
		IdempotencyKey: fmt.Sprintf("%s:%d", taskEventID, slot.Start.Unix()),
		Title:          truncateRunes(title, maxEventTitleRunes),
		Description:    fmt.Sprintf("Overdo: %s", goalTitle),
		Start:          slot.Start,
		End:            slot.End,
	}

	var externalID string
	err = conn.call(ctx, func(ctx context.Context, tokens *calendar.OAuthTokens) error {
		var createErr error
		externalID, createErr = conn.provider.CreateEvent(ctx, tokens, conn.calendarID, event)
		return createErr
	})
	if err != nil {
		return nil, fmt.Errorf("create calendar event: %w", err)
	}

	entry := &models.CalendarEntry{
		UserID:          userID,
		GoalID:          goalID,
		TaskEventID:     taskEventID,
		Provider:        conn.name,
		ExternalEventID: externalID,
		CalendarID:      conn.calendarID,
		StartsAt:        slot.Start,
		EndsAt:          slot.End,
		Status:          models.CalendarStatusScheduled,
	}
	// Trying again finds the same event, so nothing is undone when this fails.
	if createErr := s.Entries.Create(ctx, entry); createErr != nil {
		if repository.IsUniqueViolation(createErr) {
			return s.Entries.GetByTaskEventID(ctx, userID, taskEventID)
		}
		return nil, fmt.Errorf("persist calendar entry: %w", createErr)
	}

	util.Log(ctx).Info("work session scheduled", "goal_id", goalID, "starts_at", slot.Start.Format(time.RFC3339))
	return entry, nil
}

// SuggestSlot returns the first time that is free for so many minutes in the
// person's calendar and working hours, or nil when none is connected.
func (s *CalendarService) SuggestSlot(ctx context.Context, userID string, minutes int) (*time.Time, error) {
	conn, err := s.connection(ctx, userID)
	if errors.Is(err, ErrCalendarNotConnected) {
		return nil, nil //nolint:nilnil // nothing to suggest is a normal answer
	}
	if err != nil {
		return nil, err
	}
	slot, err := conn.firstFreeSlot(ctx, time.Duration(minutes)*time.Minute)
	if err != nil {
		return nil, err
	}
	return &slot.Start, nil
}

// CancelForTask removes the calendar block of a task, if one exists.
func (s *CalendarService) CancelForTask(ctx context.Context, userID, taskEventID string) error {
	entry, err := s.Entries.GetByTaskEventID(ctx, userID, taskEventID)
	if err != nil {
		if repository.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get calendar entry: %w", err)
	}
	if entry.Status != models.CalendarStatusScheduled {
		return nil
	}

	if p, ok := s.Providers[entry.Provider]; ok {
		conn := s.connectionTo(userID, entry.Provider, p, nil)
		conn.calendarID = entry.CalendarID
		if delErr := conn.delete(ctx, entry.ExternalEventID); delErr != nil {
			util.Log(ctx).WithError(delErr).Warn("failed to delete calendar event")
		}
	}

	entry.Status = models.CalendarStatusCancelled
	if _, updateErr := s.Entries.Update(ctx, entry, "status"); updateErr != nil {
		return fmt.Errorf("update calendar entry: %w", updateErr)
	}
	return nil
}

// ListUpcoming returns the user's scheduled entries.
func (s *CalendarService) ListUpcoming(ctx context.Context, userID string, limit int) ([]*models.CalendarEntry, error) {
	return s.Entries.ListUpcomingByUser(ctx, userID, s.Now(), limit)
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

// delete removes an event that Overdo created.
func (c *connection) delete(ctx context.Context, externalID string) error {
	return c.call(ctx, func(ctx context.Context, tokens *calendar.OAuthTokens) error {
		return c.provider.DeleteEvent(ctx, tokens, c.calendarID, externalID)
	})
}

// firstFreeSlot finds the first slot of the given duration inside the user's
// working hours that does not collide with a busy period.
func (c *connection) firstFreeSlot(ctx context.Context, duration time.Duration) (calendar.TimeSlot, error) {
	windows, err := WorkingWindows(c.prefs, c.service.Now(), c.service.SearchDays)
	if err != nil {
		return calendar.TimeSlot{}, err
	}
	if len(windows) == 0 {
		return calendar.TimeSlot{}, errors.New("no working hours configured")
	}
	var busy []calendar.TimeSlot
	err = c.call(ctx, func(ctx context.Context, tokens *calendar.OAuthTokens) error {
		var busyErr error
		busy, busyErr = c.provider.BusyPeriods(ctx, tokens, c.calendarID, windows[0].Start, windows[len(windows)-1].End)
		return busyErr
	})
	if err != nil {
		return calendar.TimeSlot{}, fmt.Errorf("read busy periods: %w", err)
	}
	slot, found := calendar.FirstFreeSlot(windows, busy, duration)
	if !found {
		return calendar.TimeSlot{}, fmt.Errorf("no free %d minutes in the next %d days",
			int(duration.Minutes()), c.service.SearchDays)
	}
	return slot, nil
}
