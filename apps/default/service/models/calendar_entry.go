package models

import (
	"time"

	"github.com/pitabwire/frame/v3/data"
)

// CalendarEntryStatus represents the state of a calendar entry.
type CalendarEntryStatus string

const (
	CalendarStatusScheduled CalendarEntryStatus = "scheduled"
	CalendarStatusCompleted CalendarEntryStatus = "completed"
	CalendarStatusCancelled CalendarEntryStatus = "cancelled"
)

// CalendarProvider identifies the calendar service.
type CalendarProvider string

const (
	CalendarProviderGoogle    CalendarProvider = "google"
	CalendarProviderMicrosoft CalendarProvider = "microsoft"
)

// CalendarEntry references an external calendar event.
type CalendarEntry struct {
	data.BaseModel `gorm:"embedded"`

	UserID          string              `gorm:"column:user_id;not null"`
	GoalID          string              `gorm:"column:goal_id;not null"`
	TaskEventID     string              `gorm:"column:task_event_id;not null"`
	Provider        CalendarProvider    `gorm:"column:provider;not null"`
	ExternalEventID string              `gorm:"column:external_event_id;not null"`
	CalendarID      string              `gorm:"column:calendar_id;not null;default:''"`
	StartsAt        time.Time           `gorm:"column:starts_at;not null"`
	EndsAt          time.Time           `gorm:"column:ends_at;not null"`
	Status          CalendarEntryStatus `gorm:"column:status;not null;default:scheduled"`
}

// TableName returns the database table name.
func (CalendarEntry) TableName() string {
	return "calendar_entries"
}
