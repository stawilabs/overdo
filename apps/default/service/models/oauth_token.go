package models

import (
	"time"

	"github.com/pitabwire/frame/v2/data"
)

// OAuthToken stores encrypted calendar provider OAuth tokens.
type OAuthToken struct {
	data.BaseModel `gorm:"embedded"`

	UserID       string           `gorm:"column:user_id;not null"`
	Provider     CalendarProvider `gorm:"column:provider;not null"`
	AccessToken  string           `gorm:"column:access_token;not null"`
	RefreshToken string           `gorm:"column:refresh_token;not null"`
	TokenType    string           `gorm:"column:token_type;not null;default:Bearer"`
	ExpiresAt    time.Time        `gorm:"column:expires_at;not null"`
	Scopes       string           `gorm:"column:scopes;not null;default:''"`
}

// TableName returns the database table name.
func (OAuthToken) TableName() string {
	return "oauth_tokens"
}
