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
	// ListFromTasks returns the goal's events, in ascending seq order, from its
	// latest proposal on, or from the first of the proposals taskIDs when that is
	// earlier. It is empty when nothing was ever proposed.
	ListFromTasks(ctx context.Context, goalID string, taskIDs ...string) ([]*models.Event, error)
	// ListSessions returns the goal's first limit sessions stored after seq
	// afterSeq and not before since, in ascending seq order.
	ListSessions(
		ctx context.Context, goalID string, afterSeq int64, since time.Time, limit int,
	) ([]*models.Event, error)
	// LatestByGoalAndType returns the newest event of the given type, or a not-found error.
	LatestByGoalAndType(ctx context.Context, goalID, eventType string) (*models.Event, error)
	// ListActiveGoals returns the ids, in order and after the id given, of up to
	// limit goals of any user with an event stored at or after since.
	ListActiveGoals(ctx context.Context, since time.Time, after string, limit int) ([]string, error)
	NextSeq(ctx context.Context, goalID string) (int64, error)
	// GetByIdempotencyKey returns the user's event stored under key, or a not-found error.
	GetByIdempotencyKey(ctx context.Context, userID, key string) (*models.Event, error)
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

func (r *eventRepository) ListFromTasks(
	ctx context.Context,
	goalID string,
	taskIDs ...string,
) ([]*models.Event, error) {
	latest, err := r.LatestByGoalAndType(ctx, goalID, models.EventTaskProposed)
	if IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	db := r.Pool().DB(ctx, false)
	from := latest.Seq
	if len(taskIDs) > 0 {
		err = db.Table(models.Event{}.TableName()).
			Select("COALESCE(MIN(seq), ?)", from).
			Where("goal_id = ? AND id IN ? AND deleted_at IS NULL", goalID, taskIDs).
			Scan(&from).Error
		if err != nil {
			return nil, fmt.Errorf("find proposals: %w", err)
		}
	}

	var events []*models.Event
	err = db.Where("goal_id = ? AND seq >= ? AND deleted_at IS NULL", goalID, min(from, latest.Seq)).
		Order("seq ASC").Find(&events).Error
	if err != nil {
		return nil, fmt.Errorf("list events from proposal: %w", err)
	}
	return events, nil
}

func (r *eventRepository) ListSessions(
	ctx context.Context,
	goalID string,
	afterSeq int64,
	since time.Time,
	limit int,
) ([]*models.Event, error) {
	var events []*models.Event
	err := r.Pool().DB(ctx, false).
		Where("goal_id = ? AND type = ? AND seq > ?", goalID, models.EventSessionCompleted, afterSeq).
		Where("created_at >= ? AND deleted_at IS NULL", since).
		Order("seq ASC").Limit(limit).Find(&events).Error
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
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

// MarshalPayload encodes a payload struct to JSON for event storage.
func MarshalPayload(payload any) (json.RawMessage, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal event payload: %w", err)
	}
	return data, nil
}

func (r *eventRepository) ListActiveGoals(
	ctx context.Context,
	since time.Time,
	after string,
	limit int,
) ([]string, error) {
	var ids []string
	err := r.Pool().DB(ctx, false).Model(&models.Event{}).
		Where("created_at >= ? AND goal_id > ? AND deleted_at IS NULL", since, after).
		Distinct("goal_id").Order("goal_id").Limit(limit).Pluck("goal_id", &ids).Error
	if err != nil {
		return nil, fmt.Errorf("list active goals: %w", err)
	}
	return ids, nil
}
