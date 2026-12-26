package logql

import (
	"context"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// seriesIdentitySQL is the series identity query, a range aggregation,
// projects under the enclosing context lc, as it is emitted.
func seriesIdentitySQL(t *testing.T, query string, lc lowerCtx) string {
	t.Helper()
	expr, err := syntax.ParseExpr(query)
	if err != nil {
		t.Fatalf("parse %s: %v", query, err)
	}
	s := schema.DefaultOTelLogs()
	plan, err := lowerRangeAggregation(expr.(*syntax.RangeAggregationExpr), s, lc)
	if err != nil {
		t.Fatalf("lower %s: %v", query, err)
	}
	return emittedColumn(t, plan.(*chplan.RangeWindow).Input, s.ResourceAttributesColumn)
}

// TestSeriesIdentity_NoOuterByLeavesTheMergedLabels pins that a parser
// stage's merged labels map is read only for an outer-by key that resolves
// in it: without one, the series identity reads the raw columns.
func TestSeriesIdentity_NoOuterByLeavesTheMergedLabels(t *testing.T) {
	t.Parallel()
	got := seriesIdentitySQL(t, `count_over_time({app="api"} | json [5m])`, lowerCtx{})
	if strings.Contains(got, pipelineLabelsAlias(0)) || !strings.Contains(got, "`ResourceAttributes`") {
		t.Errorf("the identity is %s, want the raw stream labels alone", got)
	}
}

// TestSeriesIdentity_OuterByReadsTheMergedLabels pins the positive half: an
// outer-by key over a parser stage resolves in the stage's labels column.
func TestSeriesIdentity_OuterByReadsTheMergedLabels(t *testing.T) {
	t.Parallel()
	got := seriesIdentitySQL(t, `count_over_time({app="api"} | json [5m])`, lowerCtx{OuterByLabels: []string{"category"}})
	if want := "`" + pipelineLabelsAlias(0) + "`['category']"; !strings.Contains(got, want) {
		t.Errorf("the identity is %s, want it to read %s", got, want)
	}
}

// TestSeriesIdentity_OuterByWithoutAStageReadsTheRawColumns pins that with
// no stage the labels map is the raw ResourceAttributes column, not a merged
// one ([hasParserMergedLabels]): an outer-by key reads the structured
// metadata first and the stream labels where that has no such key. A merged
// map answers first instead.
func TestSeriesIdentity_OuterByWithoutAStageReadsTheRawColumns(t *testing.T) {
	t.Parallel()
	got := seriesIdentitySQL(t, `count_over_time({app="api"} [5m])`, lowerCtx{OuterByLabels: []string{"category"}})
	if want := "'category', if(mapContains(`LogAttributes`, 'category'), `LogAttributes`['category'], `ResourceAttributes`['category'])"; !strings.Contains(got, want) {
		t.Errorf("the identity is %s, want it to hold %s", got, want)
	}
}

// TestProjectSamples_UnpackReplacesTheLineWithTheUnpackedEntry pins that
// the wire-path Sample reshape projects `| unpack`'s rewritten line
// rather than the raw body column.
//
// Kills the CONDITIONALS_NEGATION on the `err == nil` guarding the
// [PipelineLineExpr] rewrite: negated, the rewrite is discarded on every
// success and callers get the packed JSON payload as the log line, under
// labels that describe its contents.
func TestProjectSamples_UnpackReplacesTheLineWithTheUnpackedEntry(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelLogs()
	l := &Lang{Schema: s}

	plan, meta, err := l.Parse(context.Background(), `{app="api"} | unpack`)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	projected, err := l.ProjectSamples(plan, meta)
	if err != nil {
		t.Fatalf("ProjectSamples: %v", err)
	}
	p, ok := projected.(*chplan.Project)
	if !ok {
		t.Fatalf("ProjectSamples returned %T, want *chplan.Project", projected)
	}

	var line chplan.Expr
	for _, proj := range p.Projections {
		if proj.Alias == LogLineColumn {
			line = proj.Expr
		}
	}
	if line == nil {
		t.Fatalf("no projection aliased %q in %#v", LogLineColumn, p.Projections)
	}
	if ref, ok := line.(*chplan.ColumnRef); ok && ref.Name == s.BodyColumn {
		t.Fatalf("`| unpack` projected the raw %q column as the log line; the unpacked `_entry` member "+
			"is the line, and the body still holds the packed payload", s.BodyColumn)
	}
}
