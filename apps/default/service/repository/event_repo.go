package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/workerpool"

	"stawi.org/overdo/apps/default/service/models"
)

// EventRepository handles event store operations.
//
// Reads that feed a decision (sequence allocation, projection rebuilds, quota
// checks) go to the primary so they never observe replica lag.
type EventRepository interface {
	// Append inserts the event. A concurrent writer that took the same
	// (goal_id, seq), or a repeated idempotency key, yields an error for which
	// IsUniqueViolation is true.
	Append(ctx context.Context, event *models.Event) error
	// ListRecentByGoal returns the newest `limit` events in ascending seq order.
	ListRecentByGoal(ctx context.Context, goalID string, limit int) ([]*models.Event, error)
	// ListAllByGoal returns the full event log of a goal in ascending seq order.
	ListAllByGoal(ctx context.Context, goalID string) ([]*models.Event, error)
	// LatestByGoalAndType returns the newest event of the given type, or a not-found error.
	LatestByGoalAndType(ctx context.Context, goalID, eventType string) (*models.Event, error)
	NextSeq(ctx context.Context, goalID string) (int64, error)
	// GetByIdempotencyKey returns the user's event stored under key, or a not-found error.
	GetByIdempotencyKey(ctx context.Context, userID, key string) (*models.Event, error)
	// CountByUserTypesSince counts a user's events of the given types created at or after since.
	CountByUserTypesSince(ctx context.Context, userID string, types []string, since time.Time) (int64, error)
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

func (r *eventRepository) ListRecentByGoal(ctx context.Context, goalID string, limit int) ([]*models.Event, error) {
	db := r.Pool().DB(ctx, false)

	var events []*models.Event
	result := db.Where("goal_id = ? AND deleted_at IS NULL", goalID).
		Order("seq DESC").
		Limit(limit).
		Find(&events)
	if result.Error != nil {
		return nil, fmt.Errorf("list recent events by goal: %w", result.Error)
	}

	slices.Reverse(events)
	return events, nil
}

func (r *eventRepository) ListAllByGoal(ctx context.Context, goalID string) ([]*models.Event, error) {
	db := r.Pool().DB(ctx, false)

	var events []*models.Event
	result := db.Where("goal_id = ? AND deleted_at IS NULL", goalID).
		Order("seq ASC").
		Find(&events)
	if result.Error != nil {
		return nil, fmt.Errorf("list all events by goal: %w", result.Error)
	}

	return events, nil
}

func (r *eventRepository) LatestByGoalAndType(ctx context.Context, goalID, eventType string) (*models.Event, error) {
	db := r.Pool().DB(ctx, false)

	event := &models.Event{}
	result := db.Where("goal_id = ? AND type = ? AND deleted_at IS NULL", goalID, eventType).
		Order("seq DESC").
		First(event)
	if result.Error != nil {
		return nil, fmt.Errorf("latest %s event: %w", eventType, result.Error)
	}

	return event, nil
}

func (r *eventRepository) GetByIdempotencyKey(ctx context.Context, userID, key string) (*models.Event, error) {
	// Primary: a replay decision must not observe replica lag.
	db := r.Pool().DB(ctx, false)

	event := &models.Event{}
	result := db.Where("user_id = ? AND idempotency_key = ? AND deleted_at IS NULL", userID, key).First(event)
	if result.Error != nil {
		return nil, fmt.Errorf("event by idempotency key: %w", result.Error)
	}

	return event, nil
}

func (r *eventRepository) NextSeq(ctx context.Context, goalID string) (int64, error) {
	db := r.Pool().DB(ctx, false)

	var maxSeq int64
	result := db.Table(models.Event{}.TableName()).
		Select("COALESCE(MAX(seq), 0)").
		Where("goal_id = ?", goalID).
		Scan(&maxSeq)
	if result.Error != nil {
		return 0, fmt.Errorf("get next seq: %w", result.Error)
	}

	return maxSeq + 1, nil
}

func (r *eventRepository) CountByUserTypesSince(
	ctx context.Context,
	userID string,
	types []string,
	since time.Time,
) (int64, error) {
	db := r.Pool().DB(ctx, false)

	var count int64
	result := db.Table(models.Event{}.TableName()).
		Where("user_id = ? AND type IN ? AND created_at >= ? AND deleted_at IS NULL", userID, types, since).
		Count(&count)
	if result.Error != nil {
		return 0, fmt.Errorf("count user events: %w", result.Error)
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
