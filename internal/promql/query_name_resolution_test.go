package promql

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// resolutionWindows returns the `[start, end]` bounds of every name
// resolution arm's indexHint in plan, failing on an arm with no bound.
func resolutionWindows(t *testing.T, plan chplan.Node, s schema.Metrics) [][2]string {
	t.Helper()
	var out [][2]string
	chplan.Walk(plan, func(n chplan.Node) bool {
		f, ok := n.(*chplan.Filter)
		if !ok {
			return true
		}
		in := nameMembership(f.Predicate, s)
		if in == nil {
			return true
		}
		resolutionTables(t, in.Subquery, s)
		chplan.Walk(in.Subquery, func(arm chplan.Node) bool {
			hint, ok := arm.(*chplan.Filter)
			if !ok {
				return true
			}
			call := hint.Predicate.(*chplan.FuncCall)
			bounds, ok := call.Args[0].(*chplan.Binary)
			if !ok || bounds.Op != chplan.OpAnd {
				t.Fatalf("resolution window is not a closed [start, end]: %#v", call.Args[0])
			}
			out = append(out, [2]string{boundLiteral(t, bounds.Left, chplan.OpGe), boundLiteral(t, bounds.Right, chplan.OpLe)})
			return false
		})
		return true
	})
	return out
}

// boundLiteral returns the time literal `TimeUnix <op> <literal>` compares
// with.
func boundLiteral(t *testing.T, e chplan.Expr, op chplan.BinaryOp) string {
	t.Helper()
	b, ok := e.(*chplan.Binary)
	if !ok || b.Op != op {
		t.Fatalf("window bound %#v, want op %v", e, op)
	}
	lit, ok := b.Right.(*chplan.FuncCall)
	if !ok || lit.Fn != chplan.FnParseDateTime64BestEffort {
		t.Fatalf("window bound compares with %#v, want a time literal", b.Right)
	}
	return lit.Args[0].(*chplan.LitString).V
}

// TestQueryLowering_ResolvesRegexNamesOverTheSelectorRead pins that a query
// lowering of a regex `__name__` selector prunes every scan by the stored
// names ClickHouse resolves first, over a window holding exactly the
// samples Prometheus reads for that selector (getTimeRangesForSelector),
// widened by one step of the selector's evaluation, through rate, offsets,
// `@`, subqueries and the classic-histogram arms; and that a lowering with
// no evaluation instant keeps the row-level regex.
func TestQueryLowering_ResolvesRegexNamesOverTheSelectorRead(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	step := time.Minute
	lit := chplan.FormatTimeLiteral
	cases := []struct {
		name, query string
		// instant evaluates at end; otherwise a range query over
		// [start, end] at step.
		instant bool
		lo, hi  time.Time
	}{
		{"instant selector", `{__name__=~"fleeting.*"}`, true, end.Add(-instantLookback), end},
		{"range selector", `{__name__=~"fleeting.*"}`, false, start.Add(-instantLookback - step), end.Add(step)},
		{"rate", `rate({__name__=~"fleeting.*"}[10m])`, false, start.Add(-10*time.Minute - step), end.Add(step)},
		{"offset", `rate({__name__=~"fleeting.*"}[10m] offset 1h)`, false, start.Add(-time.Hour - 10*time.Minute - step), end.Add(-time.Hour + step)},
		{"at", `rate({__name__=~"fleeting.*"}[10m] @ 1796724000)`, false, time.Unix(1796724000, 0).UTC().Add(-10*time.Minute - step), time.Unix(1796724000, 0).UTC().Add(step)},
		{"subquery", `max_over_time(rate({__name__=~"fleeting.*"}[5m])[30m:2m])`, true, end.Add(-30*time.Minute - 5*time.Minute - 2*time.Minute), end.Add(2 * time.Minute)},
		{"histogram arms", `{__name__=~"fleeting_latency_seconds_.*", le="0.5"}`, true, end.Add(-instantLookback), end},
		{"histogram_quantile", `histogram_quantile(0.9, sum by (le) (rate({__name__=~"fleeting_latency_seconds_bucket"}[5m])))`, false, start.Add(-5*time.Minute - step), end.Add(step)},
		{"histogram_quantile instant", `histogram_quantile(0.9, {__name__=~"fleeting_latency_.*"})`, true, end.Add(-instantLookback), end},
	}
	s := schema.DefaultOTelMetrics()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			expr, err := parser.NewParser(parser.Options{}).ParseExpr(c.query)
			if err != nil {
				t.Fatal(err)
			}
			var plan chplan.Node
			if c.instant {
				plan, err = LowerAt(context.Background(), expr, s, end, end)
			} else {
				plan, err = LowerAtRange(context.Background(), expr, s, start, end, step)
			}
			if err != nil {
				t.Fatal(err)
			}
			windows := resolutionWindows(t, plan, s)
			if len(windows) == 0 {
				t.Fatalf("no scan is pruned by a name resolution")
			}
			want := [2]string{lit(c.lo), lit(c.hi)}
			for _, w := range windows {
				if w != want {
					t.Errorf("resolution window %v, want %v", w, want)
				}
			}
			chplan.Walk(plan, func(n chplan.Node) bool {
				if f, ok := n.(*chplan.Filter); ok && testsRegex(f.Predicate) && !onlyLabelRegex(f.Predicate, s) {
					t.Errorf("a Filter still tests the metric name by regex row by row: %#v", f.Predicate)
				}
				return true
			})
		})
	}

	t.Run("no evaluation instant", func(t *testing.T) {
		expr, err := parser.NewParser(parser.Options{}).ParseExpr(`{__name__=~"fleeting.*"}`)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := Lower(context.Background(), expr, s)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range scanFilters(plan) {
			if nameMembership(f.pred, s) != nil {
				t.Errorf("a lowering with no evaluation instant resolves names over no window: %#v", f.pred)
			}
		}
	})
}

// TestQueryLowering_ResolvesNoNameOverAnAbsentTable pins that a lowering
// told a metric table does not exist ([WithAbsentTables]) builds no name
// resolution reading it, and keeps every resolution over tables that
// exist: the sum table's absence drops the gauge-and-sum arm's resolution
// alone, not the classic-histogram arms'.
func TestQueryLowering_ResolvesNoNameOverAnAbsentTable(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	s := schema.DefaultOTelMetrics()
	expr, err := parser.NewParser(parser.Options{}).ParseExpr(`{__name__=~"fleeting.*"}`)
	if err != nil {
		t.Fatal(err)
	}
	resolved := func(ctx context.Context) map[string]bool {
		plan, err := LowerAtRange(ctx, expr, s, start, end, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		tables := map[string]bool{}
		chplan.Walk(plan, func(n chplan.Node) bool {
			if f, ok := n.(*chplan.Filter); ok {
				if in := nameMembership(f.Predicate, s); in != nil {
					for _, table := range resolutionTables(t, in.Subquery, s) {
						tables[table] = true
					}
				}
			}
			return true
		})
		return tables
	}
	if all := resolved(context.Background()); !all[s.SumTable] || !all[s.HistogramTable] {
		t.Fatalf("with every table present the resolutions read %v, want the sum and histogram tables among them", all)
	}
	got := resolved(WithAbsentTables(context.Background(), []string{s.SumTable}))
	if got[s.SumTable] || got[s.GaugeTable] {
		t.Errorf("with the sum table absent a resolution reads %v: the gauge-and-sum scan's resolution must not be built", got)
	}
	if !got[s.HistogramTable] {
		t.Errorf("with the sum table absent the resolutions read %v, want the histogram arms' still built", got)
	}
}
