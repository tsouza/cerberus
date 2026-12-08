package promql

import (
	"maps"
	"slices"
	"testing"

	prometheus "github.com/prometheus/prometheus/promql"
)

// TestRangeModifierSafeSetsMatchPrometheus pins anchoredSafeFunctions and
// smoothedSafeFunctions to the pinned Prometheus engine's own
// AnchoredSafeFunctions and SmoothedSafeFunctions. The lowering cannot link
// the engine (invariant 21), so the sets are copies; this test is what makes
// a parser bump that changes upstream's sets fail instead of drifting.
func TestRangeModifierSafeSetsMatchPrometheus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		got, want map[string]struct{}
	}{
		{"anchored", anchoredSafeFunctions, prometheus.AnchoredSafeFunctions},
		{"smoothed", smoothedSafeFunctions, prometheus.SmoothedSafeFunctions},
	} {
		got, want := slices.Sorted(maps.Keys(tc.got)), slices.Sorted(maps.Keys(tc.want))
		if !slices.Equal(got, want) {
			t.Errorf("%s safe functions = %v, Prometheus's = %v", tc.name, got, want)
		}
	}
}
