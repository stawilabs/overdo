package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"stawi.org/overdo/pkg/metrictest"
)

func TestModelCallsAreTimed(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(down.Close)
	answering, _ := interpretServer(t, `{"kind":"status","confidence":1}`)
	babbling, _ := interpretServer(t, "I cannot help")
	for outcome, coach := range map[string]*Coach{
		"ok":       answering,
		"unusable": babbling,
		"failed":   NewCoach(Config{APIKey: "k", BaseURL: down.URL, Model: "m", Timeout: 5 * time.Second}),
	} {
		before := metrictest.Read(t)
		_, err := coach.Interpret(t.Context(), interpretInput("how am I doing"))
		require.Equal(t, outcome == "ok", err == nil, outcome)
		require.Equal(t, metrictest.Values{`overdo_llm_seconds{op="Interpret",outcome="` + outcome + `"}`: 1},
			metrictest.Since(t, before, "overdo_llm_seconds"))
	}
}

// A call that outlasts the request failed the person; one that was called off did not.
func TestModelCallsCutShort(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(slow.Close)
	t.Cleanup(func() { close(release) })
	coach := NewCoach(Config{APIKey: "k", BaseURL: slow.URL, Model: "m", Timeout: 5 * time.Second})
	calls := func(ctx context.Context) metrictest.Values {
		before := metrictest.Read(t)
		_, err := coach.Interpret(ctx, interpretInput("how am I doing"))
		require.Error(t, err)
		return metrictest.Since(t, before, "overdo_llm_seconds")
	}
	late, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	require.Equal(t, metrictest.Values{`overdo_llm_seconds{op="Interpret",outcome="failed"}`: 1}, calls(late))

	gone, hangUp := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, hangUp)
	require.Empty(t, calls(gone))
}
