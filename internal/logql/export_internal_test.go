package logql

import (
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// pipelineLabelsForTest lowers expr's pipeline stage by stage with every
// value inline, and returns the labels map the last stage leaves.
func pipelineLabelsForTest(t *testing.T, expr syntax.Expr, s schema.Logs) chplan.Expr {
	t.Helper()
	return pipelineRowForTest(t, expr, s).labels
}

// storedRowForTest is the row of a query without a pipeline whose selector
// matched no label through a top-level column.
func storedRowForTest(s schema.Logs) pipelineRow {
	row := newPipelineRow(s, nil, detectedLevelSourceExpr(s), detectedLevelExpr(s))
	row.line = &chplan.ColumnRef{Name: s.BodyColumn}
	return row
}

// rowWithLabels is the stored row with labels in place of its labels map, as
// a stage that wrote no synthetic label leaves it.
func rowWithLabels(s schema.Logs, labels chplan.Expr) pipelineRow {
	row := storedRowForTest(s)
	row.labels = labels
	return row
}

// pipelineRowForTest lowers expr's pipeline stage by stage with every value
// inline, and returns the row the last stage leaves. A selector without a
// pipeline leaves the stored row.
func pipelineRowForTest(t *testing.T, expr syntax.Expr, s schema.Logs) pipelineRow {
	t.Helper()
	var pipe *syntax.PipelineExpr
	switch e := expr.(type) {
	case *syntax.PipelineExpr:
		pipe = e
	case *syntax.RangeAggregationExpr:
		pipe, _ = e.Left.Left.(*syntax.PipelineExpr)
	}
	if _, ok := expr.(*syntax.MatchersExpr); ok {
		return storedRowForTest(s)
	}
	if pipe == nil {
		t.Fatalf("%s has no pipeline", expr)
	}
	row := storedRowForTest(s)
	inline := func(_ string, e chplan.Expr) chplan.Expr { return e }
	for _, st := range pipe.MultiStages {
		out, err := lowerStage(st, row, lowerCtx{}, inline, func() defineFunc { return inlineDefine })
		if err != nil {
			t.Fatalf("lower %s: %v", st, err)
		}
		if out.labels != nil {
			row.labels = out.labels
		}
		if out.line != nil {
			row.line = out.line
		}
		if out.synthetic != nil {
			row.synthetic = *out.synthetic
		}
	}
	return row
}
