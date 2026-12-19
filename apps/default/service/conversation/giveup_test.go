package conversation_test

import (
	"context"
	"errors"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/frametests"
	"github.com/stretchr/testify/require"

	appconfig "stawi.org/overdo/apps/default/config"
	"stawi.org/overdo/apps/default/service/conversation"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/pkg/metrictest"
)

// unreachable fails to send anything to the people it names.
type unreachable struct {
	conversation.Messenger

	people map[string]bool
	tries  atomic.Int64
}

func (u *unreachable) Send(ctx context.Context, userID, channel, messageID, parentID, text string) error {
	if u.people[userID] {
		u.tries.Add(1)
		return errors.New("no contact")
	}
	return u.Messenger.Send(ctx, userID, channel, messageID, parentID, text)
}

// A message that waits for another try still counts as in hand. As many as may be in
// hand at a time, failing without end, would stop the queue for everyone.
func (s *InboundSuite) TestMessagesThatKeepFailingDoNotStopTheQueue() {
	s.run(func(t *testing.T, e *inboundEnv) {
		messenger := &unreachable{Messenger: e.messenger, people: map[string]bool{"carol": true, "dave": true}}
		e.deps.Messenger = messenger
		e.deps.GiveUpAfter = 3 * time.Second
		before := metrictest.Read(t)

		docs, err := os.ReadFile("../../../../docs/conversations.md")
		require.NoError(t, err)
		uri, err := url.Parse(regexp.MustCompile(`nats://\S+\?\S+`).FindString(string(docs)))
		require.NoError(t, err)
		var server *url.URL
		for _, r := range s.Resources() {
			if ds := r.GetDS(t.Context()); strings.HasPrefix(ds.String(), "nats://") {
				server, err = url.Parse(ds.String())
				require.NoError(t, err)
			}
		}
		uri.Host, uri.User = server.Host, server.User
		query := uri.Query()
		query.Set("consumer_backoff", "1s")
		query.Set("consumer_max_ack_pending", "2")
		uri.RawQuery = query.Encode()

		var cfg appconfig.Config
		ctx, svc := frame.NewServiceWithContext(t.Context(), append(conversation.QueueTrustOptions(),
			frame.WithName("overdo-giveup-test"), frame.WithConfig(&cfg), frametests.WithNoopDriver())...)
		t.Cleanup(func() { svc.Stop(context.Background()) })
		svc.Init(ctx, conversation.SubscriberOptions(uri.String(), conversation.NewInboundHandler(e.deps))...)
		require.NoError(t, svc.Run(ctx, ""))
		conn, err := nats.Connect(server.String())
		require.NoError(t, err)
		t.Cleanup(conn.Close)
		say := func(id, userID string) {
			msg := nats.NewMsg(query.Get("subject"))
			msg.Data = body(t, message(id, userID, "help"))
			for k, v := range headers() {
				msg.Header.Set(k, v)
			}
			require.NoError(t, conn.PublishMsg(msg))
		}

		say("m1", "carol")
		say("m2", "dave")
		require.Eventually(t, func() bool { return messenger.tries.Load() >= 2 }, 10*time.Second, 10*time.Millisecond)
		say("m3", "alice")
		require.Eventually(t, func() bool { return len(e.messenger.Sent()) == 1 }, 15*time.Second, 50*time.Millisecond,
			"alice waits for what cannot be done for others")
		require.Equal(t, "alice", e.messenger.Sent()[0].userID)
		require.GreaterOrEqual(t, messenger.tries.Load(), int64(4), "they were tried again before")
		// One of them giving up its place is enough for alice; the other follows.
		require.Eventually(t, func() bool {
			return int64(metrictest.Since(t, before,
				"overdo_inbound_given_up_total")[`overdo_inbound_given_up_total{reason="failing"}`]) == 2
		}, 10*time.Second, 50*time.Millisecond, "both are given up")
		for _, id := range []string{"m1", "m2"} {
			require.Equal(t, models.TurnRefused, e.turn(id).Status)
		}
	})
}

// What goes wrong before there is an answer is said, when it has gone wrong for long.
func (s *InboundSuite) TestGivenUpMessageIsSaid() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.fail.next("save state")
		require.ErrorIs(t, e.deliver("m1", "alice", "help"), errDatabase)
		require.Equal(t, models.TurnReceived, e.turn("m1").Status, "it is tried again for some hours")

		require.NoError(t, e.db.DB(e.ctx, false).Exec(
			"UPDATE conversation_turns SET created_at = now() - interval '7 hours'").Error)
		e.fail.next("save state")
		require.NoError(t, e.deliver("m1", "alice", "help"))
		sent := e.messenger.Sent()
		require.Contains(t, sent[len(sent)-1].text, "Could you send it again?")
		require.Equal(t, "m1", sent[len(sent)-1].parent)
		require.Equal(t, models.TurnReplied, e.turn("m1").Status)
	})
}
