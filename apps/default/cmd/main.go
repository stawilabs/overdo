package main

import (
	"context"
	"net/http"
	"strings"

	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/client"
	"github.com/pitabwire/frame/v3/config"
	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/security"
	"github.com/pitabwire/frame/v3/security/interceptors/httptor"
	"github.com/pitabwire/frame/v3/setup"
	"github.com/pitabwire/util"

	appconfig "stawi.org/overdo/apps/default/config"
	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/handlers"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
	"stawi.org/overdo/pkg/calendar"
	"stawi.org/overdo/pkg/llm"
)

const migrationsDir = "migrations/0001"

func main() {
	ctx := context.Background()

	cfg, err := config.LoadWithOIDC[appconfig.Config](ctx)
	if err != nil {
		util.Log(ctx).WithError(err).Fatal("failed to load configuration")
	}

	ctx, svc := frame.NewServiceWithContext(ctx,
		frame.WithName("overdo"),
		frame.WithConfig(&cfg),
		frame.WithDatastore(),
	)
	defer svc.Stop(ctx)

	// Setup process (argv "setup"/"migrate", DO_SETUP, DO_MIGRATION): migrate, then exit.
	svc.Setup().RegisterFunc(setup.NameMigrate, func(ctx context.Context) error {
		return repository.Migrate(ctx, svc.DatastoreManager(), migrationsDir)
	})
	if frame.ShouldRunSetup(&cfg) {
		if setupErr := svc.RunSetupForProcess(ctx, &cfg); setupErr != nil {
			util.Log(ctx).WithError(setupErr).Fatal("setup failed")
		}
		util.Log(ctx).Info("setup complete")
		return
	}

	if validateErr := cfg.ValidateRuntime(); validateErr != nil {
		util.Log(ctx).WithError(validateErr).Fatal("invalid configuration")
	}

	dbPool := svc.DatastoreManager().GetPool(ctx, datastore.DefaultPoolName)
	repos := repository.NewRepositories(ctx, dbPool, svc.WorkManager())

	coach := llm.NewCoach(llm.Config{
		APIKey:     cfg.LLMAPIKey,
		BaseURL:    cfg.LLMBaseURL,
		Model:      cfg.LLMModel,
		FastModel:  cfg.FastModel(),
		Timeout:    cfg.LLMRequestTimeout,
		MaxRetries: cfg.LLMMaxRetries,
		JSONMode:   cfg.LLMJSONMode,
		HTTPClient: client.NewHTTPClient(ctx, client.WithHTTPTimeout(cfg.LLMRequestTimeout)),
	})

	var calSvc *business.CalendarService
	var scheduler business.WorkScheduler
	if cfg.CalendarEnabled() {
		calSvc = buildCalendarService(ctx, &cfg, repos)
		scheduler = calSvc
	}

	goalSvc := business.NewGoalService(repos.Goal, repos.Event)
	coachSvc := business.NewCoachService(repos.Event, repos.Goal, coach, scheduler, cfg.LLMDailyCallsPerUser)
	reviewSvc := business.NewReviewService(repos.Event, repos.Goal, coach, cfg.LLMDailyCallsPerUser)
	prefsSvc := business.NewPreferencesService(repos.UserPreferences)

	mux := http.NewServeMux()
	handlers.NewGoalHandler(goalSvc, coachSvc).RegisterRoutes(mux)
	handlers.NewCoachHandler(coachSvc).RegisterRoutes(mux)
	handlers.NewReviewHandler(reviewSvc).RegisterRoutes(mux)
	handlers.NewPreferencesHandler(prefsSvc).RegisterRoutes(mux)
	if calSvc != nil {
		handlers.NewCalendarHandler(calSvc).RegisterRoutes(mux)
	}

	authenticator := svc.SecurityManager().GetAuthenticator(ctx)
	svc.Init(ctx,
		frame.WithHTTPRequestTimeout(cfg.HTTPRequestTimeout),
		frame.WithHTTPMiddleware(requireAuthentication(authenticator)),
		frame.WithHTTPHandler(mux),
	)

	util.Log(ctx).Info("overdo service starting",
		"calendar_enabled", calSvc != nil, "llm_model", cfg.LLMModel)
	if runErr := svc.Run(ctx, ""); runErr != nil {
		util.Log(ctx).WithError(runErr).Fatal("service stopped with error")
	}
}

// requireAuthentication verifies the bearer JWT on every application route
// except the OAuth provider redirects, which carry a signed state instead.
// Frame serves /healthz, /livez and /readyz outside this handler chain.
func requireAuthentication(authenticator security.Authenticator) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		authed := httptor.AuthenticationMiddleware(next, authenticator)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, handlers.OAuthCallbackPrefix) {
				next.ServeHTTP(w, r)
				return
			}
			authed.ServeHTTP(w, r)
		})
	}
}

func buildCalendarService(
	ctx context.Context,
	cfg *appconfig.Config,
	repos *repository.Repositories,
) *business.CalendarService {
	encKey, err := cfg.EncryptionKey()
	if err != nil {
		util.Log(ctx).WithError(err).Fatal("invalid token encryption key")
	}
	stateSecret, err := cfg.StateSecret()
	if err != nil {
		util.Log(ctx).WithError(err).Fatal("invalid oauth state secret")
	}

	httpClient := client.NewHTTPClient(ctx, client.WithHTTPTimeout(cfg.CalendarHTTPTimeout))
	providers := make(map[models.CalendarProvider]calendar.Provider)
	if cfg.GoogleClientID != "" {
		providers[models.CalendarProviderGoogle] = calendar.NewGoogleProvider(
			cfg.GoogleClientID, cfg.GoogleClientSecret, cfg.GoogleRedirectURI, httpClient)
	}
	if cfg.MicrosoftClientID != "" {
		providers[models.CalendarProviderMicrosoft] = calendar.NewMicrosoftProvider(
			cfg.MicrosoftClientID, cfg.MicrosoftClientSecret, cfg.MicrosoftRedirectURI, httpClient)
	}

	return business.NewCalendarService(
		repos.CalendarEntry, repos.OAuthToken, repos.UserPreferences,
		providers, encKey,
		business.NewOAuthStateSigner(stateSecret, cfg.OAuthStateTTL),
		cfg.SchedulerSearchWindowDays,
	)
}
