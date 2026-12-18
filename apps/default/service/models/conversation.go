package models

import (
	"time"

	"github.com/pitabwire/frame/v3/data"
	"gorm.io/datatypes"
)

// Conversation statuses.
const (
	ConversationActive  = "active"
	ConversationStopped = "stopped"
)

// Turn statuses.
const (
	TurnReceived = "received"
	TurnApplied  = "applied"
	TurnReplied  = "replied"
	TurnDropped  = "dropped"
	TurnDeferred = "deferred"
	// TurnRefused is an applied turn whose reply can never be delivered.
	TurnRefused = "refused"
)

// Conversation is the one chat a user has with Overdo.
type Conversation struct {
	data.BaseModel `gorm:"embedded"`

	UserID           string     `gorm:"column:user_id;not null;uniqueIndex"`
	Channel          string     `gorm:"column:channel;not null;default:''"`
	Status           string     `gorm:"column:status;not null;default:active"`
	PausedUntil      *time.Time `gorm:"column:paused_until"`
	WelcomeMessageID string     `gorm:"column:welcome_message_id;not null;default:''"`
	// WelcomeSentAt is set once the welcome was handed to notification; until
	// then every start retries it under WelcomeMessageID.
	WelcomeSentAt *time.Time `gorm:"column:welcome_sent_at"`
	// TimezoneSet records that the person chose their timezone (UTC included).
	TimezoneSet bool `gorm:"column:timezone_set;not null;default:false"`
	// CheckinsPlannedAt is set once check-ins were planned for the goals the person
	// had before the conversation.
	CheckinsPlannedAt *time.Time `gorm:"column:checkins_planned_at"`
	// SlowdownAt and SlowdownMessageID record the last "you're sending a lot"
	// reply and the inbound message it answered, so a window has only one.
	SlowdownAt        *time.Time `gorm:"column:slowdown_at"`
	SlowdownMessageID string     `gorm:"column:slowdown_message_id;not null;default:''"`
}

// TableName returns the database table name.
func (Conversation) TableName() string { return "conversations" }

// Turn is one inbound message and what Overdo did with it. MessageID is the
// notification id, so a redelivered message finds its turn instead of making another.
type Turn struct {
	data.BaseModel `gorm:"embedded"`

	// Seq is the order in which the database saw the turns. Ids do not give it:
	// those of two replicas in the same second sort either way.
	Seq         int64     `gorm:"column:seq;default:(-)"`
	MessageID   string    `gorm:"column:message_id;not null;uniqueIndex"`
	UserID      string    `gorm:"column:user_id;not null;index:conversation_turns_user_created_idx,priority:1"`
	Channel     string    `gorm:"column:channel;not null;default:''"`
	Status      string    `gorm:"column:status;not null;default:received"`
	LeasedUntil time.Time `gorm:"column:leased_until;not null"`
	Intent      string    `gorm:"column:intent;not null;default:''"`
	// Plan is what the message was understood to ask for, stored before it is
	// applied so that a redelivery applies the same thing. Nil until then.
	Plan           datatypes.JSON `gorm:"column:plan;type:jsonb"`
	ReplyMessageID string         `gorm:"column:reply_message_id;not null;default:''"`
	ReplyText      string         `gorm:"column:reply_text;not null;default:''"`
}

// TableName returns the database table name.
func (Turn) TableName() string { return "conversation_turns" }

// ConversationState is the coach's working memory for a conversation. The
// embedded BaseModel.Version is its optimistic-concurrency version: a save
// succeeds only against the version it read.
type ConversationState struct {
	data.BaseModel `gorm:"embedded"`

	UserID      string `gorm:"column:user_id;not null;uniqueIndex"`
	FocusGoalID string `gorm:"column:focus_goal_id;not null;default:''"`
	Awaiting    string `gorm:"column:awaiting;not null;default:''"`
	// OfferedTaskID is the step of the focus goal that was put to the person,
	// and OfferedAt the time suggested with it: a "yes" accepts exactly these.
	OfferedTaskID string         `gorm:"column:offered_task_id;not null;default:''"`
	OfferedAt     *time.Time     `gorm:"column:offered_at"`
	Turns         datatypes.JSON `gorm:"column:turns;type:jsonb;not null;default:'[]'"`
	// ClaimedBy is the message being worked on for this person. Until
	// ClaimedUntil no other message may be.
	ClaimedBy    string    `gorm:"column:claimed_by;not null;default:''"`
	ClaimedUntil time.Time `gorm:"column:claimed_until;not null"`
}

// TableName returns the database table name.
func (ConversationState) TableName() string { return "conversation_states" }

// LLMUsage is what a user used up on one day: LLM calls on that UTC date, and
// check-ins on that date where the user is.
type LLMUsage struct {
	data.BaseModel `gorm:"embedded"`

	UserID string    `gorm:"column:user_id;not null;uniqueIndex:llm_usage_user_day_uq,priority:1"`
	Day    time.Time `gorm:"column:day;type:date;not null;uniqueIndex:llm_usage_user_day_uq,priority:2"`
	Calls  int       `gorm:"column:calls;not null;default:0"`
	// CheckinClaims names the check-ins of the day, as "<id>:<version>" with
	// spaces between them.
	CheckinClaims string `gorm:"column:checkin_claims;not null;default:''"`
}

// TableName returns the database table name.
func (LLMUsage) TableName() string { return "llm_usage" }
