package models

import (
	"github.com/pitabwire/frame/v2/data"
)

// GoalStatus represents the lifecycle state of a goal.
type GoalStatus string

const (
	GoalStatusActive    GoalStatus = "active"
	GoalStatusPaused    GoalStatus = "paused"
	GoalStatusCompleted GoalStatus = "completed"
	GoalStatusAbandoned GoalStatus = "abandoned"
)

// Goal represents a user's goal.
type Goal struct {
	data.BaseModel `gorm:"embedded"`

	UserID      string     `gorm:"column:user_id;not null"`
	Title       string     `gorm:"column:title;not null"`
	Description string     `gorm:"column:description;not null;default:''"`
	Status      GoalStatus `gorm:"column:status;not null;default:active"`
}

// TableName returns the database table name.
func (Goal) TableName() string {
	return "goals"
}
