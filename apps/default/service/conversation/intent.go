package conversation

import "stawi.org/overdo/apps/default/service/business"

// The interpreter's types live in business, which the coach interface
// belongs to and which this package already imports. These aliases let the
// conversation code speak of its own Intent.
type (
	// Intent is what a person's message asks Overdo to do.
	Intent = business.Intent
	// GoalRef names one of the person's goals for the interpreter.
	GoalRef = business.GoalRef
	// TurnSummary is one earlier message shown to the interpreter.
	TurnSummary = business.TurnSummary
	// InterpretInput is what the interpreter is given.
	InterpretInput = business.InterpretInput
)
