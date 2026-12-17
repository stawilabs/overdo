package models

import "time"

// ProgressProjection is a goal's progress, folded from its event log on read.
type ProgressProjection struct {
	GoalID         string     `json:"goal_id"`
	CompletedTasks int        `json:"completed_tasks"`
	OpenTasks      int        `json:"open_tasks"`
	TotalTasks     int        `json:"total_tasks"`
	MilestonesDone int        `json:"milestones_done"`
	LastActivityAt *time.Time `json:"last_activity_at,omitempty"`
	LastSeq        int64      `json:"last_seq"`
}

// EffortProjection is a goal's effort, folded from its event log on read.
type EffortProjection struct {
	GoalID         string     `json:"goal_id"`
	TotalTimeSpent int        `json:"total_minutes"`
	WorkSessions   int        `json:"work_sessions"`
	ActiveDays     int        `json:"active_days"`
	RetryCount     int        `json:"retry_count"`
	LastSessionAt  *time.Time `json:"last_session_at,omitempty"`
	LastSeq        int64      `json:"last_seq"`
}

// DerivedSignals are computed at read time, not stored.
type DerivedSignals struct {
	EffortLevel  string  `json:"effort_level"`
	ProgressRate float64 `json:"progress_rate"`
	Stuck        bool    `json:"stuck"`
	Momentum     string  `json:"momentum"`
}
