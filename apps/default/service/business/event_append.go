package business

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/pitabwire/frame/v2/events"
	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

// appendGoalEvent creates an event in the store and emits it for async projection updates.
func appendGoalEvent(
	ctx context.Context,
	eventRepo repository.EventRepository,
	eventsMgr events.Manager,
	userID, goalID, eventType string,
	payload json.RawMessage,
) error {
	seq, err := eventRepo.NextSeq(ctx, goalID)
	if err != nil {
		return fmt.Errorf("get next seq: %w", err)
	}

	event := &models.Event{
		UserID:  userID,
		GoalID:  goalID,
		Type:    eventType,
		Payload: payload,
		Seq:     seq,
	}

	if appendErr := eventRepo.Append(ctx, event); appendErr != nil {
		return fmt.Errorf("append event: %w", appendErr)
	}

	if eventsMgr != nil {
		emitPayload := &EventEmitPayload{
			EventID: event.GetID(),
			UserID:  userID,
			GoalID:  goalID,
			Type:    eventType,
			Payload: payload,
			Seq:     seq,
			At:      time.Now(),
		}
		if emitErr := eventsMgr.Emit(ctx, eventType, emitPayload); emitErr != nil {
			util.Log(ctx).WithError(emitErr).Warn("failed to emit event", "type", eventType)
		}
	}

	return nil
}

// EventEmitPayload is the payload published to NATS for async processing.
type EventEmitPayload struct {
	EventID string          `json:"event_id"`
	UserID  string          `json:"user_id"`
	GoalID  string          `json:"goal_id"`
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
	Seq     int64           `json:"seq"`
	At      time.Time       `json:"at"`
}
