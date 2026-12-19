package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"time"
	_ "time/tzdata" // the image has no timezone database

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

// Directories of the image, relative to the working directory.
const (
	migrationsDir = "migrations/0001"
	workflowsDir  = "workflows"
)

// stepConversations is the setup step beside Frame's own.
const stepConversations = "conversations"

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
	if cfg.ConversationsEnabled || cfg.CalendarEnabled() { // whatever consumes queues
		serviceOpts = append(serviceOpts, conversation.QueueTrustOptions()...)
	}
	ctx, svc := frame.NewServiceWithContext(ctx, serviceOpts...)
	defer svc.Stop(ctx)

	// Setup process (argv "setup", DO_SETUP): everything that is done once per
	// deployment, then exit. "migrate" and DO_MIGRATION only migrate.
	registerSetup(svc.Setup(), svc, &cfg)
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
		calSvc = buildCalendarService(ctx, &cfg, repos, svc.QueueManager())
		scheduler = calSvc
		repos.Event = calSvc.Follow(repos.Event)
	}

	goalSvc := business.NewGoalService(repos.Goal, repos.Event)
	coachSvc := business.NewCoachService(
		repos.Event, repos.Goal, repos.LLMUsage, coach, scheduler, cfg.DailyLLMCalls(),
	)
	reviewSvc := business.NewReviewService(repos.Event, repos.Goal, repos.LLMUsage, coach, cfg.DailyLLMCalls())
	prefsSvc := business.NewPreferencesService(repos.UserPreferences)

	mux := http.NewServeMux()
	serveAPI(mux, goalSvc, coachSvc, reviewSvc, prefsSvc, calSvc)

	authenticator := svc.SecurityManager().GetAuthenticator(ctx)
	runtimeOpts := []frame.Option{
		frame.WithHTTPRequestTimeout(cfg.HTTPRequestTimeout),
		frame.WithHTTPHandler(mux),
	}
	var withoutToken []string
	booking := conversation.BookingDeps{Calendar: calSvc, Goals: repos.Goal, Planner: planner}
	if cfg.ConversationsEnabled {
		deps := buildConversations(ctx, &cfg, repos, conversation.InboundDeps{
			Goals: goalSvc, Coach: coachSvc, Reviews: reviewSvc, Preferences: prefsSvc, Interpreter: coach,
			Planner: planner, Calendar: calSvc,
		})
		runtimeOpts = append(runtimeOpts, serveConversations(ctx, &cfg, repos, svc, mux, deps)...)
		booking.Conversations, booking.States = deps.Conversations, deps.States
		booking.Preferences, booking.Messenger = prefsSvc, deps.Messenger
		withoutToken = serveCalendarPages(ctx, &cfg, mux, deps)
	}
	runtimeOpts = append(runtimeOpts,
		frame.WithHTTPMiddleware(requireAuthentication(authenticator, withoutToken...)))
	if calSvc != nil {
		runtimeOpts = append(runtimeOpts,
			conversation.CalendarQueueOptions(cfg.QueueCalendarOpsURI, conversation.NewBookingWorker(booking))...)
	}
	svc.Init(ctx, runtimeOpts...)

	util.Log(ctx).Info("overdo service starting",
		"calendar_enabled", calSvc != nil, "conversations_enabled", cfg.ConversationsEnabled, "llm_model", cfg.LLMModel)
	if runErr := svc.Run(ctx, ""); runErr != nil {
		util.Log(ctx).WithError(runErr).Fatal("service stopped with error")
	}
}

// serveAPI registers the routes of the API on mux. calendar may be nil.
func serveAPI(
	mux *http.ServeMux,
	goals *business.GoalService,
	coach *business.CoachService,
	reviews *business.ReviewService,
	preferences *business.PreferencesService,
	calendars *business.CalendarService,
) {
	handlers.NewGoalHandler(goals, coach).RegisterRoutes(mux)
	handlers.NewCoachHandler(coach).RegisterRoutes(mux)
	handlers.NewReviewHandler(reviews).RegisterRoutes(mux)
	handlers.NewPreferencesHandler(preferences).RegisterRoutes(mux)
	if calendars != nil {
		handlers.NewCalendarHandler(calendars).RegisterRoutes(mux)
	}
}

