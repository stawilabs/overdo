package config

import (
	"math"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	frameconfig "github.com/pitabwire/frame/v3/config"
	"github.com/stretchr/testify/require"
)

func TestValidateRuntime(t *testing.T) {
	cfg := Config{LLMAPIKey: "k", LLMModel: "m", LLMRequestTimeout: 1, SchedulerSearchWindowDays: 7}
	require.NoError(t, cfg.ValidateRuntime(), "calendar disabled needs no keys")

	cfg.GoogleClientID = "id"
	cfg.GoogleClientSecret = "s"
	cfg.GoogleRedirectURI = "https://x/cb"
	cfg.OAuthStateTTL = 1
	cfg.GoogleCalendarQPS, cfg.MicrosoftCalendarQPS, cfg.MaxReplicas = 10, 10, 5
	cfg.QueueCalendarOpsURI = "mem://x"
	cfg.CalendarUserMinInterval, cfg.CalendarHTTPTimeout = time.Second, 15*time.Second
	cfg.TokenEncryptionKey = strings.Repeat("00", 32)
	cfg.OAuthStateSecret = strings.Repeat("ab", 32)
	require.ErrorContains(t, cfg.ValidateRuntime(), "all zeros")

	cfg.TokenEncryptionKey = strings.Repeat("0f", 32)
	require.NoError(t, cfg.ValidateRuntime())

	cfg.TokenEncryptionKey = "0f0f"
	require.ErrorContains(t, cfg.ValidateRuntime(), "32 bytes")

	require.ErrorContains(t, (&Config{}).ValidateRuntime(), "LLM_API_KEY")
}

// The first release goes out with conversations off and no calendar. It knows nothing of
// queues, so none may be asked of it.
func TestProductionStartsWithoutConversations(t *testing.T) {
	for _, name := range []string{
		"CONVERSATIONS_ENABLED", "GOOGLE_CLIENT_ID", "MICROSOFT_CLIENT_ID", "QUEUE_CALENDAR_OPS_URI",
		"QUEUE_CONVERSATION_INBOUND_URI", "QUEUE_CHECKIN_INGEST_URI", "QUEUE_JOBS_URI",
	} {
		t.Setenv(name, "") // restores it afterwards
		require.NoError(t, os.Unsetenv(name))
	}
	t.Setenv("SERVICE_ENVIRONMENT", "production")
	t.Setenv("CONVERSATIONS_ENABLED", "false")
	t.Setenv("LLM_API_KEY", "k")
	t.Setenv("LLM_MODEL", "m")
	cfg, err := frameconfig.FromEnv[Config]()
	require.NoError(t, err)
	require.True(t, cfg.inDeployedEnvironment())
	require.NoError(t, cfg.ValidateRuntime())
	require.False(t, cfg.CalendarEnabled())

	cfg.GoogleClientID = "id"
	require.ErrorContains(t, cfg.ValidateRuntime(), "QUEUE_CALENDAR_OPS_URI must not be mem://")
}

// Each of these would let the calendar exceed a provider's limits.
func TestCalendarLimitsAreRequired(t *testing.T) {
	valid := func(t *testing.T) Config {
		t.Helper()
		t.Setenv("LLM_API_KEY", "k")
		t.Setenv("LLM_MODEL", "m")
		t.Setenv("GOOGLE_CLIENT_ID", "id")
		t.Setenv("GOOGLE_CLIENT_SECRET", "s")
		t.Setenv("GOOGLE_REDIRECT_URI", "https://x/cb")
		t.Setenv("TOKEN_ENCRYPTION_KEY", strings.Repeat("0f", 32))
		t.Setenv("OAUTH_STATE_SECRET", strings.Repeat("ab", 32))
		cfg, err := frameconfig.FromEnv[Config]()
		require.NoError(t, err)
		return cfg
	}
	cfg := valid(t)
	require.NoError(t, cfg.ValidateRuntime(), "the defaults do")
	cfg.CalendarPublicURL = "https://x/overdo/calendar"
	cfg.ServiceEnvironment, cfg.QueueCalendarOpsURI = "production", durableURI
	require.NoError(t, cfg.ValidateRuntime())
	for want, change := range map[string]func(*Config){
		"GOOGLE_CALENDAR_QPS":        func(c *Config) { c.GoogleCalendarQPS = 0 },
		"MICROSOFT_CALENDAR_QPS":     func(c *Config) { c.MicrosoftCalendarQPS = math.NaN() },
		"MAX_REPLICAS":               func(c *Config) { c.MaxReplicas = 0 },
		"CALENDAR_USER_MIN_INTERVAL": func(c *Config) { c.CalendarUserMinInterval = time.Millisecond },
		"CALENDAR_HTTP_TIMEOUT":      func(c *Config) { c.CalendarHTTPTimeout = time.Minute },
		"QUEUE_CALENDAR_OPS_URI is":  func(c *Config) { c.QueueCalendarOpsURI = "" },
		"QUEUE_CALENDAR_OPS_URI":     func(c *Config) { c.ServiceEnvironment = "production" },
		"CALENDAR_PUBLIC_URL":        func(c *Config) { c.CalendarPublicURL = "http://x/overdo/calendar" },
		"ends in /calendar":          func(c *Config) { c.CalendarPublicURL = "https://x/overdo/calendar/" },
	} {
		broken := valid(t)
		change(&broken)
		require.ErrorContains(t, broken.ValidateRuntime(), want)
	}
}

