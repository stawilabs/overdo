package business

import (
	"context"
	"errors"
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
	if goal, resumeErr := s.resumeCreate(ctx, userID); resumeErr != nil || goal != nil {
		return goal, resumeErr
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
		return nil, ErrTooManyGoals
	}

	goal := &models.Goal{
		UserID:      userID,
		Title:       title,
		Description: description,
		Status:      models.GoalStatusActive,
	}
	goal.ID = turnEntityID(ctx, goalEntity)
	if createErr := s.goalRepo.Create(ctx, goal); createErr != nil {
		if repository.IsUniqueViolation(createErr) {
			return nil, ErrTitleTaken
		}
		return nil, fmt.Errorf("create goal: %w", createErr)
	}

	return s.recordCreated(ctx, goal)
}

// goalEntity is the kind a turn's goal id is derived for.
const goalEntity = "goal"

// resumeCreate finishes a creation that an earlier delivery of the turn began:
// the goal is stored under the turn's id but its event is missing. It returns
// nil when there is none.
func (s *GoalService) resumeCreate(ctx context.Context, userID string) (*models.Goal, error) {
	id := turnEntityID(ctx, goalEntity)
	if id == "" {
		return nil, nil //nolint:nilnil // nil means "nothing to resume"
	}
	goal, err := loadOwnedGoal(ctx, s.goalRepo, userID, id)
	if errors.Is(err, ErrNotFound) {
		return nil, nil //nolint:nilnil // nil means "nothing to resume"
	}
	if err != nil {
		return nil, err
	}
	return s.recordCreated(ctx, goal)
}

func (s *GoalService) recordCreated(ctx context.Context, goal *models.Goal) (*models.Goal, error) {
	if _, err := appendGoalEvent(ctx, s.eventRepo, goal.UserID, goal.GetID(), models.EventGoalCreated,
		map[string]string{"title": goal.Title, "description": goal.Description}); err != nil {
		return nil, err
	}
	util.Log(ctx).Info("goal created", "goal_id", goal.GetID())
	return goal, nil
}

// replayedGoal returns the goal a redelivered turn already created, or nil
// when this turn has not created one.
func (s *GoalService) replayedGoal(ctx context.Context, userID string) (*models.Goal, error) {
	stored, err := replayedEvent(ctx, s.eventRepo, userID, models.EventGoalCreated)
	if err != nil || stored == nil {
		return nil, err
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

	if updateErr := s.save(ctx, goal, "title", "description"); updateErr != nil {
		if repository.IsUniqueViolation(updateErr) {
			return nil, ErrTitleTaken
		}
		return nil, updateErr
	}

	if _, appendErr := appendGoalEvent(ctx, s.eventRepo, userID, goalID, models.EventGoalUpdated,
		map[string]string{"title": goal.Title, "description": goal.Description}); appendErr != nil {
		return nil, appendErr
	}

	return goal, nil
}

// save writes fields of goal, provided nobody changed it since it was read.
func (s *GoalService) save(ctx context.Context, goal *models.Goal, fields ...string) error {
	updated, err := s.goalRepo.Update(ctx, goal, fields...)
	if err != nil {
		return fmt.Errorf("update goal: %w", err)
	}
	if updated == 0 {
		return fmt.Errorf("%w: the goal was changed meanwhile", ErrConflict)
	}
	return nil
}

// TransitionGoal changes goal status and records the corresponding event.
//
// A redelivered turn that already did this does nothing, whatever the status
// is by now; one that stored the status but not the event adds the event.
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
	replayed, err := replayedEvent(ctx, s.eventRepo, userID, statusToEventType(newStatus))
	if err != nil {
		return nil, err
	}
	if replayed != nil {
		return goal, nil
	}
	if goal.Status == newStatus {
		return goal, s.recordMissedTransition(ctx, goal, reason)
	}
	if !transitionAllowed(goal.Status, newStatus) {
		return nil, fmt.Errorf("%w from %s to %s", ErrTransition, goal.Status, newStatus)
	}

	goal.Status = newStatus
	if updateErr := s.save(ctx, goal, "status"); updateErr != nil {
		return nil, updateErr
	}
	if recordErr := s.recordTransition(ctx, goal, reason); recordErr != nil {
		return nil, recordErr
	}
	return goal, nil
}

// recordMissedTransition adds the event of the goal's current status when ctx
// is a turn and the goal's history does not lead to that status: an earlier
// delivery died between the two writes.
func (s *GoalService) recordMissedTransition(ctx context.Context, goal *models.Goal, reason string) error {
	if _, ok := TurnKeyFrom(ctx); !ok {
		return nil
	}
	events, err := s.eventRepo.ListAllByGoal(ctx, goal.GetID())
	if err != nil {
		return fmt.Errorf("load goal events: %w", err)
	}
	recorded := models.GoalStatusActive // a goal starts active
	for _, e := range events {
		for _, status := range []models.GoalStatus{
			models.GoalStatusActive, models.GoalStatusPaused, models.GoalStatusCompleted, models.GoalStatusAbandoned,
		} {
			if e.Type == statusToEventType(status) {
				recorded = status
			}
		}
	}
	if recorded == goal.Status {
		return nil
	}
	return s.recordTransition(ctx, goal, reason)
}

func (s *GoalService) recordTransition(ctx context.Context, goal *models.Goal, reason string) error {
	if _, err := appendGoalEvent(ctx, s.eventRepo, goal.UserID, goal.GetID(),
		statusToEventType(goal.Status), map[string]string{"reason": reason}); err != nil {
		return err
	}
	util.Log(ctx).Info("goal transitioned", "goal_id", goal.GetID(), "new_status", string(goal.Status))
	return nil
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
