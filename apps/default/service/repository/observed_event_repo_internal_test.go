package repository

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/models"
)

type stubEventRepo struct {
	EventRepository
	appendErr error
	plain     int
}

func (s *stubEventRepo) Append(context.Context, *models.Event) error {
	s.plain++
	return s.appendErr
}

func (s *stubEventRepo) AppendPending(context.Context, *models.Event) error { return s.appendErr }

type recordingObserver struct{ seen []*models.Event }

func (r *recordingObserver) Observes(eventType string) bool { return eventType != "ignored" }

func (r *recordingObserver) OnAppended(_ context.Context, event *models.Event) {
	r.seen = append(r.seen, event)
}

func TestObserverSeesSuccessfulAppendsOnly(t *testing.T) {
	ctx := t.Context()
	obs := &recordingObserver{}

	failing := NewObservedEventRepository(&stubEventRepo{appendErr: errors.New("boom")}, obs)
	require.Error(t, failing.Append(ctx, &models.Event{Type: "a"}))
	require.Empty(t, obs.seen, "a failed append is not observed")

	inner := &stubEventRepo{}
	ok := NewObservedEventRepository(inner, obs)
	ev := &models.Event{Type: "b"}
	require.NoError(t, ok.Append(ctx, ev))
	require.Equal(t, []*models.Event{ev}, obs.seen)
	require.Zero(t, inner.plain, "stored with a mark")
	require.NoError(t, ok.Append(ctx, &models.Event{Type: "ignored"}))
	require.Len(t, obs.seen, 1)
	require.Equal(t, 1, inner.plain)

	require.NoError(t, NewObservedEventRepository(&stubEventRepo{}, nil).Append(ctx, ev), "nil observer is allowed")
}
