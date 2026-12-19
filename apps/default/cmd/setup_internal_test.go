package main

import (
	"testing"
	"time"

	"github.com/pitabwire/frame/v3/setup"
	"github.com/stretchr/testify/require"

	appconfig "stawi.org/overdo/apps/default/config"
)

func TestSetupOrder(t *testing.T) {
	steps := setup.NewRegistry()
	registerSetup(steps, nil, &appconfig.Config{})
	require.Equal(t, []string{"migrate"}, steps.Names(), "nothing else without conversations")

	steps = setup.NewRegistry()
	registerSetup(steps, nil, &appconfig.Config{ConversationsEnabled: true})
	require.Equal(t, []string{"migrate", "conversations"}, steps.Names())
	require.ErrorContains(t, steps.Run(t.Context(), "conversations"), "NOTIFICATION_SERVICE_URI",
		"checked when it is needed, not by a job that only migrates")
}

// One service being away must not keep the other from being set up.
func TestSetupTriesBothServices(t *testing.T) {
	// Without OAuth2 settings neither client can be made.
	err := setUpConversations(t.Context(), &appconfig.Config{
		ConversationsEnabled:   true,
		NotificationServiceURI: "https://notification.example.org", NotificationHTTPTimeout: time.Second,
		TrustageServiceURI: "https://trustage.example.org", TrustageHTTPTimeout: time.Second,
		TrustageCallbackEndpoint: "https://overdo.example.org", ConversationPartitions: []string{"t/p"},
	})
	require.ErrorContains(t, err, "notification client")
	require.ErrorContains(t, err, "trustage workflow client")
}
