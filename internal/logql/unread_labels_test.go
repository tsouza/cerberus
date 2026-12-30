package logql

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// formatWrites reports whether e writes a label of names over the labels map
// before it, as a `| label_format` of one of them does.
func formatWrites(e chplan.Expr, names ...string) bool {
	writes := false
	chplan.InspectExpr(e, func(e chplan.Expr) bool {
		if update, ok := e.(*chplan.FuncCall); ok && update.Fn == chplan.FnMapUpdate {
			chplan.InspectExpr(update.Args[1], func(set chplan.Expr) bool {
				if m, ok := set.(*chplan.FuncCall); ok && m.Fn == chplan.FnMap && len(m.Args) > 0 {
					name, ok := m.Args[0].(*chplan.LitString)
					writes = writes || ok && slices.Contains(names, name.V)
				}
				return true
			})
		}
		return !writes
	})
	return writes
}

// TestUnreadLabelFormatsAreNotComputed pins which `| label_format` stages a
// metric query keeps: those that write, or rename away, a label something reads.
// A kept stage is computed where a reader takes a label from its labels map; the
// others read what the format reads.
func TestUnreadLabelFormatsAreNotComputed(t *testing.T) {
	t.Parallel()
	const count = `count_over_time({job="j"} | logfmt`
	for query, want := range map[string]struct{ kept, computed int }{
		`sum by (n) (` + count + ` | label_format m=a | n!="3" [5m]))`:                                   {0, 0},
		`sum by (n) (` + count + ` | label_format m=a, k="{{.b}}" | logfmt | n!="3" [5m]))`:              {0, 0},
		`sum by (n) (` + count + ` | label_format m=a | label_format k=m | n!="3" [5m]))`:                {0, 0},
		`sum(` + count + ` | label_format m=a [5m]))`:                                                    {0, 0},
		`sum by (n) (` + count + ` | label_format m=a | drop b="1" | json x="y" [5m]))`:                  {0, 0},
		`sum by (n) (` + count + ` | label_format m=a | drop b="1" | json n="y" [5m]))`:                  {0, 0},
		`count_over_time({job="j"} | logfmt | label_format m=a [5m])`:                                    {1, 1},
		`count_over_time({job="j"} | logfmt | label_format m=a | regexp "(?P<x>.)" | x!="3" [5m])`:       {1, 1},
		`count_over_time({job="j"} | logfmt | label_format m=a | regexp "(?P<m>.)" | m!="3" [5m])`:       {1, 1},
		`count_over_time({job="j"} | logfmt | label_format m=a | regexp "(?P<a>.)" | a!="3" [5m])`:       {1, 1},
		`count_over_time({job="j"} | logfmt | label_format m=a | logfmt x="m" | x!="3" [5m])`:            {1, 1},
		`count_over_time({job="j"} | logfmt | label_format m=a | logfmt | n!="3" [5m])`:                  {1, 1},
		`max by (n) (` + count + ` | label_format m=a [5m]))`:                                            {1, 1},
		`sum without (n) (` + count + ` | label_format m=a [5m]))`:                                       {1, 1},
		`sum by (m) (` + count + ` | label_format m=a [5m]))`:                                            {1, 1},
		`sum by (m) (` + count + ` | label_format m=a | logfmt [5m]))`:                                   {1, 1},
		`sum by (a) (` + count + ` | label_format m=a [5m]))`:                                            {1, 0},
		`sum by (a) (` + count + ` | label_format m=a | logfmt [5m]))`:                                   {1, 1},
		`sum by (n) (` + count + ` | label_format m=a | m="1" [5m]))`:                                    {1, 1},
		`sum by (n) (` + count + ` | label_format m=a | logfmt | m="1" [5m]))`:                           {1, 1},
		`sum by (n) (` + count + ` | label_format m=a | logfmt | n!="1" or m>2 [5m]))`:                   {1, 1},
		`sum by (n) (` + count + ` | label_format m=a | logfmt | m>5ms [5m]))`:                           {1, 1},
		`sum by (n) (` + count + ` | label_format m=a | logfmt | m>5KB [5m]))`:                           {1, 1},
		`sum by (n) (` + count + ` | label_format m=a | logfmt | m=ip("10.0.0.0/8") [5m]))`:              {1, 1},
		`sum by (n) (` + count + ` | label_format m=a | label_format m=k | logfmt | m="1" [5m]))`:        {2, 2},
		`sum by (n) (` + count + ` | label_format m=a | logfmt | line_format "{{.m}}" |= "1" [5m]))`:     {1, 1},
		`sum by (k) (` + count + ` | label_format m=a | label_format k=m | logfmt [5m]))`:                {2, 2},
		`sum by (k) (` + count + ` | label_format m=a | label_format k="{{.m}}" | logfmt [5m]))`:         {2, 2},
		`sum by (n) (` + count + ` | label_format m=a | logfmt | drop m="1", n [5m]))`:                   {1, 0},
		`sum by (n) (` + count + ` | label_format m=a | logfmt | keep n, m="1" [5m]))`:                   {1, 1},
		`sum by (m_extracted) (` + count + ` | label_format m=a | logfmt [5m]))`:                         {1, 1},
		`sum by (m_extracted_extracted) (` + count + ` | label_format m=a | json [5m]))`:                 {1, 1},
		`sum by (a_extracted) (` + count + ` | label_format m=a | logfmt [5m]))`:                         {1, 1},
		`sum by (n) (` + count + ` | label_format m="{{ substr 1 .a .b }}" | logfmt | n!="3" [5m]))`:     {1, 1},
		`sum by (n) (` + count + ` | label_format m=detected_level | logfmt | n!="3" [5m]))`:             {1, 1},
		`sum by (n) (` + count + ` | label_format detected_level=a [5m]))`:                               {1, 0},
		`sum by (n) (` + count + ` | label_format m=__error__ | logfmt | n!="3" [5m]))`:                  {1, 1},
		`sum by (n) (sum_over_time({job="j"} | logfmt | label_format m=a | unwrap b [5m]))`:              {1, 1},
		`sum by (n) (count_over_time({job="j"} | label_format m=a | logfmt | n!="3" [5m]))`:              {1, 1},
		`{job="j"} | logfmt | label_format m=a`:                                                          {1, 1},
		`variants(sum by (n) (` + count + ` | label_format m=a | logfmt [5m]))) of (` + `{job="j"}[5m])`: {1, 1},
	} {
		t.Run(query, func(t *testing.T) {
			t.Parallel()
			if kept := keptFormats(t, query); kept != want.kept {
				t.Errorf("the lowering keeps %d of the label_format stages, want %d", kept, want.kept)
			}
			// The labels maps a label_format writes, but for the identity of the
			// series, which adds the level to one.
			identity := schema.DefaultOTelLogs().ResourceAttributesColumn
			got := map[string]bool{}
			chplan.Walk(logPlan(t, query, LowerOpts{LogLineLimit: 100}), func(n chplan.Node) bool {
				if p, ok := n.(*chplan.Project); ok {
					for _, column := range p.Projections {
						if column.Alias != "" && column.Alias != identity && formatWrites(column.Expr, "m", "k", DetectedLevelLabel) {
							got[column.Alias] = true
						}
					}
				}
				return true
			})
			if len(got) != want.computed {
				t.Errorf("the plan computes %d of the label_format stages, want %d", len(got), want.computed)
			}
		})
	}
}