func TestValidateConversations(t *testing.T) {
	cfg := Config{
		LLMAPIKey: "k", LLMModel: "m", LLMRequestTimeout: 1, SchedulerSearchWindowDays: 7,
		ConversationsEnabled: true, NotificationServiceURI: "https://notify", NotificationHTTPTimeout: 1,
		ChannelRoutes: "chat=overdo-chat, sms=overdo-sms", DefaultChannel: "chat",
		QueueConversationInboundURI: "mem://x", ConversationInboundLimit: 20, ConversationInboundWindow: 1,
		ConversationPartitions: []string{"t/p"},
		TrustageServiceURI:     "https://trustage", TrustageHTTPTimeout: 1, QueueCheckinIngestURI: durableURI,
		QueueJobsURI: durableURI, JobCallers: []string{"service_trustage"},
	}
	require.NoError(t, cfg.ValidateRuntime())

	routes, err := cfg.ChannelRouteMap()
	require.NoError(t, err)
	require.Equal(t, map[string]string{"chat": "overdo-chat", "sms": "overdo-sms"}, routes)

	cfg.ServiceEnvironment = "production"
	require.ErrorContains(t, cfg.ValidateRuntime(), "mem://")
	cfg.QueueConversationInboundURI = durableURI
	require.NoError(t, cfg.ValidateRuntime())

	cfg.DefaultChannel = "voice"
	require.ErrorContains(t, cfg.ValidateRuntime(), "DEFAULT_CHANNEL")
	cfg.DefaultChannel = "chat"
	cfg.ConversationPartitions = []string{"only-tenant"}
	require.ErrorContains(t, cfg.ValidateRuntime(), "tenant/partition")
	cfg.ConversationPartitions = []string{"t/p"}
	cfg.NotificationServiceURI = ""
	require.ErrorContains(t, cfg.ValidateRuntime(), "NOTIFICATION_SERVICE_URI")

	cfg.ConversationsEnabled = false
	require.NoError(t, cfg.ValidateRuntime(), "disabled conversations need no settings")
}

const durableURI = "nats://svc:secret@nats:4222?jetstream=true&subject=in&stream_name=IN" +
	"&consumer_durable_name=overdo&consumer_backoff=5m,15m,1h&consumer_max_deliver=-1" +
	"&receive_batch_max_batch_size=1&receive_batch_max_handlers=1"

