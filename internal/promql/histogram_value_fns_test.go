package promql_test

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/promql/promparse"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestLower_HistogramValueFns_InstantLatestSample pins the instant-mode
// plan shape for the six native-histogram value functions over a bare
// exp-hist selector: the filtered scan is aggregated with
// argMax(<col>, TimeUnix) GROUP BY [series identity] so the value math reads
// the newest sample per series. Before the fix the lowering emitted a
// bare Project(Filter(Scan)) — every historical sample per series, all
// stamped now64(9).
func TestLower_HistogramValueFns_InstantLatestSample(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := parser.NewParser(parser.Options{EnableExperimentalFunctions: true})

	for _, q := range []string{
		`histogram_count(my_exp_hist)`,
		`histogram_sum(my_exp_hist)`,
		`histogram_avg(my_exp_hist)`,
		`histogram_stddev(my_exp_hist)`,
		`histogram_stdvar(my_exp_hist)`,
		`histogram_fraction(0.2, 0.8, my_exp_hist)`,
	} {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			expr, err := p.ParseExpr(q)
			if err != nil {
				t.Fatalf("ParseExpr(%q): %v", q, err)
			}
			plan, err := promql.Lower(context.Background(), expr, s)
			if err != nil {
				t.Fatalf("Lower(%q): %v", q, err)
			}
			pj, ok := plan.(*chplan.Project)
			if !ok {
				t.Fatalf("plan = %T, want *chplan.Project", plan)
			}
			agg, ok := pj.Input.(*chplan.Aggregate)
			if !ok {
				t.Fatalf("Project.Input = %T, want *chplan.Aggregate (per-series latest-sample selection)", pj.Input)
			}
			// GROUP BY series identity only (no per-anchor key in instant mode).
			if len(agg.GroupBy) != 1 {
				t.Fatalf("instant GroupBy len = %d, want 1 (series identity)", len(agg.GroupBy))
			}
			assertSelectorIdentityKey(t, s, "instant GroupBy[0]", agg.GroupBy[0])
			assertArgMaxLatestAggs(t, s, latestColumns(q, s), agg.AggFuncs)
		})
	}
}

// TestLower_HistogramValueFns_RangeLatestSample pins the range-mode plan
// shape: a single-pass RangeBucketFanout keyed by [anchor_ts (implicit),
// series identity] with argMax(<col>, TimeUnix) so each step emits one row
// carrying the newest in-window sample. Before the fix range queries
// emitted N rows all stamped now64(9), so the matrix pivot collapsed to
// empty; before this rework the fan-out was the O(rows × N) StepGrid
// CROSS JOIN, which RangeBucketFanout supersedes.
func TestLower_HistogramValueFns_RangeLatestSample(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := parser.NewParser(parser.Options{EnableExperimentalFunctions: true})

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(5 * time.Minute)
	step := 30 * time.Second

	for _, q := range []string{
		`histogram_count(my_exp_hist)`,
		`histogram_sum(my_exp_hist)`,
		`histogram_avg(my_exp_hist)`,
		`histogram_stddev(my_exp_hist)`,
		`histogram_stdvar(my_exp_hist)`,
		`histogram_fraction(0.2, 0.8, my_exp_hist)`,
	} {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			expr, err := p.ParseExpr(q)
			if err != nil {
				t.Fatalf("ParseExpr(%q): %v", q, err)
			}
			plan, err := promql.LowerAtRange(context.Background(), expr, s, start, end, step)
			if err != nil {
				t.Fatalf("LowerAtRange(%q): %v", q, err)
			}
			pj, ok := plan.(*chplan.Project)
			if !ok {
				t.Fatalf("plan = %T, want *chplan.Project", plan)
			}
			// TimeUnix must surface anchor_ts, not now64(9), so the matrix
			// pivot sees one row per (series, step).
			if got := timeUnixAlias(t, s, pj); got != "anchor_ts" {
				t.Errorf("range TimeUnix projection = %q, want column ref anchor_ts", got)
			}
			fanout, ok := pj.Input.(*chplan.RangeBucketFanout)
			if !ok {
				t.Fatalf("Project.Input = %T, want *chplan.RangeBucketFanout", pj.Input)
			}
			// The anchor key is implicit (AnchorAlias); the user group key
			// is the full series identity.
			if fanout.AnchorAlias != "anchor_ts" {
				t.Errorf("AnchorAlias = %q, want anchor_ts", fanout.AnchorAlias)
			}
			if len(fanout.GroupBy) != 1 {
				t.Fatalf("range GroupBy len = %d, want 1 (series identity)", len(fanout.GroupBy))
			}
			assertSelectorIdentityKey(t, s, "range GroupBy[0]", fanout.GroupBy[0])
			want := latestColumns(q, s)
			if strings.HasPrefix(q, "histogram_fraction") {
				// Each sample serves several steps, so the fraction is
				// computed below the fan-out.
				want = []string{s.ValueColumn}
			}
			assertArgMaxLatestAggs(t, s, want, fanout.AggFuncs)
			// The single-pass fan-out must NOT contain the old O(rows × N)
			// StepGrid CROSS JOIN scaffold.
			var sawStepGrid, sawCrossJoin bool
			chplan.Walk(fanout.Input, func(n chplan.Node) bool {
				switch n.(type) {
				case *chplan.StepGrid:
					sawStepGrid = true
				case *chplan.CrossJoin:
					sawCrossJoin = true
				}
				return true
			})
			if sawStepGrid {
				t.Errorf("range fan-out must not contain a StepGrid (single-pass invariant)")
			}
			if sawCrossJoin {
				t.Errorf("range fan-out must not contain a CrossJoin (single-pass invariant)")
			}
		})
	}
}

