package conversation

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/queue"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

// eventCheckinScheduled triggers the workflow that waits for a check-in's time.
const eventCheckinScheduled = "overdo.checkin.scheduled"

// ingestRetryFor outlasts the minute over which Trustage counts events, so one
// that was over its limit gets through without going back to the queue.
const ingestRetryFor = 70 * time.Second

// EventIngester hands events to the workflow service. Repeating one with the
// same idempotency key has no further effect.
type EventIngester interface {
	Ingest(ctx context.Context, eventType, idempotencyKey string, payload map[string]any) error
}

type checkinIngester struct {
	checkins repository.CheckinRepository
	events   EventIngester
	retryFor time.Duration
}

// NewCheckinIngester returns the queue worker that gives each scheduled version
// of a check-in its timer. One delivery keeps trying for retryFor (0 means 70
// seconds) before it goes back to the queue.
func NewCheckinIngester(
	checkins repository.CheckinRepository,
	events EventIngester,
	retryFor time.Duration,
) queue.SubscribeWorker {
	if retryFor == 0 {
		retryFor = ingestRetryFor
	}
	return &checkinIngester{checkins: checkins, events: events, retryFor: retryFor}
}

// Handle implements queue.SubscribeWorker.
func (w *checkinIngester) Handle(ctx context.Context, _ map[string]string, body []byte) error {
	var timer CheckinTimer
	if err := json.Unmarshal(body, &timer); err != nil || timer.CheckinID == "" {
		countCheckin(ctx, kindUnknown, resultGivenUp)
		return fmt.Errorf("check-in timer: %w", queue.ErrDecode)
	}
	err := retry(ctx, w.retryFor, timer.CheckinID, func() error { return w.ingest(ctx, timer) })
	if err != nil && ctx.Err() == nil {
		count(ctx, metrics().ingestFailures)
	}
	return err
}

func (w *checkinIngester) ingest(ctx context.Context, timer CheckinTimer) error {
	c, err := w.checkins.Get(ctx, timer.CheckinID)
	if repository.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if c.Version != timer.Version || c.Status != models.CheckinScheduled {
		return nil // superseded; a newer version has its own message
	}
	err = w.events.Ingest(ctx, eventCheckinScheduled, fmt.Sprintf("%s:%d", c.GetID(), c.Version), map[string]any{
		"checkin_id": c.GetID(), "version": c.Version, "due_at": c.DueAt.UTC().Format(time.RFC3339),
	})
	if err != nil {
		return err
	}
	return w.checkins.MarkIngested(ctx, c.GetID(), c.Version)
}

// CheckinQueueOptions register the check-in queue at uri, which the planner
// publishes to, and worker on it.
func CheckinQueueOptions(uri string, worker queue.SubscribeWorker) []frame.Option {
	return ownQueueOptions(CheckinQueue, uri, worker)
}
