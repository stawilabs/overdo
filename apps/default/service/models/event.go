package models

import (
	"encoding/json"
	"time"

	"github.com/pitabwire/frame/v3/data"
)

// Event type constants.
const (
	// Goal events.
	EventGoalCreated   = "goal.created"
	EventGoalUpdated   = "goal.updated"
	EventGoalPaused    = "goal.paused"
	EventGoalResumed   = "goal.resumed"
	EventGoalCompleted = "goal.completed"
	EventGoalAbandoned = "goal.abandoned"

	// Task events.
	EventTaskProposed  = "task.proposed"
	EventTaskAccepted  = "task.accepted"
	EventTaskRejected  = "task.rejected"
	EventTaskCompleted = "task.completed"
	EventTaskSkipped   = "task.skipped"

	// Session events.
	EventSessionStarted   = "session.started"
	EventSessionCompleted = "session.completed"
	EventSessionCancelled = "session.cancelled"

	// Blocker events.
	EventBlockedReported = "blocked.reported"
	EventBlockedResolved = "blocked.resolved"

	// Calendar events.
	EventCalendarCreated    = "calendar.event_created"
	EventCalendarUpdated    = "calendar.event_updated"
	EventCalendarDeleted    = "calendar.event_deleted"
	EventCalendarSyncFailed = "calendar.sync_failed"

	// Review events.
	EventReviewStarted             = "review.started"
	EventReviewCompleted           = "review.completed"
	EventReviewImprovementProposed = "review.improvement_proposed"

	EventEncouragementGenerated = "coach.encouragement_generated"
	EventLLMFailed              = "coach.llm_failed"
)

// Event represents a domain event in the append-only event store.
type Event struct {
	data.BaseModel `gorm:"embedded"`

	UserID  string          `gorm:"column:user_id;not null"`
	GoalID  string          `gorm:"column:goal_id"`
	Type    string          `gorm:"column:type;not null"`
	Payload json.RawMessage `gorm:"column:payload;type:jsonb;not null;default:'{}'"`
	Seq     int64           `gorm:"column:seq;not null"`
	// IdempotencyKey is set for events appended under a conversation turn key.
	IdempotencyKey *string `gorm:"column:idempotency_key"`
}

// TableName returns the database table name.
func (Event) TableName() string {
	return "events"
}

// TaskProposedPayload is the payload for task.proposed events.
type TaskProposedPayload struct {
	Description      string `json:"description"`
	EstimatedMinutes int    `json:"estimated_minutes"`
	Rationale        string `json:"rationale"`
}

// TaskAcceptedPayload is the payload for task.accepted events.
type TaskAcceptedPayload struct {
	DurationMinutes int    `json:"duration_minutes"`
	TaskEventID     string `json:"task_event_id,omitempty"`
	// ScheduledAt is the time the user agreed to do the task, when they gave one.
	ScheduledAt *time.Time `json:"scheduled_at,omitempty"`
}

// SessionCompletedPayload is the payload for session.completed events.
type SessionCompletedPayload struct {
	DurationMinutes int    `json:"duration_minutes"`
	TaskEventID     string `json:"task_event_id,omitempty"`
	Notes           string `json:"notes,omitempty"`
}

// TaskCompletedPayload is the payload for task.completed events.
type TaskCompletedPayload struct {
	Notes         string `json:"notes,omitempty"`
	ActualMinutes int    `json:"actual_minutes,omitempty"`
	TaskEventID   string `json:"task_event_id,omitempty"`
}

// BlockedReportedPayload is the payload for blocked.reported events.
type BlockedReportedPayload struct {
	Description string `json:"description"`
	Category    string `json:"category,omitempty"`
}

// CalendarCreatedPayload is the payload for calendar.event_created events.
type CalendarCreatedPayload struct {
	Provider    string `json:"provider"`
	ExternalID  string `json:"external_id"`
	TaskEventID string `json:"task_event_id,omitempty"`
	StartsAt    string `json:"starts_at"`
	EndsAt      string `json:"ends_at"`
}

// CalendarSyncFailedPayload is the payload for calendar.sync_failed events.
type CalendarSyncFailedPayload struct {
	TaskEventID string `json:"task_event_id"`
	// Reason is one of the Reason values.
	Reason string `json:"reason"`
	// NextSlot is the next time that is free, when there is one.
	NextSlot *time.Time `json:"next_slot,omitempty"`
}

// ReviewCompletedPayload is the payload for review.completed events.
type ReviewCompletedPayload struct {
	WhatWentWell string `json:"what_went_well"`
	WhatWasHard  string `json:"what_was_hard"`
	WhatToChange string `json:"what_to_change"`
	Confidence   int    `json:"confidence"`
}

// ReviewImprovementPayload is the payload for review.improvement_proposed events.
type ReviewImprovementPayload struct {
	ProcessChange    string `json:"process_change"`
	NextAction       string `json:"next_action"`
	EstimatedMinutes int    `json:"estimated_minutes"`
}
