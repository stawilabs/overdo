package conversation

import (
	"testing"
	"time"

	"github.com/rs/xid"
	"github.com/stretchr/testify/require"
)

// What waits for the morning must not all go out in its first minutes. The worst case
// is everyone in one timezone.
func TestMorningSpreadsCheckins(t *testing.T) {
	const people = 100_000
	nairobi, err := time.LoadLocation("Africa/Nairobi")
	require.NoError(t, err)
	evening := time.Date(2026, 12, 18, 21, 0, 0, 0, nairobi)
	opens := time.Date(2026, 12, 19, windowOpens, 0, 0, 0, nairobi)

	perMinute := map[int]int{}
	for range people {
		at := nextMorning(evening, xid.New().String())
		require.False(t, at.Before(opens))
		perMinute[int(at.Sub(opens)/time.Minute)]++
	}
	require.Len(t, perMinute, 60, "over the whole hour, and not beyond")
	peak := 0
	for _, n := range perMinute {
		peak = max(peak, n)
	}
	average := float64(people) / 60
	t.Logf("peak %d a minute, average %.0f: %.2f times", peak, average, float64(peak)/average)
	require.Less(t, float64(peak), 2*average)
}
