package repository

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/workerpool"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Migrate runs database migrations from the given directory.
func Migrate(ctx context.Context, dm datastore.Manager, migrationsDir string) error {
	// Frame treats a missing or empty directory as nothing to do; for this
	// service that always means a wrong path, so fail the setup instead.
	files, err := filepath.Glob(filepath.Join(migrationsDir, "*.sql"))
	if err != nil || len(files) == 0 {
		return fmt.Errorf("no migrations found in %q", migrationsDir)
	}
	dbPool := dm.GetPool(ctx, datastore.DefaultPoolName)
	if err = dm.Migrate(ctx, dbPool, migrationsDir); err != nil {
		return fmt.Errorf("run migrations: %w", err)
	}
	return nil
}

// quietPool leaves query values out of the query log. Frame logs the full SQL
// of slow and failed queries, and these tables hold what people write.
type quietPool struct{ pool.Pool }

func (p quietPool) DB(ctx context.Context, readOnly bool) *gorm.DB {
	db := p.Pool.DB(ctx, readOnly)
	if db == nil {
		return nil
	}
	return db.Session(&gorm.Session{Logger: quietLogger{db.Logger}})
}

type quietLogger struct{ logger.Interface }

// LogMode keeps the values hidden at every level.
func (l quietLogger) LogMode(level logger.LogLevel) logger.Interface {
	return quietLogger{l.Interface.LogMode(level)}
}

// ParamsFilter implements gorm.ParamsFilter.
func (quietLogger) ParamsFilter(_ context.Context, sql string, _ ...any) (string, []any) {
	return sql, nil
}

// Repositories holds all repository instances.
type Repositories struct {
	Event           EventRepository
	Goal            GoalRepository
	CalendarEntry   CalendarEntryRepository
	CalendarWork    CalendarWorkRepository
	OAuthToken      OAuthTokenRepository
	StartToken      CalendarStartTokenRepository
	UserPreferences UserPreferencesRepository
	Conversation    ConversationRepository
	Turn            TurnRepository
	State           StateRepository
	LLMUsage        LLMUsageRepository
	Checkin         CheckinRepository
	PendingPlan     PendingPlanRepository
	Retention       RetentionRepository
}

// NewRepositories creates all repositories from a database pool.
func NewRepositories(ctx context.Context, dbPool pool.Pool, workMan workerpool.Manager) *Repositories {
	dbPool = quietPool{dbPool}
	return &Repositories{
		Event:           NewEventRepository(ctx, dbPool, workMan),
		Goal:            NewGoalRepository(ctx, dbPool, workMan),
		CalendarEntry:   NewCalendarEntryRepository(dbPool),
		CalendarWork:    NewCalendarWorkRepository(dbPool),
		OAuthToken:      NewOAuthTokenRepository(dbPool),
		StartToken:      NewCalendarStartTokenRepository(dbPool),
		UserPreferences: NewUserPreferencesRepository(ctx, dbPool, workMan),
		Conversation:    NewConversationRepository(ctx, dbPool, workMan),
		Turn:            NewTurnRepository(ctx, dbPool, workMan),
		State:           NewStateRepository(ctx, dbPool, workMan),
		LLMUsage:        NewLLMUsageRepository(ctx, dbPool, workMan),
		Checkin:         NewCheckinRepository(ctx, dbPool, workMan),
		PendingPlan:     NewPendingPlanRepository(dbPool),
		Retention:       NewRetentionRepository(dbPool),
	}
}