// TestLower_HistogramFraction_ReadsTheHistogramsItsNamesAdmit checks which
// histogram tables a histogram_fraction over a selector that pins no one name
// reads: a regular expression matching a finite set of names leaves out the
// classic histograms where it holds no `_bucket` name, and the native ones
// where it holds no other.
func TestLower_HistogramFraction_ReadsTheHistogramsItsNamesAdmit(t *testing.T) {
	end := time.Unix(1_700_000_000, 0).UTC()
	s := schema.DefaultOTelMetrics()
	for selector, want := range map[string]struct{ classic, native bool }{
		`{__name__=~"h_exp_hist|f"}`:                         {native: true},
		`{__name__=~"c_bucket|d_bucket"}`:                    {classic: true},
		`{__name__=~"c_bucket|h_exp_hist"}`:                  {classic: true, native: true},
		`{__name__=~"c_bucket|h_.*"}`:                        {classic: true, native: true},
		`{__name__!~"c_bucket|d_bucket", job="x"}`:           {classic: true, native: true},
		`{__name__=~"c_bucket|h", __name__=~"h_exp_hist|h"}`: {native: true},
		`{job="x"}`: {classic: true, native: true},
	} {
		for _, step := range []time.Duration{0, time.Minute} {
			sql, _ := emitRange(t, fmt.Sprintf(`histogram_fraction(0, 2, %s)`, selector), end.Add(-10*step), end, step)
			for table, read := range map[string]bool{s.HistogramTable: want.classic, s.ExpHistogramTable: want.native} {
				if strings.Contains(sql, "`"+table+"`") != read {
					t.Errorf("%s at step %s reads %s: %v, want %v", selector, step, table, !read, read)
				}
			}
		}
	}
}

// TestLower_HistogramFraction_RefusesACollisionPerInstant checks what a
// histogram_fraction over a classic and a native histogram of one label set is
// refused by: the label set at each step of a range query, and the label set
// alone in an instant one, whose halves stamp the server's clock each.
func TestLower_HistogramFraction_RefusesACollisionPerInstant(t *testing.T) {
	end := time.Unix(1_700_000_000, 0).UTC()
	const perStep = "GROUP BY `Attributes`, `TimeUnix` HAVING (throwIf("
	for step, want := range map[time.Duration]bool{0: false, time.Minute: true} {
		sql, _ := emitRange(t, `histogram_fraction(0, 2, {job="x"})`, end.Add(-10*step), end, step)
		if got := strings.Contains(sql, perStep); got != want {
			t.Errorf("at step %s the check is per step: %v, want %v; SQL:\n%s", step, got, want, sql)
		}
	}
}

