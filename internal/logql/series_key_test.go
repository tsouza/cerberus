package logql

import (
	"slices"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestSeriesKeyFollowsWhatTheAggregationReads pins the key a range aggregation
// keeps its series under, by the vector aggregation around it: whether the key
// holds the labels or their hash ([hashedSeriesKey]), and which of the matched
// labels TraceId and SpanId are among the labels it holds.
func TestSeriesKeyFollowsWhatTheAggregationReads(t *testing.T) {
	t.Parallel()
	const (
		traces = `({TraceId=~"a.+"} [5m])`
		unwrap = `({TraceId=~"a.+"} | logfmt | unwrap n [5m])`
	)
	labels := func(matched string) seriesKey { return seriesKey{labels: matched} }
	hash := func(matched string) seriesKey { return seriesKey{hashed: true, labels: matched} }
	for query, want := range map[string]seriesKey{
		// Series add up, so only a label the sum groups by is of the key.
		`sum(count_over_time` + traces + `)`:                                    labels(""),
		`sum(rate` + traces + `)`:                                               labels(""),
		`sum(bytes_over_time` + traces + `)`:                                    labels(""),
		`sum(bytes_rate` + traces + `)`:                                         labels(""),
		`sum(sum_over_time` + unwrap + `)`:                                      labels(""),
		`sum by (job) (count_over_time` + traces + `)`:                          labels(""),
		`sum by (TraceId) (count_over_time` + traces + `)`:                      labels("TraceId"),
		`sum without (TraceId) (count_over_time` + traces + `)`:                 labels(""),
		`sum without (job) (count_over_time` + traces + `)`:                     labels("TraceId"),
		`max(sum(count_over_time` + traces + `))`:                               labels(""),
		`sum by (SpanId) (count_over_time({TraceId=~"a.+",SpanId=~"b.+"}[5m]))`: labels("SpanId"),

		// The aggregation needs the series apart and answers its groups.
		`sum(avg_over_time` + unwrap + `)`:                                                hash(""),
		`sum(max_over_time` + unwrap + `)`:                                                hash(""),
		`avg(count_over_time` + traces + `)`:                                              hash(""),
		`min(count_over_time` + traces + `)`:                                              hash(""),
		`max(count_over_time` + traces + `)`:                                              hash(""),
		`count(count_over_time` + traces + `)`:                                            hash(""),
		`stddev(count_over_time` + traces + `)`:                                           hash(""),
		`stdvar(count_over_time` + traces + `)`:                                           hash(""),
		`max(max_over_time` + unwrap + `)`:                                                hash(""),
		`max by (job) (count_over_time` + traces + `)`:                                    hash("job"),
		`max by (TraceId) (count_over_time` + traces + `)`:                                hash("TraceId"),
		`max by (service_name, level) (count_over_time` + traces + `)`:                    hash("service_name,detected_level"),
		`max(count_over_time({TraceId=~"a.+", service_name="x"}[5m]))`:                    hash(""),
		`max by (SeverityText) (count_over_time({TraceId=~"a.+"}[5m]))`:                   hash("SeverityText"),
		`max by (job) (avg_over_time` + unwrap + ` without (msg))`:                        hash("job"),
		`max(count_over_time({TraceId="abc"}[5m]))`:                                       labels("TraceId"),
		`max(count_over_time({job="api"}[5m]))`:                                           labels(""),
		`max without (job) (count_over_time` + traces + `)`:                               labels("TraceId"),
		`topk(2, count_over_time` + traces + `)`:                                          labels("TraceId"),
		`bottomk(2, count_over_time` + traces + `)`:                                       labels("TraceId"),
		`approx_topk(2, count_over_time` + traces + `)`:                                   labels("TraceId"),
		`sort(count_over_time` + traces + `)`:                                             labels("TraceId"),
		`sort_desc(count_over_time` + traces + `)`:                                        labels("TraceId"),
		`count_over_time` + traces:                                                        labels("TraceId"),
		`sum(count_over_time` + traces + ` * 2)`:                                          labels("TraceId"),
		`sum(label_replace(count_over_time` + traces + `, "x", "$1", "TraceId", "(.*)"))`: labels("TraceId"),
	} {
		t.Run(query, func(t *testing.T) {
			t.Parallel()
			if got := seriesKeysOf(t, query); !slices.Equal(got, []seriesKey{want}) {
				t.Errorf("the series key is %+v, want %+v", got, want)
			}
		})
	}
}

// TestVariantArmsKeepTheirSeriesAlike pins that a sum beside another vector
// aggregation of `variants(...)` keeps its series as that one does, so that the
// two share one window, and that a sum beside a range aggregation, which it
// shares none with, merges them.
func TestVariantArmsKeepTheirSeriesAlike(t *testing.T) {
	t.Parallel()
	const count, bytes = `count_over_time({TraceId=~"a.+"}[5m])`, `bytes_over_time({TraceId=~"a.+"}[5m])`
	const unwrap = `({TraceId=~"a.+"} | logfmt | unwrap n [5m])`
	merged, split, whole := seriesKey{}, seriesKey{hashed: true}, seriesKey{labels: "TraceId"}
	for arms, want := range map[string][]seriesKey{
		`sum(` + count + `), sum(` + bytes + `)`:                             {merged},
		`sum(sum_over_time` + unwrap + `), sum(avg_over_time` + unwrap + `)`: {split},
		`sum(avg_over_time` + unwrap + `), sum(sum_over_time` + unwrap + `)`: {split},
		`sum(` + count + `), ` + count:                                       {merged, whole},
	} {
		t.Run(arms, func(t *testing.T) {
			t.Parallel()
			if got := seriesKeysOf(t, `variants(`+arms+`) of ({TraceId=~"a.+"}[5m])`); !slices.Equal(got, want) {
				t.Errorf("the series keys are %+v, want %+v", got, want)
			}
		})
	}
}

// seriesKey is what a range aggregation keeps a series under ([seriesKeyOf]).
type seriesKey struct {
	hashed bool
	labels string
}

// seriesKeysOf is the key of each range window of query's plan.
func seriesKeysOf(t *testing.T, query string) []seriesKey {
	t.Helper()
	var out []seriesKey
	chplan.Walk(logPlan(t, query, LowerOpts{}), func(n chplan.Node) bool {
		if w, ok := n.(*chplan.RangeWindow); ok {
			hashed, held := seriesKeyOf(t, w)
			out = append(out, seriesKey{hashed, held})
		}
		return true
	})
	return out
}

// seriesKeyOf is whether w keys its series on a hash of their labels, and the
// labels its key holds: with a hash, those beside it, and otherwise TraceId and
// SpanId where they are among them. A hash must be of the TraceId too.
func seriesKeyOf(t *testing.T, w *chplan.RangeWindow) (hashed bool, held string) {
	t.Helper()
	resource := schema.DefaultOTelLogs().ResourceAttributesColumn
	columns := map[string]chplan.Expr{}
	for _, p := range w.Input.(*chplan.Project).Projections {
		columns[p.Alias] = p.Expr
	}
	var entries []string
	var inspect func(e chplan.Expr)
	inspect = func(e chplan.Expr) {
		chplan.InspectExpr(e, func(e chplan.Expr) bool {
			if v, ok := e.(*chplan.FuncCall); ok {
				if v.Fn == chplan.FnIf && strings.Contains(emittedSQL(t, v.Args[0]), "'__error__'") {
					// A sample with an error is answered under all its labels.
					inspect(v.Args[2])
					return false
				}
				for i := 0; v.Fn == chplan.FnMap && i < len(v.Args); i += 2 {
					if name := v.Args[i].(*chplan.LitString).V; name == "TraceId" || name == "SpanId" {
						entries = append(entries, name)
					}
				}
			}
			return true
		})
	}
	hash := columns[seriesHashAlias]
	if hash == nil {
		if len(w.GroupBy) != 1 || w.GroupBy[0].(*chplan.ColumnRef).Name != resource {
			t.Errorf("the window groups by %v, want the labels", w.GroupBy)
		}
		inspect(columns[resource])
		return false, strings.Join(entries, ",")
	}
	if w.GroupBy[0].(*chplan.ColumnRef).Name != seriesHashAlias {
		t.Errorf("the window groups by %v first, want the hash", w.GroupBy[0])
	}
	if grouped := columns[resource]; grouped != nil {
		if len(w.GroupBy) != 2 || w.GroupBy[1].(*chplan.ColumnRef).Name != resource {
			t.Errorf("the window groups by %v, want the hash and the grouped labels", w.GroupBy)
		}
		var names []string
		for i, arg := range grouped.(*chplan.FuncCall).Args {
			if i%2 == 0 {
				names = append(names, arg.(*chplan.LitString).V)
			}
		}
		held = strings.Join(names, ",")
		chplan.InspectExpr(grouped, func(e chplan.Expr) bool {
			if c, ok := e.(*chplan.ColumnRef); ok && c.Name != seriesLabelsAlias {
				t.Errorf("the grouped labels read the column %s, want the labels of the series", c.Name)
			}
			return true
		})
		if held == "" {
			t.Error("the key has a column of grouped labels and none in it")
		}
	}
	chplan.Walk(w.Input, func(n chplan.Node) bool {
		if p, ok := n.(*chplan.Project); ok {
			for _, projection := range p.Projections {
				inspect(projection.Expr)
			}
		}
		return true
	})
	if !slices.Contains(entries, "TraceId") {
		t.Error("the hash leaves out the matched TraceId")
	}
	return true, held
}