// keptFormats is how many `| label_format` stages of query
// [withoutUnreadFormats] leaves.
func keptFormats(t *testing.T, query string) int {
	t.Helper()
	expr, err := syntax.ParseExpr(query)
	if err != nil {
		t.Fatalf("parse %s: %v", query, err)
	}
	lc, s := lowerCtx{}, schema.DefaultOTelLogs()
	var read labelNames
	var pipeline syntax.LogSelectorExpr
	switch e := expr.(type) {
	case syntax.LogSelectorExpr:
		pipeline = e
	case *syntax.MultiVariantExpr:
		lc.variantArm = true
		expr, _ = e.Variants()[0].(syntax.Expr)
	}
	if by, ok := expr.(*syntax.VectorAggregationExpr); ok {
		lc.OuterByLabels, lc.enclosing = by.Grouping.Groups, by
		expr, _ = by.Left.(syntax.Expr)
	}
	if e, ok := expr.(*syntax.RangeAggregationExpr); ok {
		read, pipeline = labelsReadAfterPipeline(e, lc), e.Left.Left
	}
	p, ok := pipeline.(*syntax.PipelineExpr)
	if !ok {
		t.Fatalf("%s has no pipeline", query)
	}
	formats := 0
	for _, stage := range withoutUnreadFormats(reorderLineFilters(p.MultiStages), read, s, lc) {
		if _, ok := stage.(*syntax.LabelFmtExpr); ok {
			formats++
		}
	}
	return formats
}

// TestLogQueryFiltersWithoutUnreadLabelFormats pins that a log query computes
// a `| label_format` no filter reads above the limit alone, for the rows it
// returns, and one a filter reads below it too.
func TestLogQueryFiltersWithoutUnreadLabelFormats(t *testing.T) {
	t.Parallel()
	for query, want := range map[string]struct{ below, above int }{
		`{job="j"} | logfmt | label_format m=a | regexp "n=(?P<n>.)" | n!="3"`:                    {0, 1},
		`{job="j"} | logfmt | label_format m=a | json x="n" | x!="3"`:                             {0, 1},
		`{job="j"} | logfmt | label_format m=a | n!="3" | label_format k=b | n!="4"`:              {0, 2},
		`{job="j"} | logfmt | label_format m=a | label_format k=b | regexp "m=(?P<m>.)" | m!="3"`: {1, 2},
		`{job="j"} | logfmt | label_format m=a | logfmt | n!="3"`:                                 {0, 1},
		`{job="j"} | logfmt | label_format m=a | n>3 | line_format "{{.m}}" | __error__=""`:       {1, 1},
		`{job="j"} | logfmt | label_format m=a`:                                                   {0, 1},
	} {
		t.Run(query, func(t *testing.T) {
			t.Parallel()
			below, above := map[string]bool{}, map[string]bool{}
			side := above
			for n := logPlan(t, query, LowerOpts{}); n != nil; n = inputOf(n) {
				switch p := n.(type) {
				case *chplan.Limit:
					side = below
				case *chplan.Project:
					for _, column := range p.Projections {
						if formatWrites(column.Expr, "m", "k") {
							side[column.Alias] = true
						}
					}
				}
			}
			if len(below) != want.below || len(above) != want.above {
				t.Errorf("the plan computes %d of the label_format stages below the limit and %d above, want %d and %d", len(below), len(above), want.below, want.above)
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
	const parsed = ` | line_format "{{.msg}}" | regexp "n=(?P<n>.)" | n>3 | __error__=""`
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
