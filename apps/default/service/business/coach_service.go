package business

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

// CoachProvider abstracts the LLM interaction for testability.
type CoachProvider interface {
	ProposeNextAction(ctx context.Context, input *CoachInput) (*TaskProposal, error)
	GenerateEncouragement(ctx context.Context, input *CoachInput) (string, error)
	ReviewAndImprove(ctx context.Context, input *CoachInput, review *ReviewAnswers) (*ReviewImprovement, error)
	// Interpret reads one chat message and returns what it asks for, already
	// normalized (see Intent.Normalize). It makes one LLM call but does not
	// reserve quota: the caller reserves it first, as the quota belongs to the turn.
	Interpret(ctx context.Context, input *InterpretInput) (*Intent, error)
}

// MaxDaysAhead is how far ahead a time can be agreed.
const MaxDaysAhead = 90

// WorkScheduler puts agreed steps in people's calendars.
type WorkScheduler interface {
	// Enqueue has op carried out later, and reports false when the person has no
	// calendar connected. Repeating it has no further effect.
	Enqueue(ctx context.Context, op CalendarOp) (bool, error)
	// NotBooked reports whether booking what was agreed with the event acceptedID was
	// given up.
	NotBooked(ctx context.Context, goalID, acceptedID string) (bool, error)
}

// CoachInput assembles all context for the LLM.
type CoachInput struct {
	Goal         *models.Goal
	Progress     *models.ProgressProjection
	Effort       *models.EffortProjection
	Signals      *models.DerivedSignals
	RecentEvents []*models.Event
	UserMessage  string
	// UndoneStep is the step the user last agreed to, if its time has passed and
	// they have not done it.
	UndoneStep string
}

// TaskProposal is the LLM's suggested next action.
type TaskProposal struct {
	TaskEventID      string `json:"task_event_id,omitempty"`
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
	TaskEventID      string `json:"task_event_id,omitempty"`
	ProcessChange    string `json:"process_change"`
	NextAction       string `json:"next_action"`
	EstimatedMinutes int    `json:"estimated_minutes"`
}

// Whether the time of an accepted step goes into a calendar.
const (
	SchedulingPending = "pending" // it is being booked
	SchedulingNone    = "none"    // there is no time, or no calendar
)

// AcceptResult reports what accepting a proposal did.
type AcceptResult struct {
	TaskEventID string `json:"task_event_id"`
	// ScheduledAt is the time the user agreed to, when they gave one.
	ScheduledAt *time.Time `json:"scheduled_at"`
	// Scheduling is one of the Scheduling values.
	Scheduling string `json:"scheduling"`
}

// GoalDashboard aggregates all goal data for display.
type GoalDashboard struct {
	Goal         *models.Goal               `json:"goal"`
	Progress     *models.ProgressProjection `json:"progress"`
	Effort       *models.EffortProjection   `json:"effort"`
	Signals      *models.DerivedSignals     `json:"signals"`
	CurrentTask  *CurrentTaskView           `json:"current_task,omitempty"`
	RecentEvents []*models.Event            `json:"recent_events"`
}

// CurrentTaskView is the goal's open task.
type CurrentTaskView struct {
	TaskEventID      string    `json:"task_event_id"`
	Description      string    `json:"description"`
	EstimatedMinutes int       `json:"estimated_minutes"`
	Rationale        string    `json:"rationale,omitempty"`
	Accepted         bool      `json:"accepted"`
	ProposedAt       time.Time `json:"proposed_at"`
}

// Input limits. They bound prompt size (cost) and stored payloads.
const (
	MaxMessageChars   = 2000
	MaxNotesChars     = 4000
	MaxCategoryChars  = 50
	MinSessionMinutes = 1
	MaxSessionMinutes = 720
	MinTaskMinutes    = 5
	MaxTaskMinutes    = 240
)

const (
	recentEventsLimit   = 15
	minEstimateMinutes  = 15
	maxEstimateMinutes  = 120
	hoursPerDay         = 24
	highEffortMinutes   = 120
	highEffortSessions  = 3
	mediumEffortMinutes = 30
	risingMomentumDays  = 3
	steadyMomentumDays  = 7
)

