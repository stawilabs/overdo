package conversation

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFastPath(t *testing.T) {
	for _, tc := range []struct {
		name, text, awaiting string
		kind                 string
		minutes              int
		completed            bool
		match                bool
	}{
		{name: "yes accepts", text: "yes", awaiting: "accept", kind: "accept", match: true},
		{name: "ok accepts", text: "ok", awaiting: "accept", kind: "accept", match: true},
		{name: "sure with punctuation and case", text: " Sure! ", awaiting: "accept", kind: "accept", match: true},
		{name: "no rejects", text: "no", awaiting: "accept", kind: "reject", match: true},
		{name: "skip rejects", text: "skip", awaiting: "accept", kind: "reject", match: true},
		{name: "yes with nothing awaited is not a match", text: "yes", awaiting: "none"},
		{name: "yes awaiting minutes is not a match", text: "yes", awaiting: "minutes"},
		{name: "done", text: "done", awaiting: "none", kind: "log_session", completed: true, match: true},
		{name: "done 50", text: "done 50", awaiting: "none", kind: "log_session", minutes: 50, completed: true, match: true},
		{name: "done, 50 min", text: "Done, 50 min", awaiting: "", kind: "log_session", minutes: 50, completed: true, match: true},
		{name: "done 90 minutes", text: "done 90 minutes", kind: "log_session", minutes: 90, completed: true, match: true},
		{name: "done 0 goes to the model", text: "done 0"},
		{name: "done with absurd minutes goes to the model", text: "done 99999"},
		{name: "done with a story goes to the model", text: "done with chapter two"},
		{name: "bare number awaiting minutes", text: "45", awaiting: "minutes", kind: "log_session", minutes: 45, completed: true, match: true},
		{name: "number with unit awaiting minutes", text: "45 min", awaiting: "minutes", kind: "log_session", minutes: 45, completed: true, match: true},
		{name: "bare number awaiting nothing", text: "45", awaiting: "none"},
		{name: "zero awaiting minutes", text: "0", awaiting: "minutes"},
		{name: "number over the limit", text: "5000", awaiting: "minutes"},
		{name: "stop", text: "stop", awaiting: "accept", kind: "stop", match: true},
		{name: "resume", text: "RESUME", kind: "resume", match: true},
		{name: "help", text: "help", kind: "help", match: true},
		{name: "next", text: "Next", awaiting: "accept", kind: "propose", match: true},
		{name: "status", text: "Status.", kind: "status", match: true},
		{name: "free text", text: "I want to learn Spanish this year", awaiting: "none"},
		{name: "empty", text: "   "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := FastPath(tc.text, tc.awaiting)
			require.Equal(t, tc.match, ok)
			if !tc.match {
				return
			}
			require.Equal(t, tc.kind, got.Kind)
			require.Equal(t, tc.minutes, got.Minutes)
			require.Equal(t, tc.completed, got.Completed)
			require.InDelta(t, 1.0, got.Confidence, 0)
		})
	}
}
