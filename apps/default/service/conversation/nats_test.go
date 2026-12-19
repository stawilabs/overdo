package conversation_test

import (
	"context"
	"errors"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/frametests"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/frametests/deps/testnats"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	appconfig "stawi.org/overdo/apps/default/config"
	"stawi.org/overdo/apps/default/service/conversation"
)

type NATSSuite struct {
	frametests.FrameBaseTestSuite
}

func TestNATS(t *testing.T) {
	suite.Run(t, new(NATSSuite))
}

func (s *NATSSuite) SetupSuite() {
	s.InitResourceFunc = func(_ context.Context) []definition.TestResource {
		return []definition.TestResource{testnats.New()}
	}
	s.FrameBaseTestSuite.SetupSuite()
}

// failing refuses the first n deliveries and notes when each one came.
type failing struct {
	n    int
	seen chan time.Time
}

func (f *failing) Handle(context.Context, map[string]string, []byte) error {
	f.seen <- time.Now()
	if f.n--; f.n >= 0 {
		return errors.New("still down")
	}
	return nil
}

// The documented URI, with shorter waits, against a real server: a message that
// keeps failing comes back after a wait each time, more often than the list of
// waits is long, and stops once it is handled.
func (s *NATSSuite) TestDocumentedURIRedeliversAfterAWait() {
	t := s.T()
	readme, err := os.ReadFile("../../../../README.md")
	require.NoError(t, err)
	uris := regexp.MustCompile(`nats://\S+\?\S+`).FindAllString(string(readme), -1)
	require.Contains(t, uris[3], "consumer_max_ack_pending=1000")
	s.redelivers(uris[0])
	s.redelivers(uris[3])
}

func (s *NATSSuite) redelivers(uri string) {
	t := s.T()
	require.Contains(t, uri, "consumer_backoff=5m,15m,1h&")
	uri = strings.Replace(uri, "consumer_backoff=5m,15m,1h&", "consumer_backoff=1s,2s&", 1)
	documented, err := url.Parse(uri)
	require.NoError(t, err)
	server, err := url.Parse(s.Resources()[0].GetDS(t.Context()).String())
	require.NoError(t, err)
	documented.Host, documented.User = server.Host, server.User

	var cfg appconfig.Config
	ctx, svc := frame.NewServiceWithContext(t.Context(), append(conversation.QueueTrustOptions(),
		frame.WithName("overdo-nats-test"), frame.WithConfig(&cfg), frametests.WithNoopDriver())...)
	t.Cleanup(func() { svc.Stop(context.Background()) })
	worker := &failing{n: 3, seen: make(chan time.Time, 10)}
	svc.Init(ctx, append(conversation.SubscriberOptions(documented.String(), worker),
		frame.WithRegisterPublisher(conversation.InboundQueue, documented.String()))...)
	require.NoError(t, svc.Run(ctx, ""))
	require.NoError(t, svc.QueueManager().Publish(ctx, conversation.InboundQueue, []byte("x")))

	next := func() time.Time {
		select {
		case at := <-worker.seen:
			return at
		case <-time.After(15 * time.Second):
			t.Fatal("the message did not come back")
			return time.Time{}
		}
	}
	last := next()
	for i, want := range []time.Duration{time.Second, 2 * time.Second, 2 * time.Second} {
		at := next()
		t.Logf("redelivery %d after %s", i+1, at.Sub(last))
		require.Greater(t, at.Sub(last), want-200*time.Millisecond)
		last = at
	}
	select {
	case <-worker.seen:
		t.Fatal("a handled message came back")
	case <-time.After(4 * time.Second):
	}
}
