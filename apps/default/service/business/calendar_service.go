package business

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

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
	// suggestPatience is how long a person waits for a suggestion.
	suggestPatience = 2 * time.Second
)

// CalendarDeps is what the calendar service works with.
type CalendarDeps struct {
	Entries     repository.CalendarEntryRepository
	Connections repository.OAuthTokenRepository
	Preferences repository.UserPreferencesRepository
	Goals       repository.GoalRepository
	Events      repository.EventRepository
	// Queue carries the work that Sync does, and Work keeps where it is.
	Queue QueuePublisher
	Work  repository.CalendarWorkRepository
	// NoTimers means that there are no conversations, so neither timers that bring back
	// work that waits, nor maintenance: that work stays on the queue.
	NoTimers  bool
	Providers map[models.CalendarProvider]calendar.Provider
	// EncryptionKey seals the stored tokens.
	EncryptionKey []byte
	StateSigner   *OAuthStateSigner
	// PublicURL is where browsers reach the pages that connect a calendar, and
	// StartTokens keeps the links to them. Without a PublicURL there are no links.
	PublicURL   string
	StartTokens repository.CalendarStartTokenRepository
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
	return p.GetAuthURL(state, ""), nil
}

// SuggestSlot returns the first time that is free for so many minutes in the
// person's calendar and working hours, or nil when none is connected. It is for
// someone who waits for an answer, and gives up after a short time.
func (s *CalendarService) SuggestSlot(ctx context.Context, userID string, minutes int) (*time.Time, error) {
	conn, err := s.connection(ctx, userID)
	if errors.Is(err, ErrCalendarNotConnected) {
		return nil, nil //nolint:nilnil // nothing to suggest is a normal answer
	}
	if err != nil {
		return nil, err
	}
	// Only what comes after the gate is bounded, so that it can be released.
	bounded, cancel := context.WithTimeout(conn.gated(ctx), suggestPatience)
	defer cancel()
	free, err := conn.freeTime(bounded, nil)
	if err != nil {
		return nil, err
	}
	slot, ok, err := free.next(bounded, time.Duration(minutes)*time.Minute)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNoFreeSlot
	}
	return &slot.Start, nil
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
// when it still ends in the window, or else when the next one opens, but not while
// something in busy goes on. It reports false when their preferences leave no working
// window in the coming week.
func NextWindowStart(
	prefs *models.UserPreferences,
	now time.Time,
	length time.Duration,
	busy []calendar.TimeSlot,
) (time.Time, bool) {
	windows, err := WorkingWindows(prefs, now, daysPerWeek)
	if err != nil {
		return time.Time{}, false
	}
	hour, minute, err := parseClock(prefs.WorkingHoursStart)
	if err != nil {
		return time.Time{}, false
	}
	for _, w := range windows {
		if slot, ok := calendar.FirstFreeSlot([]calendar.TimeSlot{w}, busy, length); ok {
			return slot.Start, true
		}
		// No window is longer than one from its opening, so that will do for any block.
		opening := w.Start.Hour() == hour && w.Start.Minute() == minute
		taken := slices.ContainsFunc(busy, func(b calendar.TimeSlot) bool {
			return b.Start.Before(w.Start.Add(length)) && b.End.After(w.Start)
		})
		if opening && !taken {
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

// inWorkingHours reports whether block lies within the working hours of its day.
func inWorkingHours(prefs *models.UserPreferences, block calendar.TimeSlot) bool {
	windows, err := WorkingWindows(prefs, block.Start.AddDate(0, 0, -1), 1)
	return err == nil && slices.ContainsFunc(windows, func(w calendar.TimeSlot) bool {
		return !block.Start.Before(w.Start) && !block.End.After(w.End)
	})
}

// freeTime is what a person's calendar and working hours have room for.
type freeTime struct {
	conn    *connection
	search  calendar.TimeSlot   // the days to look for a time in
	windows []calendar.TimeSlot // of days that are not full
	own     []calendar.TimeSlot // Overdo's events; one may be about to be created
	busy    []calendar.TimeSlot // of the search, once it was looked up
	known   bool                // whether busy was
	loc     *time.Location
	events  map[string]int // Overdo's own, by day
}

// freeTime prepares to look at the coming days, and at the time of entry if there
// is one, which is not counted itself. The provider is only asked by at and next.
func (c *connection) freeTime(ctx context.Context, entry *models.CalendarEntry) (*freeTime, error) {
	now := c.service.Now()
	windows, err := WorkingWindows(c.prefs, now, c.service.SearchDays)
	if err != nil {
		return nil, err
	}
	loc, err := time.LoadLocation(c.prefs.Timezone)
	if err != nil {
		return nil, fmt.Errorf("load timezone %q: %w", c.prefs.Timezone, err)
	}
	free := &freeTime{
		conn: c, loc: loc, events: map[string]int{},
		search: calendar.TimeSlot{Start: now, End: now.AddDate(0, 0, c.service.SearchDays+1)},
	}
	to := free.search.End
	if entry != nil && entry.EndsAt.After(to) {
		to = entry.EndsAt
	}
	// Whole days, as a full one counts what is already over.
	live, err := c.service.Entries.ListLive(ctx, c.userID, now.AddDate(0, 0, -1), to.AddDate(0, 0, 1))
	if err != nil {
		return nil, err
	}
	for _, e := range live {
		if entry == nil || e.GetID() != entry.GetID() {
			free.events[free.day(e.StartsAt)]++
			free.own = append(free.own, calendar.TimeSlot{Start: e.StartsAt, End: e.EndsAt})
		}
	}
	for _, w := range windows {
		if !free.full(w.Start) {
			free.windows = append(free.windows, w)
		}
	}
	return free, nil
}

func (f *freeTime) day(t time.Time) string { return t.In(f.loc).Format(time.DateOnly) }

// full reports whether the day of t has as many of Overdo's events as it may.
func (f *freeTime) full(t time.Time) bool { return f.events[f.day(t)] >= maxDailyEvents }

// lookUp asks the provider what is busy in span.
func (f *freeTime) lookUp(ctx context.Context, span calendar.TimeSlot) ([]calendar.TimeSlot, error) {
	var busy []calendar.TimeSlot
	err := f.conn.call(ctx, func(ctx context.Context, tokens *calendar.OAuthTokens) error {
		var err error
		busy, err = f.conn.provider.BusyPeriods(ctx, tokens, f.conn.calendarID, span.Start, span.End)
		return err
	})
	return busy, err
}

// searched looks up the days to search, once.
func (f *freeTime) searched(ctx context.Context) ([]calendar.TimeSlot, error) {
	if !f.known {
		busy, err := f.lookUp(ctx, f.search)
		if err != nil {
			return nil, err
		}
		f.busy, f.known = busy, true
	}
	return f.busy, nil
}

// at reports whether nothing else is at the time of block. A block after the days
// to search is looked up by itself, so that the range stays small.
func (f *freeTime) at(ctx context.Context, block calendar.TimeSlot) (bool, error) {
	taken := func(b calendar.TimeSlot) bool { return b.Start.Before(block.End) && b.End.After(block.Start) }
	if slices.ContainsFunc(f.own, taken) {
		return false, nil
	}
	var busy []calendar.TimeSlot
	var err error
	if block.End.After(f.search.End) {
		busy, err = f.lookUp(ctx, block)
	} else {
		busy, err = f.searched(ctx)
	}
	return err == nil && !slices.ContainsFunc(busy, taken), err
}

// next returns the first time that is free for so long.
func (f *freeTime) next(ctx context.Context, length time.Duration) (calendar.TimeSlot, bool, error) {
	busy, err := f.searched(ctx)
	if err != nil {
		return calendar.TimeSlot{}, false, err
	}
	slot, ok := calendar.FirstFreeSlot(f.windows, slices.Concat(busy, f.own), length)
	return slot, ok, nil
}
