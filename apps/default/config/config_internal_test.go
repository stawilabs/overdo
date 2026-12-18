package config

import (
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
	cfg.TokenEncryptionKey = strings.Repeat("00", 32)
	cfg.OAuthStateSecret = strings.Repeat("ab", 32)
	require.ErrorContains(t, cfg.ValidateRuntime(), "all zeros")

	cfg.TokenEncryptionKey = strings.Repeat("0f", 32)
	require.NoError(t, cfg.ValidateRuntime())

	cfg.TokenEncryptionKey = "0f0f"
	require.ErrorContains(t, cfg.ValidateRuntime(), "32 bytes")

	require.ErrorContains(t, (&Config{}).ValidateRuntime(), "LLM_API_KEY")
}

func TestValidateConversations(t *testing.T) {
	cfg := Config{
		LLMAPIKey: "k", LLMModel: "m", LLMRequestTimeout: 1, SchedulerSearchWindowDays: 7,
		ConversationsEnabled: true, NotificationServiceURI: "https://notify", NotificationHTTPTimeout: 1,
		ChannelRoutes: "chat=overdo-chat, sms=overdo-sms", DefaultChannel: "chat",
		QueueConversationInboundURI: "mem://x", ConversationInboundLimit: 20, ConversationInboundWindow: 1,
		ConversationPartitions: []string{"t/p"},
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
	"&consumer_durable_name=overdo&consumer_backoff=5m,15m,1h&consumer_max_deliver=-1"

// A reply must survive an outage of any length, so the queue has to keep the
// message and wait between deliveries.
func TestDeployedInboundQueueKeepsMessages(t *testing.T) {
	cfg := conversationsConfig()
	cfg.ServiceEnvironment = "production"
	require.NoError(t, cfg.ValidateRuntime())
	cfg.QueueConversationInboundURI = "gcppubsub://projects/p/subscriptions/s"
	require.NoError(t, cfg.ValidateRuntime(), "other brokers are configured elsewhere")

	for name, tt := range map[string]struct{ old, new, want string }{
		"plain nats":       {"jetstream=true&", "", "jetstream=true"},
		"jetstream off":    {"jetstream=true", "jetstream=false", "jetstream=true"},
		"ephemeral":        {"&consumer_durable_name=overdo", "", "consumer_durable_name"},
		"no backoff":       {"&consumer_backoff=5m,15m,1h", "", "consumer_backoff"},
		"short first wait": {"5m,", "30s,", "consumer_backoff"},
		"short later wait": {"15m", "1m", "consumer_backoff"},
		"not a duration":   {"15m", "soon", "consumer_backoff"},
		"default limit":    {"&consumer_max_deliver=-1", "", "consumer_max_deliver=-1"},
		"a limit":          {"max_deliver=-1", "max_deliver=10", "consumer_max_deliver=-1"},
		"acks for all":     {"&consumer_max", "&consumer_ack_policy=all&consumer_max", "explicit"},
		"no acks":          {"&consumer_max", "&consumer_ack_policy=none&consumer_max", "explicit"},
		"unreadable":       {"nats:4222", "nats:42 22", "not a valid URI"},
	} {
		t.Run(name, func(t *testing.T) {
			require.Contains(t, durableURI, tt.old)
			bad := conversationsConfig()
			bad.QueueConversationInboundURI = strings.Replace(durableURI, tt.old, tt.new, 1)
			require.NoError(t, bad.ValidateRuntime(), "anything goes in development")
			bad.ServiceEnvironment = "staging"
			err := bad.ValidateRuntime()
			require.ErrorContains(t, err, tt.want)
			require.NotContains(t, err.Error(), "secret")
		})
	}
}

// The URI people copy from the README must be one the service accepts.
func TestDocumentedInboundURIIsAccepted(t *testing.T) {
	readme, err := os.ReadFile("../../../README.md")
	require.NoError(t, err)
	cfg := conversationsConfig()
	cfg.ServiceEnvironment = "production"
	cfg.QueueConversationInboundURI = regexp.MustCompile(`nats://\S+`).FindString(string(readme))
	require.NotEmpty(t, cfg.QueueConversationInboundURI)
	require.NoError(t, cfg.ValidateRuntime())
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
	}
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
