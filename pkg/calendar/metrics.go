package calendar

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// instruments are the metrics of this package.
type instruments struct {
	throttled   metric.Int64Counter
	breakerOpen metric.Int64Gauge
}

// metrics makes them on first use: an instrument made before Frame has read the
// configuration stays with a provider that does not know the service's name.
var metrics = sync.OnceValue(func() *instruments {
	var m instruments
	meter := otel.Meter("overdo")
	m.throttled, _ = meter.Int64Counter("overdo_calendar_throttled_total",
		metric.WithDescription("Requests that a calendar provider answered with: not now"))
	m.breakerOpen, _ = meter.Int64Gauge("overdo_calendar_breaker_open",
		metric.WithDescription("1 while this replica holds back its calls to the provider, as of its last call"))
	return &m
})

func (a *api) recordBreaker(ctx context.Context) {
	var open int64
	if a.breaker.Open() {
		open = 1
	}
	metrics().breakerOpen.Record(ctx, open, a.label)
}

func providerLabel(name string) metric.MeasurementOption {
	return metric.WithAttributes(attribute.String("provider", name))
}
