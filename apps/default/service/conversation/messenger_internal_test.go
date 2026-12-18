package conversation_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	appconfig "stawi.org/overdo/apps/default/config"
	"stawi.org/overdo/apps/default/service/conversation"
)

var testRoutes = map[string]string{"chat": "overdo-chat", "sms": "overdo-sms"}

func TestMessengerBuildsNotification(t *testing.T) {
	fake, client := newFakeNotifier(t)
	m := conversation.NewMessenger(client, testRoutes, "chat")

	require.NoError(t, m.Send(t.Context(), "user-1", "sms", "msg-1", "hello there"))

	sent := fake.Sent()
	require.Len(t, sent, 1)
	n := sent[0]
	require.Equal(t, "msg-1", n.GetId())
	require.Equal(t, "user-1", n.GetRecipient().GetProfileId())
	require.Equal(t, "overdo-sms", n.GetRouteId())
	require.Equal(t, "sms", n.GetType())
	require.Equal(t, "hello there", n.GetData())
	require.True(t, n.GetAutoRelease())
	require.True(t, n.GetOutBound())
}

func TestUnknownChannelUsesDefault(t *testing.T) {
	fake, client := newFakeNotifier(t)
	m := conversation.NewMessenger(client, testRoutes, "chat")

	require.NoError(t, m.Send(t.Context(), "user-1", "carrier-pigeon", "msg-2", "hi"))

	sent := fake.Sent()
	require.Len(t, sent, 1)
	require.Equal(t, "overdo-chat", sent[0].GetRouteId())
	require.Equal(t, "chat", sent[0].GetType())
}

// The service config must satisfy what the notification client needs.
var _ conversation.NotificationConfig = (*appconfig.Config)(nil)
