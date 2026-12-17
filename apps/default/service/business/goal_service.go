package business

import (
	"context"
	"fmt"

	"github.com/pitabwire/frame/v2/events"
	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

// GoalService handles goal lifecycle operations.
type GoalService struct {
	goalRepo  repository.GoalRepository
	eventRepo repository.EventRepository
	eventsMgr events.Manager
}

// NewGoalService creates a goal service.
func NewGoalService(
	goalRepo repository.GoalRepository,
	eventRepo repository.EventRepository,
	eventsMgr events.Manager,
) *GoalService {
	return &GoalService{
		goalRepo:  goalRepo,
		eventRepo: eventRepo,
		eventsMgr: eventsMgr,
	}
}

// CreateGoal creates a new goal and emits a GoalCreated event.
func (s *GoalService) CreateGoal(ctx context.Context, userID, title, description string) (*models.Goal, error) {
	log := util.Log(ctx)

	goal := &models.Goal{
		UserID:      userID,
		Title:       title,
		Description: description,
		Status:      models.GoalStatusActive,
	}

	if err := s.goalRepo.Create(ctx, goal); err != nil {
		log.WithError(err).Error("failed to create goal")
		return nil, fmt.Errorf("create goal: %w", err)
	}

	payload, err := repository.MarshalPayload(map[string]string{
		"title":       title,
		"description": description,
	})
	if err != nil {
		return nil, err
	}

	if appendErr := appendGoalEvent(
		ctx,
		s.eventRepo,
		s.eventsMgr,
		userID,
		goal.GetID(),
		models.EventGoalCreated,
		payload,
	); appendErr != nil {
		return nil, appendErr
	}

	log.Info("goal created", "goal_id", goal.GetID(), "user_id", userID)

	return goal, nil
}

// GetGoal retrieves a goal by ID.
func (s *GoalService) GetGoal(ctx context.Context, goalID string) (*models.Goal, error) {
	return s.goalRepo.GetByID(ctx, goalID)
}

// ListGoals returns all goals for a user, optionally filtered by status.
func (s *GoalService) ListGoals(ctx context.Context, userID string, status string) ([]*models.Goal, error) {
	return s.goalRepo.ListByUser(ctx, userID, status)
}

// UpdateGoal updates goal details.
func (s *GoalService) UpdateGoal(ctx context.Context, userID, goalID, title, description string) (*models.Goal, error) {
	goal, err := s.goalRepo.GetByID(ctx, goalID)
	if err != nil {
		return nil, fmt.Errorf("get goal: %w", err)
	}

	if title != "" {
		goal.Title = title
	}
	if description != "" {
		goal.Description = description
	}

	if _, updateErr := s.goalRepo.Update(ctx, goal, "title", "description"); updateErr != nil {
		return nil, fmt.Errorf("update goal: %w", updateErr)
	}

	payload, _ := repository.MarshalPayload(map[string]string{
		"title":       goal.Title,
		"description": goal.Description,
	})

	if appendErr := appendGoalEvent(
		ctx,
		s.eventRepo,
		s.eventsMgr,
		userID,
		goalID,
		models.EventGoalUpdated,
		payload,
	); appendErr != nil {
		return nil, appendErr
	}

	return goal, nil
}

// TransitionGoal changes goal status and emits the corresponding event.
func (s *GoalService) TransitionGoal(
	ctx context.Context,
	userID, goalID string,
	newStatus models.GoalStatus,
	reason string,
) (*models.Goal, error) {
	log := util.Log(ctx)

	goal, err := s.goalRepo.GetByID(ctx, goalID)
	if err != nil {
		return nil, fmt.Errorf("get goal: %w", err)
	}

	goal.Status = newStatus
	if _, updateErr := s.goalRepo.Update(ctx, goal, "status"); updateErr != nil {
		return nil, fmt.Errorf("update goal status: %w", updateErr)
	}

	eventType := statusToEventType(newStatus)
	payload, _ := repository.MarshalPayload(map[string]string{"reason": reason})

	if appendErr := appendGoalEvent(
		ctx, s.eventRepo, s.eventsMgr, userID, goalID, eventType, payload,
	); appendErr != nil {
		return nil, appendErr
	}

	log.Info("goal transitioned", "goal_id", goalID, "new_status", string(newStatus))

	return goal, nil
}

func statusToEventType(status models.GoalStatus) string {
	switch status {
	case models.GoalStatusPaused:
		return models.EventGoalPaused
	case models.GoalStatusActive:
		return models.EventGoalResumed
	case models.GoalStatusCompleted:
		return models.EventGoalCompleted
	case models.GoalStatusAbandoned:
		return models.EventGoalAbandoned
	default:
		return models.EventGoalUpdated
	}
}