// Replies and check-ins must survive an outage of any length, so a queue has to
// keep the message and wait between deliveries.
func TestDeployedQueuesKeepMessages(t *testing.T) {
	cfg := conversationsConfig()
	cfg.ServiceEnvironment = "production"
	require.NoError(t, cfg.ValidateRuntime())
	cfg.QueueConversationInboundURI = "gcppubsub://projects/p/subscriptions/s"
	require.NoError(t, cfg.ValidateRuntime(), "other brokers are configured elsewhere")

	set := map[string]func(*Config, string){
		"QUEUE_CONVERSATION_INBOUND_URI": func(c *Config, uri string) { c.QueueConversationInboundURI = uri },
		"QUEUE_CHECKIN_INGEST_URI":       func(c *Config, uri string) { c.QueueCheckinIngestURI = uri },
		"QUEUE_JOBS_URI":                 func(c *Config, uri string) { c.QueueJobsURI = uri },
	}
	for name, tt := range map[string]struct{ old, new, want string }{
		"plain nats":       {"jetstream=true&", "", "jetstream=true"},
		"jetstream off":    {"jetstream=true", "jetstream=false", "jetstream=true"},
		"ephemeral":        {"&consumer_durable_name=overdo", "", "consumer_durable_name"},
		"no backoff":       {"&consumer_backoff=5m,15m,1h", "", "consumer_backoff"},
		"short first wait": {"5m,", "30s,", "consumer_backoff"},
		"short later wait": {"15m", "50s", "consumer_backoff"},
		"not a duration":   {"15m", "soon", "consumer_backoff"},
		"default limit":    {"&consumer_max_deliver=-1", "", "consumer_max_deliver=-1"},
		"a limit":          {"max_deliver=-1", "max_deliver=10", "consumer_max_deliver=-1"},
		"acks for all":     {"&consumer_max", "&consumer_ack_policy=all&consumer_max", "explicit"},
		"no acks":          {"&consumer_max", "&consumer_ack_policy=none&consumer_max", "explicit"},
		"default batch":    {"&receive_batch_max_batch_size=1", "", "receive_batch_max_batch_size=1"},
		"a batch":          {"max_batch_size=1", "max_batch_size=10", "receive_batch_max_batch_size=1"},
		"default handlers": {"&receive_batch_max_handlers=1", "", "receive_batch_max_handlers=1"},
		"more handlers":    {"max_handlers=1", "max_handlers=2", "receive_batch_max_handlers=1"},
		"unreadable":       {"nats:4222", "nats:42 22", "not a valid URI"},
	} {
		t.Run(name, func(t *testing.T) {
			require.Contains(t, durableURI, tt.old)
			for variable, setURI := range set {
				bad := conversationsConfig()
				setURI(&bad, strings.Replace(durableURI, tt.old, tt.new, 1))
				require.NoError(t, bad.ValidateRuntime(), "anything goes in development")
				bad.ServiceEnvironment = "staging"
				err := bad.ValidateRuntime()
				require.ErrorContains(t, err, variable)
				require.ErrorContains(t, err, tt.want)
				require.NotContains(t, err.Error(), "secret")
			}
		})
	}
}

// A job is a short piece of work, so it may come back sooner than a message.
func TestJobsMayComeBackAfterAMinute(t *testing.T) {
	cfg := conversationsConfig()
	cfg.ServiceEnvironment = "production"
	sooner := strings.Replace(durableURI, "=5m,", "=1m,5m,", 1)
	cfg.QueueJobsURI = sooner
	require.NoError(t, cfg.ValidateRuntime())
	cfg.QueueCheckinIngestURI = sooner
	require.ErrorContains(t, cfg.ValidateRuntime(), "QUEUE_CHECKIN_INGEST_URI needs a consumer_backoff of at least 5m")

	// All tries of a fire have to fit in that minute, or it would run twice.
	cfg = conversationsConfig()
	cfg.NotificationHTTPTimeout = 15 * time.Second
	require.NoError(t, cfg.ValidateRuntime())
	cfg.NotificationHTTPTimeout++
	require.ErrorContains(t, cfg.ValidateRuntime(), "NOTIFICATION_HTTP_TIMEOUT must be at most 15s")
}

func TestCheckinsRequireTrustage(t *testing.T) {
	for want, spoil := range map[string]func(*Config){
		"TRUSTAGE_SERVICE_URI is required":     func(c *Config) { c.TrustageServiceURI = " " },
		"TRUSTAGE_HTTP_TIMEOUT":                func(c *Config) { c.TrustageHTTPTimeout = 0 },
		"QUEUE_CHECKIN_INGEST_URI is required": func(c *Config) { c.QueueCheckinIngestURI = " " },
		"QUEUE_CHECKIN_INGEST_URI must not be mem://": func(c *Config) {
			c.QueueCheckinIngestURI, c.ServiceEnvironment = "mem://overdo.checkins.ingest", "production"
		},
	} {
		cfg := conversationsConfig()
		spoil(&cfg)
		require.ErrorContains(t, cfg.ValidateRuntime(), want)
		cfg.ConversationsEnabled = false
		require.NoError(t, cfg.ValidateRuntime(), "not needed while conversations are off")
	}
}

