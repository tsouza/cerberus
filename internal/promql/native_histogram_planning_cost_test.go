package promql

import (
	"strings"
	"testing"
)

// TestNativeHistogramRate_SharedValuesRenderOnce pins that a native
// histogram's rate / increase window derives its per-series values once and
// reads them back by column: the boundary-extrapolation factor every
// rescaled field is multiplied by (Count and Sum wrote it out again beside
// the `_hq_window_factor` column), and the kept row numbers and coefficients
// the five narrowed arrays and the coefficient column share (written out six
// times). ClickHouse analyses a value at every place it is written, and folds
// none of these: each sat in a lambda of its own.
func TestNativeHistogramRate_SharedValuesRenderOnce(t *testing.T) {
	t.Parallel()

	markers := []struct{ value, marker string }{
		// The factor's own bindings of the ordered timestamps and of the
		// counter's in-window increase.
		{"the extrapolation factor", "arrayMap(wso ->"},
		{"the extrapolation factor's zero clamp", "arrayMap(wrc ->"},
		{"the ordered rows", "arrayMap(wcp ->"},
		{"the coefficient vector", "(wci, wcr) ->"},
	}
	for _, q := range []string{
		`rate(latency_exp_hist[5m])`,
		`increase(latency_exp_hist[5m])`,
		`histogram_quantile(0.9, sum by (service) (rate(latency_exp_hist[5m])))`,
		`rate(latency_exp_hist[10m:1m])`,
	} {
		for name, ranged := range map[string]bool{"instant": false, "range": true} {
			t.Run(q+"/"+name, func(t *testing.T) {
				t.Parallel()
				sql, _ := emitOptimized(t, q, ranged)
				for _, m := range markers {
					if got := strings.Count(sql, m.marker); got != 1 {
						t.Errorf("the statement writes %s %d times, want 1", m.value, got)
					}
				}
			})
		}
	}
}

// TestNativeHistogramTrim_KeptCountsRenderOnce pins that a native-histogram
// trim (`</`, `>/`) computes each ladder's surviving counts and the surviving
// zero count once, in a SELECT of their own: the recomputed Count and Sum
// read them back by column, where they wrote each of them out up to five
// times.
func TestNativeHistogramTrim_KeptCountsRenderOnce(t *testing.T) {
	t.Parallel()

	for _, q := range []string{
		`latency_exp_hist </ 2`,
		`latency_exp_hist >/ 2`,
		`latency_exp_hist </ on (service) group_left () trim_points`,
		`(latency_exp_hist or temperature_celsius) >/ 2`,
	} {
		for name, ranged := range map[string]bool{"instant": false, "range": true} {
			t.Run(q+"/"+name, func(t *testing.T) {
				t.Parallel()
				sql, args := emitOptimized(t, q, ranged)
				// Each ladder's interpolation divides by the bucket's log2
				// width twice, for a positive and a negative trim point; the
				// zero bucket's surviving count opens on its own emptiness.
				for value, marker := range map[string]string{
					"the positive ladder's interpolation": "(`_trim_point_log2` - arrayElement(`_trim_pos_log2`",
					"the negative ladder's interpolation": "(`_trim_point_log2` - arrayElement(`_trim_neg_log2`",
				} {
					if got, want := strings.Count(sql, marker), 2; got != want {
						t.Errorf("the statement writes %s %d times, want %d", value, got, want)
					}
				}
				if got := strings.Count(sql, "multiIf((`HistogramZeroCount` = ?)"); got != 1 {
					t.Errorf("the statement writes the surviving zero count %d times, want 1 (%d arguments)", got, len(args))
				}
			})
		}
	}
}
