package repository

import (
	"context"
	"fmt"

	"github.com/pitabwire/frame/v2/datastore"
	"github.com/pitabwire/frame/v2/datastore/pool"
	"github.com/pitabwire/frame/v2/workerpool"
)

// Migrate runs database migrations from the given directory.
func Migrate(ctx context.Context, dm datastore.Manager, migrationsDir string) error {
	dbPool := dm.GetPool(ctx, datastore.DefaultPoolName)
	if err := dm.Migrate(ctx, dbPool, migrationsDir); err != nil {
		return fmt.Errorf("run migrations: %w", err)
	}
	return nil
}

// Repositories holds all repository instances.
type Repositories struct {
	Event              EventRepository
	Goal               GoalRepository
	ProgressProjection ProgressProjectionRepository
	EffortProjection   EffortProjectionRepository
	CalendarEntry      CalendarEntryRepository
	OAuthToken         OAuthTokenRepository
	UserPreferences    UserPreferencesRepository
}

// NewRepositories creates all repositories from a database pool.
func NewRepositories(ctx context.Context, dbPool pool.Pool, workMan workerpool.Manager) *Repositories {
	return &Repositories{
		Event:              NewEventRepository(ctx, dbPool, workMan),
		Goal:               NewGoalRepository(ctx, dbPool, workMan),
		ProgressProjection: NewProgressProjectionRepository(ctx, dbPool, workMan),
		EffortProjection:   NewEffortProjectionRepository(ctx, dbPool, workMan),
		CalendarEntry:      NewCalendarEntryRepository(ctx, dbPool, workMan),
		OAuthToken:         NewOAuthTokenRepository(ctx, dbPool, workMan),
		UserPreferences:    NewUserPreferencesRepository(ctx, dbPool, workMan),
	}
}
