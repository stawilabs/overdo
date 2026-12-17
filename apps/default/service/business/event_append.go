package business

import (
	"context"
	"fmt"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

// maxSeqAttempts bounds retries when concurrent writers race for the same seq.
const maxSeqAttempts = 5

// appendGoalEvent stores an event with the next per-goal sequence number.
//
// Sequence allocation is optimistic: the (goal_id, seq) unique index rejects
// a concurrent writer, which then retries with a fresh sequence number.
func appendGoalEvent(
	ctx context.Context,
	eventRepo repository.EventRepository,
	userID, goalID, eventType string,
	payload any,
) (*models.Event, error) {
	raw, err := repository.MarshalPayload(payload)
	if err != nil {
		return nil, err
	}

	for attempt := 1; ; attempt++ {
		seq, seqErr := eventRepo.NextSeq(ctx, goalID)
		if seqErr != nil {
			return nil, fmt.Errorf("get next seq: %w", seqErr)
		}

		event := &models.Event{
			UserID:  userID,
			GoalID:  goalID,
			Type:    eventType,
			Payload: raw,
			Seq:     seq,
		}

		appendErr := eventRepo.Append(ctx, event)
		if appendErr == nil {
			return event, nil
		}
		if !repository.IsUniqueViolation(appendErr) || attempt >= maxSeqAttempts {
			return nil, fmt.Errorf("append %s event: %w", eventType, appendErr)
		}
	}
}
