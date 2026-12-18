package business

import (
	"context"
	"fmt"
	"math/rand/v2"
	"time"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

// maxSeqAttempts bounds retries when concurrent writers race for the same seq;
// a jittered pause between attempts spreads the writers out. Running out of
// attempts is ErrConflict (409), which the client may retry.
const (
	maxSeqAttempts = 12
	seqRetryJitter = 5 * time.Millisecond

	// idempotencyIndex is the unique index on (user_id, idempotency_key).
	idempotencyIndex = "events_user_idempotency_key_uq"
)

// replayedEvent returns the next event of eventType that ctx's turn already
// stored in an earlier delivery, or nil when it has not (or there is no turn).
// It does not consume the key.
func replayedEvent(
	ctx context.Context,
	eventRepo repository.EventRepository,
	userID, eventType string,
) (*models.Event, error) {
	key, ok := NextTurnKey(ctx, eventType)
	if !ok {
		return nil, nil //nolint:nilnil // nil means "no replay"
	}
	stored, err := eventRepo.GetByIdempotencyKey(ctx, userID, key)
	if err != nil {
		if repository.IsNotFound(err) {
			return nil, nil //nolint:nilnil // nil means "no replay"
		}
		return nil, fmt.Errorf("check replayed %s: %w", eventType, err)
	}
	return stored, nil
}

// appendGoalEvent stores an event with the next per-goal sequence number.
//
// Sequence allocation is optimistic: the (goal_id, seq) unique index rejects
// a concurrent writer, which then retries with a fresh sequence number.
//
// Under a turn key (WithTurnKey) the event also carries the idempotency key
// <turn>:<eventType>:<n>; if that key is already stored the earlier event is
// returned instead and nothing is written.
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

	var idemKey *string
	if k, ok := NextTurnKey(ctx, eventType); ok {
		idemKey = &k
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

			IdempotencyKey: idemKey,
		}

		appendErr := eventRepo.Append(ctx, event)
		if appendErr == nil {
			consumeTurnKey(ctx, eventType)
			return event, nil
		}
		if idemKey != nil && repository.IsUniqueViolationOn(appendErr, idempotencyIndex) {
			stored, getErr := eventRepo.GetByIdempotencyKey(ctx, userID, *idemKey)
			if getErr != nil {
				return nil, fmt.Errorf("load replayed %s event: %w", eventType, getErr)
			}
			consumeTurnKey(ctx, eventType)
			return stored, nil
		}
		if !repository.IsUniqueViolation(appendErr) {
			return nil, fmt.Errorf("append %s event: %w", eventType, appendErr)
		}
		if attempt >= maxSeqAttempts {
			return nil, fmt.Errorf("append %s event: %w", eventType, ErrConflict)
		}

		jitter := rand.Int64N(int64(seqRetryJitter) * int64(attempt)) //nolint:gosec // retry jitter, not security
		pause := time.NewTimer(time.Duration(jitter))
		select {
		case <-ctx.Done():
			pause.Stop()
			return nil, ctx.Err()
		case <-pause.C:
		}
	}
}
