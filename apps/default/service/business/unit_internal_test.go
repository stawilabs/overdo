package business

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/models"
)

func ev(seq int64, typ, payload string, at time.Time) *models.Event {
	e := &models.Event{Type: typ, Seq: seq, Payload: []byte(payload)}
	e.ID = typ + string(rune('a'+seq))
	e.CreatedAt = at
	return e
}

func TestBuildProjectionsOneActionAtATime(t *testing.T) {
	day1 := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	day2 := day1.Add(24 * time.Hour)
	events := []*models.Event{
		ev(1, models.EventGoalCreated, `{}`, day1),
		ev(2, models.EventTaskProposed, `{"estimated_minutes":30}`, day1),
		ev(3, models.EventTaskProposed, `{"estimated_minutes":20}`, day1), // replaces the open one
		ev(4, models.EventTaskAccepted, `{}`, day1),
		ev(5, models.EventSessionCompleted, `{"duration_minutes":25}`, day1),
		ev(6, models.EventTaskCompleted, `{}`, day1),
		ev(7, models.EventTaskProposed, `{}`, day2),
		ev(8, models.EventTaskRejected, `{}`, day2),
		ev(9, models.EventSessionCompleted, `{"duration_minutes":-5}`, day2),
		ev(10, models.EventBlockedReported, `{}`, day2),
	}

	progress, effort := BuildProjections("g", events)
	require.Equal(t, 1, progress.TotalTasks)
	require.Equal(t, 1, progress.CompletedTasks)
	require.Equal(t, 0, progress.OpenTasks)
	require.Equal(t, int64(10), progress.LastSeq)
	require.Equal(t, 25, effort.TotalTimeSpent, "negative durations are ignored")
	require.Equal(t, 2, effort.WorkSessions)
	require.Equal(t, 2, effort.ActiveDays)
	require.Equal(t, 1, effort.RetryCount)

	require.Nil(t, CurrentTask(events).Proposal)
	task := CurrentTask(events[:4])
	require.Equal(t, events[2], task.Proposal)
	require.True(t, task.Accepted)
}

func TestComputeSignals(t *testing.T) {
	now := time.Now()
	old := now.Add(-10 * 24 * time.Hour)
	s := computeSignals(&models.ProgressProjection{},
		&models.EffortProjection{TotalTimeSpent: 300, WorkSessions: 5, LastSessionAt: &old}, now)
	require.Equal(t, "high", s.EffortLevel)
	require.True(t, s.Stuck)
	require.Equal(t, "fading", s.Momentum)

	require.Equal(t, "new", computeSignals(&models.ProgressProjection{}, &models.EffortProjection{}, now).Momentum)
}

func TestAPIShapesHideTenancy(t *testing.T) {
	g := models.Goal{Title: "Run", Status: models.GoalStatusActive}
	g.ID, g.TenantID, g.AccessID = "g1", "tenant", "access"
	out, err := json.Marshal(&g)
	require.NoError(t, err)
	require.Contains(t, string(out), `"id":"g1"`)
	require.NotContains(t, string(out), "tenant")
	require.NotContains(t, string(out), "access")
}

func TestOAuthState(t *testing.T) {
	signer := NewOAuthStateSigner([]byte(strings.Repeat("k", 32)), time.Minute)
	state, err := signer.Sign("alice", "google")
	require.NoError(t, err)

	uid, err := signer.Verify(state, "google")
	require.NoError(t, err)
	require.Equal(t, "alice", uid)

	_, err = signer.Verify(state, "microsoft")
	require.ErrorIs(t, err, ErrInvalidState, "bound to the provider")

	_, err = signer.Verify("alice:google", "google")
	require.ErrorIs(t, err, ErrInvalidState, "the old unsigned format is rejected")

	body, sig, _ := strings.Cut(state, ".")
	_, err = signer.Verify(body+"x."+sig, "google")
	require.ErrorIs(t, err, ErrInvalidState, "tampered body")

	other := NewOAuthStateSigner([]byte(strings.Repeat("z", 32)), time.Minute)
	_, err = other.Verify(state, "google")
	require.ErrorIs(t, err, ErrInvalidState, "other key")

	signer.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	_, err = signer.Verify(state, "google")
	require.ErrorIs(t, err, ErrInvalidState, "expired")
}

