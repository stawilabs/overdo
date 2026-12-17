package business

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/pitabwire/frame/v2/events"
	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

// CoachProvider abstracts the LLM interaction for testability.
type CoachProvider interface {
	ProposeNextAction(ctx context.Context, input *CoachInput) (*TaskProposal, error)
	GenerateEncouragement(ctx context.Context, input *CoachInput) (string, error)
	ReviewAndImprove(ctx context.Context, input *CoachInput, review *ReviewAnswers) (*ReviewImprovement, error)
}

// CoachInput assembles all context for the LLM.
type CoachInput struct {
	Goal         *models.Goal
	Progress     *models.ProgressProjection
	Effort       *models.EffortProjection
	Signals      *models.DerivedSignals
	RecentEvents []*models.Event
	UserMessage  string
}

// TaskProposal is the LLM's suggested next action.
type TaskProposal struct {
	NextAction       string `json:"next_action"`
	EstimatedMinutes int    `json:"estimated_minutes"`
	Rationale        string `json:"rationale"`
}

// ReviewAnswers holds the user's review responses.
type ReviewAnswers struct {
	WhatWentWell string `json:"what_went_well"`
	WhatWasHard  string `json:"what_was_hard"`
	WhatToChange string `json:"what_to_change"`
	Confidence   int    `json:"confidence"`
}

// ReviewImprovement is the LLM's review-based improvement.
type ReviewImprovement struct {
	ProcessChange    string `json:"process_change"`
	NextAction       string `json:"next_action"`
	EstimatedMinutes int    `json:"estimated_minutes"`
}

// CoachService coordinates between projections, events, and the LLM.
type CoachService struct {
	eventRepo    repository.EventRepository
	goalRepo     repository.GoalRepository
	progressRepo repository.ProgressProjectionRepository
	effortRepo   repository.EffortProjectionRepository
	coach        CoachProvider
	eventsMgr    events.Manager
}

// NewCoachService creates a coach service.
func NewCoachService(
	eventRepo repository.EventRepository,
	goalRepo repository.GoalRepository,
	progressRepo repository.ProgressProjectionRepository,
	effortRepo repository.EffortProjectionRepository,
	coach CoachProvider,
	eventsMgr events.Manager,
) *CoachService {
	return &CoachService{
		eventRepo:    eventRepo,
		goalRepo:     goalRepo,
		progressRepo: progressRepo,
		effortRepo:   effortRepo,
		coach:        coach,
		eventsMgr:    eventsMgr,
	}
}

const (
	recentEventsLimit   = 10
	minEstimateMinutes  = 15
	maxEstimateMinutes  = 120
	hoursPerDay         = 24
	highEffortMinutes   = 120
	highEffortSessions  = 3
	mediumEffortMinutes = 30
	risingMomentumDays  = 3
	steadyMomentumDays  = 7
)

// ProposeNextAction asks the LLM for the next action and emits a TaskProposed event.
func (s *CoachService) ProposeNextAction(
	ctx context.Context,
	userID, goalID, userMessage string,
) (*TaskProposal, error) {
	log := util.Log(ctx)

	input, err := s.assembleCoachInput(ctx, goalID, userMessage)
	if err != nil {
		return nil, fmt.Errorf("assemble coach input: %w", err)
	}

	proposal, err := s.coach.ProposeNextAction(ctx, input)
	if err != nil {
		log.WithError(err).Error("LLM propose failed", "goal_id", goalID)
		return nil, fmt.Errorf("propose next action: %w", err)
	}

	// Clamp estimate to valid range.
	if proposal.EstimatedMinutes < minEstimateMinutes {
		proposal.EstimatedMinutes = minEstimateMinutes
	}
	if proposal.EstimatedMinutes > maxEstimateMinutes {
		proposal.EstimatedMinutes = maxEstimateMinutes
	}

	payload, _ := repository.MarshalPayload(&models.TaskProposedPayload{
		Description:      proposal.NextAction,
		EstimatedMinutes: proposal.EstimatedMinutes,
		Rationale:        proposal.Rationale,
	})

	if appendErr := appendGoalEvent(
		ctx,
		s.eventRepo,
		s.eventsMgr,
		userID,
		goalID,
		models.EventTaskProposed,
		payload,
	); appendErr != nil {
		return nil, appendErr
	}

	log.Info("task proposed", "goal_id", goalID, "minutes", proposal.EstimatedMinutes)

	return proposal, nil
}

// AcceptProposal marks the last proposed task as accepted and emits TaskAccepted.
func (s *CoachService) AcceptProposal(ctx context.Context, userID, goalID string, durationMinutes int) error {
	payload, _ := repository.MarshalPayload(&models.TaskAcceptedPayload{
		DurationMinutes: durationMinutes,
	})

	return appendGoalEvent(ctx, s.eventRepo, s.eventsMgr, userID, goalID, models.EventTaskAccepted, payload)
}

// RejectProposal marks the last proposed task as rejected.
func (s *CoachService) RejectProposal(ctx context.Context, userID, goalID, reason string) error {
	payload, _ := repository.MarshalPayload(map[string]string{"reason": reason})
	return appendGoalEvent(ctx, s.eventRepo, s.eventsMgr, userID, goalID, models.EventTaskRejected, payload)
}

