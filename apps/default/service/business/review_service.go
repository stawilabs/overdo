package business

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

// ReviewService runs the review loop: answers → one process change → one next action.
type ReviewService struct {
	eventRepo  repository.EventRepository
	goalRepo   repository.GoalRepository
	usage      repository.LLMUsageRepository
	coach      CoachProvider
	dailyQuota int
}

// NewReviewService creates a review service.
func NewReviewService(
	eventRepo repository.EventRepository,
	goalRepo repository.GoalRepository,
	usage repository.LLMUsageRepository,
	coach CoachProvider,
	dailyQuota int,
) *ReviewService {
	return &ReviewService{
		eventRepo:  eventRepo,
		goalRepo:   goalRepo,
		usage:      usage,
		coach:      coach,
		dailyQuota: dailyQuota,
	}
}

// StartReview records that the user opened a review.
func (s *ReviewService) StartReview(ctx context.Context, userID, goalID string) error {
	if _, err := loadOwnedGoal(ctx, s.goalRepo, userID, goalID); err != nil {
		return err
	}
	_, err := appendGoalEvent(ctx, s.eventRepo, userID, goalID, models.EventReviewStarted,
		map[string]string{})
	return err
}

// SubmitReview stores the answers, asks the coach for one improvement, and
// records the improvement and its next action as the goal's open proposal. It
// returns ErrReviewSaved when only the first of these worked.
func (s *ReviewService) SubmitReview(
	ctx context.Context,
	userID, goalID string,
	answers *ReviewAnswers,
) (*ReviewImprovement, error) {
	if err := validateReview(answers); err != nil {
		return nil, err
	}

	goal, err := loadOwnedGoal(ctx, s.goalRepo, userID, goalID)
	if err != nil {
		return nil, err
	}
	if activeErr := requireActive(goal); activeErr != nil {
		return nil, activeErr
	}
	if replayed, replayErr := s.replayedReview(ctx, userID, goalID); replayErr != nil || replayed != nil {
		return replayed, replayErr
	}
	if quotaErr := ReserveLLMCall(ctx, s.usage, userID, s.dailyQuota); quotaErr != nil {
		return nil, quotaErr
	}

	if _, appendErr := appendGoalEvent(ctx, s.eventRepo, userID, goalID, models.EventReviewCompleted,
		&models.ReviewCompletedPayload{
			WhatWentWell: answers.WhatWentWell,
			WhatWasHard:  answers.WhatWasHard,
			WhatToChange: answers.WhatToChange,
			Confidence:   answers.Confidence,
		}); appendErr != nil {
		return nil, appendErr
	}

	input, err := assembleCoachInput(ctx, s.eventRepo, goal, "")
	if err != nil {
		return nil, err
	}

	improvement, err := s.coach.ReviewAndImprove(ctx, input, answers)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrReviewSaved,
			llmFailed(ctx, s.eventRepo, userID, goalID, "review and improve", err))
	}
	improvement.EstimatedMinutes = clampEstimate(improvement.EstimatedMinutes)

	if _, appendErr := appendGoalEvent(ctx, s.eventRepo, userID, goalID,
		models.EventReviewImprovementProposed, &models.ReviewImprovementPayload{
			ProcessChange:    improvement.ProcessChange,
			NextAction:       improvement.NextAction,
			EstimatedMinutes: improvement.EstimatedMinutes,
		}); appendErr != nil {
		return nil, appendErr
	}

	task, err := appendGoalEvent(ctx, s.eventRepo, userID, goalID, models.EventTaskProposed,
		&models.TaskProposedPayload{
			Description:      improvement.NextAction,
			EstimatedMinutes: improvement.EstimatedMinutes,
			Rationale:        "From review: " + improvement.ProcessChange,
		})
	if err != nil {
		return nil, err
	}
	improvement.TaskEventID = task.GetID()

	util.Log(ctx).Info("review completed", "goal_id", goalID)
	return improvement, nil
}

// replayedReview returns the improvement a redelivered turn already stored, or
// nil when this turn has not finished its review yet. It never calls the LLM.
func (s *ReviewService) replayedReview(ctx context.Context, userID, goalID string) (*ReviewImprovement, error) {
	task, err := replayedEvent(ctx, s.eventRepo, userID, models.EventTaskProposed)
	if err != nil || task == nil {
		return nil, err
	}
	stored, err := replayedEvent(ctx, s.eventRepo, userID, models.EventReviewImprovementProposed)
	if err != nil || stored == nil {
		return nil, err
	}
	if stored.GoalID != goalID {
		return nil, fmt.Errorf("%w: this turn already reviewed a different goal", ErrConflict)
	}
	var payload models.ReviewImprovementPayload
	if unmarshalErr := json.Unmarshal(stored.Payload, &payload); unmarshalErr != nil {
		return nil, fmt.Errorf("decode replayed review: %w", unmarshalErr)
	}
	return &ReviewImprovement{
		TaskEventID:      task.GetID(),
		ProcessChange:    payload.ProcessChange,
		NextAction:       payload.NextAction,
		EstimatedMinutes: payload.EstimatedMinutes,
	}, nil
}

func validateReview(a *ReviewAnswers) error {
	a.WhatWentWell = strings.TrimSpace(a.WhatWentWell)
	a.WhatWasHard = strings.TrimSpace(a.WhatWasHard)
	a.WhatToChange = strings.TrimSpace(a.WhatToChange)
	for name, v := range map[string]string{
		"what_went_well": a.WhatWentWell,
		"what_was_hard":  a.WhatWasHard,
		"what_to_change": a.WhatToChange,
	} {
		if utf8.RuneCountInString(v) > MaxMessageChars {
			return invalidf("%s must be at most %d characters", name, MaxMessageChars)
		}
	}
	if a.Confidence < 1 || a.Confidence > 5 {
		return invalidf("confidence must be between 1 and 5")
	}
	return nil
}