// registerSetup registers the setup steps in the order they run.
func registerSetup(steps *setup.Registry, svc *frame.Service, cfg *appconfig.Config) {
	steps.RegisterFunc(setup.NameMigrate, func(ctx context.Context) error {
		return repository.Migrate(ctx, svc.DatastoreManager(), migrationsDir)
	})
	if !cfg.ConversationsEnabled {
		return
	}
	steps.RegisterFunc(stepConversations, func(ctx context.Context) error { return setUpConversations(ctx, cfg) })
	steps.RunAfter(stepConversations, setup.NameMigrate)
}

// setUpConversations registers the message templates and the workflows. It is one
// step, as Frame stops at the first that fails and neither should wait for the
// other's service.
func setUpConversations(ctx context.Context, cfg *appconfig.Config) error {
	if err := cfg.ValidateSetup(); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	notifier, err := conversation.NewNotificationClient(
		ctx, cfg, cfg.NotificationServiceURI, cfg.NotificationHTTPTimeout)
	if err != nil {
		err = fmt.Errorf("notification client: %w", err)
	} else {
		err = conversation.SyncTemplates(ctx, notifier, cfg.Partitions())
	}
	return errors.Join(err, trustage.SyncWorkflows(ctx, cfg, cfg.TrustageServiceURI, cfg.TrustageHTTPTimeout,
		os.DirFS(workflowsDir), cfg.CallbackEndpoint()))
}

// planCheckins has check-ins planned from every event and timezone that repos
// stores from now on. Without conversations there are none, and the planner is nil.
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
		Checkins: repos.Checkin, Pending: repos.PendingPlan, Queue: publisher,
	})
	repos.Event = repository.NewObservedEventRepository(repos.Event, planner)
	repos.UserPreferences = repository.NewObservedPreferencesRepository(repos.UserPreferences, planner)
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

// requireAuthentication verifies the bearer JWT on every application route but
// those that are exactly one of the paths in without. Frame serves /healthz, /livez
// and /readyz outside this handler chain.
func requireAuthentication(authenticator security.Authenticator, without ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		authenticated := httptor.AuthenticationMiddleware(next, authenticator)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if slices.Contains(without, r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			authenticated.ServeHTTP(w, r)
		})
	}
}

// serveCalendarPages registers the pages where people connect a calendar, if they
// can, and returns their paths.
func serveCalendarPages(
	ctx context.Context,
	cfg *appconfig.Config,
	mux *http.ServeMux,
	deps conversation.InboundDeps,
) []string {
	if deps.Calendar == nil || cfg.CalendarPublicURL == "" {
		return nil
	}
	connector := &conversation.CalendarConnector{CalendarService: deps.Calendar}
	pages, err := handlers.NewCalendarBrowserHandler(connector, cfg.CalendarPublicURL)
	if err != nil {
		util.Log(ctx).WithError(err).Fatal("invalid calendar address")
	}
	pages.RegisterRoutes(mux)
	return handlers.BrowserPaths()
}

// newLLMHTTPClient builds the client for the model endpoint. Without
// WithHTTPNoAuth Frame would replace its API key with this service's token.
func newLLMHTTPClient(ctx context.Context, cfg *appconfig.Config) *http.Client {
	return client.NewHTTPClient(ctx, client.WithHTTPTimeout(cfg.LLMRequestTimeout), client.WithHTTPNoAuth())
}

// newCalendarHTTPClient builds the client for Google and Microsoft, which must
// see the person's own token and never this service's. It does not retry: each
// request has to pass the provider's limits, which are applied before the client.
func newCalendarHTTPClient(ctx context.Context, cfg *appconfig.Config) *http.Client {
	return client.NewHTTPClient(ctx, client.WithHTTPTimeout(cfg.CalendarHTTPTimeout), client.WithHTTPNoAuth(),
		client.WithHTTPRetryPolicy(&client.RetryPolicy{
			MaxAttempts: 1, Backoff: func(int) time.Duration { return 0 },
		}))
}