// CompleteSession records a completed work session.
func (s *CoachService) CompleteSession(
	ctx context.Context,
	userID, goalID string,
	durationMinutes int,
	notes string,
	taskCompleted bool,
) error {
	sessionPayload, _ := repository.MarshalPayload(&models.SessionCompletedPayload{
		DurationMinutes: durationMinutes,
		Notes:           notes,
	})

	if err := appendGoalEvent(
		ctx,
		s.eventRepo,
		s.eventsMgr,
		userID,
		goalID,
		models.EventSessionCompleted,
		sessionPayload,
	); err != nil {
		return err
	}

	if taskCompleted {
		taskPayload, _ := repository.MarshalPayload(&models.TaskCompletedPayload{
			Notes:         notes,
			ActualMinutes: durationMinutes,
		})
		if err := appendGoalEvent(
			ctx,
			s.eventRepo,
			s.eventsMgr,
			userID,
			goalID,
			models.EventTaskCompleted,
			taskPayload,
		); err != nil {
			return err
		}
	}

	return nil
}

// ReportBlocked records a blocker.
func (s *CoachService) ReportBlocked(ctx context.Context, userID, goalID, description, category string) error {
	payload, _ := repository.MarshalPayload(&models.BlockedReportedPayload{
		Description: description,
		Category:    category,
	})
	return appendGoalEvent(ctx, s.eventRepo, s.eventsMgr, userID, goalID, models.EventBlockedReported, payload)
}

// GetEncouragement asks the LLM for effort recognition.
func (s *CoachService) GetEncouragement(ctx context.Context, goalID string) (string, error) {
	input, err := s.assembleCoachInput(ctx, goalID, "")
	if err != nil {
		return "", fmt.Errorf("assemble coach input: %w", err)
	}

	encouragement, err := s.coach.GenerateEncouragement(ctx, input)
	if err != nil {
		return "", fmt.Errorf("generate encouragement: %w", err)
	}

	return encouragement, nil
}

// GetGoalDashboard returns all data needed for the goal dashboard view.
func (s *CoachService) GetGoalDashboard(ctx context.Context, goalID string) (*GoalDashboard, error) {
	goal, err := s.goalRepo.GetByID(ctx, goalID)
	if err != nil {
		return nil, fmt.Errorf("get goal: %w", err)
	}

	progress, err := s.progressRepo.GetByGoalID(ctx, goalID)
	if err != nil {
		progress = &models.ProgressProjection{}
	}

	effort, err := s.effortRepo.GetByGoalID(ctx, goalID)
	if err != nil {
		effort = &models.EffortProjection{}
	}

	recentEvents, err := s.eventRepo.ListByGoal(ctx, goalID, recentEventsLimit)
	if err != nil {
		recentEvents = nil
	}

	signals := computeSignals(progress, effort)

	return &GoalDashboard{
		Goal:         goal,
		Progress:     progress,
		Effort:       effort,
		Signals:      signals,
		RecentEvents: recentEvents,
	}, nil
}

// GoalDashboard aggregates all goal data for display.
type GoalDashboard struct {
	Goal         *models.Goal
	Progress     *models.ProgressProjection
	Effort       *models.EffortProjection
	Signals      *models.DerivedSignals
	RecentEvents []*models.Event
}

func (s *CoachService) assembleCoachInput(ctx context.Context, goalID, userMessage string) (*CoachInput, error) {
	goal, err := s.goalRepo.GetByID(ctx, goalID)
	if err != nil {
		return nil, fmt.Errorf("get goal: %w", err)
	}

	progress, err := s.progressRepo.GetByGoalID(ctx, goalID)
	if err != nil {
		progress = &models.ProgressProjection{}
	}

	effort, err := s.effortRepo.GetByGoalID(ctx, goalID)
	if err != nil {
		effort = &models.EffortProjection{}
	}

	recentEvents, err := s.eventRepo.ListByGoal(ctx, goalID, recentEventsLimit)
	if err != nil {
		recentEvents = nil
	}

	signals := computeSignals(progress, effort)

	return &CoachInput{
		Goal:         goal,
		Progress:     progress,
		Effort:       effort,
		Signals:      signals,
		RecentEvents: recentEvents,
		UserMessage:  userMessage,
	}, nil
}

func computeSignals(progress *models.ProgressProjection, effort *models.EffortProjection) *models.DerivedSignals {
	signals := &models.DerivedSignals{}

	// Effort level.
	switch {
	case effort.TotalTimeSpent > highEffortMinutes && effort.WorkSessions > highEffortSessions:
		signals.EffortLevel = "high"
	case effort.TotalTimeSpent > mediumEffortMinutes || effort.WorkSessions > 1:
		signals.EffortLevel = "medium"
	default:
		signals.EffortLevel = "low"
	}

	// Progress rate.
	activeDays := math.Max(float64(effort.ActiveDays), 1)
	signals.ProgressRate = float64(progress.CompletedTasks) / activeDays

	// Stuck signal.
	signals.Stuck = signals.EffortLevel == "high" && progress.CompletedTasks == 0

	// Momentum.
	if effort.LastSessionAt != nil {
		daysSinceLastSession := time.Since(*effort.LastSessionAt).Hours() / hoursPerDay
		switch {
		case daysSinceLastSession <= float64(risingMomentumDays):
			signals.Momentum = "rising"
		case daysSinceLastSession <= float64(steadyMomentumDays):
			signals.Momentum = "steady"
		default:
			signals.Momentum = "fading"
		}
	} else {
		signals.Momentum = "fading"
	}

	return signals
}
