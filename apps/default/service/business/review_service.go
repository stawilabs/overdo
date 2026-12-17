package business

import (
	"context"
	"fmt"

	"github.com/pitabwire/frame/v2/events"
	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

// ReviewService handles the review loop.
type ReviewService struct {
	eventRepo    repository.EventRepository
	goalRepo     repository.GoalRepository
	progressRepo repository.ProgressProjectionRepository
	effortRepo   repository.EffortProjectionRepository
	coach        CoachProvider
	eventsMgr    events.Manager
}

// NewReviewService creates a review service.
func NewReviewService(
	eventRepo repository.EventRepository,
	goalRepo repository.GoalRepository,
	progressRepo repository.ProgressProjectionRepository,
	effortRepo repository.EffortProjectionRepository,
	coach CoachProvider,
	eventsMgr events.Manager,
) *ReviewService {
	return &ReviewService{
		eventRepo:    eventRepo,
		goalRepo:     goalRepo,
		progressRepo: progressRepo,
		effortRepo:   effortRepo,
		coach:        coach,
		eventsMgr:    eventsMgr,
	}
}

// StartReview emits a review.started event.
func (s *ReviewService) StartReview(ctx context.Context, userID, goalID string) error {
	payload, _ := repository.MarshalPayload(map[string]string{})

	seq, err := s.eventRepo.NextSeq(ctx, goalID)
	if err != nil {
		return fmt.Errorf("get next seq: %w", err)
	}

	event := &models.Event{
		UserID:  userID,
		GoalID:  goalID,
		Type:    models.EventReviewStarted,
		Payload: payload,
		Seq:     seq,
	}

	if appendErr := s.eventRepo.Append(ctx, event); appendErr != nil {
		return fmt.Errorf("append review started: %w", appendErr)
	}

	return nil
}

// SubmitReview processes the user's review answers through the LLM and creates improvement actions.
func (s *ReviewService) SubmitReview(
	ctx context.Context,
	userID, goalID string,
	answers *ReviewAnswers,
) (*ReviewImprovement, error) {
	log := util.Log(ctx)

	if err := s.persistReviewAnswers(ctx, userID, goalID, answers); err != nil {
		return nil, err
	}

	improvement, err := s.requestReviewImprovement(ctx, goalID, answers)
	if err != nil {
		return nil, err
	}

	if emitErr := s.emitImprovementEvents(ctx, userID, goalID, improvement); emitErr != nil {
		return nil, emitErr
	}

	log.Info("review completed", "goal_id", goalID, "improvement", improvement.ProcessChange)

	return improvement, nil
}

func (s *ReviewService) persistReviewAnswers(
	ctx context.Context,
	userID, goalID string,
	answers *ReviewAnswers,
) error {
	reviewPayload, _ := repository.MarshalPayload(&models.ReviewCompletedPayload{
		WhatWentWell: answers.WhatWentWell,
		WhatWasHard:  answers.WhatWasHard,
		WhatToChange: answers.WhatToChange,
		Confidence:   answers.Confidence,
	})

	seq, err := s.eventRepo.NextSeq(ctx, goalID)
	if err != nil {
		return fmt.Errorf("get next seq: %w", err)
	}

	reviewEvent := &models.Event{
		UserID:  userID,
		GoalID:  goalID,
		Type:    models.EventReviewCompleted,
		Payload: reviewPayload,
		Seq:     seq,
	}

	if appendErr := s.eventRepo.Append(ctx, reviewEvent); appendErr != nil {
		return fmt.Errorf("append review completed: %w", appendErr)
	}
	return nil
}

func (s *ReviewService) requestReviewImprovement(
	ctx context.Context,
	goalID string,
	answers *ReviewAnswers,
) (*ReviewImprovement, error) {
	log := util.Log(ctx)

	goal, err := s.goalRepo.GetByID(ctx, goalID)
	if err != nil {
		return nil, fmt.Errorf("get goal: %w", err)
	}

	progress, _ := s.progressRepo.GetByGoalID(ctx, goalID)
	if progress == nil {
		progress = &models.ProgressProjection{}
	}

	effort, _ := s.effortRepo.GetByGoalID(ctx, goalID)
	if effort == nil {
		effort = &models.EffortProjection{}
	}

	recentEvents, _ := s.eventRepo.ListByGoal(ctx, goalID, recentEventsLimit)
	signals := computeSignals(progress, effort)

	input := &CoachInput{
		Goal:         goal,
		Progress:     progress,
		Effort:       effort,
		Signals:      signals,
		RecentEvents: recentEvents,
	}

	improvement, err := s.coach.ReviewAndImprove(ctx, input, answers)
	if err != nil {
		log.WithError(err).Error("LLM review failed", "goal_id", goalID)
		return nil, fmt.Errorf("review and improve: %w", err)
	}
	return improvement, nil
}

func (s *ReviewService) emitImprovementEvents(
	ctx context.Context,
	userID, goalID string,
	improvement *ReviewImprovement,
) error {
	improvPayload, _ := repository.MarshalPayload(&models.ReviewImprovementPayload{
		ProcessChange:    improvement.ProcessChange,
		NextAction:       improvement.NextAction,
		EstimatedMinutes: improvement.EstimatedMinutes,
	})

	seq2, _ := s.eventRepo.NextSeq(ctx, goalID)
	improvEvent := &models.Event{
		UserID:  userID,
		GoalID:  goalID,
		Type:    models.EventReviewImprovementProposed,
		Payload: improvPayload,
		Seq:     seq2,
	}
	if appendErr := s.eventRepo.Append(ctx, improvEvent); appendErr != nil {
		return fmt.Errorf("append improvement: %w", appendErr)
	}

	// The improvement becomes a task proposal, re-entering the normal loop.
	taskPayload, _ := repository.MarshalPayload(&models.TaskProposedPayload{
		Description:      improvement.NextAction,
		EstimatedMinutes: improvement.EstimatedMinutes,
		Rationale:        "From review: " + improvement.ProcessChange,
	})

	seq3, _ := s.eventRepo.NextSeq(ctx, goalID)
	taskEvent := &models.Event{
		UserID:  userID,
		GoalID:  goalID,
		Type:    models.EventTaskProposed,
		Payload: taskPayload,
		Seq:     seq3,
	}
	if appendErr := s.eventRepo.Append(ctx, taskEvent); appendErr != nil {
		return fmt.Errorf("append review task: %w", appendErr)
	}

	if s.eventsMgr != nil {
		emitPayload := &EventEmitPayload{
			EventID: taskEvent.GetID(),
			UserID:  userID,
			GoalID:  goalID,
			Type:    models.EventTaskProposed,
			Payload: taskPayload,
			Seq:     seq3,
		}
		_ = s.eventsMgr.Emit(ctx, models.EventTaskProposed, emitPayload)
	}

	return nil
}
