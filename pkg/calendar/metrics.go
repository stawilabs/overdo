package calendar

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var (
	meter = otel.Meter("overdo")

	throttledTotal, _ = meter.Int64Counter("overdo_calendar_throttled_total",
		metric.WithDescription("Requests that a calendar provider answered with: not now"))
	breakerOpen, _ = meter.Int64Gauge("overdo_calendar_breaker_open",
		metric.WithDescription("1 while this replica holds back its calls to the provider, as of its last call"))
)

func (a *api) recordBreaker(ctx context.Context) {
	var open int64
	if a.breaker.Open() {
		open = 1
	}
	breakerOpen.Record(ctx, open, a.label)
}

func providerLabel(name string) metric.MeasurementOption {
	return metric.WithAttributes(attribute.String("provider", name))
}
