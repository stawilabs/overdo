package models

import (
	"time"

	"github.com/pitabwire/frame/v3/data"
)

// CalendarStartToken is a link with which a person connects a calendar.
type CalendarStartToken struct {
	data.BaseModel `gorm:"embedded"`

	// TokenHash is the SHA-256 of the token in the link, which is not kept.
	TokenHash string           `gorm:"column:token_hash;not null"`
	UserID    string           `gorm:"column:user_id;not null"`
	Provider  CalendarProvider `gorm:"column:provider;not null"`
	ExpiresAt time.Time        `gorm:"column:expires_at;not null"`
	UsedAt    *time.Time       `gorm:"column:used_at"`
}

// TableName returns the database table name.
func (CalendarStartToken) TableName() string {
	return "calendar_start_tokens"
}
