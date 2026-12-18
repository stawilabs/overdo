package repository

import (
	"context"

	"stawi.org/overdo/apps/default/service/models"
)

// ActivityObserver is told about every event successfully appended. It cannot
// fail an append: implementations log their own failures, and anything they
// miss is repaired by periodic maintenance.
type ActivityObserver interface {
	OnAppended(ctx context.Context, event *models.Event)
}

type observedEventRepository struct {
	EventRepository
	observer ActivityObserver
}

// NewObservedEventRepository wraps inner so observer sees each successful
// Append. A nil observer returns inner unchanged.
func NewObservedEventRepository(inner EventRepository, observer ActivityObserver) EventRepository {
	if observer == nil {
		return inner
	}
	return &observedEventRepository{EventRepository: inner, observer: observer}
}

func (r *observedEventRepository) Append(ctx context.Context, event *models.Event) error {
	if err := r.EventRepository.Append(ctx, event); err != nil {
		return err
	}
	r.observer.OnAppended(ctx, event)
	return nil
}
