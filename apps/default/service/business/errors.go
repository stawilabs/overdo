package business

import (
	"context"
	"errors"
	"fmt"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

var (
	// ErrNotFound means the resource does not exist or belongs to someone else.
	ErrNotFound = errors.New("not found")
	// ErrInvalidArgument means the request is malformed.
	ErrInvalidArgument = errors.New("invalid argument")
	// ErrConflict means the request clashes with the current state.
	ErrConflict = errors.New("conflict")
	// ErrRateLimited means the caller used up its LLM quota.
	ErrRateLimited = errors.New("rate limited")
	// ErrUnavailable means a dependency (LLM, calendar) failed.
	ErrUnavailable = errors.New("dependency unavailable")
)

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidArgument, fmt.Sprintf(format, args...))
}

// loadOwnedGoal returns the goal only if userID owns it. A goal owned by
// someone else is reported as not found so its existence does not leak.
func loadOwnedGoal(
	ctx context.Context,
	goalRepo repository.GoalRepository,
	userID, goalID string,
) (*models.Goal, error) {
	if userID == "" || goalID == "" {
		return nil, ErrNotFound
	}
	goal, err := goalRepo.GetByID(ctx, goalID)
	if err != nil {
		if repository.IsNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("get goal: %w", err)
	}
	if goal.UserID != userID {
		return nil, ErrNotFound
	}
	return goal, nil
}

// requireActive rejects coaching actions on goals that are not active.
func requireActive(goal *models.Goal) error {
	if goal.Status != models.GoalStatusActive {
		return fmt.Errorf("%w: goal is %s", ErrConflict, goal.Status)
	}
	return nil
}
