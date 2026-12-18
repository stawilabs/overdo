package main

import (
	"context"
	"net/http"

	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/client"
	"github.com/pitabwire/frame/v3/config"
	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/queue"
	"github.com/pitabwire/frame/v3/security"
	"github.com/pitabwire/frame/v3/security/interceptors/httptor"
	"github.com/pitabwire/frame/v3/setup"
	"github.com/pitabwire/util"

	appconfig "stawi.org/overdo/apps/default/config"
	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/conversation"
	"stawi.org/overdo/apps/default/service/handlers"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
	"stawi.org/overdo/pkg/calendar"
	"stawi.org/overdo/pkg/llm"
	"stawi.org/overdo/pkg/trustage"
)

const migrationsDir = "migrations/0001"

func main() {
	ctx := context.Background()

	cfg, err := config.LoadWithOIDC[appconfig.Config](ctx)
	if err != nil {
		util.Log(ctx).WithError(err).Fatal("failed to load configuration")
	}

	serviceOpts := []frame.Option{
		frame.WithName("overdo"),
		frame.WithConfig(&cfg),
		frame.WithDatastore(),
	}
	if cfg.ConversationsEnabled {
		serviceOpts = append(serviceOpts, conversation.QueueTrustOptions()...)
	}
	ctx, svc := frame.NewServiceWithContext(ctx, serviceOpts...)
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
	planner := planCheckins(&cfg, repos, svc.QueueManager())

	coach := llm.NewCoach(llm.Config{
		APIKey:     cfg.LLMAPIKey,
		BaseURL:    cfg.LLMBaseURL,
		Model:      cfg.LLMModel,
		FastModel:  cfg.FastModel(),
		Timeout:    cfg.LLMRequestTimeout,
		MaxRetries: cfg.LLMMaxRetries,
		JSONMode:   cfg.LLMJSONMode,
		HTTPClient: newLLMHTTPClient(ctx, &cfg),
	})

	var calSvc *business.CalendarService
	var scheduler business.WorkScheduler
	if cfg.CalendarEnabled() {
		calSvc = buildCalendarService(ctx, &cfg, repos)
		scheduler = calSvc
	}

	goalSvc := business.NewGoalService(repos.Goal, repos.Event)
	coachSvc := business.NewCoachService(
		repos.Event, repos.Goal, repos.LLMUsage, coach, scheduler, cfg.DailyLLMCalls(),
	)
	reviewSvc := business.NewReviewService(repos.Event, repos.Goal, repos.LLMUsage, coach, cfg.DailyLLMCalls())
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
	runtimeOpts := []frame.Option{
		frame.WithHTTPRequestTimeout(cfg.HTTPRequestTimeout),
		frame.WithHTTPMiddleware(requireAuthentication(authenticator)),
		frame.WithHTTPHandler(mux),
	}
	if cfg.ConversationsEnabled {
		starter, inbound := buildConversations(ctx, &cfg, repos, conversation.InboundDeps{
			Goals: goalSvc, Coach: coachSvc, Reviews: reviewSvc, Preferences: prefsSvc, Interpreter: coach,
			Planner: planner,
		})
		handlers.NewConversationHandler(starter).RegisterRoutes(mux)
		runtimeOpts = append(runtimeOpts,
			conversation.SubscriberOptions(cfg.QueueConversationInboundURI, inbound)...)
		runtimeOpts = append(runtimeOpts,
			conversation.CheckinQueueOptions(cfg.QueueCheckinIngestURI, buildCheckinIngester(ctx, &cfg, repos))...)
	}
	svc.Init(ctx, runtimeOpts...)

	util.Log(ctx).Info("overdo service starting",
		"calendar_enabled", calSvc != nil, "conversations_enabled", cfg.ConversationsEnabled, "llm_model", cfg.LLMModel)
	if runErr := svc.Run(ctx, ""); runErr != nil {
		util.Log(ctx).WithError(runErr).Fatal("service stopped with error")
	}
}

