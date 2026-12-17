package repository

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/pitabwire/frame/v2/datastore"
	"github.com/pitabwire/frame/v2/datastore/pool"
	"github.com/pitabwire/frame/v2/workerpool"

	"stawi.org/overdo/apps/default/service/models"
)

// EventRepository handles event store operations.
type EventRepository interface {
	Append(ctx context.Context, event *models.Event) error
	ListByGoal(ctx context.Context, goalID string, limit int) ([]*models.Event, error)
	ListByGoalSince(ctx context.Context, goalID string, sinceEventID string) ([]*models.Event, error)
	NextSeq(ctx context.Context, goalID string) (int64, error)
	CountByGoalAndType(ctx context.Context, goalID string, eventType string, sinceEventID string) (int64, error)
}

type eventRepository struct {
	datastore.BaseRepository[*models.Event]
}

// NewEventRepository creates an event repository.
func NewEventRepository(ctx context.Context, dbPool pool.Pool, workMan workerpool.Manager) EventRepository {
	return &eventRepository{
		BaseRepository: datastore.NewBaseRepository[*models.Event](
			ctx, dbPool, workMan, func() *models.Event { return &models.Event{} },
		),
	}
}

func (r *eventRepository) Append(ctx context.Context, event *models.Event) error {
	return r.BaseRepository.Create(ctx, event)
}

func (r *eventRepository) ListByGoal(ctx context.Context, goalID string, limit int) ([]*models.Event, error) {
	db := r.Pool().DB(ctx, true)

	var events []*models.Event
	result := db.Where("goal_id = ? AND deleted_at IS NULL", goalID).
		Order("seq ASC").
		Limit(limit).
		Find(&events)
	if result.Error != nil {
		return nil, fmt.Errorf("list events by goal: %w", result.Error)
	}

	return events, nil
}

func (r *eventRepository) ListByGoalSince(
	ctx context.Context,
	goalID string,
	sinceEventID string,
) ([]*models.Event, error) {
	db := r.Pool().DB(ctx, true)

	var events []*models.Event
	query := db.Where("goal_id = ? AND deleted_at IS NULL", goalID)
	if sinceEventID != "" {
		query = query.Where("id > ?", sinceEventID)
	}
	result := query.Order("seq ASC").Find(&events)
	if result.Error != nil {
		return nil, fmt.Errorf("list events since: %w", result.Error)
	}

	return events, nil
}

func (r *eventRepository) NextSeq(ctx context.Context, goalID string) (int64, error) {
	db := r.Pool().DB(ctx, true)

	var maxSeq *int64
	result := db.Table(models.Event{}.TableName()).
		Select("COALESCE(MAX(seq), 0)").
		Where("goal_id = ?", goalID).
		Scan(&maxSeq)
	if result.Error != nil {
		return 0, fmt.Errorf("get next seq: %w", result.Error)
	}

	return *maxSeq + 1, nil
}

func (r *eventRepository) CountByGoalAndType(
	ctx context.Context,
	goalID string,
	eventType string,
	sinceEventID string,
) (int64, error) {
	db := r.Pool().DB(ctx, true)

	query := db.Table(models.Event{}.TableName()).
		Where("goal_id = ? AND type = ? AND deleted_at IS NULL", goalID, eventType)
	if sinceEventID != "" {
		query = query.Where("id > ?", sinceEventID)
	}

	var count int64
	result := query.Count(&count)
	if result.Error != nil {
		return 0, fmt.Errorf("count events: %w", result.Error)
	}

	return count, nil
}

// MarshalPayload encodes a payload struct to JSON for event storage.
func MarshalPayload(payload any) (json.RawMessage, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal event payload: %w", err)
	}
	return data, nil
}
