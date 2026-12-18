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
	// ErrGoalNotActive means the action needs an active goal.
	ErrGoalNotActive = fmt.Errorf("%w: goal is not active", ErrConflict)
	// ErrNoOpenProposal means nothing is proposed for the goal right now.
	ErrNoOpenProposal = fmt.Errorf("%w: there is no open proposal", ErrConflict)
	// ErrProposalChanged means the open proposal is not the one that was answered.
	ErrProposalChanged = fmt.Errorf("%w: a different step is proposed now", ErrConflict)
	// ErrTitleTaken means another open goal of the user has the same title.
	ErrTitleTaken = fmt.Errorf("%w: a goal with this title already exists", ErrConflict)
	// ErrTooManyGoals means the user already has MaxActiveGoalsPerUser open goals.
	ErrTooManyGoals = fmt.Errorf("%w: at most %d open goals", ErrConflict, MaxActiveGoalsPerUser)
	// ErrTransition means a goal cannot move from its status to the requested one.
	ErrTransition = fmt.Errorf("%w: cannot move a goal", ErrConflict)
	// ErrTimePassed means the agreed time is no longer in the future.
	ErrTimePassed = fmt.Errorf("%w: scheduled_at must be in the future", ErrInvalidArgument)
	// ErrTooFarAhead means the agreed time is after the last one that is planned for.
	ErrTooFarAhead = fmt.Errorf("%w: scheduled_at must be within %d days", ErrInvalidArgument, MaxDaysAhead)
	// ErrRateLimited means the caller used up its LLM quota.
	ErrRateLimited = errors.New("rate limited")
	// ErrUnavailable means a dependency (LLM, calendar) failed.
	ErrUnavailable = errors.New("dependency unavailable")
	// ErrTryAgain means the request was stored, and making it again finishes it.
	ErrTryAgain = errors.New("not finished yet")
	// ErrReviewSaved means the review was recorded but the coach could not
	// suggest anything from it. Submitting it again would record a second one.
	ErrReviewSaved = fmt.Errorf("%w: the review is saved, without a suggestion", ErrUnavailable)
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
		return fmt.Errorf("%w: it is %s", ErrGoalNotActive, goal.Status)
	}
	return nil
}