// planCheckins has check-ins planned from every event that repos stores from now
// on. Without conversations there are none, and the planner is nil.
func planCheckins(
	cfg *appconfig.Config,
	repos *repository.Repositories,
	publisher conversation.Publisher,
) *conversation.Planner {
	if !cfg.ConversationsEnabled {
		return nil
	}
	planner := conversation.NewPlanner(conversation.PlannerDeps{
		Goals: repos.Goal, Events: repos.Event, Preferences: repos.UserPreferences,
		Checkins: repos.Checkin, Queue: publisher,
	})
	repos.Event = repository.NewObservedEventRepository(repos.Event, planner)
	return planner
}

// buildCheckinIngester wires the worker that hands planned check-ins to Trustage.
func buildCheckinIngester(
	ctx context.Context,
	cfg *appconfig.Config,
	repos *repository.Repositories,
) queue.SubscribeWorker {
	events, err := trustage.NewEvents(ctx, cfg, cfg.TrustageServiceURI, cfg.TrustageHTTPTimeout)
	if err != nil {
		util.Log(ctx).WithError(err).Fatal("failed to create trustage client")
	}
	return conversation.NewCheckinIngester(repos.Checkin, events, 0)
}

// requireAuthentication verifies the bearer JWT on every application route.
// Frame serves /healthz, /livez and /readyz outside this handler chain.
func requireAuthentication(authenticator security.Authenticator) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return httptor.AuthenticationMiddleware(next, authenticator)
	}
}

// newLLMHTTPClient builds the client for the model endpoint. Without
// WithHTTPNoAuth Frame would replace its API key with this service's token.
func newLLMHTTPClient(ctx context.Context, cfg *appconfig.Config) *http.Client {
	return client.NewHTTPClient(ctx, client.WithHTTPTimeout(cfg.LLMRequestTimeout), client.WithHTTPNoAuth())
}

// newCalendarHTTPClient builds the client for Google and Microsoft, which must
// see the person's own token and never this service's.
func newCalendarHTTPClient(ctx context.Context, cfg *appconfig.Config) *http.Client {
	return client.NewHTTPClient(ctx, client.WithHTTPTimeout(cfg.CalendarHTTPTimeout), client.WithHTTPNoAuth())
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

	httpClient := newCalendarHTTPClient(ctx, cfg)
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

// buildConversations wires conversations to the notification service: what
// opens one, and the worker that answers inbound messages. deps brings the
// services the worker acts through; the rest is filled in here.
func buildConversations(
	ctx context.Context,
	cfg *appconfig.Config,
	repos *repository.Repositories,
	deps conversation.InboundDeps,
) (*conversation.Starter, queue.SubscribeWorker) {
	routes, err := cfg.ChannelRouteMap()
	if err != nil {
		util.Log(ctx).WithError(err).Fatal("invalid channel routes")
	}
	notifier, err := conversation.NewNotificationClient(
		ctx, cfg, cfg.NotificationServiceURI, cfg.NotificationHTTPTimeout)
	if err != nil {
		util.Log(ctx).WithError(err).Fatal("failed to create notification client")
	}
	messenger := conversation.NewMessenger(notifier, routes, cfg.DefaultChannel)
	starter := conversation.NewStarter(
		repos.Conversation, repos.State, deps.Preferences, messenger, routes, cfg.DefaultChannel)

	deps.Conversations = repos.Conversation
	deps.Turns = repos.Turn
	deps.States = repos.State
	deps.Usage = repos.LLMUsage
	deps.Messenger = messenger
	deps.Routes = routes
	deps.DefaultChannel = cfg.DefaultChannel
	deps.Partitions = cfg.ConversationPartitions
	deps.InboundLimit = cfg.ConversationInboundLimit
	deps.InboundWindow = cfg.ConversationInboundWindow
	deps.DailyLLMCalls = cfg.DailyLLMCalls()
	return starter, conversation.NewInboundHandler(deps)
}
