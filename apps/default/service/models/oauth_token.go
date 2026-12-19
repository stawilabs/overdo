package models

import (
	"time"

	"github.com/pitabwire/frame/v3/data"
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
	// Status is one of the Connection statuses. Only an active one has tokens.
	Status string `gorm:"column:status;not null;default:active"`
	// NextAllowedAt is when the provider may next be called for this connection.
	NextAllowedAt time.Time `gorm:"column:next_allowed_at;not null;default:'1970-01-01 00:00:00+00'"`

	// PendingConnectID is the attempt to connect that may still store its tokens.
	PendingConnectID string `gorm:"column:pending_connect_id;not null;default:''"`
	// ConnectID is the attempt that the stored tokens came from.
	ConnectID string `gorm:"column:connect_id;not null;default:''"`
	// ConnectedAt is when they were stored; 1970 for those from before it was kept.
	ConnectedAt time.Time `gorm:"column:connected_at;not null;default:'1970-01-01 00:00:00+00'"`
}

// The statuses of a calendar connection.
const (
	ConnectionActive       = "active"
	ConnectionConnecting   = "connecting"   // no tokens yet
	ConnectionRevoked      = "revoked"      // the provider refuses the tokens; they are gone
	ConnectionDisconnected = "disconnected" // the person ended it; the tokens are gone
)

// TableName returns the database table name.
func (OAuthToken) TableName() string {
	return "oauth_tokens"
}
