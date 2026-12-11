package promql

import (
	"context"
	"errors"
	"maps"
	"slices"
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
	// WalkDeep: a scalar() argument's plan is a subquery held by an
	// expression.
	chplan.WalkDeep(plan, func(n chplan.Node) bool {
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
// `@`, subqueries, the classic-histogram arms, scalar(), absent() and
// info()'s second argument, which info reads at the instants of the call;
// and that a lowering with no evaluation instant keeps the row-level
// regex.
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
		{"scalar", `scalar(sum({__name__=~"fleeting.*"}))`, false, start.Add(-instantLookback - step), end.Add(step)},
		{"scalar instant", `scalar(sum({__name__=~"fleeting.*"}))`, true, end.Add(-instantLookback), end},
		{"info", `info(fleeting_provisioner_instances, {__name__=~"fleeting_.*_info"})`, false, start.Add(-instantLookback - step), end.Add(step)},
		{"info instant", `info(fleeting_provisioner_instances, {__name__!~"build_info"})`, true, end.Add(-instantLookback), end},
		{"absent", `absent({__name__=~"fleeting.*"})`, false, start.Add(-instantLookback - step), end.Add(step)},
		{"histogram_count rate", `histogram_count(rate({__name__=~"fleeting.*"}[5m]))`, false, start.Add(-5*time.Minute - step), end.Add(step)},
		{"histogram_count rate instant", `histogram_count(rate({__name__=~"fleeting.*"}[5m]))`, true, end.Add(-5 * time.Minute), end},
		{"histogram_count", `histogram_count({__name__=~"fleeting.*"})`, false, start.Add(-instantLookback - step), end.Add(step)},
		{"histogram_count instant", `histogram_count({__name__=~"fleeting.*"})`, true, end.Add(-instantLookback), end},
	}
	s := schema.DefaultOTelMetrics()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			expr, err := parser.NewParser(parser.Options{EnableExperimentalFunctions: true}).ParseExpr(c.query)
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
			chplan.WalkDeep(plan, func(n chplan.Node) bool {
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

// TestQueryLowering_ReadsNoAbsentTable pins that a lowering told a metric
// table does not exist ([WithAbsentTables]) reads none of it, by scan or by
// name resolution, and reads every table that exists as it does without
// the knowledge: a regex selector's gauge-and-sum arm reads the gauge
// alone, and resolves names over it, when the sum table is absent; its
// classic-histogram arms go when the histogram table is absent; a pinned
// companion reads its other tables. A selector whose every table is
// absent reads none of them: a query answers it as a selector over no
// series, and it is [ErrReadsNoTable] to a metadata lowering.
func TestQueryLowering_ReadsNoAbsentTable(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	s := schema.DefaultOTelMetrics()
	// read returns the tables the lowering of query scans and the ones its
	// name resolutions read.
	read := func(t *testing.T, ctx context.Context, query string) (scanned, resolved map[string]bool) {
		t.Helper()
		expr, err := parser.NewParser(parser.Options{}).ParseExpr(query)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := LowerAtRange(ctx, expr, s, start, end, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		scanned, resolved = map[string]bool{}, map[string]bool{}
		chplan.Walk(plan, func(n chplan.Node) bool {
			if scan, ok := n.(*chplan.Scan); ok {
				for _, table := range append([]string{scan.Table}, scan.UnionTables...) {
					if table != "" {
						scanned[table] = true
					}
				}
			}
			if f, ok := n.(*chplan.Filter); ok {
				if in := nameMembership(f.Predicate, s); in != nil {
					for _, table := range resolutionTables(t, in.Subquery, s) {
						resolved[table] = true
					}
				}
			}
			return true
		})
		return scanned, resolved
	}
	cases := []struct {
		name, query string
		absent      []string
		// scanned and resolved are the tables the lowering reads, by scan
		// and by name resolution.
		scanned, resolved []string
	}{
		{
			name: "regex selector, every table present", query: `{__name__=~"fleeting.*"}`,
			scanned:  []string{s.GaugeTable, s.SumTable, s.HistogramTable, s.ExpHistogramTable},
			resolved: []string{s.GaugeTable, s.SumTable, s.HistogramTable, s.ExpHistogramTable},
		},
		{
			name: "regex selector, sum table absent", query: `{__name__=~"fleeting.*"}`, absent: []string{s.SumTable},
			scanned:  []string{s.GaugeTable, s.HistogramTable, s.ExpHistogramTable},
			resolved: []string{s.GaugeTable, s.HistogramTable, s.ExpHistogramTable},
		},
		{
			name: "regex selector, histogram table absent", query: `{__name__=~"fleeting.*"}`, absent: []string{s.HistogramTable},
			scanned:  []string{s.GaugeTable, s.SumTable, s.ExpHistogramTable},
			resolved: []string{s.GaugeTable, s.SumTable, s.ExpHistogramTable},
		},
		{
			name: "regex selector, exponential histogram table absent", query: `rate({__name__=~"fleeting.*"}[5m])`, absent: []string{s.ExpHistogramTable},
			scanned:  []string{s.GaugeTable, s.SumTable, s.HistogramTable},
			resolved: []string{s.GaugeTable, s.SumTable, s.HistogramTable},
		},
		{
			name: "companion, gauge table absent", query: `fleeting_latency_seconds_count`, absent: []string{s.GaugeTable},
			scanned: []string{s.SumTable, s.HistogramTable},
		},
		{
			name: "unsuffixed name, gauge table absent", query: `fleeting_provisioner_instances`, absent: []string{s.GaugeTable},
			scanned: []string{s.SumTable},
		},
		{
			name: "every table of the selector absent", query: `fleeting_provisioner_instances_total`, absent: []string{s.SumTable},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			scanned, resolved := read(t, WithAbsentTables(context.Background(), c.absent), c.query)
			for _, want := range []struct {
				what string
				got  map[string]bool
				want []string
			}{{"scans", scanned, c.scanned}, {"name resolutions read", resolved, c.resolved}} {
				got := slices.Sorted(maps.Keys(want.got))
				if !slices.Equal(got, slices.Sorted(slices.Values(want.want))) {
					t.Errorf("%s %v, want %v", want.what, got, slices.Sorted(slices.Values(want.want)))
				}
			}
		})
	}

	t.Run("metadata lowering of a selector reading only absent tables", func(t *testing.T) {
		expr, err := parser.NewParser(parser.Options{}).ParseExpr(`fleeting_provisioner_instances_total`)
		if err != nil {
			t.Fatal(err)
		}
		ctx := WithAbsentTables(context.Background(), []string{s.SumTable})
		for endpoint, lower := range metadataLowerings {
			if _, err := lower(ctx, expr, s, start, end); !errors.Is(err, ErrReadsNoTable) {
				t.Errorf("%s: err = %v, want ErrReadsNoTable", endpoint, err)
			}
		}
	})
}
