package conversation

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/rs/xid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
)

// instruments are the metrics of this package. Labels are words from small fixed
// sets, never an id or a text.
type instruments struct {
	turns, inboundGivenUp, sends, checkins, ingestFailures, maintenanceRuns metric.Int64Counter
	replySeconds, inboundLagSeconds, calendarWaitingSeconds                 metric.Float64Histogram
	retentionBacklog                                                        metric.Int64Gauge
}

// metrics makes them on first use. Frame sets a provider before it has read the
// configuration and another one after, and an instrument made earlier would stay with
// the first, which does not know the service's name. They are not Frame's
// BusinessMetrics: those add the tenant to every measurement, and its gauges are
// exported with "_ratio" after their name.
//
// An instrument with a valid name cannot fail to be made.
var metrics = sync.OnceValue(func() *instruments {
	var m instruments
	meter := otel.Meter("overdo")
	m.turns, _ = meter.Int64Counter("overdo_turns_total", metric.WithDescription(
		"Messages from people by how they were answered, and deliveries that went back to the queue"))
	m.replySeconds, _ = meter.Float64Histogram("overdo_reply_seconds", metric.WithUnit("s"),
		metric.WithDescription("From the first time Overdo saw a message until its reply was handed over"),
		metric.WithExplicitBucketBoundaries([]float64{.05, .1, .25, .5, 1, 2, 3, 5, 10, 20, 30, 60, 120, 300, 900}...))
	m.inboundLagSeconds, _ = meter.Float64Histogram("overdo_inbound_lag_seconds", metric.WithUnit("s"),
		metric.WithDescription("From when a message was written until Overdo first saw it, to the second"),
		metric.WithExplicitBucketBoundaries([]float64{1, 2, 3, 5, 10, 30, 60, 300, 900, 3600, 21600, 86400}...))
	m.inboundGivenUp, _ = meter.Int64Counter("overdo_inbound_given_up_total",
		metric.WithDescription("Inbound messages that were dropped for good: unusable, or failing for hours"))
	m.sends, _ = meter.Int64Counter("overdo_sends_total",
		metric.WithDescription("Messages handed to the notification service, each try, by outcome"))
	m.checkins, _ = meter.Int64Counter("overdo_checkins_total",
		metric.WithDescription("Timers of check-ins that were set, and what became of those that fired"))
	m.ingestFailures, _ = meter.Int64Counter("overdo_checkin_ingest_failures_total",
		metric.WithDescription("Deliveries of a check-in that could not be handed to Trustage"))
	m.maintenanceRuns, _ = meter.Int64Counter("overdo_maintenance_runs_total",
		metric.WithDescription("Maintenance passes, which include retention, by result"))
	m.retentionBacklog, _ = meter.Int64Gauge("overdo_retention_backlog", metric.WithDescription(
		"Rows that the last maintenance pass did not get to, by step; 20 batches means at least that many"))
	m.calendarWaitingSeconds, _ = meter.Float64Histogram("overdo_calendar_waiting_seconds", metric.WithUnit("s"),
		metric.WithDescription("How long calendar work has waited, each time that it has to wait again"),
		metric.WithExplicitBucketBoundaries([]float64{60, 300, 900, 1800, 3600, 7200, 21600, 86400}...))
	return &m
})

// How a turn was answered.
const (
	pathFast = "fast" // without the model
	pathLLM  = "llm"
	pathNone = "none" // it was not read

	// Statuses of deliveries that went back to the queue, beside those of turns.
	statusReturned = "returned"
	statusWaiting  = "waiting" // only because of the person's other messages

	// Results of a check-in beside those of Fire.
	resultScheduled = "scheduled"
	resultFailed    = "failed" // one try
	kindUnknown     = "unknown"

	runSucceeded = "success"
	runFailed    = "failure"
	runCutShort  = "out_of_time"

	none = "none"

	// maxLag is longer than the queue keeps a message.
	maxLag = 7 * 24 * time.Hour
)

func count(ctx context.Context, counter metric.Int64Counter, labels ...attribute.KeyValue) {
	counter.Add(ctx, 1, metric.WithAttributes(labels...))
}

func countTurn(ctx context.Context, turn *models.Turn, status string) {
	count(ctx, metrics().turns, attribute.String("path", pathOf(turn)),
		attribute.String("intent", cmp.Or(turn.Intent, none)), attribute.String("status", status))
}

// countReturned counts a delivery that goes back to the queue because of err.
func countReturned(ctx context.Context, turn *models.Turn, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	if turn == nil {
		turn = &models.Turn{}
	}
	status := statusReturned
	if waits(err) {
		status = statusWaiting
	}
	countTurn(ctx, turn, status)
}

// waits reports whether err only says that the person's other messages come first.
func waits(err error) bool {
	return errors.Is(err, errTooManyWait) || errors.Is(err, errPersonClaimed) || errors.Is(err, errTurnLeased)
}

func recordReply(ctx context.Context, turn *models.Turn) {
	metrics().replySeconds.Record(ctx, max(0, time.Since(turn.CreatedAt).Seconds()),
		metric.WithAttributes(attribute.String("path", pathOf(turn))))
}

// recordLag records how long ago the message was written, which its id says. The
// person's app chose that time, so one that cannot be is left out.
func recordLag(ctx context.Context, messageID string) {
	id, err := xid.FromString(messageID)
	if err != nil {
		return
	}
	lag := time.Since(id.Time())
	if lag >= 0 && lag <= maxLag {
		metrics().inboundLagSeconds.Record(ctx, lag.Seconds())
	}
}

// pathOf tells whether a turn took the model, to read the message or to answer it.
func pathOf(turn *models.Turn) string {
	var p plan
	if len(turn.Plan) == 0 || json.Unmarshal(turn.Plan, &p) != nil {
		return pathNone
	}
	if p.Interpreted || p.asksCoach() {
		return pathLLM
	}
	return pathFast
}

// asksCoach reports whether dispatch has the coach think of something for p.
func (p *plan) asksCoach() bool {
	if p.Ask != "" {
		return false
	}
	switch p.Intent.Kind {
	case business.IntentCreateGoal, business.IntentPropose, business.IntentEncourage, business.IntentReviewAnswer:
		return true
	case business.IntentLogSession:
		return p.Intent.Completed
	}
	return false
}

func countSend(ctx context.Context, err error) {
	outcome := "sent"
	switch {
	case errors.Is(err, ErrRefused):
		outcome = "refused"
	case err != nil:
		outcome = "failed"
	}
	count(ctx, metrics().sends, attribute.String("outcome", outcome))
}

func countGivenUp(ctx context.Context, reason string) {
	count(ctx, metrics().inboundGivenUp, attribute.String("reason", reason))
}

func countCheckin(ctx context.Context, kind, result string) {
	count(ctx, metrics().checkins, attribute.String("kind", kind), attribute.String("result", result))
}

func countRun(ctx context.Context, result string) {
	count(ctx, metrics().maintenanceRuns, attribute.String("result", result))
}
