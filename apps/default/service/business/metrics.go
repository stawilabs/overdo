package business

import (
	"context"
	"errors"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
	"stawi.org/overdo/pkg/calendar"
)

// calendarOps is made on first use: an instrument made before Frame has read the
// configuration stays with a provider that does not know the service's name.
var calendarOps = sync.OnceValue(func() metric.Int64Counter {
	counter, _ := otel.Meter("overdo").Int64Counter("overdo_calendar_ops_total",
		metric.WithDescription("Events booked in and removed from calendars, each try, by outcome"))
	return counter
})

// Outcomes beside the models.Reason values.
const (
	opBooked    = "booked"
	opCancelled = "cancelled"
	// These are tried again.
	opThrottled = "throttled" // by the provider or by our own limits
	opError     = "error"
)

func countCalendarOp(ctx context.Context, provider models.CalendarProvider, outcome string) {
	calendarOps().Add(ctx, 1, metric.WithAttributes(
		attribute.String("provider", string(provider)), attribute.String("outcome", outcome)))
}

// countFailedOp counts a try that ended in err, which another one will follow.
func countFailedOp(ctx context.Context, provider models.CalendarProvider, err error) {
	var throttled *calendar.ThrottledError
	switch {
	case ctx.Err() != nil || errors.Is(err, repository.ErrConflict):
	case errors.As(err, &throttled):
		countCalendarOp(ctx, provider, opThrottled)
	default:
		countCalendarOp(ctx, provider, opError)
	}
}