// TestLower_HistogramFractionRange_ComputedPerSampleOnShortSteps checks where
// a range histogram_fraction is computed: over the samples while each serves
// perSampleFractionMinSteps steps or more, and over each step's newest one
// past that, or where a step computes a bound.
func TestLower_HistogramFractionRange_ComputedPerSampleOnShortSteps(t *testing.T) {
	end := time.Unix(1_700_000_000, 0).UTC()
	const lookback = 5 * time.Minute
	for _, c := range []struct {
		query     string
		step      time.Duration
		perSample bool
	}{
		{`histogram_fraction(0, 2, request_size_exp_hist)`, lookback / 3, true},
		{`histogram_fraction(0, 2, request_size_exp_hist)`, lookback/3 + time.Second, false},
		{`histogram_fraction(0, scalar(level), request_size_exp_hist)`, time.Minute, false},
	} {
		sampled := false
		chplan.Walk(lowerRange(t, c.query, end.Add(-time.Hour), end, c.step), func(n chplan.Node) bool {
			if fanout, ok := n.(*chplan.RangeBucketFanout); ok && slices.ContainsFunc(fanout.AggFuncs, func(a chplan.AggFunc) bool {
				return a.Alias == schema.DefaultOTelMetrics().ValueColumn
			}) {
				sampled = true
			}
			return true
		})
		if sampled != c.perSample {
			t.Errorf("%s at step %s: computed per sample = %v, want %v", c.query, c.step, sampled, c.perSample)
		}
		// The probe that counts the fan-out's rows reads no value.
		sql, _ := emitRange(t, c.query, end.Add(-time.Hour), end, c.step)
		if n := strings.Count(sql, "(_hf_v, _hf_pl, _hf_nl) ->"); n != 1 {
			t.Errorf("%s at step %s: the statement locates the bounds %d times, want once", c.query, c.step, n)
		}
	}
}

// TestLower_HistogramFractionRange_ComputedBoundWrittenOnce checks that a range
// histogram_fraction writes each bound a step computes into the statement once,
// however many times the fraction reads it, and once more in the condition that
// keeps it read under the legacy analyzer: ClickHouse analyses an expression at
// every place it is written.
func TestLower_HistogramFractionRange_ComputedBoundWrittenOnce(t *testing.T) {
	const lowerMetric, upperMetric = "lower_bound", "upper_bound"
	query := fmt.Sprintf(`histogram_fraction(scalar(%s), scalar(%s), request_size_exp_hist)`, lowerMetric, upperMetric)
	end := time.Unix(1_700_000_000, 0).UTC()
	for _, metric := range []string{lowerMetric, upperMetric} {
		// One read of a bound names its metric as often as the same scalar()
		// does on its own.
		const reads = 2
		got, read := metricArgsOf(t, query, metric, end), metricArgsOf(t, fmt.Sprintf(`scalar(%s)`, metric), metric, end)
		if got != reads*read {
			t.Errorf("the statement names %s %d times; %d reads of the bound name it %d times", metric, got, reads, reads*read)
		}
	}
}

// TestLower_HistogramFraction_ComputedBoundsOfOtherOperands checks that a
// histogram_fraction of an operand that is no bare selector, whose computed
// bounds are written out at every place they are read, reads each of them few
// enough times for the statement to stay under the size chsql emits: a rank
// that reads both sides of the bucket ladder where one applies does not.
func TestLower_HistogramFraction_ComputedBoundsOfOtherOperands(t *testing.T) {
	end := time.Unix(1_700_000_000, 0).UTC()
	for _, operand := range []string{
		`request_size_exp_hist * 2`,
		`sum by (service) (request_size_exp_hist)`,
		`last_over_time(request_size_exp_hist[5m])`,
		`(request_size_exp_hist </ 1.5)`,
	} {
		t.Run(operand, func(t *testing.T) {
			// emitRange fails the test when the statement is refused.
			emitRange(t, fmt.Sprintf(`histogram_fraction(scalar(lower_bound), scalar(upper_bound), %s)`, operand),
				end.Add(-time.Hour), end, time.Minute)
		})
	}
}