func buildCalendarService(
	ctx context.Context,
	cfg *appconfig.Config,
	repos *repository.Repositories,
	publisher business.QueuePublisher,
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
			cfg.GoogleClientID, cfg.GoogleClientSecret, cfg.GoogleRedirectURI, httpClient,
			calendar.NewLimiter(cfg.GoogleCalendarQPS, cfg.MaxReplicas))
	}
	if cfg.MicrosoftClientID != "" {
		providers[models.CalendarProviderMicrosoft] = calendar.NewMicrosoftProvider(
			cfg.MicrosoftClientID, cfg.MicrosoftClientSecret, cfg.MicrosoftRedirectURI, httpClient,
			calendar.NewLimiter(cfg.MicrosoftCalendarQPS, cfg.MaxReplicas))
	}

	return business.NewCalendarService(business.CalendarDeps{
		Entries: repos.CalendarEntry, Connections: repos.OAuthToken, Preferences: repos.UserPreferences,
		Goals: repos.Goal, Events: repos.Event, Queue: publisher, Work: repos.CalendarWork,
		NoTimers:  !cfg.ConversationsEnabled,
		Providers: providers, EncryptionKey: encKey,
		StateSigner: business.NewOAuthStateSigner(stateSecret, cfg.OAuthStateTTL),
		PublicURL:   cfg.CalendarPublicURL, StartTokens: repos.StartToken,
		SearchDays:  cfg.SchedulerSearchWindowDays,
		MinInterval: cfg.CalendarUserMinInterval, CallTimeout: cfg.CalendarHTTPTimeout,
	})
}

// serveConversations registers the routes of conversations and check-ins on mux
// and returns the options that connect their queues.
func serveConversations(
	ctx context.Context,
	cfg *appconfig.Config,
	repos *repository.Repositories,
	svc *frame.Service,
	mux *http.ServeMux,
	deps conversation.InboundDeps,
) []frame.Option {
	handlers.NewConversationHandler(conversation.NewStarter(
		repos.Conversation, deps.Planner, repos.State, deps.Preferences, deps.Messenger, deps.Routes,
		cfg.DefaultChannel,
	)).RegisterRoutes(mux)
	firer := conversation.NewFirer(conversation.FirerDeps{
		Planner: deps.Planner, Goals: deps.Goals, Conversations: repos.Conversation, States: repos.State,
		Usage: repos.LLMUsage, Messenger: deps.Messenger, Calendar: deps.Calendar,
	})
	maintainer := conversation.NewMaintainer(conversation.MaintainerDeps{
		Planner: deps.Planner, Retention: repos.Retention, Workers: svc.WorkManager(), Calendar: deps.Calendar,
	})
	jobs := conversation.NewJobs(svc.QueueManager())
	handlers.NewJobsHandler(jobs, cfg.JobCallerNames()).RegisterRoutes(mux)
	return slices.Concat(
		conversation.SubscriberOptions(cfg.QueueConversationInboundURI, conversation.NewInboundHandler(deps)),
		conversation.CheckinQueueOptions(cfg.QueueCheckinIngestURI, buildCheckinIngester(ctx, cfg, repos)),
		conversation.JobQueueOptions(cfg.QueueJobsURI, conversation.NewJobWorker(firer, maintainer, jobs)),
	)
}

// buildConversations completes deps, which brings the services that messages act
// through, with what conversations keep and with the notification service.
func buildConversations(
	ctx context.Context,
	cfg *appconfig.Config,
	repos *repository.Repositories,
	deps conversation.InboundDeps,
) conversation.InboundDeps {
	routes, err := cfg.ChannelRouteMap()
	if err != nil {
		util.Log(ctx).WithError(err).Fatal("invalid channel routes")
	}
	notifier, err := conversation.NewNotificationClient(
		ctx, cfg, cfg.NotificationServiceURI, cfg.NotificationHTTPTimeout)
	if err != nil {
		util.Log(ctx).WithError(err).Fatal("failed to create notification client")
	}
	deps.Conversations = repos.Conversation
	deps.Turns = repos.Turn
	deps.States = repos.State
	deps.Usage = repos.LLMUsage
	deps.Messenger = conversation.NewMessenger(notifier, routes, cfg.DefaultChannel)
	deps.Routes = routes
	deps.DefaultChannel = cfg.DefaultChannel
	deps.Partitions = cfg.Partitions()
	deps.InboundLimit = cfg.ConversationInboundLimit
	deps.InboundWindow = cfg.ConversationInboundWindow
	deps.DailyLLMCalls = cfg.DailyLLMCalls()
	return deps
}
