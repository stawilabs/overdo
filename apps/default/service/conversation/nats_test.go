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
	docs, err := os.ReadFile("../../../../docs/conversations.md")
	require.NoError(t, err)
	uris := regexp.MustCompile(`nats://\S+\?\S+`).FindAllString(string(docs), -1)
	require.Contains(t, uris[3], "consumer_max_ack_pending=1000")
	s.redelivers(uris[0], "5m", time.Second, time.Second, time.Second)
	s.redelivers(uris[3], "5m,15m,1h", time.Second, 2*time.Second, 2*time.Second)
}

// Every message is taken at once, when there are more than may be in hand and when
// there are fewer than replicas. The driver holds a batch back until it is full, for
// five minutes, if at the time there seemed to be more to come: what may not be
// delivered yet, or went to another replica.
func (s *NATSSuite) TestDocumentedURIsHoldNothingBack() {
	t := s.T()
	docs, err := os.ReadFile("../../../../docs/conversations.md")
	require.NoError(t, err)
	uris := regexp.MustCompile(`nats://\S+\?\S+`).FindAllString(string(docs), -1)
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

		const burst, few, rounds = 1000, 4, 25
		worker := &failing{takes: 100 * time.Millisecond, seen: make(chan time.Time, 2*(burst+few*rounds))}
		replicas := []*frame.Service{s.replica(uri.String(), worker), s.replica(uri.String(), worker)}
		published := 0
		publish := func(n int) {
			var publishing sync.WaitGroup
			for i := range n {
				publishing.Go(func() {
					assert.NoError(
						t,
						replicas[i%2].QueueManager().Publish(t.Context(), conversation.InboundQueue, []byte("x")),
					)
				})
			}
			publishing.Wait()
			published += n
		}
		taken := func() bool { return len(worker.seen) >= published }

		publish(burst)
		require.Eventually(t, taken, 20*time.Second, 10*time.Millisecond, query.Get("subject"))
		for range rounds {
			publish(few)
			require.Eventually(t, taken, 3*time.Second, 5*time.Millisecond, query.Get("subject"))
		}
	}
}

func (s *NATSSuite) replica(uri string, worker *failing) *frame.Service {
	t := s.T()
	var cfg appconfig.Config
	ctx, svc := frame.NewServiceWithContext(t.Context(), append(conversation.QueueTrustOptions(),
		frame.WithName("overdo-nats-test"), frame.WithConfig(&cfg), frametests.WithNoopDriver())...)
	t.Cleanup(func() { svc.Stop(context.Background()) })
	svc.Init(ctx, append(conversation.SubscriberOptions(uri, worker),
		frame.WithRegisterPublisher(conversation.InboundQueue, uri))...)
	require.NoError(t, svc.Run(ctx, ""))
	return svc
}

// redelivers checks the times between deliveries, with backoff shortened to seconds.
func (s *NATSSuite) redelivers(uri, backoff string, waits ...time.Duration) {
	t := s.T()
	require.Contains(t, uri, "consumer_backoff="+backoff+"&")
	short := "1s"
	if strings.Contains(backoff, ",") {
		short = "1s,2s"
	}
	uri = strings.Replace(uri, "consumer_backoff="+backoff+"&", "consumer_backoff="+short+"&", 1)
	documented, err := url.Parse(uri)
	require.NoError(t, err)
	server, err := url.Parse(s.Resources()[0].GetDS(t.Context()).String())
	require.NoError(t, err)
	documented.Host, documented.User = server.Host, server.User

	worker := &failing{seen: make(chan time.Time, 10)}
	worker.n.Store(3)
	svc := s.replica(documented.String(), worker)
	require.NoError(t, svc.QueueManager().Publish(t.Context(), conversation.InboundQueue, []byte("x")))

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
	for i, want := range waits {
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
