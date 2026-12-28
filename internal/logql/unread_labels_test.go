package logql

import (
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

// TestUnreadLabelFormatsAreNotComputed pins which `| label_format` stages a
// metric query computes: those that write, or rename away, a label something
// reads.
func TestUnreadLabelFormatsAreNotComputed(t *testing.T) {
	t.Parallel()
	const count = `count_over_time({job="j"} | logfmt`
	for query, formats := range map[string]int{
		`sum by (n) (` + count + ` | label_format m=a | n!="3" [5m]))`:                          0,
		`sum by (n) (` + count + ` | label_format m=a, k="{{.b}}" | logfmt | n!="3" [5m]))`:     0,
		`sum by (n) (` + count + ` | label_format m=a | label_format k=m | n!="3" [5m]))`:       0,
		`sum(` + count + ` | label_format m=a [5m]))`:                                           0,
		`sum by (n) (` + count + ` | label_format m=a | drop b="1" | json x="y" [5m]))`:         0,
		`sum by (m) (` + count + ` | label_format m=a [5m]))`:                                   1,
		`sum by (a) (` + count + ` | label_format m=a [5m]))`:                                   1,
		`sum by (n) (` + count + ` | label_format m=a | m="1" [5m]))`:                           1,
		`sum by (n) (` + count + ` | label_format m=a | n!="1" or m>2 [5m]))`:                   1,
		`sum by (n) (` + count + ` | label_format m=a | line_format "{{.m}}" |= "1" [5m]))`:     1,
		`sum by (k) (` + count + ` | label_format m=a | label_format k=m [5m]))`:                2,
		`sum by (k) (` + count + ` | label_format m=a | label_format k="{{.m}}" [5m]))`:         2,
		`sum by (n) (` + count + ` | label_format m=a | drop m="1", n [5m]))`:                   1,
		`sum by (n) (` + count + ` | label_format m=a | keep n, m="1" [5m]))`:                   1,
		`sum by (m_extracted) (` + count + ` | label_format m=a | logfmt [5m]))`:                1,
		`sum by (m_extracted_extracted) (` + count + ` | label_format m=a | json [5m]))`:        1,
		`sum by (a_extracted) (` + count + ` | label_format m=a | logfmt [5m]))`:                1,
		`sum by (n) (` + count + ` | label_format m="{{ substr 1 .a .b }}" [5m]))`:              1,
		`sum by (n) (` + count + ` | label_format m=detected_level [5m]))`:                      1,
		`sum by (n) (` + count + ` | label_format detected_level=a [5m]))`:                      1,
		`sum by (n) (` + count + ` | label_format m=__error__ [5m]))`:                           1,
		`sum by (n) (sum_over_time({job="j"} | logfmt | label_format m=a | unwrap b [5m]))`:     1,
		`count_over_time({job="j"} | logfmt | label_format m=a [5m])`:                           0,
		`sum by (n) (count_over_time({job="j"} | label_format m=a | logfmt | n!="3" [5m]))`:     1,
		`{job="j"} | logfmt | label_format m=a`:                                                 1,
		`variants(sum by (n) (` + count + ` | label_format m=a [5m]))) of (` + `{job="j"}[5m])`: 1,
	} {
		t.Run(query, func(t *testing.T) {
			t.Parallel()
			// The labels maps a label_format writes.
			got := map[string]bool{}
			chplan.Walk(logPlan(t, query, LowerOpts{LogLineLimit: 100}), func(n chplan.Node) bool {
				p, ok := n.(*chplan.Project)
				if !ok {
					return true
				}
				for _, column := range p.Projections {
					chplan.InspectExpr(column.Expr, func(e chplan.Expr) bool {
						if call, ok := e.(*chplan.FuncCall); ok && call.Fn == chplan.FnMapUpdate && column.Alias != "" {
							got[column.Alias] = true
						}
						return true
					})
				}
				return true
			})
			if len(got) != formats {
				t.Errorf("the plan computes %d of the label_format stages, want %d", len(got), formats)
			}
		})
	}
}

// TestLogQueryFiltersWithoutUnreadLabelFormats pins that a log query computes
// a `| label_format` no filter reads above the limit alone, for the rows it
// returns, and one a filter reads below it too.
func TestLogQueryFiltersWithoutUnreadLabelFormats(t *testing.T) {
	t.Parallel()
	for query, want := range map[string]struct{ below, above int }{
		`{job="j"} | logfmt | label_format m=a | logfmt | n!="3"`:                           {0, 1},
		`{job="j"} | logfmt | label_format m=a | n!="3" | label_format k=b | n!="4"`:        {0, 2},
		`{job="j"} | logfmt | label_format m=a | label_format k=b | logfmt | m!="3"`:        {1, 2},
		`{job="j"} | logfmt | label_format m=a | n>3 | line_format "{{.m}}" | __error__=""`: {1, 1},
		`{job="j"} | logfmt | label_format m=a`:                                             {0, 1},
	} {
		t.Run(query, func(t *testing.T) {
			t.Parallel()
			var below, above int
			limited := false
			for n := logPlan(t, query, LowerOpts{}); n != nil; n = inputOf(n) {
				if _, ok := n.(*chplan.Limit); ok {
					limited = true
				}
				p, ok := n.(*chplan.Project)
				if !ok {
					continue
				}
				for _, column := range p.Projections {
					chplan.InspectExpr(column.Expr, func(e chplan.Expr) bool {
						if call, ok := e.(*chplan.FuncCall); !ok || call.Fn != chplan.FnMapUpdate {
							return true
						}
						if limited {
							below++
						} else {
							above++
						}
						return false
					})
				}
			}
			if below != want.below || above != want.above {
				t.Errorf("the plan computes %d of the label_format stages below the limit and %d above, want %d and %d", below, above, want.below, want.above)
			}
		})
	}
}