// CoachService coordinates between projections, events, and the LLM.
type CoachService struct {
	eventRepo  repository.EventRepository
	goalRepo   repository.GoalRepository
	usage      repository.LLMUsageRepository
	coach      CoachProvider
	scheduler  WorkScheduler
	dailyQuota int
}

// NewCoachService creates a coach service. scheduler may be nil when no
// calendar provider is configured; dailyQuota 0 disables the LLM quota.
func NewCoachService(
	eventRepo repository.EventRepository,
	goalRepo repository.GoalRepository,
	usage repository.LLMUsageRepository,
	coach CoachProvider,
	scheduler WorkScheduler,
	dailyQuota int,
) *CoachService {
	return &CoachService{
		eventRepo:  eventRepo,
		goalRepo:   goalRepo,
		usage:      usage,
		coach:      coach,
		scheduler:  scheduler,
		dailyQuota: dailyQuota,
	}
}

// ProposeNextAction asks the LLM for the next action and records it.
func (s *CoachService) ProposeNextAction(
	ctx context.Context,
	userID, goalID, userMessage string,
) (*TaskProposal, error) {
	userMessage = strings.TrimSpace(userMessage)
	if utf8.RuneCountInString(userMessage) > MaxMessageChars {
		return nil, invalidf("message must be at most %d characters", MaxMessageChars)
	}

	if replayed, replayErr := s.replayedProposal(ctx, userID, goalID); replayErr != nil || replayed != nil {
		return replayed, replayErr
	}

	goal, err := loadOwnedGoal(ctx, s.goalRepo, userID, goalID)
	if err != nil {
		return nil, err
	}
	if activeErr := requireActive(goal); activeErr != nil {
		return nil, activeErr
	}
	if quotaErr := ReserveLLMCall(ctx, s.usage, userID, s.dailyQuota); quotaErr != nil {
		return nil, quotaErr
	}

	input, err := assembleCoachInput(ctx, s.eventRepo, goal, userMessage)
	if err != nil {
		return nil, err
	}

	proposal, err := s.coach.ProposeNextAction(ctx, input)
	if err != nil {
		return nil, llmFailed(ctx, s.eventRepo, userID, goalID, "propose next action", err)
	}
	proposal.EstimatedMinutes = clampEstimate(proposal.EstimatedMinutes)

	event, err := appendGoalEvent(ctx, s.eventRepo, userID, goalID, models.EventTaskProposed,
		&models.TaskProposedPayload{
			Description:      proposal.NextAction,
			EstimatedMinutes: proposal.EstimatedMinutes,
			Rationale:        proposal.Rationale,
		})
	if err != nil {
		return nil, err
	}
	proposal.TaskEventID = event.GetID()

	util.Log(ctx).Info("task proposed", "goal_id", goalID, "minutes", proposal.EstimatedMinutes)
	return proposal, nil
}

// replayedProposal returns the proposal a redelivered turn already stored, or
// nil when this turn has not proposed yet. It never calls the LLM.
func (s *CoachService) replayedProposal(ctx context.Context, userID, goalID string) (*TaskProposal, error) {
	stored, err := replayedEvent(ctx, s.eventRepo, userID, models.EventTaskProposed)
	if err != nil || stored == nil {
		return nil, err
	}
	if stored.GoalID != goalID {
		return nil, fmt.Errorf("%w: this turn already proposed for a different goal", ErrConflict)
	}
	var payload models.TaskProposedPayload
	if unmarshalErr := json.Unmarshal(stored.Payload, &payload); unmarshalErr != nil {
		return nil, fmt.Errorf("decode replayed proposal: %w", unmarshalErr)
	}
	return &TaskProposal{
		TaskEventID:      stored.GetID(),
		NextAction:       payload.Description,
		EstimatedMinutes: payload.EstimatedMinutes,
		Rationale:        payload.Rationale,
	}, nil
}

