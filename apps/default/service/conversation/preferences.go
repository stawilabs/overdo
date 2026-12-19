package conversation

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
)

// Preferences a person may change by writing (see business.Intent.Field).
const (
	fieldHoursStart   = "working_hours_start"
	fieldHoursEnd     = "working_hours_end"
	fieldDays         = "working_days"
	fieldReview       = "review_frequency"
	fieldReviewsEvery = "review_session_count"
)

var (
	clockLayouts = []string{"15:04", "15:04:05", "3:04pm", "3pm", "15"}
	dayRe        = regexp.MustCompile(`[a-z]+|\d|-|–`)
	weekdays     = []int{1, 2, 3, 4, 5}
)

// parsePreference reads a preference the way people write it: "9am", "Mon-Fri".
func parsePreference(field, text string) (*business.PreferencesUpdate, bool) {
	text = strings.ToLower(strings.TrimSpace(text))
	switch field {
	case fieldHoursStart:
		clock, ok := parseClock(text)
		return &business.PreferencesUpdate{WorkingHoursStart: clock}, ok
	case fieldHoursEnd:
		clock, ok := parseClock(text)
		return &business.PreferencesUpdate{WorkingHoursEnd: clock}, ok
	case fieldDays:
		days, ok := parseDays(text)
		return &business.PreferencesUpdate{WorkingDays: days}, ok
	case fieldReview:
		return &business.PreferencesUpdate{ReviewFrequency: strings.ReplaceAll(text, " ", "_")}, text != ""
	case fieldReviewsEvery:
		n, err := strconv.Atoi(text)
		return &business.PreferencesUpdate{ReviewSessionCount: n}, err == nil && n > 0
	default:
		return nil, false
	}
}

func parseClock(text string) (string, bool) {
	text = strings.NewReplacer(" ", "", ".", "").Replace(text)
	for _, layout := range clockLayouts {
		if t, err := time.Parse(layout, text); err == nil {
			return t.Format("15:04"), true
		}
	}
	return "", false
}

// parseDays reads day names, numbers (0 or 7 is Sunday) and ranges of them.
func parseDays(text string) ([]int, bool) {
	switch text {
	case "weekdays":
		return weekdays, true
	case "every day", "everyday", "daily", "all":
		return []int{0, 1, 2, 3, 4, 5, 6}, true
	}
	var days []int
	inRange := false
	for _, token := range dayRe.FindAllString(text, -1) {
		switch token {
		case "and":
			continue
		case "-", "–", "to":
			if len(days) == 0 {
				return nil, false
			}
			inRange = true
			continue
		}
		day, ok := parseDay(token)
		if !ok {
			return nil, false
		}
		if inRange {
			for d := days[len(days)-1]; d != day; {
				d = (d + 1) % daysPerWeek
				days = append(days, d)
			}
			inRange = false
			continue
		}
		days = append(days, day)
	}
	slices.Sort(days)
	return slices.Compact(days), len(days) > 0 && !inRange
}

const minDayLetters = 3

func parseDay(token string) (int, bool) {
	if n, err := strconv.Atoi(token); err == nil {
		return n % daysPerWeek, n <= daysPerWeek
	}
	for d := time.Sunday; d <= time.Saturday; d++ {
		name := strings.ToLower(d.String())
		if len(token) >= minDayLetters && (strings.HasPrefix(name, token) || token == name+"s") {
			return int(d), true
		}
	}
	return 0, false
}

func preferenceSetText(field string, prefs *models.UserPreferences) string {
	switch field {
	case fieldHoursStart, fieldHoursEnd:
		return fmt.Sprintf("Done. Your working hours are now %s to %s.",
			shortClock(prefs.WorkingHoursStart), shortClock(prefs.WorkingHoursEnd))
	case fieldDays:
		var names []string
		for _, d := range prefs.WorkingDays {
			names = append(names, time.Weekday(d%daysPerWeek).String())
		}
		return "Done. Your working days are now " + strings.Join(names, ", ") + "."
	case fieldReviewsEvery:
		return fmt.Sprintf("Done. Your review cadence is now every %d sessions.", prefs.ReviewSessionCount)
	default:
		return "Done. Your review cadence is now " + strings.ReplaceAll(string(prefs.ReviewFrequency), "_", " ") + "."
	}
}

func shortClock(v string) string {
	if t, err := time.Parse("15:04", v[:min(len(v), len("15:04"))]); err == nil {
		return strconv.Itoa(t.Hour()) + t.Format(":04")
	}
	return v
}

// preferenceHint says how to give a value that could not be used.
func preferenceHint(field string) string {
	switch field {
	case fieldHoursStart, fieldHoursEnd:
		return "I couldn't use that time. Your day has to end after it starts. " +
			"Try “start my day at 9:00” or “end my day at 17:30”."
	case fieldDays:
		return "I couldn't work out those days. Try “I work Monday to Friday”."
	case fieldReviewsEvery:
		return "I can review every 1 to 50 sessions. Try “review every 5 sessions”."
	default:
		return "I can review weekly, after a number of sessions, or only when you ask. Which would you like?"
	}
}
