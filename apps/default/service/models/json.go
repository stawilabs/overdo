package models

import (
	"encoding/json"
	"time"
)

// The API shapes below are snake_case and leave out the tenancy and audit
// columns of the embedded data.BaseModel.

// MarshalJSON is the goal's API shape.
func (g Goal) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ID          string     `json:"id"`
		Title       string     `json:"title"`
		Description string     `json:"description"`
		Status      GoalStatus `json:"status"`
		CreatedAt   time.Time  `json:"created_at"`
		UpdatedAt   time.Time  `json:"updated_at"`
	}{g.ID, g.Title, g.Description, g.Status, g.CreatedAt, g.ModifiedAt})
}

// MarshalJSON is the event's API shape.
func (e Event) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ID        string          `json:"id"`
		GoalID    string          `json:"goal_id"`
		Type      string          `json:"type"`
		Seq       int64           `json:"seq"`
		Payload   json.RawMessage `json:"payload"`
		CreatedAt time.Time       `json:"created_at"`
	}{e.ID, e.GoalID, e.Type, e.Seq, e.Payload, e.CreatedAt})
}

// MarshalJSON is the preferences' API shape.
func (p UserPreferences) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Timezone           string          `json:"timezone"`
		WorkingHoursStart  string          `json:"working_hours_start"`
		WorkingHoursEnd    string          `json:"working_hours_end"`
		WorkingDays        []int           `json:"working_days"`
		CalendarProvider   string          `json:"calendar_provider"`
		CalendarID         string          `json:"calendar_id"`
		ReviewFrequency    ReviewFrequency `json:"review_frequency"`
		ReviewSessionCount int             `json:"review_session_count"`
	}{
		p.Timezone, p.WorkingHoursStart, p.WorkingHoursEnd, p.WorkingDays,
		p.CalendarProvider, p.CalendarID, p.ReviewFrequency, p.ReviewSessionCount,
	})
}

// MarshalJSON is the calendar entry's API shape.
func (c CalendarEntry) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ID          string              `json:"id"`
		GoalID      string              `json:"goal_id"`
		TaskEventID string              `json:"task_event_id"`
		Provider    CalendarProvider    `json:"provider"`
		StartsAt    time.Time           `json:"starts_at"`
		EndsAt      time.Time           `json:"ends_at"`
		Status      CalendarEntryStatus `json:"status"`
	}{c.ID, c.GoalID, c.TaskEventID, c.Provider, c.StartsAt, c.EndsAt, c.Status})
}
