package models

import (
	"time"

	"github.com/pitabwire/frame/v3/data"
)

// PendingPlan marks a goal that something happened to and whose check-ins have
// yet to be planned for it. It is stored with the event and goes once they are,
// so there are only as many as there are goals being planned, or that failed.
type PendingPlan struct {
	data.BaseModel `gorm:"embedded"`

	GoalID string `gorm:"column:goal_id;not null;uniqueIndex:pending_plans_goal_uq"`
	// EventID is the latest such event. Who planned for an earlier one sees by it
	// that there is more to do.
	EventID   string    `gorm:"column:event_id;not null"`
	PendingAt time.Time `gorm:"column:pending_at;not null"`
}

// TableName returns the database table name.
func (PendingPlan) TableName() string { return "pending_plans" }
