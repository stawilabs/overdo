package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNeedsExplicitTargets(t *testing.T) {
	const local = "nats://127.0.0.1:4222"
	for name, tc := range map[string]struct {
		allowed string
		targets []string
		ok      bool
	}{
		"local":             {"", []string{local, "postgres://u:p@localhost:5432/d"}, true},
		"no database":       {"", []string{local, ""}, false},
		"no queue":          {"", []string{"", local}, false},
		"another machine":   {"", []string{local, "postgres://u:p@db.example.org/d"}, false},
		"named twice":       {"db.example.org", []string{local, "postgres://u:p@db.example.org/d"}, true},
		"another was named": {"db2.example.org", []string{local, "postgres://u:p@db.example.org/d"}, false},
		"host in the query": {"", []string{local, "postgres://u:p@localhost/d?host=db.example.org"}, false},
		"no URL":            {"", []string{local, "host=db.example.org"}, false},
	} {
		err := checkTargets(tc.allowed, tc.targets...)
		require.Equal(t, tc.ok, err == nil, name)
		if err != nil {
			require.NotContains(t, err.Error(), "u:p", "no password in the output")
		}
	}
	t.Setenv("LOAD_NATS", "")
	t.Setenv("LOAD_DATABASE", "")
	require.ErrorContains(t, run(t.Context(), []string{"talk"}), "refusing to start")
}

func TestPercentile(t *testing.T) {
	var values []time.Duration
	for i := 100; i > 0; i-- {
		values = append(values, time.Duration(i))
	}
	require.Equal(t, time.Duration(95), percentile(values, 95))
	require.Equal(t, time.Duration(100), percentile(values, 100))
	require.Equal(t, time.Duration(7), percentile([]time.Duration{7}, 50))
	require.Zero(t, percentile(nil, 95))
}
