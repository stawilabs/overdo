package business_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/pkg/calendar"
	"stawi.org/overdo/pkg/metrictest"
)

func (s *Suite) TestCalendarOpsAreCounted() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		count := func(outcome string, do func()) {
			t.Helper()
			before := metrictest.Read(t)
			do()
			require.Equal(t, metrictest.Values{
				`overdo_calendar_ops_total{outcome="` + outcome + `",provider="google"}`: 1,
			}, metrictest.Since(t, before, "overdo_calendar_ops_total"))
		}
		id, _ := b.goal("Write")
		b.accept(id, tomorrow(10, 0))
		b.google.answer = func(string, string) *http.Response { return status(http.StatusBadGateway) }
		count("error", func() {
			_, err := b.cal.Sync(ctx, id)
			require.Error(t, err)
		})
		b.google.answer = func(string, string) *http.Response { return status(http.StatusTooManyRequests, "Retry-After", "1") }
		count("throttled", func() {
			_, err := b.cal.Sync(ctx, id)
			require.Error(t, err)
		})
		b.google.answer = nil
		count("booked", func() { require.Empty(t, b.book(id).Reason) })
		require.NoError(t, b.coach.RejectProposal(ctx, "alice", id, "", ""))
		count("cancelled", func() { require.Nil(t, b.book(id)) })

		taken, _ := b.goal("Read")
		b.accept(taken, tomorrow(10, 0))
		b.google.busy = []calendar.TimeSlot{{Start: time.Now().Add(-time.Hour), End: tomorrow(11, 0)}}
		count("slot_taken", func() { require.Equal(t, models.ReasonSlotTaken, b.book(taken).Reason) })

		b.accept(taken, tomorrow(12, 0))
		b.book(taken)
		require.NoError(t, b.coach.RejectProposal(ctx, "alice", taken, "", ""))
		b.google.revoked = true
		count("disconnected", func() { require.Equal(t, models.ReasonDisconnected, b.book(taken).Reason) })
	})
}
