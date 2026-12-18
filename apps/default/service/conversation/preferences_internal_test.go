package conversation

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseClock(t *testing.T) {
	for text, want := range map[string]string{
		"9": "09:00", "9:30": "09:30", "09:00": "09:00", "9am": "09:00", "5 pm": "17:00", "5:30 p.m.": "17:30",
		"25": "", "noonish": "", "": "",
	} {
		got, ok := parseClock(text)
		require.Equal(t, want, got, text)
		require.Equal(t, want != "", ok, text)
	}
}

func TestParseDays(t *testing.T) {
	for text, want := range map[string][]int{
		"weekdays":               {1, 2, 3, 4, 5},
		"monday to friday":       {1, 2, 3, 4, 5},
		"mon-wed, sat":           {1, 2, 3, 6},
		"fri-mon":                {0, 1, 5, 6},
		"tuesdays and thursdays": {2, 4},
		"1,3,7":                  {0, 1, 3},
	} {
		got, ok := parseDays(text)
		require.True(t, ok, text)
		require.Equal(t, want, got, text)
	}
	for _, text := range []string{"", "whenever", "mon-", "- mon", "9"} {
		_, ok := parseDays(text)
		require.False(t, ok, text)
	}
}
