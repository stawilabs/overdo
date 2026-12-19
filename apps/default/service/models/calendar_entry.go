package models

import (
	"time"

	"github.com/pitabwire/frame/v3/data"
)

// CalendarEntryStatus represents the state of a calendar entry.
type CalendarEntryStatus string

const (
	// CalendarStatusBooking means the event is yet to be created, or may have been.
	CalendarStatusBooking   CalendarEntryStatus = "booking"
	CalendarStatusScheduled CalendarEntryStatus = "scheduled"
	// CalendarStatusFailed means there is no event, for the entry's reason.
	CalendarStatusFailed    CalendarEntryStatus = "failed"
	CalendarStatusCompleted CalendarEntryStatus = "completed"
	CalendarStatusCancelled CalendarEntryStatus = "cancelled"
)

// CalendarProvider identifies the calendar service.
type CalendarProvider string

const (
	CalendarProviderGoogle    CalendarProvider = "google"
	CalendarProviderMicrosoft CalendarProvider = "microsoft"
)

// Why an agreed time was not booked.
const (
	ReasonSlotTaken    = "slot_taken"
	ReasonDayFull      = "day_full"
	ReasonOutsideHours = "outside_hours"
	ReasonDisconnected = "disconnected"  // the provider ended the connection
	ReasonNotConnected = "not_connected" // the person ended the connection
	ReasonRemoved      = "removed"       // the person deleted the event
	ReasonUnusable     = "unusable"      // the provider refuses the calendar or the request
	ReasonNotRemoved   = "not_removed"   // the provider refuses to remove an event
	ReasonTooLate      = "too_late"      // the time passed before it could be booked
)

// CalendarEntry is the event for an accepted step, from before it is created.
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
	// AcceptedEventID is the acceptance the event is for. Accepting the step for
	// another time is another one.
	AcceptedEventID string `gorm:"column:accepted_event_id;not null;default:''"`
	// Reason is why a failed entry has no event, and NextSlot what is free instead.
	Reason   string     `gorm:"column:reason;not null;default:''"`
	NextSlot *time.Time `gorm:"column:next_slot"`
	// SettledAt is when the person knew how it went; nil means they may not yet.
	SettledAt *time.Time `gorm:"column:settled_at"`
}

// Live reports whether the entry has, or may have, an event in the calendar.
func (e CalendarEntry) Live() bool {
	return e.Status == CalendarStatusBooking || e.Status == CalendarStatusScheduled
}

// TableName returns the database table name.
func (CalendarEntry) TableName() string {
	return "calendar_entries"
}
