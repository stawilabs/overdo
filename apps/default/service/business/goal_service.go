package business

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

// Goal field limits (title matches the VARCHAR(500) column).
const (
	MaxGoalTitleChars       = 500
	MaxGoalDescriptionChars = 4000
	MaxActiveGoalsPerUser   = 20
)

// allowedTransitions lists the statuses each status may move to.
var allowedTransitions = map[models.GoalStatus][]models.GoalStatus{
	models.GoalStatusActive:    {models.GoalStatusPaused, models.GoalStatusCompleted, models.GoalStatusAbandoned},
	models.GoalStatusPaused:    {models.GoalStatusActive, models.GoalStatusCompleted, models.GoalStatusAbandoned},
	models.GoalStatusCompleted: {},
	models.GoalStatusAbandoned: {},
}

// GoalService handles goal lifecycle operations.
type GoalService struct {
	goalRepo  repository.GoalRepository
	eventRepo repository.EventRepository
}

// NewGoalService creates a goal service.
func NewGoalService(
	goalRepo repository.GoalRepository,
	eventRepo repository.EventRepository,
) *GoalService {
	return &GoalService{goalRepo: goalRepo, eventRepo: eventRepo}
}

// CreateGoal creates a new goal and records GoalCreated.
func (s *GoalService) CreateGoal(ctx context.Context, userID, title, description string) (*models.Goal, error) {
	title, description, err := validateGoalText(title, description, true)
	if err != nil {
		return nil, err
	}

	if replayed, replayErr := s.replayedGoal(ctx, userID); replayErr != nil || replayed != nil {
		return replayed, replayErr
	}

	open, err := s.goalRepo.ListByUser(ctx, userID, "")
	if err != nil {
		return nil, fmt.Errorf("list goals: %w", err)
	}
	activeCount := 0
	for _, g := range open {
		if g.Status == models.GoalStatusActive || g.Status == models.GoalStatusPaused {
			activeCount++
		}
	}
	if activeCount >= MaxActiveGoalsPerUser {
		return nil, fmt.Errorf("%w: at most %d open goals", ErrConflict, MaxActiveGoalsPerUser)
	}

	goal := &models.Goal{
		UserID:      userID,
		Title:       title,
		Description: description,
		Status:      models.GoalStatusActive,
	}
	if createErr := s.goalRepo.Create(ctx, goal); createErr != nil {
		if repository.IsUniqueViolation(createErr) {
			return nil, fmt.Errorf("%w: a goal with this title already exists", ErrConflict)
		}
		return nil, fmt.Errorf("create goal: %w", createErr)
	}

	if _, appendErr := appendGoalEvent(ctx, s.eventRepo, userID, goal.GetID(), models.EventGoalCreated,
		map[string]string{"title": title, "description": description}); appendErr != nil {
		return nil, appendErr
	}

	util.Log(ctx).Info("goal created", "goal_id", goal.GetID())
	return goal, nil
}

// replayedGoal returns the goal a redelivered turn already created, or nil
// when this turn has not created one.
func (s *GoalService) replayedGoal(ctx context.Context, userID string) (*models.Goal, error) {
	key, ok := NextTurnKey(ctx, models.EventGoalCreated)
	if !ok {
		return nil, nil //nolint:nilnil // nil means "no replay"
	}
	stored, err := s.eventRepo.GetByIdempotencyKey(ctx, userID, key)
	if err != nil {
		if repository.IsNotFound(err) {
			return nil, nil //nolint:nilnil // nil means "no replay"
		}
		return nil, fmt.Errorf("check replayed goal: %w", err)
	}
	return loadOwnedGoal(ctx, s.goalRepo, userID, stored.GoalID)
}

// GetGoal returns a goal the user owns.
func (s *GoalService) GetGoal(ctx context.Context, userID, goalID string) (*models.Goal, error) {
	return loadOwnedGoal(ctx, s.goalRepo, userID, goalID)
}

// ListGoals returns the user's goals, optionally filtered by status.
func (s *GoalService) ListGoals(ctx context.Context, userID, status string) ([]*models.Goal, error) {
	switch models.GoalStatus(status) {
	case "", models.GoalStatusActive, models.GoalStatusPaused, models.GoalStatusCompleted, models.GoalStatusAbandoned:
	default:
		return nil, invalidf("unknown status %q", status)
	}
	return s.goalRepo.ListByUser(ctx, userID, status)
}

// UpdateGoal updates goal title and/or description.
func (s *GoalService) UpdateGoal(ctx context.Context, userID, goalID, title, description string) (*models.Goal, error) {
	title, description, err := validateGoalText(title, description, false)
	if err != nil {
		return nil, err
	}

	goal, err := loadOwnedGoal(ctx, s.goalRepo, userID, goalID)
	if err != nil {
		return nil, err
	}

	if title != "" {
		goal.Title = title
	}
	if description != "" {
		goal.Description = description
	}

	if _, updateErr := s.goalRepo.Update(ctx, goal, "title", "description"); updateErr != nil {
		if repository.IsUniqueViolation(updateErr) {
			return nil, fmt.Errorf("%w: a goal with this title already exists", ErrConflict)
		}
		return nil, fmt.Errorf("update goal: %w", updateErr)
	}

	if _, appendErr := appendGoalEvent(ctx, s.eventRepo, userID, goalID, models.EventGoalUpdated,
		map[string]string{"title": goal.Title, "description": goal.Description}); appendErr != nil {
		return nil, appendErr
	}

	return goal, nil
}

// TransitionGoal changes goal status and records the corresponding event.
func (s *GoalService) TransitionGoal(
	ctx context.Context,
	userID, goalID string,
	newStatus models.GoalStatus,
	reason string,
) (*models.Goal, error) {
	reason = strings.TrimSpace(reason)
	if utf8.RuneCountInString(reason) > MaxMessageChars {
		return nil, invalidf("reason must be at most %d characters", MaxMessageChars)
	}

	goal, err := loadOwnedGoal(ctx, s.goalRepo, userID, goalID)
	if err != nil {
		return nil, err
	}
	if goal.Status == newStatus {
		return goal, nil
	}
	if !transitionAllowed(goal.Status, newStatus) {
		return nil, fmt.Errorf("%w: cannot move a goal from %s to %s", ErrConflict, goal.Status, newStatus)
	}

	goal.Status = newStatus
	if _, updateErr := s.goalRepo.Update(ctx, goal, "status"); updateErr != nil {
		return nil, fmt.Errorf("update goal status: %w", updateErr)
	}

	if _, appendErr := appendGoalEvent(ctx, s.eventRepo, userID, goalID,
		statusToEventType(newStatus), map[string]string{"reason": reason}); appendErr != nil {
		return nil, appendErr
	}

	util.Log(ctx).Info("goal transitioned", "goal_id", goalID, "new_status", string(newStatus))
	return goal, nil
}

func validateGoalText(title, description string, titleRequired bool) (string, string, error) {
	title = strings.TrimSpace(title)
	description = strings.TrimSpace(description)
	if titleRequired && title == "" {
		return "", "", invalidf("title is required")
	}
	if utf8.RuneCountInString(title) > MaxGoalTitleChars {
		return "", "", invalidf("title must be at most %d characters", MaxGoalTitleChars)
	}
	if utf8.RuneCountInString(description) > MaxGoalDescriptionChars {
		return "", "", invalidf("description must be at most %d characters", MaxGoalDescriptionChars)
	}
	return title, description, nil
}

func transitionAllowed(from, to models.GoalStatus) bool {
	for _, s := range allowedTransitions[from] {
		if s == to {
			return true
		}
	}
	return false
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