// The URIs people copy from the docs must be ones the service accepts.
func TestDocumentedQueueURIsAreAccepted(t *testing.T) {
	docs, err := os.ReadFile("../../../docs/conversations.md")
	require.NoError(t, err)
	cfg := conversationsConfig()
	cfg.ServiceEnvironment = "production"
	uris := regexp.MustCompile(`nats://\w\S+`).FindAllString(string(docs), -1)
	require.Len(t, uris, 4)
	cfg.QueueConversationInboundURI, cfg.QueueCheckinIngestURI, cfg.QueueJobsURI = uris[0], uris[1], uris[2]
	require.Contains(t, uris[1], "subject=overdo.checkins.ingest&")
	require.Contains(t, uris[2], "subject=overdo.jobs&")
	require.Contains(t, uris[3], "subject=overdo.calendar.ops&")
	require.NoError(t, cfg.ValidateRuntime())
	require.Empty(t, cfg.validateQueue("QUEUE_CALENDAR_OPS_URI", uris[3], minQueueBackoff))
}

// A model call that outlasts the lease on its message would be done twice.
func TestModelCallsMustFitTheTurnLease(t *testing.T) {
	for _, tt := range []struct {
		timeout time.Duration
		retries int
		ok      bool
	}{
		{45 * time.Second, 2, true}, // the defaults
		{165 * time.Second, 0, true},
		{166 * time.Second, 0, false},
		{56 * time.Second, 2, false},
		{time.Second, 1 << 40, false},
		{time.Second, -1, false},
	} {
		cfg := conversationsConfig()
		cfg.LLMRequestTimeout, cfg.LLMMaxRetries = tt.timeout, tt.retries
		err := cfg.ValidateRuntime()
		if tt.ok {
			require.NoError(t, err, tt)
			continue
		}
		require.ErrorContains(t, err, "LLM_MAX_RETRIES", tt)
		cfg.ConversationsEnabled = false
		if tt.retries >= 0 {
			require.NoError(t, cfg.ValidateRuntime(), "the API has no lease")
		}
	}
}

func conversationsConfig() Config {
	return Config{
		LLMAPIKey: "k", LLMModel: "m", LLMRequestTimeout: 1, SchedulerSearchWindowDays: 7,
		ConversationsEnabled: true, NotificationServiceURI: "https://notify", NotificationHTTPTimeout: 1,
		ChannelRoutes: "chat=overdo-chat", DefaultChannel: "chat",
		QueueConversationInboundURI: durableURI, ConversationInboundLimit: 20, ConversationInboundWindow: 1,
		ConversationPartitions: []string{"t/p"},
		TrustageServiceURI:     "https://trustage", TrustageHTTPTimeout: 1, QueueCheckinIngestURI: durableURI,
		QueueJobsURI: durableURI, JobCallers: []string{"service_trustage"},
	}
}

func TestListsAreTrimmed(t *testing.T) {
	cfg := conversationsConfig()
	cfg.JobCallers = []string{" service_trustage", "", "ops "}
	cfg.ConversationPartitions = []string{"t/p ", " t/q"}
	require.NoError(t, cfg.ValidateRuntime())
	require.Equal(t, []string{"service_trustage", "ops"}, cfg.JobCallerNames())
	require.Equal(t, []string{"t/p", "t/q"}, cfg.Partitions())

	cfg.JobCallers = []string{" "}
	require.ErrorContains(t, cfg.ValidateRuntime(), "JOB_CALLERS", "or no check-in would ever fire")
	cfg.ConversationPartitions = []string{""}
	require.ErrorContains(t, cfg.ValidateRuntime(), "CONVERSATION_PARTITIONS")
	require.ErrorContains(t, cfg.ValidateSetup(), "CONVERSATION_PARTITIONS")
	cfg.ConversationsEnabled = false
	require.NoError(t, cfg.ValidateRuntime())
}

