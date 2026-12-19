package calendar

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"stawi.org/overdo/pkg/metrictest"
)

func TestThrottlesAndBreakerAreRecorded(t *testing.T) {
	f, g, m := newFake(t)
	before := metrictest.Read(t)
	f.script(googleError(403, "userRateLimitExceeded"))
	require.Error(t, g.DeleteEvent(f.ctx(), tokens, "primary", "e"))
	require.InDelta(t, 0, metrictest.Read(t)[`overdo_calendar_breaker_open{provider="google"}`], 0)

	f.script(googleError(403, "dailyLimitExceeded"))
	require.Error(t, g.DeleteEvent(f.ctx(), tokens, "primary", "e"))
	require.Error(t, g.DeleteEvent(f.ctx(), tokens, "primary", "e"), "not sent")
	require.Equal(t, metrictest.Values{`overdo_calendar_throttled_total{provider="google"}`: 2},
		metrictest.Since(t, before, "overdo_calendar_throttled_total"), "what the provider said, not our own limits")
	require.InDelta(t, 1, metrictest.Read(t)[`overdo_calendar_breaker_open{provider="google"}`], 0)

	g.api.breaker.openUntil = time.Now()
	f.script(answer{status: 204})
	require.NoError(t, g.DeleteEvent(f.ctx(), tokens, "primary", "e"))
	require.InDelta(t, 0, metrictest.Read(t)[`overdo_calendar_breaker_open{provider="google"}`], 0)

	f.script(answer{status: 429})
	require.Error(t, m.DeleteEvent(f.ctx(), tokens, "primary", "e"))
	require.InDelta(
		t,
		1,
		metrictest.Since(t, before, "overdo_calendar_throttled_total")[`overdo_calendar_throttled_total{provider="microsoft"}`],
		0,
	)
}
