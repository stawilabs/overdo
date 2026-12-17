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
