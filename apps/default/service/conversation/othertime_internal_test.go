package conversation

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLocalTime(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	for text, want := range map[string]string{
		"2026-12-22T15:00":          "2026-12-22T15:00:00+01:00",
		"2026-07-01T07:30:00":       "2026-07-01T07:30:00+02:00",
		"2026-12-22T15:00:00+01:00": "2026-12-22T15:00:00+01:00",
		"2026-12-22T15:00:00Z":      "", // whose clock is that?
		"2026-03-29T02:30":          "", // the clocks jump over it
		"2026-10-25T02:30":          "", // it comes twice
		"2026-10-25T03:30":          "2026-10-25T03:30:00+01:00",
		"unclear":                   "",
		"15:00":                     "",
		"2026-12-22":                "",
	} {
		at, ok := localTime(text, berlin)
		require.Equal(t, want != "", ok, text)
		if ok {
			require.Equal(t, want, at.Format(time.RFC3339), text)
		}
	}
}
