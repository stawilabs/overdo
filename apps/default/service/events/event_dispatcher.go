package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/business"
)

// Dispatcher routes domain events to the appropriate handlers.
type Dispatcher struct {
	projectionUpdater *ProjectionUpdater
}

// NewDispatcher creates an event dispatcher.
func NewDispatcher(projUpdater *ProjectionUpdater) *Dispatcher {
	return &Dispatcher{
		projectionUpdater: projUpdater,
	}
}

// Name returns the event name this handler processes.
func (d *Dispatcher) Name() string {
	return "overdo.domain.event"
}

// PayloadType returns the template payload type.
func (d *Dispatcher) PayloadType() any {
	return &business.EventEmitPayload{}
}

// Validate checks the payload.
func (d *Dispatcher) Validate(_ context.Context, payload any) error {
	emit, ok := payload.(*business.EventEmitPayload)
	if !ok {
		return errors.New("invalid payload type: expected *EventEmitPayload")
	}
	if emit.EventID == "" || emit.Type == "" {
		return errors.New("event_id and type are required")
	}
	return nil
}

// Execute processes the event through all handlers.
func (d *Dispatcher) Execute(ctx context.Context, payload any) error {
	log := util.Log(ctx)

	emit, ok := payload.(*business.EventEmitPayload)
	if !ok {
		return errors.New("invalid payload type")
	}

	log.Info("processing domain event", "type", emit.Type, "event_id", emit.EventID, "goal_id", emit.GoalID)

	if err := d.projectionUpdater.HandleEvent(ctx, emit); err != nil {
		log.WithError(err).Error("projection update failed", "type", emit.Type)
		return fmt.Errorf("projection update: %w", err)
	}

	return nil
}

// Handle implements queue.SubscribeWorker for direct queue subscription.
func (d *Dispatcher) Handle(ctx context.Context, _ map[string]string, message []byte) error {
	var emit business.EventEmitPayload
	if err := json.Unmarshal(message, &emit); err != nil {
		return fmt.Errorf("unmarshal event: %w", err)
	}

	return d.Execute(ctx, &emit)
}