// TestLower_NativeHistogramValue_ComputedOnlyWhereRead checks that a native
// quantile or fraction whose value the query never reads, or whose level is
// outside [0, 1], leaves the walk over the buckets out of the statement:
// ClickHouse keeps the whole tuple a quantile's quantities leave their stage
// in, and a count's argument. A level or bound that reads another query keeps
// the walk, since the query fails where that one does. Each statement is
// checked as lowered and as optimized, which joins a chain of `and` or `or`
// into one node.
func TestLower_NativeHistogramValue_ComputedOnlyWhereRead(t *testing.T) {
	const walk = "arrayCumSum("
	end := time.Unix(1_700_000_000, 0).UTC()
	statement := func(query string, start time.Time, step time.Duration) string {
		sql, _ := emitRange(t, query, start, end, step)
		return sql
	}
	optimized := func(query string, start time.Time, step time.Duration) string {
		plan := optimizer.Default().Run(context.Background(), lowerRange(t, query, start, end, step))
		sql, _ := emitPlan(t, query, plan)
		return sql
	}
	for value, readsQuery := range map[string]bool{
		`histogram_quantile(0.5, request_size_exp_hist)`:                     false,
		`histogram_quantile((time() % 300) / 299, request_size_exp_hist)`:    false,
		`histogram_quantile(scalar(level), request_size_exp_hist)`:           true,
		`histogram_quantiles(request_size_exp_hist, "q", 0.5, 0.9)`:          false,
		`histogram_fraction(0, 2, request_size_exp_hist)`:                    false,
		`histogram_fraction(0, (time() % 300) / 100, request_size_exp_hist)`: false,
		`histogram_fraction(0, scalar(level), request_size_exp_hist)`:        true,
		`histogram_fraction(scalar(level), 2, request_size_exp_hist * 2)`:    true,
	} {
		for reader, reads := range map[string]bool{
			`level unless %s`:              false,
			`level and %s`:                 false,
			`level and level and %s`:       false,
			`level and %s and level`:       false,
			`level unless sum by (a) (%s)`: false,
			`count by (a) (%s)`:            false,
			`group(%s)`:                    false,
			`timestamp(%s)`:                false,
			`%s and level`:                 true,
			`%s and level and level`:       true,
			`level or %s`:                  true,
			`level or level or %s`:         true,
			`level unless (%s > 1)`:        true,
			`sum by (a) (%s)`:              true,
			`count_values("v", %s)`:        true,
		} {
			query, walks := fmt.Sprintf(reader, value), reads || readsQuery
			for form, sql := range map[string]string{
				"range":             statement(query, end.Add(-time.Hour), time.Minute),
				"optimized range":   optimized(query, end.Add(-time.Hour), time.Minute),
				"instant":           statement(query, end, 0),
				"optimized instant": optimized(query, end, 0),
			} {
				if strings.Contains(sql, walk) != walks {
					t.Errorf("%s %s: the statement walks the buckets: %v, want %v", form, query, !walks, walks)
				}
			}
		}
	}
	for query, walks := range map[string]bool{
		`histogram_quantile(-0.5, request_size_exp_hist)`:          false,
		`histogram_quantile(1.5, request_size_exp_hist)`:           false,
		`histogram_quantiles(request_size_exp_hist, "q", -1, 2)`:   false,
		`histogram_quantiles(request_size_exp_hist, "q", -1, 0.5)`: true,
		`histogram_quantile(0, request_size_exp_hist)`:             true,
		`histogram_quantile(1, request_size_exp_hist)`:             true,
		`histogram_quantile(NaN, request_size_exp_hist)`:           false,
	} {
		if sql := statement(query, end.Add(-time.Hour), time.Minute); strings.Contains(sql, walk) != walks {
			t.Errorf("%s: the statement walks the buckets: %v, want %v", query, !walks, walks)
		}
	}
}

// TestLower_HistogramKernelOverFloats_EvaluatesItsScalars checks that a
// quantile or fraction of an operand that holds no histogram, which answers no
// series, still reads a level or bound the query computes, on which it can
// fail, and reads nothing for a literal one.
func TestLower_HistogramKernelOverFloats_EvaluatesItsScalars(t *testing.T) {
	const failing = "many-to-many matching not allowed"
	end := time.Unix(1_700_000_000, 0).UTC()
	for _, call := range []string{
		`histogram_quantile(%s, up * 2)`,
		`histogram_fraction(%s, 2, up * 2)`,
		`histogram_fraction(0, %s, vector(1))`,
		`histogram_fraction(0, %s, rate(req_bucket[1ms/2]))`,
		`histogram_quantile(%s, rate(req_exp_hist[1ms/2]))`,
		// max_over_time() has no answer over native histograms.
		`histogram_quantile(%s, max_over_time(req_exp_hist[5m]))`,
		`histogram_fraction(0, %s, max_over_time(req_exp_hist[5m]))`,
	} {
		t.Run(call, func(t *testing.T) {
			sql, _ := emitRange(t, fmt.Sprintf(call, `scalar(up / on () up)`), end.Add(-time.Hour), end, time.Minute)
			if !strings.Contains(sql, failing) {
				t.Errorf("the statement leaves the computed scalar out:\n%s", sql)
			}
			if sql, _ := emitRange(t, fmt.Sprintf(call, `1`), end.Add(-time.Hour), end, time.Minute); strings.Contains(sql, "otel_metrics") {
				t.Errorf("the statement with a literal reads a table:\n%s", sql)
			}
		})
	}
}

