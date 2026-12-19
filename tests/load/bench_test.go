package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPlanOfAStep(t *testing.T) {
	b := &bench{options: &options{step: time.Minute, modelShare: 0.25}}
	messages, people := b.plan(7, 800)
	require.Len(t, messages, 800)
	said := map[string][]string{}
	withModel := 0
	for i, m := range messages {
		if i > 0 {
			require.False(t, m.due.Before(messages[i-1].due))
		}
		said[m.person] = append(said[m.person], m.text)
		if m.model {
			withModel++
		}
	}
	require.Equal(t, 200, withModel)
	require.Len(t, said, people)
	require.Equal(t, []string{"yes", "status", "help", "status"}, said[person(7)])
	require.Equal(t, []string{"yes", "status", "help", "status"}, said[person(7+149)])
	require.Len(t, said[person(7+people-1)], turnsEach, "of those who need the model")
}
