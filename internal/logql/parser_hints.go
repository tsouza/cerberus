package logql

import (
	"slices"
	"strings"
	"text/template/parse"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
)

// requiredLabels are the labels the reference requires the parsers of e's
// samples to extract, or nil when it requires all of them. Where the samples
// are grouped by names, or by nothing, it knows which labels can matter: those
// a stage reads, those grouped by, and the unwrapped one
// (pkg/logql/log/parser_hints.go::NewParserHint). A typed `| logfmt` then
// answers otherwise than it does without them ([logfmtReads]); the labels any
// other parser leaves out reach no answer.
func requiredLabels(e *syntax.RangeAggregationExpr, lc lowerCtx) []string {
	if lc.variantArm {
		return nil
	}
	grouping := e.Grouping
	if grouping == nil && lc.enclosing != nil && mergesSeries(lc.enclosing) {
		if grouping = lc.enclosing.Grouping; grouping == nil {
			grouping = &syntax.Grouping{}
		}
	}
	if e.Operation != syntax.OpRangeTypeAbsent && (grouping == nil || grouping.Without) {
		return nil
	}
	var names []string
	if pipeline, ok := e.Left.Left.(*syntax.PipelineExpr); ok {
		for _, stage := range pipeline.MultiStages {
			names = append(names, labelsStageReads(stage)...)
		}
	}
	if u := e.Left.Unwrap; u != nil {
		for _, filter := range u.PostFilters {
			names = append(names, labelFiltererNames(filter)...)
		}
		names = append(names, u.Identifier)
	}
	if grouping != nil {
		names = append(names, grouping.Groups...)
	}
	for _, name := range names {
		// A label can be the one a parser moves away from a stream label.
		if key, moved := strings.CutSuffix(name, duplicateSuffix); moved {
			names = append(names, key)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// labelsStageReads are the labels stage reads by name (RequiredLabelNames of
// the reference's stages, which has none for `| drop` and `| keep`).
func labelsStageReads(stage syntax.StageExpr) []string {
	switch st := stage.(type) {
	case *syntax.LabelFilterExpr:
		return labelFiltererNames(st.LabelFilterer)
	case *syntax.LineFmtExpr:
		return templateFields(st.Value)
	case *syntax.LabelFmtExpr:
		var names []string
		for _, f := range st.Formats {
			if f.Rename {
				names = append(names, f.Value)
				continue
			}
			names = append(names, templateFields(f.Value)...)
		}
		return names
	}
	return nil
}

// templateFields are the names of the fields the template src reads, where
// the reference's listNodeFields looks for them. A template that does not
// parse has none; its stage reports the error.
func templateFields(src string) []string {
	t, err := parseTemplate("", src)
	if err != nil || t.Tree == nil {
		return nil
	}
	return nodeFields(t.Root)
}

func nodeFields(node parse.Node) []string {
	var children []parse.Node
	list := func(l *parse.ListNode) {
		if l != nil {
			children = append(children, l.Nodes...)
		}
	}
	pipe := func(p *parse.PipeNode) {
		if p == nil {
			return
		}
		for _, c := range p.Cmds {
			children = append(children, c.Args...)
		}
	}
	branch := func(b parse.BranchNode) {
		pipe(b.Pipe)
		list(b.List)
		list(b.ElseList)
	}
	switch n := node.(type) {
	case *parse.FieldNode:
		return n.Ident
	case *parse.ListNode:
		list(n)
	case *parse.PipeNode:
		pipe(n)
	case *parse.ActionNode:
		pipe(n.Pipe)
	case *parse.IfNode:
		branch(n.BranchNode)
	case *parse.WithNode:
		branch(n.BranchNode)
	case *parse.RangeNode:
		branch(n.BranchNode)
	}
	var fields []string
	for _, child := range children {
		fields = append(fields, nodeFields(child)...)
	}
	return fields
}

// logfmtReads is what a typed `| logfmt` reads of the line for the labels it
// names, as the reference's LogfmtExpressionParser does. A pair sets the label
// whose source its key is, or else the label its key names. The last pair that
// sets a label stands, but the first of a label moved away from a stream label,
// which counts as extracted from then on. Except that
//
//   - a pair whose key the stage does not name as a label is skipped once a
//     stage before extracted that key, and, where only some labels are
//     required, unless the key is one of them;
//   - where every required label is extracted already, the labels of the stage
//     among them, the parser stops at the first pair that sets a label.
type logfmtReads struct {
	before labelsBefore
	exprs  []syntax.LabelExtractionExpr
	pairs  chplan.Expr
	// stops is the predicate that the first pair is the only one set, or nil
	// when it is on no row.
	stops chplan.Expr
}

func newLogfmtReads(before labelsBefore, line chplan.Expr, exprs []syntax.LabelExtractionExpr) logfmtReads {
	r := logfmtReads{before: before, exprs: exprs, pairs: logfmtPairs(line)}
	r.stops = before.extractedAll(func(name string) bool { return r.names(name) })
	return r
}

// logfmtSource is the key of the line e takes its label from.
func logfmtSource(e syntax.LabelExtractionExpr) string {
	if e.Expression == "" {
		return e.Identifier
	}
	return e.Expression
}

// names reports whether the stage names label key.
func (r logfmtReads) names(key string) bool {
	return slices.ContainsFunc(r.exprs, func(e syntax.LabelExtractionExpr) bool { return e.Identifier == key })
}

// sets is the predicate that a pair of the line sets e's label, or nil when
// none can.
func (r logfmtReads) sets(e syntax.LabelExtractionExpr) chplan.Expr {
	is := func(key string) chplan.Expr {
		return &chplan.Binary{Op: chplan.OpEq, Left: logfmtPairField(jsonPairKeyField), Right: &chplan.LitString{V: key}}
	}
	var sets chplan.Expr
	source := logfmtSource(e)
	switch {
	case r.names(source):
		sets = is(source)
	case len(r.before.required) == 0 || slices.Contains(r.before.required, source):
		sets = is(source)
		if extracted := r.before.extracted(&chplan.LitString{V: source}); extracted != nil {
			sets = andExpr(sets, notExpr(extracted))
		}
	}
	named := func(o syntax.LabelExtractionExpr) bool { return logfmtSource(o) == e.Identifier }
	if !slices.ContainsFunc(r.exprs, named) {
		sets = orExpr(sets, is(e.Identifier))
	}
	return sets
}

// value is what e's label is set to, the empty string where no pair sets it.
func (r logfmtReads) value(e syntax.LabelExtractionExpr) chplan.Expr {
	sets := r.sets(e)
	if sets == nil {
		return &chplan.LitString{V: ""}
	}
	var position chplan.Expr = &chplan.LitInt{V: firstPair}
	if !r.before.stream.has(e.Identifier) {
		position = fnCall(chplan.FnIf, r.before.stream.collides(&chplan.LitString{V: e.Identifier}), position, &chplan.LitInt{V: lastPair})
	}
	standing := jsonTupleField(r.pairAt(sets, position), jsonPairValueField)
	if r.stops == nil {
		return standing
	}
	var any chplan.Expr
	for _, o := range r.exprs {
		if one := r.sets(o); one != nil {
			any = orExpr(any, one)
		}
	}
	// The first pair that sets a label, if it is e's that it sets.
	first := fnCall(
		chplan.FnArrayMap,
		&chplan.Lambda{Params: []string{logfmtPairParam}, Body: fnCall(
			chplan.FnIf, chplan.CloneExpr(sets), logfmtPairField(jsonPairValueField), &chplan.LitString{V: ""},
		)},
		fnCall(chplan.FnArray, r.pairAt(any, &chplan.LitInt{V: firstPair})),
	)
	return fnCall(chplan.FnIf, chplan.CloneExpr(r.stops), fnCall(chplan.FnArrayElement, first, &chplan.LitInt{V: firstPair}), standing)
}

const (
	// logfmtPairParam names the pair of the line a lambda looks at.
	logfmtPairParam = "logfmt_pair"
	// firstPair and lastPair are positions arrayElement takes.
	firstPair = 1
	lastPair  = -1
)

func logfmtPairField(field int64) chplan.Expr {
	return jsonTupleField(&chplan.BareIdent{Name: logfmtPairParam}, field)
}

// pairAt is the pair at position among those of the line sets holds of, a pair
// of empty strings where there is none.
func (r logfmtReads) pairAt(sets, position chplan.Expr) chplan.Expr {
	return fnCall(
		chplan.FnArrayElement,
		fnCall(chplan.FnArrayFilter, &chplan.Lambda{Params: []string{logfmtPairParam}, Body: chplan.CloneExpr(sets)}, chplan.CloneExpr(r.pairs)),
		position,
	)
}
