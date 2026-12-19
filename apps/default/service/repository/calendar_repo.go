package repository

import (
	"context"
	"encoding/binary"
	"fmt"
	"time"

	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/rs/xid"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	"stawi.org/overdo/apps/default/service/models"
)

// CalendarEntryRepository keeps what Overdo has put, or is putting, in people's
// calendars: one entry for each step that a time was agreed for.
type CalendarEntryRepository interface {
	// Save stores a new entry, or one that was read, with everything that can
	// change. The error is ErrConflict when someone else has stored or changed it
	// since.
	Save(ctx context.Context, entry *models.CalendarEntry) error
	// ListByGoal returns all entries of a goal.
	ListByGoal(ctx context.Context, goalID string) ([]*models.CalendarEntry, error)
	// ListLive returns a person's entries that have or may have an event starting
	// in [from, to).
	ListLive(ctx context.Context, userID string, from, to time.Time) ([]*models.CalendarEntry, error)
	// ListUpcomingByUser returns up to limit events that are in the person's
	// calendar and not over yet, first ones first.
	ListUpcomingByUser(ctx context.Context, userID string, now time.Time, limit int) ([]*models.CalendarEntry, error)
	// ListUnsynced returns up to limit goals whose calendar may have missed what
	// happened between after and before: a time was agreed for which there is no
	// entry though a calendar is connected, or a step with an event to come ended.
	ListUnsynced(ctx context.Context, after, before time.Time, limit int) ([]UnsyncedGoal, error)
}

// UnsyncedGoal is a goal whose calendar has to be looked at.
type UnsyncedGoal struct{ UserID, GoalID, TenantID, PartitionID string }

type calendarEntryRepository struct{ pool pool.Pool }

// NewCalendarEntryRepository creates a calendar entry repository.
func NewCalendarEntryRepository(dbPool pool.Pool) CalendarEntryRepository {
	return &calendarEntryRepository{pool: dbPool}
}

func (r *calendarEntryRepository) Save(ctx context.Context, entry *models.CalendarEntry) error {
	db := r.pool.DB(ctx, false)
	if entry.ID == "" {
		err := db.Create(entry).Error
		if IsUniqueViolation(err) {
			err = ErrConflict
		}
		if err != nil {
			return fmt.Errorf("save calendar entry: %w", err)
		}
		return nil
	}
	now := time.Now().Truncate(time.Microsecond) // as it is stored, since message ids depend on it
	res := db.Table(models.CalendarEntry{}.TableName()).
		Where("id = ? AND version = ? AND deleted_at IS NULL", entry.ID, entry.Version).
		Updates(map[string]any{
			"provider": entry.Provider, "calendar_id": entry.CalendarID, "external_event_id": entry.ExternalEventID,
			"starts_at": entry.StartsAt, "ends_at": entry.EndsAt, "accepted_event_id": entry.AcceptedEventID,
			"reason": entry.Reason, "next_slot": entry.NextSlot, "settled_at": entry.SettledAt,
			columnStatus: entry.Status, columnVersion: entry.Version + 1, columnModifiedAt: now,
		})
	if res.Error != nil {
		return fmt.Errorf("save calendar entry: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("save calendar entry: %w", ErrConflict)
	}
	entry.Version, entry.ModifiedAt = entry.Version+1, now
	return nil
}

func (r *calendarEntryRepository) ListByGoal(ctx context.Context, goalID string) ([]*models.CalendarEntry, error) {
	var entries []*models.CalendarEntry
	err := r.pool.DB(ctx, false).Where("goal_id = ? AND deleted_at IS NULL", goalID).Find(&entries).Error
	if err != nil {
		return nil, fmt.Errorf("list calendar entries of a goal: %w", err)
	}
	return entries, nil
}

func (r *calendarEntryRepository) ListLive(
	ctx context.Context,
	userID string,
	from, to time.Time,
) ([]*models.CalendarEntry, error) {
	var entries []*models.CalendarEntry
	err := r.pool.DB(ctx, false).
		Where("user_id = ? AND status IN ? AND deleted_at IS NULL", userID,
			[]models.CalendarEntryStatus{models.CalendarStatusBooking, models.CalendarStatusScheduled}).
		Where("starts_at >= ? AND starts_at < ?", from, to).Find(&entries).Error
	if err != nil {
		return nil, fmt.Errorf("list live calendar entries: %w", err)
	}
	return entries, nil
}

func (r *calendarEntryRepository) ListUpcomingByUser(
	ctx context.Context,
	userID string,
	now time.Time,
	limit int,
) ([]*models.CalendarEntry, error) {
	var entries []*models.CalendarEntry
	err := r.pool.DB(ctx, true).Where("user_id = ? AND status = ? AND ends_at > ? AND deleted_at IS NULL",
		userID, models.CalendarStatusScheduled, now).
		Order("starts_at ASC").Limit(limit).Find(&entries).Error
	if err != nil {
		return nil, fmt.Errorf("list upcoming calendar entries: %w", err)
	}
	return entries, nil
}

func (r *calendarEntryRepository) ListUnsynced(
	ctx context.Context,
	after, before time.Time,
	limit int,
) ([]UnsyncedGoal, error) {
	var goals []UnsyncedGoal
	err := r.unsynced(ctx, after, before).Limit(limit).Scan(&goals).Error
	if err != nil {
		return nil, fmt.Errorf("list goals for the calendar: %w", err)
	}
	return goals, nil
}

// unsynced reads the events of the period by their ids, which are in the order of
// time, so that it needs no index of its own on that table.
func (r *calendarEntryRepository) unsynced(ctx context.Context, after, before time.Time) *gorm.DB {
	db := r.pool.DB(ctx, false)
	entry := func() *gorm.DB {
		return db.Table("calendar_entries AS c").Select("1").
			Where("c.goal_id = events.goal_id AND c.deleted_at IS NULL")
	}
	connected := db.Table("oauth_tokens AS o").Select("1").
		Where("o.user_id = events.user_id AND o.status = ? AND o.deleted_at IS NULL", models.ConnectionActive)
	agreed := db.Where("events.type = ?", models.EventTaskAccepted).
		Where(datatypes.JSONQuery("payload").HasKey("scheduled_at")).
		Where("EXISTS (?)", connected).
		Where("NOT EXISTS (?)", entry().Where("c.accepted_event_id = events.id"))
	ended := db.Where("events.type IN ?", BlockEndingEvents).
		Where("EXISTS (?)", entry().Joins("JOIN events AS a ON a.id = c.accepted_event_id AND a.seq < events.seq").
			Where("c.status IN ?", []models.CalendarEntryStatus{
				models.CalendarStatusBooking, models.CalendarStatusScheduled,
			}).Where("c.starts_at > ?", before))
	return db.Table("events").
		Distinct("events.user_id", "events.goal_id", "events.tenant_id", "events.partition_id").
		Where("events.id >= ? AND events.id < ? AND events.deleted_at IS NULL", firstID(after), firstID(before)).
		Where(db.Where(agreed).Or(ended))
}

// BlockEndingEvents are the types of events after which an agreed step may not be
// the goal's step any more.
//
//nolint:gochecknoglobals // a constant list
var BlockEndingEvents = []string{
	models.EventTaskProposed, models.EventTaskRejected, models.EventTaskSkipped, models.EventTaskCompleted,
	models.EventGoalCompleted, models.EventGoalAbandoned,
}

// firstID is the lowest id that a row created at t can have.
func firstID(t time.Time) string {
	var id xid.ID
	binary.BigEndian.PutUint32(id[:], uint32(t.Unix())) //nolint:gosec // an xid holds 32-bit seconds
	return id.String()
}
