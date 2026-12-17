package models

import (
	"github.com/pitabwire/frame/v2/data"
)

// ReviewFrequency determines when reviews are triggered.
type ReviewFrequency string

const (
	ReviewFrequencyWeekly         ReviewFrequency = "weekly"
	ReviewFrequencyAfterNSessions ReviewFrequency = "after_n_sessions"
	ReviewFrequencyManual         ReviewFrequency = "manual"
)

// UserPreferences stores per-user scheduling and review configuration.
type UserPreferences struct {
	data.BaseModel `gorm:"embedded"`

	UserID             string          `gorm:"column:user_id;not null;uniqueIndex"`
	Timezone           string          `gorm:"column:timezone;not null;default:UTC"`
	WorkingHoursStart  string          `gorm:"column:working_hours_start;not null;default:09:00"`
	WorkingHoursEnd    string          `gorm:"column:working_hours_end;not null;default:17:00"`
	WorkingDays        data.JSONMap    `gorm:"column:working_days;type:jsonb;not null;default:'[1,2,3,4,5]'"`
	CalendarProvider   string          `gorm:"column:calendar_provider;not null;default:''"`
	CalendarID         string          `gorm:"column:calendar_id;not null;default:''"`
	ReviewFrequency    ReviewFrequency `gorm:"column:review_frequency;not null;default:weekly"`
	ReviewSessionCount int             `gorm:"column:review_session_count;not null;default:5"`
}

// TableName returns the database table name.
func (UserPreferences) TableName() string {
	return "user_preferences"
}
