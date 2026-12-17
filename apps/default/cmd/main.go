package main

import (
	"context"
	"encoding/hex"
	"net/http"

	"github.com/pitabwire/frame/v2"
	"github.com/pitabwire/frame/v2/config"
	"github.com/pitabwire/frame/v2/datastore"
	"github.com/pitabwire/util"

	appconfig "stawi.org/overdo/apps/default/config"
	"stawi.org/overdo/apps/default/service/business"
	appevents "stawi.org/overdo/apps/default/service/events"
	"stawi.org/overdo/apps/default/service/handlers"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
	"stawi.org/overdo/pkg/calendar"
	"stawi.org/overdo/pkg/llm"
)

const aesKeySize = 32

func main() {
	ctx := context.Background()

	cfg, err := config.LoadWithOIDC[appconfig.Config](ctx)
	if err != nil {
		util.Log(ctx).WithError(err).Fatal("failed to load configuration")
	}

	// Build HTTP handler mux.
	mux := http.NewServeMux()

	// Health check.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		if _, writeErr := w.Write([]byte(`{"status":"ok"}`)); writeErr != nil {
			util.Log(context.Background()).WithError(writeErr).Debug("healthz write failed")
		}
	})

	// Create Frame service.
	ctx, svc := frame.NewServiceWithContext(ctx,
		frame.WithName("overdo"),
		frame.WithConfig(&cfg),
		frame.WithDatastore(),
		frame.WithCacheManager(),
		frame.WithHTTPHandler(mux),
	)

	// Run migrations.
	if migrateErr := repository.Migrate(ctx, svc.DatastoreManager(), "migrations/0001"); migrateErr != nil {
		util.Log(ctx).WithError(migrateErr).Fatal("failed to run migrations")
	}

	// Initialize repositories.
	dbPool := svc.DatastoreManager().GetPool(ctx, datastore.DefaultPoolName)
	repos := repository.NewRepositories(ctx, dbPool, svc.WorkManager())

	// Initialize calendar providers.
	httpClient := svc.HTTPClientManager().Client(ctx)
	calProviders := buildCalendarProviders(&cfg, httpClient)

	// Encryption key.
	encKey, err := hex.DecodeString(cfg.TokenEncryptionKey)
	if err != nil {
		util.Log(ctx).Warn("invalid TOKEN_ENCRYPTION_KEY, calendar encryption disabled")
		encKey = make([]byte, aesKeySize)
	}

	// Initialize BAML coach.
	coach := llm.NewBAMLCoach()

	// Initialize business services.
	goalSvc := business.NewGoalService(repos.Goal, repos.Event, svc.EventsManager())
	coachSvc := business.NewCoachService(
		repos.Event, repos.Goal,
		repos.ProgressProjection, repos.EffortProjection,
		coach, svc.EventsManager(),
	)
	reviewSvc := business.NewReviewService(
		repos.Event, repos.Goal,
		repos.ProgressProjection, repos.EffortProjection,
		coach, svc.EventsManager(),
	)
	calSvc := business.NewCalendarService(
		repos.CalendarEntry, repos.OAuthToken, repos.UserPreferences,
		calProviders, encKey,
	)
	prefsSvc := business.NewPreferencesService(repos.UserPreferences)

	// Initialize event handlers.
	projUpdater := appevents.NewProjectionUpdater(repos.ProgressProjection, repos.EffortProjection)
	dispatcher := appevents.NewDispatcher(projUpdater)

	// Register event handlers with Frame.
	svc.Init(ctx,
		frame.WithRegisterEvents(dispatcher),
	)

	// Register HTTP handlers.
	goalHandler := handlers.NewGoalHandler(goalSvc, coachSvc)
	goalHandler.RegisterRoutes(mux)

	coachHandler := handlers.NewCoachHandler(coachSvc)
	coachHandler.RegisterRoutes(mux)

	sessionHandler := handlers.NewSessionHandler(coachSvc)
	sessionHandler.RegisterRoutes(mux)

	reviewHandler := handlers.NewReviewHandler(reviewSvc)
	reviewHandler.RegisterRoutes(mux)

	calHandler := handlers.NewCalendarHandler(calSvc, prefsSvc)
	calHandler.RegisterRoutes(mux)

	prefsHandler := handlers.NewPreferencesHandler(prefsSvc)
	prefsHandler.RegisterRoutes(mux)

	util.Log(ctx).Info("overdo service starting")

	// Run the service.
	if runErr := svc.Run(ctx, cfg.HTTPPort()); runErr != nil {
		util.Log(ctx).WithError(runErr).Fatal("service stopped with error")
	}
}

func buildCalendarProviders(
	cfg *appconfig.Config,
	httpClient *http.Client,
) map[models.CalendarProvider]calendar.Provider {
	providers := make(map[models.CalendarProvider]calendar.Provider)

	if cfg.GoogleClientID != "" {
		providers[models.CalendarProviderGoogle] = calendar.NewGoogleProvider(
			cfg.GoogleClientID, cfg.GoogleClientSecret, cfg.GoogleRedirectURI, httpClient,
		)
	}

	if cfg.MicrosoftClientID != "" {
		providers[models.CalendarProviderMicrosoft] = calendar.NewMicrosoftProvider(
			cfg.MicrosoftClientID, cfg.MicrosoftClientSecret, cfg.MicrosoftRedirectURI, httpClient,
		)
	}

	return providers
}
