package llm

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// callSeconds is made on first use: an instrument made before Frame has read the
// configuration stays with a provider that does not know the service's name.
var callSeconds = sync.OnceValue(func() metric.Float64Histogram {
	histogram, _ := otel.Meter("overdo").Float64Histogram("overdo_llm_seconds", metric.WithUnit("s"),
		metric.WithDescription("Calls of the model, with their retries"),
		metric.WithExplicitBucketBoundaries([]float64{.25, .5, 1, 2, 3, 5, 8, 12, 20, 30, 45, 60, 90, 120, 180}...))
	return histogram
})

// How a call went.
const (
	callOK       = "ok"
	callFailed   = "failed"
	callUnusable = "unusable" // there was an answer, but not one that was asked for
)

func recordCall(ctx context.Context, op, outcome string, began time.Time) {
	if errors.Is(ctx.Err(), context.Canceled) {
		return // it was called off
	}
	callSeconds().Record(ctx, time.Since(began).Seconds(),
		metric.WithAttributes(attribute.String("op", op), attribute.String("outcome", outcome)))
}
