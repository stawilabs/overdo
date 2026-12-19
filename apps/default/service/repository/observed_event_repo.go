package repository

import (
	"context"

	"stawi.org/overdo/apps/default/service/models"
)

// ActivityObserver is told about every event successfully appended of the types it
// asks for. It cannot fail an append: implementations log their own failures. The
// goal stays marked as pending until they clear it, so maintenance finds what they
// missed.
type ActivityObserver interface {
	Observes(eventType string) bool
	OnAppended(ctx context.Context, event *models.Event)
}

type observedEventRepository struct {
	EventRepository
	observer ActivityObserver
}

// NewObservedEventRepository wraps inner so observer sees each successful
// Append of a type it observes. A nil observer returns inner unchanged.
func NewObservedEventRepository(inner EventRepository, observer ActivityObserver) EventRepository {
	if observer == nil {
		return inner
	}
	return &observedEventRepository{EventRepository: inner, observer: observer}
}

func (r *observedEventRepository) Append(ctx context.Context, event *models.Event) error {
	if !r.observer.Observes(event.Type) {
		return r.EventRepository.Append(ctx, event)
	}
	if err := r.EventRepository.AppendPending(ctx, event); err != nil {
		return err
	}
	r.observer.OnAppended(ctx, event)
	return nil
}
