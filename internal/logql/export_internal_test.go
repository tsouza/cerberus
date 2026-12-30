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
	var pipe *syntax.PipelineExpr
	switch e := expr.(type) {
	case *syntax.PipelineExpr:
		pipe = e
	case *syntax.RangeAggregationExpr:
		pipe, _ = e.Left.Left.(*syntax.PipelineExpr)
	}
	if pipe == nil {
		t.Fatalf("%s has no pipeline", expr)
	}
	row := newPipelineRow(s)
	inline := func(_ string, e chplan.Expr) chplan.Expr { return e }
	for _, st := range pipe.MultiStages {
		out, err := lowerStage(st, row, lowerCtx{}, inline)
		if err != nil {
			t.Fatalf("lower %s: %v", st, err)
		}
		if out.labels != nil {
			row.labels = out.labels
		}
		if out.line != nil {
			row.line = out.line
		}
	}
	return row.labels
}

// levelAfterPipeline is what [levelState.derived] leaves of level after the
// stages of sel.
func levelAfterPipeline(t *testing.T, sel syntax.Expr, level chplan.Expr) chplan.Expr {
	t.Helper()
	pipe, ok := sel.(*syntax.PipelineExpr)
	if !ok {
		return levelState{}.derived(level, schema.DefaultOTelLogs())
	}
	row, err := lowerPipelineStages(pipe, schema.DefaultOTelLogs(), lowerCtx{row: filterRow{level: level}}, newRowLayers(&chplan.Scan{}))
	if err != nil {
		t.Fatalf("lower %s: %v", sel, err)
	}
	return row.level.derived(level, schema.DefaultOTelLogs())
}
