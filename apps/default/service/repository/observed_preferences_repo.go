package repository

import (
	"context"
	"slices"

	"stawi.org/overdo/apps/default/service/models"
)

// TimezoneObserver is told when a person sets their timezone, before it is
// stored. Its failure is that of the update, so that whoever set it tries again.
type TimezoneObserver interface {
	OnTimezone(ctx context.Context, userID string) error
}

type observedPreferencesRepository struct {
	UserPreferencesRepository
	observer TimezoneObserver
}

// NewObservedPreferencesRepository wraps inner so observer hears of timezones.
func NewObservedPreferencesRepository(
	inner UserPreferencesRepository,
	observer TimezoneObserver,
) UserPreferencesRepository {
	return &observedPreferencesRepository{UserPreferencesRepository: inner, observer: observer}
}

func (r *observedPreferencesRepository) Update(
	ctx context.Context,
	prefs *models.UserPreferences,
	fields ...string,
) (int64, error) {
	if slices.Contains(fields, "timezone") {
		if err := r.observer.OnTimezone(ctx, prefs.UserID); err != nil {
			return 0, err
		}
	}
	return r.UserPreferencesRepository.Update(ctx, prefs, fields...)
}
