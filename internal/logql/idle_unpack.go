package logql

import (
	"slices"

	"github.com/prometheus/prometheus/model/labels"

	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// sumsAllSeries reports whether e is a `sum` that names no label to group by,
// so that the samples it adds up need none.
func sumsAllSeries(e *syntax.VectorAggregationExpr) bool {
	return e.Operation == syntax.OpTypeSum && (e.Grouping == nil || !e.Grouping.Without && len(e.Grouping.Groups) == 0)
}

// withoutIdleUnpack returns e, whose samples need no label, without its
// `| unpack` stages when nothing in e reads a label either. The reference runs
// no parser in such a query (pkg/logql/log/parser_hints.go::NewParserHint), and
// `| unpack` is the parser that replaces the line, which a line filter after it
// and a range aggregation over the bytes read.
//
// The arms of a `variants` share one pipeline, whose parsers always run.
func withoutIdleUnpack(e *syntax.RangeAggregationExpr, s schema.Logs, lc lowerCtx) *syntax.RangeAggregationExpr {
	if e.Left == nil || e.Left.Unwrap != nil || lc.variantArm {
		return e
	}
	pipeline, ok := e.Left.Left.(*syntax.PipelineExpr)
	if !ok || !slices.ContainsFunc(pipeline.MultiStages, isUnpack) ||
		slices.ContainsFunc(pipeline.MultiStages, func(stage syntax.StageExpr) bool { return needsLabel(stage, s, lc) }) {
		return e
	}
	aggregation, logRange := *e, *e.Left
	logRange.Left = &syntax.PipelineExpr{
		Left:        pipeline.Left,
		MultiStages: slices.DeleteFunc(slices.Clone(pipeline.MultiStages), isUnpack),
	}
	aggregation.Left = &logRange
	return &aggregation
}

func isUnpack(stage syntax.StageExpr) bool {
	st, ok := stage.(*syntax.LineParserExpr)
	return ok && st.Op == syntax.OpParserTypeUnpack
}

// needsLabel reports whether the reference counts a label among those stage
// requires. The names a `| drop`, a `| keep` or a parser lists are not.
func needsLabel(stage syntax.StageExpr, s schema.Logs, lc lowerCtx) bool {
	switch st := stage.(type) {
	case *syntax.LabelFilterExpr:
		return !passesAnyValue(st.LabelFilterer)
	case *syntax.LineFmtExpr, *syntax.LabelFmtExpr:
		read := labelNames{}
		return !read.addStage(stage, s, lc) || len(read) > 0
	}
	return false
}

// passesAnyValue reports whether f is a filter the reference drops from the
// pipeline because every value passes it.
func passesAnyValue(f syntax.LabelFilterer) bool {
	switch f := f.(type) {
	case *syntax.StringLabelFilter:
		return f.Type == labels.MatchRegexp && f.Value == ".*"
	case *syntax.BinaryLabelFilter:
		return passesAnyValue(f.Left) && passesAnyValue(f.Right)
	}
	return false
}
