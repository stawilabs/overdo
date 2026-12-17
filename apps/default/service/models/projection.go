package models

import (
	"time"

	"github.com/pitabwire/frame/v3/data"
)

// ProgressProjection holds the progress read model for a goal.
type ProgressProjection struct {
	data.BaseModel `gorm:"embedded"`

	GoalID         string     `gorm:"column:goal_id;not null;uniqueIndex"`
	CompletedTasks int        `gorm:"column:completed_tasks;not null;default:0"`
	OpenTasks      int        `gorm:"column:open_tasks;not null;default:0"`
	TotalTasks     int        `gorm:"column:total_tasks;not null;default:0"`
	MilestonesDone int        `gorm:"column:milestones_done;not null;default:0"`
	LastActivityAt *time.Time `gorm:"column:last_activity_at"`
	LastEventID    string     `gorm:"column:last_event_id;not null;default:''"`
	LastSeq        int64      `gorm:"column:last_seq;not null;default:0"`
}

// TableName returns the database table name.
func (ProgressProjection) TableName() string {
	return "progress_projections"
}

// EffortProjection holds the effort read model for a goal.
type EffortProjection struct {
	data.BaseModel `gorm:"embedded"`

	GoalID           string       `gorm:"column:goal_id;not null;uniqueIndex"`
	TotalTimeSpent   int          `gorm:"column:total_time_spent;not null;default:0"`
	WorkSessions     int          `gorm:"column:work_sessions;not null;default:0"`
	ActiveDays       int          `gorm:"column:active_days;not null;default:0"`
	RetryCount       int          `gorm:"column:retry_count;not null;default:0"`
	LastSessionAt    *time.Time   `gorm:"column:last_session_at"`
	ActiveDaysBitmap data.JSONMap `gorm:"column:active_days_bitmap;type:jsonb;not null;default:'[]'"`
	LastEventID      string       `gorm:"column:last_event_id;not null;default:''"`
	LastSeq          int64        `gorm:"column:last_seq;not null;default:0"`
}

// TableName returns the database table name.
func (EffortProjection) TableName() string {
	return "effort_projections"
}

// DerivedSignals are computed at read time, not stored.
type DerivedSignals struct {
	EffortLevel  string  `json:"effort_level"`
	ProgressRate float64 `json:"progress_rate"`
	Stuck        bool    `json:"stuck"`
	Momentum     string  `json:"momentum"`
}
