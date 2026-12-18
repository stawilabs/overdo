package config

import (
	"strings"
	"testing"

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
