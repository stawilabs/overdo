package conversation_test

import (
	"context"
	"errors"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/frametests"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/frametests/deps/testnats"
	"github.com/stretchr/testify/assert"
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
	n     atomic.Int64
	takes time.Duration
	seen  chan time.Time
}

func (f *failing) Handle(context.Context, map[string]string, []byte) error {
	time.Sleep(f.takes)
	f.seen <- time.Now()
	if f.n.Add(-1) >= 0 {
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

// More messages than may be in hand at once are taken one after the other. Without a
// limit on what is fetched together, the driver waits five minutes for a batch that
// the server may not complete before some of it is done.
func (s *NATSSuite) TestDocumentedURIsTakeABurst() {
	t := s.T()
	readme, err := os.ReadFile("../../../../README.md")
	require.NoError(t, err)
	uris := regexp.MustCompile(`nats://\S+\?\S+`).FindAllString(string(readme), -1)
	require.Len(t, uris, 4)
	for _, documented := range uris {
		uri, parseErr := url.Parse(strings.NewReplacer("overdo", "burst", "OVERDO", "BURST").Replace(documented))
		require.NoError(t, parseErr)
		server, parseErr := url.Parse(s.Resources()[0].GetDS(t.Context()).String())
		require.NoError(t, parseErr)
		uri.Host, uri.User = server.Host, server.User
		query := uri.Query()
		query.Set("consumer_max_ack_pending", "64")
		uri.RawQuery = query.Encode()

		const messages = 1000
		worker := &failing{takes: 100 * time.Millisecond, seen: make(chan time.Time, 2*messages)}
		var cfg appconfig.Config
		ctx, svc := frame.NewServiceWithContext(t.Context(), append(conversation.QueueTrustOptions(),
			frame.WithName("overdo-burst-test"), frame.WithConfig(&cfg), frametests.WithNoopDriver())...)
		t.Cleanup(func() { svc.Stop(context.Background()) })
		svc.Init(ctx, append(conversation.SubscriberOptions(uri.String(), worker),
			frame.WithRegisterPublisher(conversation.InboundQueue, uri.String()))...)
		require.NoError(t, svc.Run(ctx, ""))
		const publishers = 20
		var publishing sync.WaitGroup
		for range publishers {
			publishing.Go(func() {
				for range messages / publishers {
					assert.NoError(t, svc.QueueManager().Publish(ctx, conversation.InboundQueue, []byte("x")))
				}
			})
		}
		publishing.Wait()
		require.Eventually(t, func() bool { return len(worker.seen) >= messages }, 20*time.Second, 50*time.Millisecond,
			uri.Path+query.Get("subject"))
	}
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
	worker := &failing{seen: make(chan time.Time, 10)}
	worker.n.Store(3)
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
