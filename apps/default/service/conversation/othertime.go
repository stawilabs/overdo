package conversation

import (
	"regexp"
	"time"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
)

// namesHour finds a time of day in a message: "15:00", "3pm", "at 7".
var namesHour = regexp.MustCompile(`(?i)\b\d{1,2}[:.]\d{2}\b|\b\d{1,2} ?(am|pm|a\.m|p\.m|o'?clock)\b|\bat \d{1,2}\b`)

// pickTime makes the time that the person named, if they did, the one to agree on.
// When it is not certain which that is, it asks: the proposed one is not what they want.
func (p *plan) pickTime(r *request, state *models.ConversationState) {
	if p.Ask != "" || p.Intent.Kind != business.IntentAccept {
		return
	}
	// The model may overlook a time, or the answer may be none to the question for one.
	missing := state.Awaiting == awaitingTime || namesHour.MatchString(r.text)
	if p.Intent.At == "" && !missing {
		return
	}
	p.At = nil
	if !timezoneKnown(r.conv, r.prefs) {
		p.Ask, p.Awaiting = askCityText, awaitingTimezone
		return
	}
	at, ok := localTime(p.Intent.At, r.location())
	switch {
	case !ok:
		p.Ask, p.Awaiting = askOtherTimeText, awaitingTime
	case !at.After(r.now):
		p.Ask, p.Awaiting = pastTimeText, awaitingTime
	default:
		p.At, p.OwnTime = &at, true
	}
}

// localTime reads a date and time on the clock in loc. It reports false for one that
// the clock skips or shows twice, when it is put forward or back, and for one with the
// offset of another place.
func localTime(text string, loc *time.Location) (time.Time, bool) {
	if at, err := time.Parse(time.RFC3339, text); err == nil {
		local := at.In(loc)
		text = at.Format(wallClock)
		if local.Format(wallClock) != text {
			return time.Time{}, false
		}
	}
	for _, layout := range []string{wallClock, "2006-01-02T15:04"} {
		at, err := time.ParseInLocation(layout, text, loc)
		if err != nil {
			continue
		}
		wall := at.Format(layout)
		again := func(d time.Duration) bool { return at.Add(d).Format(layout) == wall }
		return at, wall == text && !again(time.Hour) && !again(-time.Hour)
	}
	return time.Time{}, false
}

const wallClock = "2006-01-02T15:04:05"
