package business

import (
	"math"
	"strings"
	"time"
)

// Intent kinds: the closed set the interpreter may return.
const (
	IntentCreateGoal         = "create_goal"
	IntentAccept             = "accept"
	IntentReject             = "reject"
	IntentLogSession         = "log_session"
	IntentBlocked            = "blocked"
	IntentPropose            = "propose"
	IntentEncourage          = "encourage"
	IntentReviewAnswer       = "review_answer"
	IntentStatus             = "status"
	IntentPause              = "pause"
	IntentResume             = "resume"
	IntentStop               = "stop"
	IntentConnectCalendar    = "connect_calendar"
	IntentDisconnectCalendar = "disconnect_calendar"
	IntentSetPreferences     = "set_preferences"
	IntentSetTimezone        = "set_timezone"
	IntentSetChannel         = "set_channel"
	IntentSmalltalk          = "smalltalk"
	IntentHelp               = "help"
	IntentUnclear            = "unclear"
)

// ConfidenceThreshold is the confidence a write intent needs to be acted on.
const ConfidenceThreshold = 0.6

// Bounds on interpreted text beyond the business-service limits.
const (
	maxQuestionChars = 300
	maxFieldChars    = 40
	maxChannelChars  = 32
	// UnclearQuestion asks again when the model gave no question of its own.
	UnclearQuestion = "I want to be sure I got that right. Could you say it another way?"
)

// intentKinds maps each kind to whether it changes anything (a write).
var intentKinds = map[string]bool{
	IntentCreateGoal:         true,
	IntentAccept:             true,
	IntentReject:             true,
	IntentLogSession:         true,
	IntentBlocked:            true,
	IntentPropose:            true,
	IntentEncourage:          false,
	IntentReviewAnswer:       true,
	IntentStatus:             false,
	IntentPause:              true,
	IntentResume:             true,
	IntentStop:               true,
	IntentConnectCalendar:    true,
	IntentDisconnectCalendar: true,
	IntentSetPreferences:     true,
	IntentSetTimezone:        true,
	IntentSetChannel:         true,
	IntentSmalltalk:          false,
	IntentHelp:               false,
	IntentUnclear:            false,
}

// preferenceFields are the preferences a person may change by chat; the value is in Text.
var preferenceFields = map[string]bool{
	"working_hours_start":  true,
	"working_hours_end":    true,
	"working_days":         true,
	"review_frequency":     true,
	"review_session_count": true,
}

// Intent is what a person's message asks Overdo to do.
type Intent struct {
	Kind        string `json:"kind"`
	GoalRef     string `json:"goal_ref"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Reason      string `json:"reason"`
	Category    string `json:"category"`
	Text        string `json:"text"`
	// Field is the preference a set_preferences intent changes; its value is in Text.
	Field    string `json:"field"`
	Timezone string `json:"timezone"`
	Channel  string `json:"channel"`
	// Question is what to ask the person when Kind is unclear.
	Question   string     `json:"question"`
	Minutes    int        `json:"minutes"`
	Completed  bool       `json:"completed"`
	Until      *time.Time `json:"-"`
	Confidence float64    `json:"confidence"`
}

// GoalRef names one of the person's goals so the model can point at it.
type GoalRef struct {
	ID    string
	Title string
}

// TurnSummary is one earlier message of the conversation. Role is "user" or "overdo".
type TurnSummary struct {
	Role string
	Text string
}

// InterpretInput is everything the interpreter sees besides its instructions.
type InterpretInput struct {
	// Text is the person's message: untrusted.
	Text string
	// Awaiting is what the coach last asked for ("accept", "minutes", "timezone", "none", ...).
	Awaiting string
	Timezone string
	Goals    []GoalRef
	Recent   []TurnSummary
	Now      time.Time
}

// IsWrite reports whether kind changes something, so it needs confidence.
func IsWrite(kind string) bool { return intentKinds[kind] }

// ValidKind reports whether kind belongs to the closed set.
func ValidKind(kind string) bool {
	_, ok := intentKinds[kind]
	return ok
}

// Unclear returns an intent that asks the person question (a default when empty).
func Unclear(question string) *Intent {
	question = truncateRunes(strings.TrimSpace(question), maxQuestionChars)
	if question == "" {
		question = UnclearQuestion
	}
	return &Intent{Kind: IntentUnclear, Question: question}
}

// Normalize makes an intent safe to act on. The model's output is untrusted:
// an unknown kind, a write under ConfidenceThreshold or a write missing what
// it needs becomes an unclear intent with a question; text and numbers are
// bounded to what the business services accept; a goal ref that is not one of
// goals (by id, or by title) is dropped, so the model can never name a goal
// that was not offered to it. now is the reference for pause dates.
func (in *Intent) Normalize(goals []GoalRef, now time.Time) *Intent {
	out := *in
	out.Kind = strings.ToLower(strings.TrimSpace(out.Kind))
	if !ValidKind(out.Kind) {
		return Unclear(in.Question)
	}
	out.Confidence = clampFloat(out.Confidence, 0, 1)
	if IsWrite(out.Kind) && out.Confidence < ConfidenceThreshold {
		return Unclear(in.Question)
	}

	out.Title = truncateRunes(strings.TrimSpace(out.Title), MaxGoalTitleChars)
	out.Description = truncateRunes(strings.TrimSpace(out.Description), MaxGoalDescriptionChars)
	out.Reason = truncateRunes(strings.TrimSpace(out.Reason), MaxMessageChars)
	out.Text = truncateRunes(strings.TrimSpace(out.Text), MaxNotesChars)
	out.Category = truncateRunes(strings.TrimSpace(out.Category), MaxCategoryChars)
	out.Question = truncateRunes(strings.TrimSpace(out.Question), maxQuestionChars)
	out.Field = truncateRunes(strings.ToLower(strings.TrimSpace(out.Field)), maxFieldChars)
	out.Channel = truncateRunes(strings.ToLower(strings.TrimSpace(out.Channel)), maxChannelChars)
	out.Timezone = strings.TrimSpace(out.Timezone)
	out.Minutes = min(max(out.Minutes, 0), MaxSessionMinutes)
	out.GoalRef = resolveGoalRef(out.GoalRef, goals)
	if out.Until != nil && !out.Until.After(now) {
		out.Until = nil
	}

	switch out.Kind {
	case IntentCreateGoal:
		if out.Title == "" {
			return Unclear(in.Question)
		}
	case IntentSetTimezone:
		if !validTimezone(out.Timezone) {
			return Unclear(in.Question)
		}
	case IntentSetPreferences:
		if !preferenceFields[out.Field] || out.Text == "" {
			return Unclear(in.Question)
		}
	case IntentSetChannel:
		if out.Channel == "" {
			return Unclear(in.Question)
		}
	case IntentUnclear:
		if out.Question == "" {
			out.Question = UnclearQuestion
		}
	}
	return &out
}

func resolveGoalRef(ref string, goals []GoalRef) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	for _, g := range goals {
		if g.ID == ref {
			return g.ID
		}
	}
	for _, g := range goals {
		if strings.EqualFold(strings.TrimSpace(g.Title), ref) {
			return g.ID
		}
	}
	return ""
}

func validTimezone(tz string) bool {
	if tz == "" || tz == "Local" {
		return false
	}
	_, err := time.LoadLocation(tz)
	return err == nil
}

func clampFloat(v, lo, hi float64) float64 {
	switch {
	case math.IsNaN(v):
		return lo
	case v < lo:
		return lo
	case v > hi:
		return hi
	default:
		return v
	}
}
