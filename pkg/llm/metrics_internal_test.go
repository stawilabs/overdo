package llm

import (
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
