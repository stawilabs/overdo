package config

import (
	"os"
	"strings"
	"testing"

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
	cfg.QueueConversationInboundURI = "nats://x"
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

func conversationsConfig() Config {
	return Config{
		LLMAPIKey: "k", LLMModel: "m", LLMRequestTimeout: 1, SchedulerSearchWindowDays: 7,
		ConversationsEnabled: true, NotificationServiceURI: "https://notify", NotificationHTTPTimeout: 1,
		ChannelRoutes: "chat=overdo-chat", DefaultChannel: "chat",
		QueueConversationInboundURI: "nats://x", ConversationInboundLimit: 20, ConversationInboundWindow: 1,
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