// AcceptProposal accepts the goal's open proposal. A taskEventID names the one
// that was answered: if another is open by now it returns ErrProposalChanged
// and changes nothing. An agreed time goes into the user's calendar, if they have
// one connected. Accepting an accepted proposal again changes only what is given
// and different: the time or the duration. When the agreed time could not be booked,
// it is agreed on anew.
func (s *CoachService) AcceptProposal(
	ctx context.Context,
	userID, goalID, taskEventID string,
	durationMinutes int,
	scheduledAt *time.Time,
) (*AcceptResult, error) {
	// A redelivered turn gets its stored outcome, even if the time has since passed.
	if replayed, replayErr := s.replayedAccept(ctx, userID, goalID); replayErr != nil || replayed != nil {
		return replayed, replayErr
	}
	if scheduledAt != nil && !scheduledAt.After(time.Now()) {
		return nil, ErrTimePassed
	}
	if scheduledAt != nil && scheduledAt.After(time.Now().AddDate(0, 0, MaxDaysAhead)) {
		return nil, ErrTooFarAhead
	}
	if durationMinutes != 0 && (durationMinutes < MinTaskMinutes || durationMinutes > MaxTaskMinutes) {
		return nil, invalidf("duration_minutes must be between %d and %d", MinTaskMinutes, MaxTaskMinutes)
	}

	goal, err := loadOwnedGoal(ctx, s.goalRepo, userID, goalID)
	if err != nil {
		return nil, err
	}
	if activeErr := requireActive(goal); activeErr != nil {
		return nil, activeErr
	}

	allEvents, err := s.eventRepo.ListAllByGoal(ctx, goalID)
	if err != nil {
		return nil, fmt.Errorf("load goal events: %w", err)
	}
	task := CurrentTask(allEvents)
	if task.Proposal == nil {
		return nil, fmt.Errorf("%w to accept", ErrNoOpenProposal)
	}
	if taskEventID != "" && taskEventID != task.Proposal.GetID() {
		return nil, ErrProposalChanged
	}

	accepted := models.TaskAcceptedPayload{
		TaskEventID: task.Proposal.GetID(), DurationMinutes: durationMinutes, ScheduledAt: scheduledAt,
	}
	earlier, known := models.TaskAcceptedPayload{
		DurationMinutes: cmp.Or(decodeProposal(task.Proposal).EstimatedMinutes, minEstimateMinutes),
	}, false
	if task.Accepted {
		var last *models.Event
		last, earlier = lastAccepted(allEvents, task.Proposal)
		if known, err = s.stands(ctx, last, &earlier); err != nil {
			return nil, err
		}
	}
	if accepted.DurationMinutes == 0 {
		accepted.DurationMinutes = earlier.DurationMinutes
	}
	if accepted.ScheduledAt == nil {
		accepted.ScheduledAt = earlier.ScheduledAt
	}
	if !known || accepted.DurationMinutes != earlier.DurationMinutes ||
		(scheduledAt != nil && (earlier.ScheduledAt == nil || !scheduledAt.Equal(*earlier.ScheduledAt))) {
		if _, err = appendGoalEvent(ctx, s.eventRepo, userID, goalID, models.EventTaskAccepted, &accepted); err != nil {
			return nil, err
		}
	}
	return s.schedule(ctx, userID, goalID, &accepted)
}

// stands reports whether accepting the same again adds nothing to the event last.
func (s *CoachService) stands(
	ctx context.Context,
	last *models.Event,
	accepted *models.TaskAcceptedPayload,
) (bool, error) {
	if last == nil || s.scheduler == nil || accepted.ScheduledAt == nil || !accepted.ScheduledAt.After(time.Now()) {
		return true, nil
	}
	notBooked, err := s.scheduler.NotBooked(ctx, last.GoalID, last.GetID())
	return !notBooked, err
}

