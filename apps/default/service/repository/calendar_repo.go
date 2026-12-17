package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/workerpool"

	"stawi.org/overdo/apps/default/service/models"
)

// CalendarEntryRepository handles calendar entry operations.
type CalendarEntryRepository interface {
	Create(ctx context.Context, entry *models.CalendarEntry) error
	GetByID(ctx context.Context, id string) (*models.CalendarEntry, error)
	Update(ctx context.Context, entry *models.CalendarEntry, fields ...string) (int64, error)
	GetByTaskEventID(ctx context.Context, userID, taskEventID string) (*models.CalendarEntry, error)
	ListUpcomingByUser(ctx context.Context, userID string, now time.Time, limit int) ([]*models.CalendarEntry, error)
}

type calendarEntryRepository struct {
	datastore.BaseRepository[*models.CalendarEntry]
}

// NewCalendarEntryRepository creates a calendar entry repository.
func NewCalendarEntryRepository(
	ctx context.Context,
	dbPool pool.Pool,
	workMan workerpool.Manager,
) CalendarEntryRepository {
	return &calendarEntryRepository{
		BaseRepository: datastore.NewBaseRepository[*models.CalendarEntry](
			ctx, dbPool, workMan, func() *models.CalendarEntry { return &models.CalendarEntry{} },
		),
	}
}

func (r *calendarEntryRepository) Create(ctx context.Context, entry *models.CalendarEntry) error {
	return r.BaseRepository.Create(ctx, entry)
}

func (r *calendarEntryRepository) GetByID(ctx context.Context, id string) (*models.CalendarEntry, error) {
	return r.BaseRepository.GetByID(ctx, id)
}

func (r *calendarEntryRepository) Update(
	ctx context.Context,
	entry *models.CalendarEntry,
	fields ...string,
) (int64, error) {
	return r.BaseRepository.Update(ctx, entry, fields...)
}

func (r *calendarEntryRepository) GetByTaskEventID(
	ctx context.Context,
	userID, taskEventID string,
) (*models.CalendarEntry, error) {
	return r.BaseRepository.GetLastestBy(ctx, map[string]any{columnUserID: userID, "task_event_id": taskEventID})
}

func (r *calendarEntryRepository) ListUpcomingByUser(
	ctx context.Context,
	userID string,
	now time.Time,
	limit int,
) ([]*models.CalendarEntry, error) {
	db := r.Pool().DB(ctx, true)

	var entries []*models.CalendarEntry
	result := db.Where("user_id = ? AND status = ? AND ends_at > ? AND deleted_at IS NULL",
		userID, models.CalendarStatusScheduled, now).
		Order("starts_at ASC").
		Limit(limit).
		Find(&entries)
	if result.Error != nil {
		return nil, fmt.Errorf("list upcoming calendar entries: %w", result.Error)
	}

	return entries, nil
}
