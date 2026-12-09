package promql

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// metadataLowerings are the three match[]-driven metadata lowerings, keyed
// by the endpoint each serves.
var metadataLowerings = map[string]func(context.Context, parser.Expr, schema.Metrics, time.Time, time.Time) (chplan.Node, error){
	"series": LowerMetadataRange,
	"labels": LowerMetadataLabelNames,
	"label_values": func(ctx context.Context, e parser.Expr, s schema.Metrics, start, end time.Time) (chplan.Node, error) {
		return LowerMetadataLabelValues(ctx, e, s, start, end, "job")
	},
}

// scanFilter is a Filter directly above a metric-table Scan: the predicate
// the MetricName primary key prunes the read by.
type scanFilter struct {
	tables []string
	pred   chplan.Expr
}

// scanFilters collects every scanFilter of plan, InSubquery plans aside.
func scanFilters(plan chplan.Node) []scanFilter {
	var out []scanFilter
	chplan.Walk(plan, func(n chplan.Node) bool {
		f, ok := n.(*chplan.Filter)
		if !ok {
			return true
		}
		if scan, ok := f.Input.(*chplan.Scan); ok {
			tables := scan.UnionTables
			if scan.Table != "" {
				tables = []string{scan.Table}
			}
			out = append(out, scanFilter{tables: tables, pred: f.Predicate})
		}
		return true
	})
	return out
}

// testsRegex reports whether e evaluates a regex match outside any
// InSubquery: a row-level regex the primary key cannot prune by.
func testsRegex(e chplan.Expr) bool {
	found := false
	chplan.InspectExpr(e, func(x chplan.Expr) bool {
		switch v := x.(type) {
		case *chplan.InSubquery:
			return false
		case *chplan.Binary:
			if v.Op == chplan.OpMatch || v.Op == chplan.OpNotMatch {
				found = true
			}
		}
		return !found
	})
	return found
}

// nameMembership returns the `MetricName IN (<plan>)` conjunct of e, if any.
func nameMembership(e chplan.Expr, s schema.Metrics) *chplan.InSubquery {
	var in *chplan.InSubquery
	chplan.InspectExpr(e, func(x chplan.Expr) bool {
		if v, ok := x.(*chplan.InSubquery); ok {
			if ref, ok := v.Left.(*chplan.ColumnRef); ok && ref.Name == s.MetricNameColumn {
				in = v
			}
			return false
		}
		return in == nil
	})
	return in
}

// resolutionTables returns the tables a resolution plan groups names from,
// failing unless every arm is the projection-routable
// `SELECT MetricName FROM <t> WHERE indexHint(<window>) GROUP BY MetricName
// HAVING <regex>` shape.
func resolutionTables(t *testing.T, sub chplan.Node, s schema.Metrics) []string {
	t.Helper()
	arms := []chplan.Node{sub}
	if u, ok := sub.(*chplan.UnionAll); ok {
		arms = u.Inputs
	}
	var tables []string
	for _, arm := range arms {
		agg, ok := arm.(*chplan.Aggregate)
		if !ok || len(agg.AggFuncs) != 0 || len(agg.GroupBy) != 1 || agg.Having == nil {
			t.Fatalf("resolution arm is not a bare GROUP BY MetricName HAVING: %#v", arm)
		}
		if ref, ok := agg.GroupBy[0].(*chplan.ColumnRef); !ok || ref.Name != s.MetricNameColumn {
			t.Fatalf("resolution arm groups by %#v, want MetricName", agg.GroupBy[0])
		}
		if !testsRegex(agg.Having) {
			t.Errorf("resolution arm's HAVING tests no regex: %#v", agg.Having)
		}
		f, ok := agg.Input.(*chplan.Filter)
		if !ok {
			t.Fatalf("resolution arm reads %T, want a Filter carrying the window's indexHint", agg.Input)
		}
		hint, ok := f.Predicate.(*chplan.FuncCall)
		if !ok || hint.Fn != chplan.FnIndexHint {
			t.Errorf("resolution arm filters by %#v, want indexHint(<window>) alone: a row filter would keep the read off the projection", f.Predicate)
		}
		scan, ok := f.Input.(*chplan.Scan)
		if !ok || scan.Table == "" {
			t.Fatalf("resolution arm reads %#v, want one physical table: merge() keeps the read off the projection", f.Input)
		}
		tables = append(tables, scan.Table)
	}
	return tables
}