func TestConversationsRequireNotificationURI(t *testing.T) {
	cfg := conversationsConfig()
	require.NoError(t, cfg.ValidateRuntime())
	for _, uri := range []string{"", "  "} {
		cfg.NotificationServiceURI = uri
		require.ErrorContains(t, cfg.ValidateRuntime(), "NOTIFICATION_SERVICE_URI")
	}
	cfg.ConversationsEnabled = false
	require.NoError(t, cfg.ValidateRuntime(), "not needed while conversations are off")
}

func TestInboundQueueIsRequired(t *testing.T) {
	cfg := conversationsConfig()
	cfg.QueueConversationInboundURI = " "
	require.ErrorContains(t, cfg.ValidateRuntime(), "QUEUE_CONVERSATION_INBOUND_URI is required")
}

func TestMemInboundRefusedInProduction(t *testing.T) {
	for env, refused := range map[string]bool{
		"": false, "development": false, "staging": true, "production": true, "Production": true,
	} {
		cfg := conversationsConfig()
		cfg.QueueConversationInboundURI = "mem://overdo.conversation.inbound"
		cfg.ServiceEnvironment = env
		if refused {
			require.ErrorContains(t, cfg.ValidateRuntime(), "mem://", env)
		} else {
			require.NoError(t, cfg.ValidateRuntime(), env)
		}
	}
}

func TestDailyLLMCalls(t *testing.T) {
	five, zero := 5, 0
	tests := []struct {
		name          string
		set           *int
		conversations bool
		want          int
	}{
		{"unset, conversations off", nil, false, 60},
		{"unset, conversations on", nil, true, 30},
		{"explicit value wins", &five, true, 5},
		{"explicit zero disables", &zero, true, 0},
		{"explicit zero, conversations off", &zero, false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{LLMDailyCallsPerUser: tt.set, ConversationsEnabled: tt.conversations}
			require.Equal(t, tt.want, cfg.DailyLLMCalls())
		})
	}
}

func TestDailyLLMCallsFromEnv(t *testing.T) {
	t.Setenv("LLM_DAILY_CALLS_PER_USER", "0")
	cfg, err := frameconfig.FromEnv[Config]()
	require.NoError(t, err)
	require.Equal(t, 0, cfg.DailyLLMCalls(), "an explicit 0 is kept, not replaced by a default")

	t.Setenv("LLM_DAILY_CALLS_PER_USER", "")
	_ = os.Unsetenv("LLM_DAILY_CALLS_PER_USER")
	cfg, err = frameconfig.FromEnv[Config]()
	require.NoError(t, err)
	require.Equal(t, 60, cfg.DailyLLMCalls())
}

func TestTrustageMayRunJobsByDefault(t *testing.T) {
	cfg, err := frameconfig.FromEnv[Config]()
	require.NoError(t, err)
	require.Equal(t, []string{"service_trustage"}, cfg.JobCallers)
}

func TestValidateSetup(t *testing.T) {
	cfg := conversationsConfig()
	require.ErrorContains(t, cfg.ValidateSetup(), "TRUSTAGE_CALLBACK_ENDPOINT")
	cfg.Oauth2ResourceAudience = "overdo" // not an address
	require.ErrorContains(t, cfg.ValidateSetup(), "TRUSTAGE_CALLBACK_ENDPOINT")
	cfg.Oauth2ResourceAudience = "https://api.example.org/overdo/"
	require.NoError(t, cfg.ValidateSetup())
	require.Equal(t, "https://api.example.org/overdo", cfg.CallbackEndpoint())
	cfg.TrustageCallbackEndpoint = "http://overdo.stawi.svc:80/"
	require.Equal(t, "http://overdo.stawi.svc:80", cfg.CallbackEndpoint())

	cfg.LLMAPIKey = ""
	require.NoError(t, cfg.ValidateSetup(), "it needs no model")
	cfg.TrustageServiceURI, cfg.NotificationServiceURI = "", ""
	require.ErrorContains(t, cfg.ValidateSetup(), "TRUSTAGE_SERVICE_URI")
	require.ErrorContains(t, cfg.ValidateSetup(), "NOTIFICATION_SERVICE_URI")
	cfg.ConversationsEnabled = false
	require.NoError(t, cfg.ValidateSetup(), "nothing to set up")
}
