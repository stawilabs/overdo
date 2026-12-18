package business

import (
	"encoding/json"
	"time"

	"stawi.org/overdo/apps/default/service/models"
)

// TaskState is the state of the goal's single current task, folded from events.
type TaskState struct {
	// Proposal is the latest task.proposed event that is still open, if any.
	Proposal *models.Event
	// Accepted reports whether that proposal has been accepted.
	Accepted bool
}

// BuildProjections folds a goal's full, seq-ordered event log into its read
// models. Folding on read keeps them exact: there is no stored copy to drift.
func BuildProjections(
	goalID string,
	events []*models.Event,
) (*models.ProgressProjection, *models.EffortProjection) {
	progress := &models.ProgressProjection{GoalID: goalID}
	effort := &models.EffortProjection{GoalID: goalID}
	days := map[string]struct{}{}
	var task TaskState

	for _, e := range events {
		at := e.CreatedAt.UTC()
		progress.LastSeq = e.Seq
		effort.LastSeq = e.Seq

		switch e.Type {
		case models.EventTaskProposed:
			// One action at a time: a new proposal replaces an open one.
			if task.Proposal == nil {
				progress.OpenTasks++
				progress.TotalTasks++
			}
			task = TaskState{Proposal: e}
			progress.LastActivityAt = timePtr(at)
		case models.EventTaskAccepted:
			progress.LastActivityAt = timePtr(at)
		case models.EventTaskRejected:
			if task.Proposal != nil {
				progress.OpenTasks--
				progress.TotalTasks--
				task = TaskState{}
			}
		case models.EventTaskSkipped:
			if task.Proposal != nil {
				progress.OpenTasks--
				task = TaskState{}
			}
		case models.EventTaskCompleted:
			progress.CompletedTasks++
			if task.Proposal != nil && answers(e, task.Proposal) {
				progress.OpenTasks--
				task = TaskState{}
			} else {
				// Work completed on no tracked proposal, or on one that another has
				// replaced, still counts as a task.
				progress.TotalTasks++
			}
			progress.LastActivityAt = timePtr(at)
		case models.EventSessionCompleted:
			var p models.SessionCompletedPayload
			if json.Unmarshal(e.Payload, &p) == nil && p.DurationMinutes > 0 {
				effort.TotalTimeSpent += p.DurationMinutes
			}
			effort.WorkSessions++
			effort.LastSessionAt = timePtr(at)
			days[at.Format(time.DateOnly)] = struct{}{}
			progress.LastActivityAt = timePtr(at)
		case models.EventBlockedReported:
			effort.RetryCount++
		case models.EventGoalCompleted:
			progress.MilestonesDone++
			progress.LastActivityAt = timePtr(at)
		}
	}

	effort.ActiveDays = len(days)

	return progress, effort
}

// CurrentTask folds the event log to the goal's current open task. An answer
// that names another task, proposed earlier, does not touch it.
func CurrentTask(events []*models.Event) TaskState {
	var task TaskState
	for _, e := range events {
		if e.Type == models.EventTaskProposed {
			task = TaskState{Proposal: e}
			continue
		}
		if task.Proposal == nil || !answers(e, task.Proposal) {
			continue
		}
		switch e.Type {
		case models.EventTaskAccepted:
			task.Accepted = true
		case models.EventTaskRejected, models.EventTaskSkipped, models.EventTaskCompleted:
			task = TaskState{}
		}
	}
	return task
}

// answers reports whether e is about proposal: it names it, or names no task.
func answers(e, proposal *models.Event) bool {
	var about struct {
		TaskEventID string `json:"task_event_id"`
	}
	if len(e.Payload) == 0 || json.Unmarshal(e.Payload, &about) != nil {
		return true
	}
	return about.TaskEventID == "" || about.TaskEventID == proposal.GetID()
}

func timePtr(t time.Time) *time.Time { return &t }