// schedule has the time that was accepted booked, also when that was done before:
// whoever did may not have got this far.
func (s *CoachService) schedule(
	ctx context.Context,
	userID, goalID string,
	accepted *models.TaskAcceptedPayload,
) (*AcceptResult, error) {
	result := &AcceptResult{
		TaskEventID: accepted.TaskEventID, ScheduledAt: accepted.ScheduledAt, Scheduling: SchedulingNone,
	}
	if s.scheduler == nil || accepted.ScheduledAt == nil || !accepted.ScheduledAt.After(time.Now()) {
		return result, nil
	}
	queued, err := s.scheduler.Enqueue(ctx, CalendarOp{
		UserID: userID, GoalID: goalID, TaskEventID: accepted.TaskEventID,
		Start: accepted.ScheduledAt, Minutes: accepted.DurationMinutes,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: the step is accepted, but not in the calendar yet: %w", ErrTryAgain, err)
	}
	if queued {
		result.Scheduling = SchedulingPending
	}
	return result, nil
}

// replayedAccept returns what a redelivered turn already accepted, or nil when
// this turn has not accepted anything yet.
func (s *CoachService) replayedAccept(ctx context.Context, userID, goalID string) (*AcceptResult, error) {
	stored, err := replayedEvent(ctx, s.eventRepo, userID, models.EventTaskAccepted)
	if err != nil || stored == nil {
		return nil, err
	}
	if stored.GoalID != goalID {
		return nil, fmt.Errorf("%w: this turn already accepted for a different goal", ErrConflict)
	}
	var payload models.TaskAcceptedPayload
	if unmarshalErr := json.Unmarshal(stored.Payload, &payload); unmarshalErr != nil {
		return nil, fmt.Errorf("decode replayed acceptance: %w", unmarshalErr)
	}
	return s.schedule(ctx, userID, goalID, &payload)
}

// RejectProposal rejects the goal's open proposal, provided it is taskEventID
// when that is given (ErrProposalChanged otherwise).
func (s *CoachService) RejectProposal(ctx context.Context, userID, goalID, taskEventID, reason string) error {
	reason = strings.TrimSpace(reason)
	if utf8.RuneCountInString(reason) > MaxMessageChars {
		return invalidf("reason must be at most %d characters", MaxMessageChars)
	}

	if _, err := loadOwnedGoal(ctx, s.goalRepo, userID, goalID); err != nil {
		return err
	}
	if replayed, err := replayedEvent(
		ctx,
		s.eventRepo,
		userID,
		models.EventTaskRejected,
	); err != nil ||
		replayed != nil {
		return err
	}

	allEvents, err := s.eventRepo.ListAllByGoal(ctx, goalID)
	if err != nil {
		return fmt.Errorf("load goal events: %w", err)
	}
	task := CurrentTask(allEvents)
	if task.Proposal == nil {
		return fmt.Errorf("%w to reject", ErrNoOpenProposal)
	}
	if taskEventID != "" && taskEventID != task.Proposal.GetID() {
		return ErrProposalChanged
	}
	taskEventID = task.Proposal.GetID()

	if _, appendErr := appendGoalEvent(ctx, s.eventRepo, userID, goalID, models.EventTaskRejected,
		map[string]string{"reason": reason, "task_event_id": taskEventID}); appendErr != nil {
		return appendErr
	}
	return nil
}

// CompleteSession records a completed work session, optionally completing the
// task worked on: taskEventID, or the open one when that is empty.
func (s *CoachService) CompleteSession(
	ctx context.Context,
	userID, goalID, taskEventID string,
	durationMinutes int,
	notes string,
	taskCompleted bool,
) error {
	if durationMinutes < MinSessionMinutes || durationMinutes > MaxSessionMinutes {
		return invalidf("duration_minutes must be between %d and %d", MinSessionMinutes, MaxSessionMinutes)
	}
	notes = strings.TrimSpace(notes)
	if utf8.RuneCountInString(notes) > MaxNotesChars {
		return invalidf("notes must be at most %d characters", MaxNotesChars)
	}

	goal, err := loadOwnedGoal(ctx, s.goalRepo, userID, goalID)
	if err != nil {
		return err
	}
	if activeErr := requireActive(goal); activeErr != nil {
		return activeErr
	}

	if !taskCompleted {
		taskEventID = ""
	}
	if taskCompleted && taskEventID == "" {
		allEvents, listErr := s.eventRepo.ListAllByGoal(ctx, goalID)
		if listErr != nil {
			return fmt.Errorf("load goal events: %w", listErr)
		}
		if task := CurrentTask(allEvents); task.Proposal != nil {
			taskEventID = task.Proposal.GetID()
		}
	}

	if _, appendErr := appendGoalEvent(ctx, s.eventRepo, userID, goalID, models.EventSessionCompleted,
		&models.SessionCompletedPayload{
			DurationMinutes: durationMinutes,
			TaskEventID:     taskEventID,
			Notes:           notes,
		}); appendErr != nil {
		return appendErr
	}

	if taskCompleted {
		if _, appendErr := appendGoalEvent(ctx, s.eventRepo, userID, goalID, models.EventTaskCompleted,
			&models.TaskCompletedPayload{
				Notes:         notes,
				ActualMinutes: durationMinutes,
				TaskEventID:   taskEventID,
			}); appendErr != nil {
			return appendErr
		}
	}

	return nil
}

// ReportBlocked records a blocker.
func (s *CoachService) ReportBlocked(ctx context.Context, userID, goalID, description, category string) error {
	description = strings.TrimSpace(description)
	if description == "" {
		return invalidf("description is required")
	}
	if utf8.RuneCountInString(description) > MaxMessageChars {
		return invalidf("description must be at most %d characters", MaxMessageChars)
	}
	if utf8.RuneCountInString(category) > MaxCategoryChars {
		return invalidf("category must be at most %d characters", MaxCategoryChars)
	}

	goal, err := loadOwnedGoal(ctx, s.goalRepo, userID, goalID)
	if err != nil {
		return err
	}
	if activeErr := requireActive(goal); activeErr != nil {
		return activeErr
	}

	_, err = appendGoalEvent(ctx, s.eventRepo, userID, goalID, models.EventBlockedReported,
		&models.BlockedReportedPayload{Description: description, Category: strings.TrimSpace(category)})
	return err
}

// GetEncouragement asks the LLM for effort recognition.
func (s *CoachService) GetEncouragement(ctx context.Context, userID, goalID string) (string, error) {
	goal, err := loadOwnedGoal(ctx, s.goalRepo, userID, goalID)
	if err != nil {
		return "", err
	}
	if quotaErr := ReserveLLMCall(ctx, s.usage, userID, s.dailyQuota); quotaErr != nil {
		return "", quotaErr
	}

	input, err := assembleCoachInput(ctx, s.eventRepo, goal, "")
	if err != nil {
		return "", err
	}

	encouragement, err := s.coach.GenerateEncouragement(ctx, input)
	if err != nil {
		return "", llmFailed(ctx, s.eventRepo, userID, goalID, "generate encouragement", err)
	}

	if _, appendErr := appendGoalEvent(ctx, s.eventRepo, userID, goalID,
		models.EventEncouragementGenerated, map[string]string{"text": encouragement}); appendErr != nil {
		return "", appendErr
	}

	return encouragement, nil
}

// GetGoalDashboard returns all data needed for the goal dashboard view.
func (s *CoachService) GetGoalDashboard(ctx context.Context, userID, goalID string) (*GoalDashboard, error) {
	goal, err := loadOwnedGoal(ctx, s.goalRepo, userID, goalID)
	if err != nil {
		return nil, err
	}

	allEvents, err := s.eventRepo.ListAllByGoal(ctx, goalID)
	if err != nil {
		return nil, fmt.Errorf("load goal events: %w", err)
	}
	progress, effort := BuildProjections(goalID, allEvents)

	dashboard := &GoalDashboard{
		Goal:         goal,
		Progress:     progress,
		Effort:       effort,
		Signals:      computeSignals(progress, effort, time.Now()),
		RecentEvents: tail(allEvents, recentEventsLimit),
	}

	if task := CurrentTask(allEvents); task.Proposal != nil {
		p := decodeProposal(task.Proposal)
		dashboard.CurrentTask = &CurrentTaskView{
			TaskEventID:      task.Proposal.GetID(),
			Description:      p.Description,
			EstimatedMinutes: p.EstimatedMinutes,
			Rationale:        p.Rationale,
			Accepted:         task.Accepted,
			ProposedAt:       task.Proposal.CreatedAt,
		}
	}

	return dashboard, nil
}

// assembleCoachInput builds LLM context from the goal's event log. Projections
// are folded on read so the coach never sees a stale read model.
func assembleCoachInput(
	ctx context.Context,
	eventRepo repository.EventRepository,
	goal *models.Goal,
	userMessage string,
) (*CoachInput, error) {
	allEvents, err := eventRepo.ListAllByGoal(ctx, goal.GetID())
	if err != nil {
		return nil, fmt.Errorf("load goal events: %w", err)
	}
	progress, effort := BuildProjections(goal.GetID(), allEvents)
	now := time.Now()

	return &CoachInput{
		Goal:         goal,
		Progress:     progress,
		Effort:       effort,
		Signals:      computeSignals(progress, effort, now),
		RecentEvents: tail(allEvents, recentEventsLimit),
		UserMessage:  userMessage,
		UndoneStep:   undoneStep(allEvents, now),
	}, nil
}

// undoneStep returns the step that was last agreed to, unless a step was
// completed since, the user set it aside, or its block is yet to end.
func undoneStep(events []*models.Event, now time.Time) string {
	proposals := map[string]*models.Event{}
	var open, agreed *models.Event
	for _, e := range events {
		switch e.Type {
		case models.EventTaskProposed:
			open = e
			proposals[e.GetID()] = e
		case models.EventTaskAccepted:
			var accepted models.TaskAcceptedPayload
			if json.Unmarshal(e.Payload, &accepted) != nil {
				continue
			}
			agreed = open
			if accepted.TaskEventID != "" {
				agreed = proposals[accepted.TaskEventID]
			}
			length := time.Duration(accepted.DurationMinutes) * time.Minute
			if at := accepted.ScheduledAt; at != nil && now.Before(at.Add(length)) {
				agreed = nil
			}
		case models.EventTaskCompleted:
			agreed = nil
		case models.EventTaskRejected, models.EventTaskSkipped:
			if agreed != nil && answers(e, agreed) {
				agreed = nil
			}
		}
	}
	if agreed == nil {
		return ""
	}
	return decodeProposal(agreed).Description
}

// llmFailed records a failed LLM call and returns ErrUnavailable. The call
// already counted against the quota when it was reserved. Recording is best
// effort: the caller gets the LLM error either way.
func llmFailed(ctx context.Context, eventRepo repository.EventRepository, userID, goalID, op string, err error) error {
	util.Log(ctx).WithError(err).Error("LLM call failed", "operation", op, "goal_id", goalID)
	if _, appendErr := appendGoalEvent(ctx, eventRepo, userID, goalID, models.EventLLMFailed,
		map[string]string{"operation": op}); appendErr != nil {
		util.Log(ctx).WithError(appendErr).Warn("could not record failed LLM call")
	}
	return fmt.Errorf("%w: %s: %w", ErrUnavailable, op, err)
}

// ReserveLLMCall takes one of the user's LLM calls for today (UTC) before the
// call is made, so failed calls count too. Every LLM call goes through it.
func ReserveLLMCall(ctx context.Context, usage repository.LLMUsageRepository, userID string, quota int) error {
	if quota <= 0 {
		noteModelCall(ctx)
		return nil
	}
	ok, err := usage.Reserve(ctx, userID, time.Now().UTC(), quota)
	if err != nil {
		return fmt.Errorf("check llm quota: %w", err)
	}
	if !ok {
		return fmt.Errorf("%w: daily coaching limit of %d reached", ErrRateLimited, quota)
	}
	noteModelCall(ctx)
	return nil
}

func decodeProposal(e *models.Event) models.TaskProposedPayload {
	var p models.TaskProposedPayload
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		return models.TaskProposedPayload{}
	}
	return p
}

