package conversation

import (
	"testing"
	"time"

	"github.com/rs/xid"
	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
)

func TestYesCountsOnlyAfterTheQuestion(t *testing.T) {
	asked := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	before, after := asked.Add(-10*time.Minute), asked.Add(10*time.Second)
	for name, tc := range map[string]struct {
		awaiting      string
		id, seen      time.Time
		sure, idsMute bool
	}{
		"after":                           {awaitingAbandon, after, after, true, false},
		"slow phone":                      {awaitingAbandon, before, after, false, true},
		"slow phone, asked again":         {awaitingAbandon + askedAgain, before, after, true, true},
		"arrived before":                  {awaitingAbandon, before, before, false, false},
		"arrived before it was repeated":  {awaitingAbandon + askedAgain, before, before, false, true},
		"fast phone, but arrived before":  {awaitingAbandon, after, before, false, false},
		"complete, slow phone":            {awaitingComplete, before, after, false, true},
		"complete, slow phone, once more": {awaitingComplete + askedAgain, before, after, true, true},
	} {
		p := &plan{Intent: business.Intent{Kind: business.IntentAccept}}
		r := &request{messageID: xid.NewWithTime(tc.id).String(), seen: tc.seen}
		require.True(t, p.answersEnding(r, &models.ConversationState{
			FocusGoalID: "g", Awaiting: tc.awaiting, OfferedAt: &asked,
		}), name)
		require.Equal(t, tc.sure, p.Sure, name)
		require.Equal(t, tc.idsMute, p.Again, name)
	}
}
