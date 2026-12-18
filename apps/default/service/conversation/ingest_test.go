package conversation_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/frametests"
	"github.com/pitabwire/frame/v3/queue"
	"github.com/pitabwire/util"
	"github.com/stretchr/testify/require"

	appconfig "stawi.org/overdo/apps/default/config"
	"stawi.org/overdo/apps/default/service/conversation"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

type ingested struct {
	eventType, key string
	payload        map[string]any
}

// recordingIngester records events and can fail the first n of them.
type recordingIngester struct {
	mu       sync.Mutex
	failures int
	events   []ingested
}

var errTrustageDown = errors.New("trustage unavailable")

func (r *recordingIngester) Ingest(_ context.Context, eventType, key string, payload map[string]any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ingested{eventType, key, payload})
	if r.failures > 0 {
		r.failures--
		return errTrustageDown
	}
	return nil
}

type flakyMarks struct {
	repository.CheckinRepository
	fail *failOnce
}

func (r flakyMarks) MarkIngested(ctx context.Context, id string, version uint) error {
	if err := r.fail.check("mark ingested"); err != nil {
		return err
	}
	return r.CheckinRepository.MarkIngested(ctx, id, version)
}

// ingest delivers a timer message to a worker that tries for retryFor.
func (e *inboundEnv) ingest(to *recordingIngester, timer conversation.CheckinTimer, retryFor time.Duration) error {
	e.t.Helper()
	raw, err := json.Marshal(timer)
	require.NoError(e.t, err)
	return conversation.NewCheckinIngester(flakyMarks{e.repos.Checkin, e.fail}, to, retryFor).Handle(e.ctx, nil, raw)
}

func (s *InboundSuite) TestIngestSendsIdempotencyKey() {
	s.run(func(t *testing.T, e *inboundEnv) {
		c := e.planned(e.goal("Run").GetID(), models.CheckinStalled)
		timer := e.queue.of(c.GetID())[0]
		trustage := &recordingIngester{}
		require.NoError(t, e.ingest(trustage, timer, 0))
		want := ingested{"overdo.checkin.scheduled", c.GetID() + ":1", map[string]any{
			"checkin_id": c.GetID(), "version": uint(1), "due_at": c.DueAt.UTC().Format(time.RFC3339),
		}}
		require.Equal(t, []ingested{want}, trustage.events)
		require.Equal(t, models.IngestDone, e.planned(c.GoalID, models.CheckinStalled).IngestStatus)

		require.NoError(t, e.ingest(trustage, timer, 0))
		require.Equal(t, []ingested{want, want}, trustage.events, "a repeat is the same event")
	})
}

func (s *InboundSuite) TestIngestSkipsSuperseded() {
	s.run(func(t *testing.T, e *inboundEnv) {
		c := e.planned(e.goal("Run").GetID(), models.CheckinStalled)
		old := e.queue.of(c.GetID())[0]
		c.DueAt = c.DueAt.Add(-time.Hour)
		moved, err := e.repos.Checkin.Schedule(e.ctx, c, "")
		require.NoError(t, err)

		trustage := &recordingIngester{}
		require.NoError(t, e.ingest(trustage, old, 0))
		require.Equal(t, models.IngestPending, e.planned(c.GoalID, models.CheckinStalled).IngestStatus)
		require.NoError(t, e.repos.Checkin.CancelVersion(e.ctx, moved.GetID(), moved.Version))
		require.NoError(t, e.ingest(trustage,
			conversation.CheckinTimer{CheckinID: moved.GetID(), Version: moved.Version}, 0), "cancelled")
		require.NoError(t, e.ingest(trustage,
			conversation.CheckinTimer{CheckinID: util.IDString(), Version: 1}, 0), "deleted")
		require.Empty(t, trustage.events)

		worker := conversation.NewCheckinIngester(e.repos.Checkin, trustage, 0)
		for _, garbage := range []string{"not json", "{}"} {
			require.True(t, queue.IsTerminal(worker.Handle(e.ctx, nil, []byte(garbage))), garbage)
		}
	})
}