func clampEstimate(minutes int) int {
	return min(max(minutes, minEstimateMinutes), maxEstimateMinutes)
}

func tail(events []*models.Event, n int) []*models.Event {
	if len(events) <= n {
		return events
	}
	return events[len(events)-n:]
}

func computeSignals(
	progress *models.ProgressProjection,
	effort *models.EffortProjection,
	now time.Time,
) *models.DerivedSignals {
	signals := &models.DerivedSignals{}

	switch {
	case effort.TotalTimeSpent > highEffortMinutes && effort.WorkSessions > highEffortSessions:
		signals.EffortLevel = "high"
	case effort.TotalTimeSpent > mediumEffortMinutes || effort.WorkSessions > 1:
		signals.EffortLevel = "medium"
	default:
		signals.EffortLevel = "low"
	}

	activeDays := math.Max(float64(effort.ActiveDays), 1)
	signals.ProgressRate = float64(progress.CompletedTasks) / activeDays

	signals.Stuck = signals.EffortLevel == "high" && progress.CompletedTasks == 0

	// "new" until the first session; afterwards momentum fades with time since the last one.
	signals.Momentum = "new"
	if effort.LastSessionAt != nil {
		signals.Momentum = "fading"
		daysSince := now.Sub(*effort.LastSessionAt).Hours() / hoursPerDay
		switch {
		case daysSince <= float64(risingMomentumDays):
			signals.Momentum = "rising"
		case daysSince <= float64(steadyMomentumDays):
			signals.Momentum = "steady"
		}
	}

	return signals
}
