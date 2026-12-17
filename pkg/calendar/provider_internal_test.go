package calendar

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func at(h, m int) time.Time { return time.Date(2026, 3, 2, h, m, 0, 0, time.UTC) }

func TestFirstFreeSlot(t *testing.T) {
	windows := []TimeSlot{{at(9, 0), at(12, 0)}, {at(13, 0), at(17, 0)}}
	hour := time.Hour

	slot, ok := FirstFreeSlot(windows, nil, hour)
	require.True(t, ok)
	require.Equal(t, at(9, 0), slot.Start)

	// Unsorted, overlapping busy periods; the morning gap is only 30 minutes.
	busy := []TimeSlot{{at(10, 30), at(12, 30)}, {at(8, 0), at(9, 30)}, {at(9, 45), at(10, 45)}}
	slot, ok = FirstFreeSlot(windows, busy, hour)
	require.True(t, ok)
	require.Equal(t, at(13, 0), slot.Start, "skips gaps that are too short and the lunch break")
	require.Equal(t, at(14, 0), slot.End)

	_, ok = FirstFreeSlot(windows, []TimeSlot{{at(0, 0), at(23, 0)}}, hour)
	require.False(t, ok)
}

func TestGraphDateTime(t *testing.T) {
	got, err := graphDateTime{DateTime: "2026-03-02T09:15:00.0000000", TimeZone: "UTC"}.UTC()
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 3, 2, 9, 15, 0, 0, time.UTC), got)

	_, err = graphDateTime{DateTime: "2026-03-02T09:15:00", TimeZone: "Pacific Standard Time"}.UTC()
	require.Error(t, err)
}
