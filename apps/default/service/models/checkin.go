package models

import (
	"time"

	"github.com/pitabwire/frame/v3/data"
)

// Check-in kinds.
const (
	CheckinBlockStart    = "block_start"
	CheckinBlockFollowup = "block_followup"
	CheckinReviewDue     = "review_due"
	CheckinStalled       = "stalled_checkin"
	CheckinResumeGoal    = "resume_goal"
	// CheckinCalendar is work on a calendar that waits to be done. Nothing is said.
	CheckinCalendar = "calendar"
)

// Slots of calendar work, which say what its GoalID is the id of.
const (
	CalendarSlotGoal = "goal"
	CalendarSlotLink = "link"
)

// Check-in statuses.
const (
	CheckinScheduled = "scheduled"
	CheckinSent      = "sent"
	CheckinCancelled = "cancelled"
	// CheckinMissed is a block start that came too late to be said.
	CheckinMissed = "missed"

	// CheckinQueued and CheckinWorking are for calendar work: its message is on the
	// queue, or is being worked on. It is cancelled once it is done.
	CheckinQueued  = "queued"
	CheckinWorking = "working"
)

// Ingest statuses: whether Trustage has the timer of a check-in's version.
const (
	IngestPending = "pending"
	IngestDone    = "done"
	// IngestMore is for calendar work that a worker is at: there is more to do.
	IngestMore = "more"
)

// Checkin is one thing Overdo plans to say to a person first. The embedded
// BaseModel.Version counts how often it was scheduled: each version has its own
// timer, and only the current one may fire.
type Checkin struct {
	data.BaseModel `gorm:"embedded"`

	UserID string `gorm:"column:user_id;not null;uniqueIndex:checkins_user_goal_kind_slot_uq,priority:1"`
	GoalID string `gorm:"column:goal_id;not null;uniqueIndex:checkins_user_goal_kind_slot_uq,priority:2"`
	Kind   string `gorm:"column:kind;not null;uniqueIndex:checkins_user_goal_kind_slot_uq,priority:3"`
	// SlotKey tells check-ins of one kind apart: the task of a work block.
	SlotKey string `gorm:"column:slot_key;not null;default:'';uniqueIndex:checkins_user_goal_kind_slot_uq,priority:4"`
	// AgreedAt is the time the check-in is for, such as the start of a block.
	AgreedAt time.Time `gorm:"column:agreed_at;not null"`
	// DueAt is when its timer fires: at AgreedAt, or later when it has to wait.
	DueAt  time.Time `gorm:"column:due_at;not null"`
	Status string    `gorm:"column:status;not null;default:scheduled"`

	IngestStatus string `gorm:"column:ingest_status;not null;default:pending"`
	// MessageID is stored before the first send and belongs to AgreedAt: however
	// often the check-in is scheduled for that time, it is one message.
	MessageID string `gorm:"column:message_id;not null;default:''"`
	// SentAt is when it was last sent. Scheduling it again keeps it.
	SentAt *time.Time `gorm:"column:sent_at"`
}

// TableName returns the database table name.
func (Checkin) TableName() string { return "checkins" }
