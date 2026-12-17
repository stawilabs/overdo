// Coach input types.

class GoalContext {
  title string @description("The goal's title")
  description string @description("Detailed description of the goal")
  status string @description("Current status: active, paused, completed, abandoned")
  created_at string @description("ISO 8601 timestamp of goal creation")
}

class ProgressContext {
  completed_tasks int @description("Number of tasks completed for this goal")
  open_tasks int @description("Number of tasks currently open")
  total_tasks int @description("Total tasks ever proposed for this goal")
  milestones_done int @description("Number of milestones completed")
  last_activity_at string? @description("ISO 8601 timestamp of last activity, if any")
}

class EffortContext {
  total_time_spent int @description("Total minutes spent working on this goal")
  work_sessions int @description("Number of completed work sessions")
  active_days int @description("Number of distinct days with activity")
  retry_count int @description("Number of times a blocker was reported")
}

class DerivedSignalsContext {
  effort_level string @description("high, medium, or low based on time and sessions")
  progress_rate float @description("Completed tasks per active day")
  stuck bool @description("True if high effort but zero completed tasks")
  momentum string @description("rising, steady, or fading based on session recency")
}

class RecentEvent {
  type string @description("Event type identifier")
  payload string @description("JSON payload of the event")
  created_at string @description("ISO 8601 timestamp")
}

class ReviewAnswers {
  what_went_well string @description("User's answer: what helped")
  what_was_hard string @description("User's answer: what blocked them")
  what_to_change string @description("User's answer: what they would do differently")
  confidence int @description("User's confidence level 1-5")
}

// Coach output types.

class TaskProposal {
  next_action string @description("A single, concrete, actionable task description")
  estimated_minutes int @description("Realistic time estimate in minutes for this task")
  rationale string @description("Brief explanation of why this is the best next step")
}

class EncouragementResponse {
  encouragement string @description("Genuine, specific recognition of the user's effort based on actual data")
}

class ReviewImprovement {
  process_change string @description("One specific, actionable change to the user's process")
  next_action string @description("One concrete next task based on the review insights")
  estimated_minutes int @description("Time estimate for the next action in minutes")
}
