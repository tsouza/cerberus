package logql

import (
	"cmp"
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
		`sum(min_over_time` + unwrap + `)`:                                                hash(""),
		`sum(first_over_time` + unwrap + `)`:                                              hash(""),
		`sum(last_over_time` + unwrap + `)`:                                               hash(""),
		`sum(stddev_over_time` + unwrap + `)`:                                             hash(""),
		`sum(stdvar_over_time` + unwrap + `)`:                                             hash(""),
		`sum(quantile_over_time(0.5, ` + strings.Trim(unwrap, "()") + `))`:                hash(""),
		`sum(rate_counter` + unwrap + `)`:                                                 hash(""),
		`sum(rate` + unwrap + `)`:                                                         labels(""),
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

// TestVariantArmsKeepTheirSeriesAlike pins that a sum of `variants(...)` keeps
// its series apart where that lets it share one window with the other arms, and
// merges them beside an arm it shares none with.
func TestVariantArmsKeepTheirSeriesAlike(t *testing.T) {
	t.Parallel()
	const count, bytes = `count_over_time({TraceId=~"a.+"}[5m])`, `bytes_over_time({TraceId=~"a.+"}[5m])`
	const unwrap = `({TraceId=~"a.+"} | logfmt | unwrap n [5m])`
	merged, split, whole := seriesKey{}, seriesKey{hashed: true}, seriesKey{labels: "TraceId"}
	for arms, want := range map[string][]seriesKey{
		`sum(` + count + `), sum(` + bytes + `)`:                                       {merged},
		`sum(sum_over_time` + unwrap + `), sum(avg_over_time` + unwrap + `)`:           {split},
		`sum(avg_over_time` + unwrap + `), sum(sum_over_time` + unwrap + `)`:           {split},
		`sum(` + count + `), ` + count:                                                 {merged, whole},
		`sum(` + count + `), max(` + count + `)`:                                       {merged, split},
		`max(` + count + `), sum(` + count + `)`:                                       {split, merged},
		`sum(sum_over_time` + unwrap + `), sum by (job) (avg_over_time` + unwrap + `)`: {merged, {hashed: true, labels: "job"}},
		`sum(` + count + `), sum(` + bytes + `), max(` + count + `)`:                   {merged, merged, split},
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
	// A hash of fewer bits would merge series by chance.
	if !strings.HasPrefix(emittedSQL(t, hash), "sipHash128(") {
		t.Errorf("the hash is %s, want a sipHash128", emittedSQL(t, hash))
	}
	if columns[resource] != nil {
		t.Error("the key holds a labels map beside the hash")
	}
	var grouped []string
	for i, key := range w.GroupBy[1:] {
		column := key.(*chplan.ColumnRef).Name
		if column != groupedLabelColumn(i) {
			t.Errorf("the window groups by %s, want %s", column, groupedLabelColumn(i))
		}
		name := ""
		chplan.InspectExpr(columns[column], func(e chplan.Expr) bool {
			switch v := e.(type) {
			case *chplan.ColumnRef:
				if v.Name != seriesLabelsAlias {
					t.Errorf("the grouped label %s reads the column %s, want the labels of the series", column, v.Name)
				}
			case *chplan.LitString:
				name = cmp.Or(name, v.V)
			}
			return true
		})
		grouped = append(grouped, name)
	}
	held = strings.Join(grouped, ",")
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

// TestErrorSampleHoldsGroupedLabelsByName pins that the labels a hashed series
// key takes of an error sample hold each grouped label under its own name, as
// those of every other sample do: the key looks a label up by that name alone,
// and the sample's stream can have stored it under a dotted one.
func TestErrorSampleHoldsGroupedLabelsByName(t *testing.T) {
	plan := logPlan(t, `max by (k8s_pod_name) (max_over_time({TraceId=~"a.+"} | logfmt | unwrap duration(d) [5m]))`, LowerOpts{})
	names := func(e chplan.Expr) (found bool) {
		chplan.InspectExpr(e, func(e chplan.Expr) bool {
			if m, ok := e.(*chplan.FuncCall); ok && m.Fn == chplan.FnMap {
				for i := 0; i < len(m.Args); i += 2 {
					name, ok := m.Args[i].(*chplan.LitString)
					found = found || ok && name.V == "k8s_pod_name"
				}
			}
			return true
		})
		return found
	}
	branches := 0
	chplan.Walk(plan, func(n chplan.Node) bool {
		p, ok := n.(*chplan.Project)
		if !ok {
			return true
		}
		for _, column := range p.Projections {
			if column.Alias != seriesLabelsAlias {
				continue
			}
			chplan.InspectExpr(column.Expr, func(e chplan.Expr) bool {
				bypass, ok := e.(*chplan.FuncCall)
				if !ok || bypass.Fn != chplan.FnIf || !strings.Contains(emittedSQL(t, bypass.Args[0]), "__error__") {
					return true
				}
				for i, labels := range bypass.Args[1:] {
					branches++
					if !names(labels) {
						t.Errorf("branch %d of the labels does not hold k8s_pod_name", i)
					}
				}
				return false
			})
		}
		return true
	})
	if branches != 2 {
		t.Fatalf("found %d branches, want an error sample's labels and any other's", branches)
	}
}
