package conversation

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/rs/xid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
)

// These use the provider that Frame sets up, but not Frame's BusinessMetrics: that
// adds the tenant to every measurement, and its gauges are exported with "_ratio" after
// their name. Labels are words from small fixed sets, never an id or a text.
//
// An instrument with a valid name cannot fail to be created.
var (
	meter = otel.Meter("overdo")

	turnsTotal, _ = meter.Int64Counter("overdo_turns_total", metric.WithDescription(
		"Messages from people by how they were answered, and deliveries that went back to the queue"))
	replySeconds, _ = meter.Float64Histogram("overdo_reply_seconds", metric.WithUnit("s"),
		metric.WithDescription("From the first time Overdo saw a message until its reply was handed over"),
		metric.WithExplicitBucketBoundaries([]float64{.05, .1, .25, .5, 1, 2, 3, 5, 10, 20, 30, 60, 120, 300, 900}...))
	inboundLagSeconds, _ = meter.Float64Histogram("overdo_inbound_lag_seconds", metric.WithUnit("s"),
		metric.WithDescription("From when a message was written until Overdo first saw it, to the second"),
		metric.WithExplicitBucketBoundaries([]float64{1, 2, 3, 5, 10, 30, 60, 300, 900, 3600, 21600, 86400}...))
	inboundGivenUpTotal, _ = meter.Int64Counter("overdo_inbound_given_up_total",
		metric.WithDescription("Inbound deliveries that were dropped for good without becoming a turn"))
	sendsTotal, _ = meter.Int64Counter("overdo_sends_total",
		metric.WithDescription("Messages handed to the notification service, each try, by outcome"))

	checkinsTotal, _ = meter.Int64Counter("overdo_checkins_total",
		metric.WithDescription("Timers of check-ins that were set, and what became of those that fired"))
	ingestFailuresTotal, _ = meter.Int64Counter("overdo_checkin_ingest_failures_total",
		metric.WithDescription("Deliveries of a check-in that could not be handed to Trustage"))

	maintenanceRunsTotal, _ = meter.Int64Counter("overdo_maintenance_runs_total",
		metric.WithDescription("Maintenance passes, which include retention, by result"))
	retentionBacklog, _ = meter.Int64Gauge("overdo_retention_backlog", metric.WithDescription(
		"Rows that the last maintenance pass did not get to, by step; 20 batches means at least that many"))

	calendarWaitingSeconds, _ = meter.Float64Histogram("overdo_calendar_waiting_seconds", metric.WithUnit("s"),
		metric.WithDescription("How long calendar work has waited, each time that it has to wait again"),
		metric.WithExplicitBucketBoundaries([]float64{60, 300, 900, 1800, 3600, 7200, 21600, 86400}...))
)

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
	count(ctx, turnsTotal, attribute.String("path", pathOf(turn)),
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
	if errors.Is(err, errTooManyWait) || errors.Is(err, errPersonClaimed) || errors.Is(err, errTurnLeased) {
		status = statusWaiting
	}
	countTurn(ctx, turn, status)
}

func recordReply(ctx context.Context, turn *models.Turn) {
	replySeconds.Record(ctx, max(0, time.Since(turn.CreatedAt).Seconds()),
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
		inboundLagSeconds.Record(ctx, lag.Seconds())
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
	count(ctx, sendsTotal, attribute.String("outcome", outcome))
}

func countGivenUp(ctx context.Context, reason string) {
	count(ctx, inboundGivenUpTotal, attribute.String("reason", reason))
}

func countCheckin(ctx context.Context, kind, result string) {
	count(ctx, checkinsTotal, attribute.String("kind", kind), attribute.String("result", result))
}

func countRun(ctx context.Context, result string) {
	count(ctx, maintenanceRunsTotal, attribute.String("result", result))
}