// TestMetadataLowering_ResolvesRegexNamesToMembership pins that every
// metadata lowering of a regex `__name__` selector filters each scan by the
// stored names ClickHouse resolves first, `MetricName IN (<resolution>)`,
// rather than by the regex row by row, so the MetricName primary key prunes
// the scan, and that the resolution reads the scan's own tables.
func TestMetadataLowering_ResolvesRegexNamesToMembership(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 7, 13, 53, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	noHistogram := schema.DefaultOTelMetrics()
	noHistogram.HistogramTable = ""
	noHistogram.ExpHistogramTable = ""
	schemas := map[string]schema.Metrics{"default": schema.DefaultOTelMetrics(), "no_histogram_table": noHistogram}
	selectors := []string{
		`{__name__=~".*fleeting_provisioner_instances.*"}`,
		`{__name__!~"metric_.*", job="api"}`,
		`{__name__=~"fleeting.*", __name__!~".*total", job=~"a.*"}`,
	}
	for schemaName, s := range schemas {
		for endpoint, lower := range metadataLowerings {
			for _, sel := range selectors {
				t.Run(schemaName+"/"+endpoint+"/"+sel, func(t *testing.T) {
					expr, err := parser.NewParser(parser.Options{}).ParseExpr(sel)
					if err != nil {
						t.Fatal(err)
					}
					plan, err := lower(context.Background(), expr, s, start, end)
					if err != nil {
						t.Fatal(err)
					}
					filters := scanFilters(plan)
					if len(filters) == 0 {
						t.Fatalf("no Filter above a Scan in the plan")
					}
					for _, f := range filters {
						in := nameMembership(f.pred, s)
						if in == nil {
							t.Errorf("scan of %v has no MetricName membership: %#v", f.tables, f.pred)
							continue
						}
						got := resolutionTables(t, in.Subquery, s)
						if !slices.Equal(got, f.tables) {
							t.Errorf("scan of %v resolves names from %v", f.tables, got)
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
		}
	}
}

// TestMetadataLowering_ExactNameKeepsCandidateList pins that a pinned
// `__name__` selector keeps the flat candidate list it prunes by already.
func TestMetadataLowering_ExactNameKeepsCandidateList(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 7, 13, 53, 0, 0, time.UTC)
	s := schema.DefaultOTelMetrics()
	expr, err := parser.NewParser(parser.Options{}).ParseExpr(`{__name__="fleeting_provisioner_instances"}`)
	if err != nil {
		t.Fatal(err)
	}
	for endpoint, lower := range metadataLowerings {
		t.Run(endpoint, func(t *testing.T) {
			plan, err := lower(context.Background(), expr, s, start, start.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range scanFilters(plan) {
				if nameMembership(f.pred, s) != nil {
					t.Errorf("pinned name resolved through a subquery: %#v", f.pred)
				}
				found := false
				chplan.InspectExpr(f.pred, func(x chplan.Expr) bool {
					if in, ok := x.(*chplan.InList); ok && len(in.List) == len(format.PromLabelToOTelCandidates("fleeting_provisioner_instances")) {
						found = true
					}
					return !found
				})
				if !found {
					t.Errorf("scan of %v lacks the candidate list: %#v", f.tables, f.pred)
				}
			}
		})
	}
}

// onlyLabelRegex reports whether every regex e tests reads a label other
// than the metric name.
func onlyLabelRegex(e chplan.Expr, s schema.Metrics) bool {
	ok := true
	chplan.InspectExpr(e, func(x chplan.Expr) bool {
		if _, sub := x.(*chplan.InSubquery); sub {
			return false
		}
		b, isBinary := x.(*chplan.Binary)
		if !isBinary || (b.Op != chplan.OpMatch && b.Op != chplan.OpNotMatch) {
			return ok
		}
		chplan.InspectExpr(b.Left, func(y chplan.Expr) bool {
			if ref, isRef := y.(*chplan.ColumnRef); isRef && ref.Name == s.MetricNameColumn {
				ok = false
			}
			return ok
		})
		return ok
	})
	return ok
}

// TestHistogramBaseNameFilter pins the rows the histogram base
// classification reads: a bare name's own equality candidates, the stored
// names a regex accepts under some companion suffix resolved from the
// histogram table over the window, every row when a selector carries no
// positive regex, and nothing to read with no histogram table.
func TestHistogramBaseNameFilter(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 7, 13, 53, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	s := schema.DefaultOTelMetrics()
	regex := labels.MustNewMatcher(labels.MatchRegexp, "__name__", "fleeting_latency.*")
	negated := labels.MustNewMatcher(labels.MatchNotRegexp, "__name__", "fleeting.*")

	filter := HistogramBaseNameFilter([]string{"fleeting_latency_seconds"}, [][]*labels.Matcher{{regex, negated}}, s, start, end)
	or, ok := filter.(*chplan.Binary)
	if !ok || or.Op != chplan.OpOr {
		t.Fatalf("filter = %#v, want the bare name's term OR the regex's", filter)
	}
	list, ok := or.Left.(*chplan.InList)
	if !ok || len(list.List) != len(format.PromLabelToOTelCandidates("fleeting_latency_seconds")) {
		t.Errorf("bare name term = %#v, want its equality candidates", or.Left)
	}
	in, ok := or.Right.(*chplan.InSubquery)
	if !ok {
		t.Fatalf("regex term = %#v, want a name resolution", or.Right)
	}
	if got := resolutionTables(t, in.Subquery, s); !slices.Equal(got, []string{s.HistogramTable}) {
		t.Errorf("regex term resolves names from %v, want the histogram table", got)
	}
	read := map[string]bool{}
	chplan.InspectExpr(in.Subquery.(*chplan.Aggregate).Having, func(x chplan.Expr) bool {
		if lit, ok := x.(*chplan.InlineString); ok {
			read[lit.V] = true
		}
		return true
	})
	for _, suffix := range histogramSyntheticSuffixes(s) {
		if !read[suffix] {
			t.Errorf("regex term never reads the %q companion spelling", suffix)
		}
	}

	if got := HistogramBaseNameFilter(nil, [][]*labels.Matcher{{negated}}, s, start, end); got != nil {
		t.Errorf("a selector with no positive regex filters the rows: %#v", got)
	}
	noHistogram := s
	noHistogram.HistogramTable = ""
	if got := HistogramBaseNameFilter([]string{"x"}, nil, noHistogram, start, end); got != nil {
		t.Errorf("no histogram table, filter %#v", got)
	}
}