func (s *InboundSuite) TestIngestErrorRedelivers() {
	s.run(func(t *testing.T, e *inboundEnv) {
		c := e.planned(e.goal("Run").GetID(), models.CheckinStalled)
		timer := e.queue.of(c.GetID())[0]
		status := func() string { return e.planned(c.GoalID, models.CheckinStalled).IngestStatus }

		trustage := &recordingIngester{failures: 1}
		err := e.ingest(trustage, timer, time.Nanosecond)
		require.ErrorIs(t, err, errTrustageDown)
		require.False(t, queue.IsTerminal(err), "it comes back")
		require.Equal(t, models.IngestPending, status())

		e.fail.next("mark ingested")
		require.ErrorIs(t, e.ingest(trustage, timer, time.Nanosecond), errDatabase)
		require.Equal(t, models.IngestPending, status())

		trustage.failures = 2
		require.NoError(t, e.ingest(trustage, timer, 20*time.Second), "a short outage is ridden out")
		require.Equal(t, models.IngestDone, status())
	})
}

type capture chan []byte

func (c capture) Handle(_ context.Context, _ map[string]string, body []byte) error {
	c <- body
	return nil
}

// What the planner publishes comes out of the queue as the worker reads it.
func TestCheckinQueueCarriesTimers(t *testing.T) {
	var cfg appconfig.Config
	ctx, svc := frame.NewServiceWithContext(t.Context(), append(conversation.QueueTrustOptions(),
		frame.WithName("overdo-queue-test"), frame.WithConfig(&cfg), frametests.WithNoopDriver())...)
	t.Cleanup(func() { svc.Stop(context.Background()) })
	got := make(capture, 1)
	svc.Init(ctx, conversation.CheckinQueueOptions(" mem://overdo.checkins.ingest.test ", got)...)
	require.NoError(t, svc.Run(ctx, ""))

	want := conversation.CheckinTimer{CheckinID: "c1", Version: 3, DueAt: time.Now().UTC().Truncate(time.Second)}
	require.NoError(t, svc.QueueManager().Publish(ctx, conversation.CheckinQueue, want))
	select {
	case raw := <-got:
		var timer conversation.CheckinTimer
		require.NoError(t, json.Unmarshal(raw, &timer))
		require.Equal(t, want, timer)
	case <-time.After(15 * time.Second):
		t.Fatal("nothing arrived")
	}
}

type oneCheckin struct {
	repository.CheckinRepository
	c *models.Checkin
}

func (r oneCheckin) Get(context.Context, string) (*models.Checkin, error) { return r.c, nil }

func (r oneCheckin) MarkIngested(context.Context, string, uint) error {
	r.c.IngestStatus = models.IngestDone
	return nil
}

// limitedIngester refuses everything until its minute is over.
type limitedIngester struct{ openAt time.Time }

func (l limitedIngester) Ingest(context.Context, string, string, map[string]any) error {
	if time.Now().Before(l.openAt) {
		return errTrustageDown
	}
	return nil
}

// Trustage counts events per minute. One delivery outlasts that, and an outage
// that goes on is left to the queue long before it would deliver again.
func TestIngestOutlastsTheRateWindow(t *testing.T) {
	for _, tt := range []struct {
		limited time.Duration
		want    error
	}{{time.Minute, nil}, {time.Hour, errTrustageDown}} {
		synctest.Test(t, func(t *testing.T) {
			c := &models.Checkin{Status: models.CheckinScheduled}
			c.ID, c.Version = "c1", 1
			start := time.Now()
			err := conversation.NewCheckinIngester(oneCheckin{c: c}, limitedIngester{start.Add(tt.limited)}, 0).
				Handle(t.Context(), nil, []byte(`{"checkin_id":"c1","version":1}`))
			require.ErrorIs(t, err, tt.want)
			require.Equal(t, tt.want == nil, c.IngestStatus == models.IngestDone)
			require.Less(t, time.Since(start), 75*time.Second)
		})
	}
}
