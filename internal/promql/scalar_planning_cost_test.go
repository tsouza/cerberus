package promql

import (
	"strings"
	"testing"
)

// TestScalarSubqueries_RenderOnce pins that a scalar subquery a statement
// reads more than once is written once, bound on the outermost statement
// (chsql's shared scalar subqueries): `scalar(...)` as a quantile's phi, a
// topk's k or a smoothing factor. ClickHouse analyses a scalar subquery's
// statement at every place it is written before computing its value once; a
// quantile's phi was written seven times.
func TestScalarSubqueries_RenderOnce(t *testing.T) {
	t.Parallel()

	// scalarArg opens the subquery behind scalar(...).
	const scalarArg = "(SELECT if((`_cerb_scnt` = ?)"
	for _, tc := range []struct {
		q    string
		want int
	}{
		{`quantile(scalar(threshold), up)`, 1},
		{`quantile_over_time(scalar(threshold), up[5m])`, 1},
		{`topk(scalar(metric_k), up)`, 1},
		{`double_exponential_smoothing(rate(http_requests_total[5m])[1h:5m], scalar(sf_k), scalar(tf_k))`, 2},
	} {
		t.Run(tc.q, func(t *testing.T) {
			t.Parallel()
			sql, _ := emitOptimized(t, tc.q, false)
			if got := strings.Count(sql, scalarArg); got != tc.want {
				t.Errorf("the statement writes scalar(...)'s subquery %d times, want %d", got, tc.want)
			}
		})
	}
}

// TestScalarSubqueries_StayInlineUnderTheLegacyAnalyzer pins the other half:
// a plan the engine may run under ClickHouse's legacy analyzer (a
// native-histogram node, chplan.NativeHistogramAnalyzerHazard) keeps its
// scalar subqueries inline. There the bound form measured two to ten times
// the inline form's ClickHouse CPU.
func TestScalarSubqueries_StayInlineUnderTheLegacyAnalyzer(t *testing.T) {
	t.Parallel()

	// scalarCount names the count every scalar(...) subquery computes.
	const scalarCount = "AS `_cerb_scnt`"
	for _, q := range []string{
		`round(latency_exp_hist or temperature_celsius, scalar(vector(2)))`,
		`topk(scalar(vector(2)), latency_exp_hist or temperature_celsius)`,
	} {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			sql, _ := emitOptimized(t, q, false)
			if strings.Contains(sql, "_shared_scalar_") {
				t.Errorf("the statement binds a shared scalar: %.300s…", sql)
			}
			if got := strings.Count(sql, scalarCount); got < 2 {
				t.Errorf("the statement writes the scalar argument %d times, want it inline at each read", got)
			}
		})
	}
}
