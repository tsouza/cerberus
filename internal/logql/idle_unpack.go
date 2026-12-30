package logql

import (
	resyntax "regexp/syntax"
	"slices"
	"text/template"
	"text/template/parse"

	"github.com/prometheus/prometheus/model/labels"

	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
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
// and a range aggregation over the bytes read. A label filter of such a query
// passes every value, so it goes too.
//
// The arms of a `variants` share one pipeline, whose parsers always run.
func withoutIdleUnpack(e *syntax.RangeAggregationExpr, lc lowerCtx) *syntax.RangeAggregationExpr {
	if e.Left == nil || e.Left.Unwrap != nil || lc.variantArm {
		return e
	}
	pipeline, ok := e.Left.Left.(*syntax.PipelineExpr)
	if !ok || !slices.ContainsFunc(pipeline.MultiStages, isUnpack) ||
		slices.ContainsFunc(pipeline.MultiStages, needsLabel) {
		return e
	}
	aggregation, logRange := *e, *e.Left
	logRange.Left = &syntax.PipelineExpr{
		Left: pipeline.Left,
		MultiStages: slices.DeleteFunc(slices.Clone(pipeline.MultiStages), func(stage syntax.StageExpr) bool {
			_, filter := stage.(*syntax.LabelFilterExpr)
			return filter || isUnpack(stage)
		}),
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
func needsLabel(stage syntax.StageExpr) bool {
	switch st := stage.(type) {
	case *syntax.LabelFilterExpr:
		return !passesAnyValue(st.LabelFilterer)
	case *syntax.LineFmtExpr:
		return templateNamesField(st.Value)
	case *syntax.LabelFmtExpr:
		return slices.ContainsFunc(st.Formats, func(f syntax.LabelFmt) bool { return f.Rename || templateNamesField(f.Value) })
	}
	return false
}

// templateNamesField reports whether the reference finds a field in the
// template src (pkg/logql/log/fmt.go::listNodeFields). It finds none in
// `$.name`. A template that does not parse is an error of its stage.
func templateNamesField(src string) bool {
	t, err := template.New("").Funcs(templateParseFuncs).Parse(src)
	return err != nil || t.Tree != nil && namesField(t.Root)
}

func namesField(n parse.Node) bool {
	branch := func(b parse.BranchNode) bool {
		return namesField(b.Pipe) || namesField(b.List) || namesField(b.ElseList)
	}
	switch n := n.(type) {
	case *parse.FieldNode:
		return true
	case *parse.ListNode:
		return n != nil && slices.ContainsFunc(n.Nodes, namesField)
	case *parse.ActionNode:
		return namesField(n.Pipe)
	case *parse.PipeNode:
		return n != nil && slices.ContainsFunc(n.Cmds, func(c *parse.CommandNode) bool { return namesField(c) })
	case *parse.CommandNode:
		return slices.ContainsFunc(n.Args, namesField)
	case *parse.IfNode:
		return branch(n.BranchNode)
	case *parse.WithNode:
		return branch(n.BranchNode)
	case *parse.RangeNode:
		return branch(n.BranchNode)
	}
	return false
}

// passesAnyValue reports whether f is a filter the reference drops from the
// pipeline because every value passes it.
func passesAnyValue(f syntax.LabelFilterer) bool {
	switch f := f.(type) {
	case *syntax.StringLabelFilter:
		return f.Type == labels.MatchRegexp && matchesAnyText(f.Value)
	case *syntax.BinaryLabelFilter:
		return passesAnyValue(f.Left) && passesAnyValue(f.Right)
	}
	return false
}

// matchesAnyText reports whether the reference takes the regular expression
// for one that matches every value (pkg/logql/log/filter.go::Simplify): `.*`,
// greedy or not, or nothing at all, in any number of groups.
func matchesAnyText(expr string) bool {
	re, err := resyntax.Parse(expr, resyntax.Perl)
	if err != nil {
		return false
	}
	re = re.Simplify()
	for re.Op == resyntax.OpCapture {
		re = re.Sub[0]
	}
	return re.Op == resyntax.OpEmptyMatch || re.Op == resyntax.OpStar && re.Sub[0].Op == resyntax.OpAnyCharNotNL
}