// metricArgsOf counts the arguments of query's range statement equal to metric.
func metricArgsOf(t *testing.T, query, metric string, end time.Time) int {
	t.Helper()
	_, args := emitRange(t, query, end.Add(-time.Hour), end, time.Minute)
	count := 0
	for _, arg := range args {
		if arg == any(metric) {
			count++
		}
	}
	if count == 0 {
		t.Fatalf("%s names no %s", query, metric)
	}
	return count
}

// emitRange is query's statement over [start, end] every step.
func emitRange(t *testing.T, query string, start, end time.Time, step time.Duration) (string, []any) {
	t.Helper()
	return emitPlan(t, query, lowerRange(t, query, start, end, step))
}

// lowerRange is query's plan over [start, end] every step.
func lowerRange(t *testing.T, query string, start, end time.Time, step time.Duration) chplan.Node {
	t.Helper()
	expr, err := promparse.New().ParseExpr(query)
	if err != nil {
		t.Fatalf("ParseExpr(%q): %v", query, err)
	}
	plan, err := promql.LowerAtRange(context.Background(), expr, schema.DefaultOTelMetrics(), start, end, step)
	if err != nil {
		t.Fatalf("LowerAtRange(%q): %v", query, err)
	}
	return plan
}

// emitPlan is the statement of query's plan.
func emitPlan(t *testing.T, query string, plan chplan.Node) (string, []any) {
	t.Helper()
	sql, args, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit(%q): %v", query, err)
	}
	return sql, args
}

// latestColumns are the exp-hist columns the value math of query reads off
// each series' newest sample: histogram_fraction reads whether Sum is NaN as
// the sign of Count.
func latestColumns(query string, s schema.Metrics) []string {
	columns := []string{s.CountColumn}
	if !strings.HasPrefix(query, "histogram_fraction") {
		columns = append(columns, s.SumColumn)
	}
	return append(
		columns,
		s.ScaleColumn,
		s.ZeroCountColumn,
		s.PositiveOffsetColumn,
		s.PositiveBucketCountsColumn,
		s.NegativeOffsetColumn,
		s.NegativeBucketCountsColumn,
	)
}

// assertArgMaxLatestAggs verifies the Aggregate's AggFuncs are exactly
// the argMax(<col>, TimeUnix) selections of the columns want, each aliased
// back to its source column.
func assertArgMaxLatestAggs(t *testing.T, s schema.Metrics, want []string, aggs []chplan.AggFunc) {
	t.Helper()
	if len(aggs) != len(want) {
		t.Fatalf("AggFuncs len = %d, want %d", len(aggs), len(want))
	}
	for i, col := range want {
		a := aggs[i]
		if a.Fn != chplan.FnArgMax {
			t.Errorf("AggFuncs[%d].Fn = %q, want argMax", i, a.Fn)
		}
		if a.Alias != col {
			t.Errorf("AggFuncs[%d].Alias = %q, want %q", i, a.Alias, col)
		}
		if len(a.Args) != 2 {
			t.Fatalf("AggFuncs[%d] args len = %d, want 2", i, len(a.Args))
		}
		if _, signed := a.Args[0].(*chplan.FuncCall); signed && col == s.CountColumn {
			if !chplan.ReadsAnyColumn(a.Args[0], map[string]struct{}{s.SumColumn: {}}) {
				t.Errorf("AggFuncs[%d]'s signed Count does not read %s", i, s.SumColumn)
			}
		} else if got := colName(t, a.Args[0]); got != col {
			t.Errorf("AggFuncs[%d] argMax value col = %q, want %q", i, got, col)
		}
		if got := colName(t, a.Args[1]); got != s.TimestampColumn {
			t.Errorf("AggFuncs[%d] argMax order col = %q, want %q", i, got, s.TimestampColumn)
		}
	}
}

// colName returns the column name of a *chplan.ColumnRef expression, or
// fails the test if the expression is not a column ref.
func colName(t *testing.T, e chplan.Expr) string {
	t.Helper()
	cr, ok := e.(*chplan.ColumnRef)
	if !ok {
		t.Fatalf("expr = %T, want *chplan.ColumnRef", e)
	}
	return cr.Name
}

