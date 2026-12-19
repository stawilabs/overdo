package conversation

import (
	"regexp"
	"strconv"
	"strings"

	"stawi.org/overdo/apps/default/service/business"
)

// What the coach can be waiting for, as stored in the conversation state.
const (
	awaitingAccept = "accept"
	// awaitingSlot waits for a yes to another time, for a step that is accepted.
	awaitingSlot    = "accept_slot"
	awaitingMinutes = "minutes"
	// awaitingMinutesOpen waits for the minutes of a session that did not
	// finish the task.
	awaitingMinutesOpen = "minutes_open"
	awaitingGoal        = "goal"
	// awaitingTime waits for the time of a step, as the one that was named is not clear.
	awaitingTime = "time"
	// awaitingComplete and awaitingAbandon wait for a yes to ending a goal.
	awaitingComplete = "complete"
	awaitingAbandon  = "abandon"
	// askedAgain, after either of those, marks that a yes was not taken as its id made
	// it older than the question. The phone's clock may be slow, so ids do not count now.
	askedAgain = "_again"
)

var (
	yesWords = wordSet("yes", "y", "yep", "yeah", "yup", "ok", "okay", "sure", "sounds good", "do it", "lets do it")
	noWords  = wordSet("no", "n", "nope", "skip", "not now", "pass")
	// "done", "done 50", "done, 50 min", "done 90 minutes".
	doneRe = regexp.MustCompile(`^done(?:[ ,]+(\d{1,4})(?: ?(?:m|min|mins|minute|minutes))?)?$`)
	// "45", "45 min", for when the coach asked how long.
	minutesRe = regexp.MustCompile(`^(\d{1,4})(?: ?(?:m|min|mins|minute|minutes))?$`)
	spaceRe   = regexp.MustCompile(`\s+`)
)

func wordSet(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

// FastPath reads the simplest replies without a model: yes or no to an offer,
// "done" with optional minutes, a bare number when the coach asked for
// minutes, and the words Overdo's own messages suggest: next, status, stop,
// resume, help, connect my calendar and disconnect. awaiting is what the coach last asked
// for. It reports false for anything else, which then goes to the model. A
// matched intent has confidence 1.
func FastPath(text, awaiting string) (business.Intent, bool) {
	t := normalizeReply(text)
	if t == "" {
		return business.Intent{}, false
	}

	switch t {
	case "stop":
		return fast(business.IntentStop), true
	case "resume":
		return fast(business.IntentResume), true
	case "help", "?":
		return fast(business.IntentHelp), true
	case "next":
		return fast(business.IntentPropose), true
	case "status":
		return fast(business.IntentStatus), true
	case "connect my calendar", "connect calendar":
		return fast(business.IntentConnectCalendar), true
	case "disconnect", "disconnect my calendar", "disconnect calendar":
		return fast(business.IntentDisconnectCalendar), true
	}

	switch awaiting {
	case awaitingAccept, awaitingSlot, awaitingComplete, awaitingAbandon:
		switch {
		case yesWords[t]:
			return fast(business.IntentAccept), true
		case noWords[t]:
			return fast(business.IntentReject), true
		}
	}

	if m := doneRe.FindStringSubmatch(t); m != nil {
		in := fast(business.IntentLogSession)
		in.Completed = true
		if m[1] != "" {
			minutes, ok := sessionMinutes(m[1])
			if !ok {
				return business.Intent{}, false
			}
			in.Minutes = minutes
		}
		return in, true
	}

	if awaiting == awaitingMinutes {
		if m := minutesRe.FindStringSubmatch(t); m != nil {
			minutes, ok := sessionMinutes(m[1])
			if !ok {
				return business.Intent{}, false
			}
			in := fast(business.IntentLogSession)
			in.Completed = true
			in.Minutes = minutes
			return in, true
		}
	}
	return business.Intent{}, false
}

// silenceKind returns IntentStop or IntentResume for a message that plainly asks for
// silence or for its end, else "".
func silenceKind(text string) string {
	if in, _ := FastPath(text, ""); in.Kind == business.IntentStop || in.Kind == business.IntentResume {
		return in.Kind
	}
	return ""
}

func fast(kind string) business.Intent {
	return business.Intent{Kind: kind, Confidence: 1}
}

// sessionMinutes parses digits and checks them against what a session may be.
func sessionMinutes(digits string) (int, bool) {
	n, err := strconv.Atoi(digits)
	if err != nil || n < business.MinSessionMinutes || n > business.MaxSessionMinutes {
		return 0, false
	}
	return n, true
}

// normalizeReply lowercases, trims and drops trailing punctuation so
// "Sure!" and " ok. " match.
func normalizeReply(text string) string {
	t := strings.ToLower(strings.TrimSpace(text))
	t = strings.TrimRight(t, ".!,;: ")
	t = strings.ReplaceAll(t, "'", "")
	return spaceRe.ReplaceAllString(t, " ")
}
