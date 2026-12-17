package llm

import (
	"context"
	"fmt"
	"time"

	"github.com/pitabwire/util"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
	baml "stawi.org/overdo/baml_client/baml_client"
	"stawi.org/overdo/baml_client/baml_client/types"
)

var tracer = otel.Tracer("stawi.org/overdo/pkg/llm")

// BAMLCoach implements CoachProvider using BoundaryML generated client.
type BAMLCoach struct{}

// NewBAMLCoach creates a BAML-backed coach.
func NewBAMLCoach() *BAMLCoach {
	return &BAMLCoach{}
}

func (c *BAMLCoach) ProposeNextAction(ctx context.Context, input *business.CoachInput) (*business.TaskProposal, error) {
	ctx, span := tracer.Start(ctx, "BAMLCoach.ProposeNextAction")
	defer span.End()

	span.SetAttributes(attribute.String("goal.id", input.Goal.GetID()))

	log := util.Log(ctx)

	goalCtx := toGoalContext(input.Goal)
	progressCtx := toProgressContext(input.Progress)
	effortCtx := toEffortContext(input.Effort)
	signalsCtx := toSignalsContext(input.Signals)
	recentEvents := toRecentEvents(input.RecentEvents)

	var userMsg *string
	if input.UserMessage != "" {
		userMsg = &input.UserMessage
	}

	result, err := baml.ProposeNextAction(ctx,
		goalCtx, progressCtx, effortCtx, signalsCtx,
		recentEvents, userMsg,
	)
	if err != nil {
		log.WithError(err).Error("BAML ProposeNextAction failed")
		return nil, fmt.Errorf("baml propose: %w", err)
	}

	return &business.TaskProposal{
		NextAction:       result.Next_action,
		EstimatedMinutes: int(result.Estimated_minutes),
		Rationale:        result.Rationale,
	}, nil
}

func (c *BAMLCoach) GenerateEncouragement(ctx context.Context, input *business.CoachInput) (string, error) {
	ctx, span := tracer.Start(ctx, "BAMLCoach.GenerateEncouragement")
	defer span.End()

	result, err := baml.GenerateEncouragement(ctx,
		toGoalContext(input.Goal),
		toProgressContext(input.Progress),
		toEffortContext(input.Effort),
		toSignalsContext(input.Signals),
	)
	if err != nil {
		return "", fmt.Errorf("baml encouragement: %w", err)
	}

	return result.Encouragement, nil
}

func (c *BAMLCoach) ReviewAndImprove(
	ctx context.Context,
	input *business.CoachInput,
	review *business.ReviewAnswers,
) (*business.ReviewImprovement, error) {
	ctx, span := tracer.Start(ctx, "BAMLCoach.ReviewAndImprove")
	defer span.End()

	result, err := baml.ReviewAndImprove(ctx,
		toGoalContext(input.Goal),
		toProgressContext(input.Progress),
		toEffortContext(input.Effort),
		toSignalsContext(input.Signals),
		toRecentEvents(input.RecentEvents),
		types.ReviewAnswers{
			What_went_well: review.WhatWentWell,
			What_was_hard:  review.WhatWasHard,
			What_to_change: review.WhatToChange,
			Confidence:     int64(review.Confidence),
		},
	)
	if err != nil {
		return nil, fmt.Errorf("baml review: %w", err)
	}

	return &business.ReviewImprovement{
		ProcessChange:    result.Process_change,
		NextAction:       result.Next_action,
		EstimatedMinutes: int(result.Estimated_minutes),
	}, nil
}

func toGoalContext(g *models.Goal) types.GoalContext {
	return types.GoalContext{
		Title:       g.Title,
		Description: g.Description,
		Status:      string(g.Status),
		Created_at:  g.CreatedAt.Format(time.RFC3339),
	}
}

func toProgressContext(p *models.ProgressProjection) types.ProgressContext {
	var lastActivity *string
	if p.LastActivityAt != nil {
		s := p.LastActivityAt.Format(time.RFC3339)
		lastActivity = &s
	}

	return types.ProgressContext{
		Completed_tasks:  int64(p.CompletedTasks),
		Open_tasks:       int64(p.OpenTasks),
		Total_tasks:      int64(p.TotalTasks),
		Milestones_done:  int64(p.MilestonesDone),
		Last_activity_at: lastActivity,
	}
}

func toEffortContext(e *models.EffortProjection) types.EffortContext {
	return types.EffortContext{
		Total_time_spent: int64(e.TotalTimeSpent),
		Work_sessions:    int64(e.WorkSessions),
		Active_days:      int64(e.ActiveDays),
		Retry_count:      int64(e.RetryCount),
	}
}

func toSignalsContext(s *models.DerivedSignals) types.DerivedSignalsContext {
	return types.DerivedSignalsContext{
		Effort_level:  s.EffortLevel,
		Progress_rate: s.ProgressRate,
		Stuck:         s.Stuck,
		Momentum:      s.Momentum,
	}
}

func toRecentEvents(events []*models.Event) []types.RecentEvent {
	result := make([]types.RecentEvent, 0, len(events))
	for _, e := range events {
		result = append(result, types.RecentEvent{
			Type:       e.Type,
			Payload:    string(e.Payload),
			Created_at: e.CreatedAt.Format(time.RFC3339),
		})
	}
	return result
}
