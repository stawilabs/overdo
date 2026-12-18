package main

import (
	"testing"

	"github.com/pitabwire/frame/v3/setup"
	"github.com/stretchr/testify/require"

	appconfig "stawi.org/overdo/apps/default/config"
)

// Trustage being away must not keep the database or the messages from being ready.
func TestSetupOrder(t *testing.T) {
	steps := setup.NewRegistry()
	registerSetup(steps, nil, &appconfig.Config{})
	require.Equal(t, []string{"migrate"}, steps.Names(), "nothing else without conversations")

	steps = setup.NewRegistry()
	registerSetup(steps, nil, &appconfig.Config{ConversationsEnabled: true})
	require.Equal(t, []string{"migrate", "templates", "workflows"}, steps.Names())
}
