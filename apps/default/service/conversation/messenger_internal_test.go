package conversation_test

import (
	"testing"

	"github.com/pitabwire/util"
	"github.com/stretchr/testify/require"

	appconfig "stawi.org/overdo/apps/default/config"
	"stawi.org/overdo/apps/default/service/conversation"
)

var (
	msgOne = util.IDString()
	msgTwo = util.IDString()
)

var testRoutes = map[string]string{"chat": "overdo-chat", "sms": "overdo-sms"}

func TestMessengerBuildsNotification(t *testing.T) {
	fake, client := newFakeNotifier(t)
	m := conversation.NewMessenger(client, testRoutes, "chat")

	require.NoError(t, m.Send(t.Context(), "user-1", "sms", msgOne, "hello there"))

	sent := fake.Sent()
	require.Len(t, sent, 1)
	n := sent[0]
	require.Equal(t, msgOne, n.GetId())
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

	require.NoError(t, m.Send(t.Context(), "user-1", "carrier-pigeon", msgTwo, "hi"))

	sent := fake.Sent()
	require.Len(t, sent, 1)
	require.Equal(t, "overdo-chat", sent[0].GetRouteId())
	require.Equal(t, "chat", sent[0].GetType())
}

func TestSendRejectsInvalidMessageID(t *testing.T) {
	fake, client := newFakeNotifier(t)
	m := conversation.NewMessenger(client, testRoutes, "chat")

	for _, id := range []string{"", "msg-1", "not-an-xid", "zzzzzzzzzzzzzzzzzzzz"} {
		err := m.Send(t.Context(), "user-1", "chat", id, "hi")
		require.ErrorIs(t, err, conversation.ErrInvalidMessageID, id)
	}
	require.Empty(t, fake.Sent(), "nothing reaches the notification service")
}

// The service config must satisfy what the notification client needs.
var _ conversation.NotificationConfig = (*appconfig.Config)(nil)