func TestWorkingWindows(t *testing.T) {
	prefs := &models.UserPreferences{
		Timezone: "Africa/Nairobi", WorkingHoursStart: "09:00:00", WorkingHoursEnd: "17:00",
		WorkingDays: []int{1, 2, 3, 4, 5},
	}
	nairobi, err := time.LoadLocation("Africa/Nairobi")
	require.NoError(t, err)
	// Friday 16:30 local: today's window is too short to start after the lead time.
	now := time.Date(2026, 3, 6, 16, 30, 0, 0, nairobi)

	windows, err := WorkingWindows(prefs, now, 4)
	require.NoError(t, err)
	require.Len(t, windows, 3, "today plus 4 days: Friday remainder, Monday, Tuesday; the weekend is skipped")
	require.Equal(t, time.Date(2026, 3, 6, 16, 45, 0, 0, nairobi), windows[0].Start.In(nairobi))
	require.Equal(t, time.Monday, windows[1].Start.In(nairobi).Weekday())
	require.Equal(t, 9, windows[1].Start.In(nairobi).Hour())
	require.Equal(t, 17, windows[1].End.In(nairobi).Hour())

	prefs.Timezone = "Nowhere/Land"
	_, err = WorkingWindows(prefs, now, 4)
	require.Error(t, err)
}

func TestNextWindowStart(t *testing.T) {
	nairobi, err := time.LoadLocation("Africa/Nairobi")
	require.NoError(t, err)
	prefs := &models.UserPreferences{
		Timezone: "Africa/Nairobi", WorkingHoursStart: "09:00", WorkingHoursEnd: "17:00",
		WorkingDays: []int{1, 2, 3, 4, 5},
	}
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 12, day, hour, minute, 0, 0, nairobi) }

	tests := []struct {
		name      string
		now, want time.Time
		minutes   int
	}{
		{"early on a working day", at(17, 6, 0), at(17, 9, 0), 45},
		{"just before the window", at(17, 8, 50), at(17, 9, 15), 45},
		{"during the window", at(17, 12, 0), at(17, 12, 15), 45},
		{"at the next quarter hour", at(17, 12, 1), at(17, 12, 30), 45},
		{"just fits", at(17, 16, 0), at(17, 16, 15), 45},
		{"no longer fits", at(17, 16, 1), at(18, 9, 0), 45},
		{"longer than a day", at(17, 12, 0), at(18, 9, 0), 600},
		{"in the evening", at(17, 22, 0), at(18, 9, 0), 45},
		{"over the weekend", at(18, 18, 0), at(21, 9, 0), 45},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := NextWindowStart(prefs, tt.now, time.Duration(tt.minutes)*time.Minute, nil)
			require.True(t, ok)
			require.True(t, tt.want.Equal(got), "got %s", got)
		})
	}

	prefs.WorkingDays = nil
	_, ok := NextWindowStart(prefs, at(17, 6, 0), time.Hour, nil)
	require.False(t, ok, "no working days, no suggestion")
}

func TestUndoneStep(t *testing.T) {
	now := time.Now()
	event := func(id, eventType, payload string) *models.Event {
		e := &models.Event{Type: eventType, Payload: []byte(payload)}
		e.ID = id
		return e
	}
	proposed := func(id, step string) *models.Event {
		return event(id, models.EventTaskProposed, `{"description":"`+step+`"}`)
	}
	accepted := func(id string, at time.Time) *models.Event {
		return event("", models.EventTaskAccepted,
			`{"task_event_id":"`+id+`","duration_minutes":30,"scheduled_at":"`+at.Format(time.RFC3339)+`"}`)
	}
	about := func(eventType, id string) *models.Event {
		return event("", eventType, `{"task_event_id":"`+id+`"}`)
	}
	run, walk := proposed("a", "run"), proposed("b", "walk")
	past := accepted("a", now.Add(-time.Hour))

	for name, tt := range map[string]struct {
		events []*models.Event
		want   string
	}{
		"only offered":             {[]*models.Event{run}, ""},
		"its time has passed":      {[]*models.Event{run, past}, "run"},
		"agreed without a time":    {[]*models.Event{run, about(models.EventTaskAccepted, "a")}, "run"},
		"its block is still on":    {[]*models.Event{run, accepted("a", now.Add(-10*time.Minute))}, ""},
		"its block is to come":     {[]*models.Event{run, accepted("a", now.Add(time.Hour))}, ""},
		"done":                     {[]*models.Event{run, past, about(models.EventTaskCompleted, "a")}, ""},
		"another was offered":      {[]*models.Event{run, past, walk}, "run"},
		"that one was turned down": {[]*models.Event{run, past, walk, about(models.EventTaskRejected, "b")}, "run"},
		"that one was done":        {[]*models.Event{run, past, walk, about(models.EventTaskCompleted, "b")}, ""},
		"set aside":                {[]*models.Event{run, past, about(models.EventTaskSkipped, "a")}, ""},
	} {
		t.Run(name, func(t *testing.T) { require.Equal(t, tt.want, undoneStep(tt.events, now)) })
	}
}