// assertSelectorIdentityKey pins a histogram group key to the exact
// series-identity expression a plain selector binds for the same schema.
//
// The histogram paths group straight off the scan with no selector
// projection in between, so their group key IS the binding site. It must
// therefore reproduce the selector's identity exactly — `mapSort` over the
// ResourceAttributes-merged, ServiceName-overlaid label map. A bare
// `mapSort(Attributes)` key would be canonically ordered yet carry a
// different series identity than every gauge in the same query: two
// services writing the same histogram would collapse into one series.
func assertSelectorIdentityKey(t *testing.T, s schema.Metrics, what string, got chplan.Expr) {
	t.Helper()
	want := selectorIdentityExpr(t, s)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s does not match the selector series identity\n got: %s\nwant: %s",
			what, exprShape(got), exprShape(want))
	}
}

// selectorIdentityExpr lowers a bare gauge selector and returns the
// expression its Project binds to the Attributes column — the one
// definition of Prometheus-visible series identity on the read path.
//
// It also asserts that identity is itself well-formed (a `mapSort` wrap
// that reads both the resource-attribute and dedicated service columns),
// so the comparison in [assertSelectorIdentityKey] cannot be satisfied by
// a regression that flattens BOTH the selector and the histogram paths
// back to the bare Attributes column.
func selectorIdentityExpr(t *testing.T, s schema.Metrics) chplan.Expr {
	t.Helper()
	expr, err := parser.NewParser(parser.Options{}).ParseExpr("my_gauge")
	if err != nil {
		t.Fatalf("ParseExpr(my_gauge): %v", err)
	}
	plan, err := promql.Lower(context.Background(), expr, s)
	if err != nil {
		t.Fatalf("Lower(my_gauge): %v", err)
	}
	var identity chplan.Expr
	chplan.Walk(plan, func(n chplan.Node) bool {
		pj, ok := n.(*chplan.Project)
		if !ok || identity != nil {
			return true
		}
		for _, p := range pj.Projections {
			// The binding is the projection that BUILDS the map; the
			// alias-to-itself pass-throughs stacked above it are not.
			if p.Alias != s.AttributesColumn {
				continue
			}
			if _, bare := p.Expr.(*chplan.ColumnRef); bare {
				continue
			}
			identity = p.Expr
			return false
		}
		return true
	})
	if identity == nil {
		t.Fatalf("no Project binds %q to a built label map in the bare-selector plan", s.AttributesColumn)
	}
	if fc, ok := identity.(*chplan.FuncCall); !ok || fc.Fn != chplan.FnMapSort {
		t.Fatalf("selector identity = %s, want a mapSort(...) wrap", exprShape(identity))
	}
	for _, col := range []string{s.AttributesColumn, s.ResourceAttributesColumn, s.ServiceNameColumn} {
		if !exprReadsColumn(identity, col) {
			t.Fatalf("selector identity %s does not read column %q", exprShape(identity), col)
		}
	}
	return identity
}

// exprReadsColumn reports whether e references the named table column.
func exprReadsColumn(e chplan.Expr, name string) bool {
	found := false
	chplan.InspectExpr(e, func(sub chplan.Expr) bool {
		if cr, ok := sub.(*chplan.ColumnRef); ok && cr.Name == name {
			found = true
		}
		return !found
	})
	return found
}

// exprShape renders an expression as a nested function/column sketch so a
// mismatch reports a readable tree instead of pointer addresses.
func exprShape(e chplan.Expr) string {
	switch v := e.(type) {
	case *chplan.ColumnRef:
		return v.Name
	case *chplan.LitString:
		return strconv.Quote(v.V)
	case *chplan.FuncCall:
		args := make([]string, 0, len(v.Args))
		for _, a := range v.Args {
			args = append(args, exprShape(a))
		}
		return string(v.Fn) + "(" + strings.Join(args, ", ") + ")"
	default:
		return fmt.Sprintf("%T", e)
	}
}

// timeUnixAlias returns the column name backing the projection that the
// top-level Project aliases to TimeUnix, or "" if it is not a plain
// column ref (e.g. now64(9)).
func timeUnixAlias(t *testing.T, s schema.Metrics, pj *chplan.Project) string {
	t.Helper()
	for _, proj := range pj.Projections {
		if proj.Alias == s.TimestampColumn {
			if cr, ok := proj.Expr.(*chplan.ColumnRef); ok {
				return cr.Name
			}
			return ""
		}
	}
	t.Fatalf("no projection aliased to %q", s.TimestampColumn)
	return ""
}
