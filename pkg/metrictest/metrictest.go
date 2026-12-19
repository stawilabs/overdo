// Package metrictest lets tests read the metrics that the code under test records.
package metrictest

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

var reader = sdkmetric.NewManualReader()

// Instruments that a package keeps in variables belong to the first provider that is
// set, and the services that tests start each set one. This runs before any of them.
func init() { otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))) }

// Values are measurements by name and labels, like `overdo_turns_total{path="fast"}`.
// That of a histogram is how many measurements it has.
type Values map[string]float64

// Read returns everything that was recorded so far in this process.
func Read(t *testing.T) Values {
	t.Helper()
	var all metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &all))
	values := Values{}
	for _, scope := range all.ScopeMetrics {
		for _, m := range scope.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, p := range data.DataPoints {
					values[key(m.Name, p.Attributes)] = float64(p.Value)
				}
			case metricdata.Gauge[int64]:
				for _, p := range data.DataPoints {
					values[key(m.Name, p.Attributes)] = float64(p.Value)
				}
			case metricdata.Histogram[float64]:
				for _, p := range data.DataPoints {
					values[key(m.Name, p.Attributes)] = float64(p.Count)
				}
			}
		}
	}
	return values
}

// Since returns what was recorded after before was read, of the metrics named. A
// gauge is not among them unless it changed, and then by how much.
func Since(t *testing.T, before Values, names ...string) Values {
	t.Helper()
	changed := Values{}
	for k, v := range Read(t) {
		name, _, _ := strings.Cut(k, "{")
		for _, want := range names {
			if name == want && v != before[k] {
				changed[k] = v - before[k]
			}
		}
	}
	return changed
}

func key(name string, labels attribute.Set) string {
	var pairs []string
	for _, l := range labels.ToSlice() { // sorted by name
		pairs = append(pairs, fmt.Sprintf("%s=%q", l.Key, l.Value.String()))
	}
	return name + "{" + strings.Join(pairs, ",") + "}"
}
