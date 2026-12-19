package llm

import (
	"context"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var callSeconds, _ = otel.Meter("overdo").Float64Histogram("overdo_llm_seconds", metric.WithUnit("s"),
	metric.WithDescription("Calls of the model, with their retries"),
	metric.WithExplicitBucketBoundaries([]float64{.25, .5, 1, 2, 3, 5, 8, 12, 20, 30, 45, 60, 90, 120, 180}...))

// How a call went.
const (
	callOK       = "ok"
	callFailed   = "failed"
	callUnusable = "unusable" // there was an answer, but not one that was asked for
)

func recordCall(ctx context.Context, op, outcome string, began time.Time) {
	if ctx.Err() != nil {
		return // nobody waited for it
	}
	callSeconds.Record(ctx, time.Since(began).Seconds(),
		metric.WithAttributes(attribute.String("op", op), attribute.String("outcome", outcome)))
}
