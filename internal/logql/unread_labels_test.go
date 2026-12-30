package logql

import (
	"errors"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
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
		`sum by (n) (` + count + ` | label_format m=a | m>5ms [5m]))`:                           1,
		`sum by (n) (` + count + ` | label_format m=a | m>5KB [5m]))`:                           1,
		`sum by (n) (` + count + ` | label_format m=a | m=ip("10.0.0.0/8") [5m]))`:              1,
		`sum by (n) (` + count + ` | label_format m=a | label_format m=k | m="1" [5m]))`:        2,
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

// TestUnreadInvalidLabelFormatIsRefused pins that a `| label_format` nothing
// reads is refused like any other when it writes a label twice.
func TestUnreadInvalidLabelFormatIsRefused(t *testing.T) {
	t.Parallel()
	for _, query := range []string{
		`sum by (n) (count_over_time({job="j"} | logfmt | label_format m1=a, m1=b | n!="3" [5m]))`,
		`{job="j"} | logfmt | label_format m1=a, m1=b | n!="3"`,
	} {
		expr, err := syntax.ParseExpr(query)
		if err != nil {
			t.Fatalf("parse %s: %v", query, err)
		}
		end := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if _, err := LowerAtRangeOpts(t.Context(), expr, schema.DefaultOTelLogs(), end.Add(-time.Minute), end, 0, LowerOpts{LogLineLimit: 100}); !errors.As(err, new(*TemplateError)) {
			t.Errorf("%s: lowers with error %v, want a TemplateError, which the API answers with a 400", query, err)
		}
	}
}

// TestFiltersKeepTheirOwnValuesBesideReturned pins that a stack hoisted with
// the layers of another above its limit ([rowLayers.returned]) expands its
// filters' conditions with its own values: both number their aliases from
// their first stage, so one alias can define a value in each.
func TestFiltersKeepTheirOwnValuesBesideReturned(t *testing.T) {
	t.Parallel()
	own, others := &chplan.LitString{V: "own"}, &chplan.LitString{V: "other"}
	other := newRowLayers(&chplan.Scan{Table: "otel_logs"})
	other.define("_value", others)
	rows := newRowLayers(&chplan.Scan{Table: "otel_logs"})
	rows.filter(&chplan.Binary{Op: chplan.OpEq, Left: rows.define("_value", own), Right: &chplan.LitString{V: "y"}})
	rows.returned = other.layers
	rows.hoist(nil, &chplan.OrderBy{}, &chplan.Limit{Count: 1})
	if got := rows.values(nil).defs["_value"]; !got.Equal(own) {
		t.Errorf("the filters expand the value to %#v, want their own %#v", got, own)
	}
}

// TestLogFiltersNestWithTheirPipeline pins that a log query nests the stages
// its filters read whenever it would with the renames only the returned rows
// read, whose layers ClickHouse plans in the same statement, and leaves them
// as layers when it would not.
func TestLogFiltersNestWithTheirPipeline(t *testing.T) {
	t.Parallel()
	const parsed = ` | line_format "{{.msg}}" | logfmt | n!="3"`
	for query, nested := range map[string]bool{
		`{job="j"} | json | label_format m1=a | label_format m2=a | label_format m3=a` + parsed: true,
		`{job="j"} | json` + parsed:                       false,
		`{job="j"} | logfmt | label_format m1=a | n!="3"`: false,
	} {
		if got := nestsStages(logPlan(t, query, LowerOpts{})); got != nested {
			t.Errorf("%s: nests the stages %t, want %t", query, got, nested)
		}
	}
}
