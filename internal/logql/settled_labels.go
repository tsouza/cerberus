package logql

import (
	"slices"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
)

// settledLabelsPart names the column that holds [pipelineRow.settled] after a
// stage.
const settledLabelsPart = "settled"

// leavesSettledLabels reports whether stage is a parser that leaves a label
// extracted or written before it as it is: every one but a parser that names
// the labels it extracts, `| logfmt x="..."` and `| json x="..."`.
func leavesSettledLabels(stage syntax.StageExpr) bool {
	switch stage.(type) {
	case *syntax.LineParserExpr, *syntax.LogfmtParserExpr:
		return true
	}
	return false
}

// settles are the names of the labels stage decides on: those a `| drop` or a
// `| label_format` names, or every label for a `| keep` (all). A reserved error
// label is not among them, since a deletion resets it.
func settles(stage syntax.StageExpr) (names []string, all bool) {
	switch st := stage.(type) {
	case *syntax.KeepLabelsExpr:
		return nil, len(st.Matchers()) > 0
	case *syntax.DropLabelsExpr:
		for _, e := range st.Matchers() {
			if e.Matcher != nil {
				names = append(names, e.Matcher.Name)
				continue
			}
			names = append(names, e.Name)
		}
	case *syntax.LabelFmtExpr:
		for _, f := range st.Formats {
			names = append(names, f.Name)
			if f.Rename {
				names = append(names, f.Value)
			}
		}
	}
	names = slices.DeleteFunc(names, func(name string) bool { return slices.Contains(specialLabels, name) })
	slices.Sort(names)
	return slices.Compact(names), false
}

// settledForParser reports whether one of stages decides on a label a later
// one, a parser, then leaves as it is.
func settledForParser(stages []syntax.StageExpr) bool {
	for i, stage := range stages {
		if names, all := settles(stage); all || len(names) > 0 {
			return slices.ContainsFunc(stages[i+1:], leavesSettledLabels)
		}
	}
	return false
}

// settledBy is, as an array of names, the labels stage decides on
// ([settles]) that the row has in before, the labels map before the stage, or
// after, the one it leaves; nil when it decides on none.
//
// The reference records each label a stage extracts or writes, a record no
// deletion clears, and its parsers skip a recorded label (LabelsBuilder.Set,
// ParserHint.Extracted). A stream label among the names changes nothing, since
// a parser extracts a key of its name under another one.
func settledBy(stage syntax.StageExpr, before, after chplan.Expr) chplan.Expr {
	names, all := settles(stage)
	if all {
		return arrayWhere(notExpr(specialLabelKeyPredicate()), fnCall(chplan.FnMapKeys, chplan.CloneExpr(before)))
	}
	if len(names) == 0 {
		return nil
	}
	list := make([]chplan.Expr, len(names))
	for i, name := range names {
		list[i] = &chplan.LitString{V: name}
	}
	in := func(labels chplan.Expr) chplan.Expr {
		return fnCall(chplan.FnMapContainsKey, chplan.CloneExpr(labels), &chplan.BareIdent{Name: projectionKeyParam})
	}
	return arrayWhere(orExpr(in(before), in(after)), fnCall(chplan.FnArray, list...))
}

// extractsAny is the predicate that stage, a parser that names its labels
// whatever the line holds, extracts any from line; nil for any other parser,
// whose labels are those it finds.
func extractsAny(stage syntax.StageExpr, line chplan.Expr) chplan.Expr {
	switch st := stage.(type) {
	case *syntax.LineParserExpr:
		if st.Op == syntax.OpParserTypeRegexp {
			return fnCall(chplan.FnRegexMatch, chplan.CloneExpr(line), &chplan.LitString{V: st.Param})
		}
	case *syntax.JSONExpressionParserExpr:
		return fnCall(chplan.FnIsValidJSON, chplan.CloneExpr(line))
	}
	return nil
}

// arrayWhere is names, an array, without those pred, over the lambda's key
// parameter, does not hold for.
func arrayWhere(pred, names chplan.Expr) chplan.Expr {
	return fnCall(chplan.FnArrayFilter, &chplan.Lambda{Params: []string{projectionKeyParam}, Body: pred}, names)
}

// withSettled is after, the labels map a parser stage made of r's labels, with
// each settled label as it was before the stage.
func (r pipelineRow) withSettled(after chplan.Expr) chplan.Expr {
	if r.settled == nil {
		return after
	}
	settled := func() chplan.Expr {
		return fnCall(chplan.FnArrayHas, chplan.CloneExpr(r.settled), &chplan.BareIdent{Name: projectionKeyParam})
	}
	return fnCall(chplan.FnMapUpdate, mapWithout(after, settled()), mapFilterExpr(chplan.CloneExpr(r.labels), settled()))
}

// settle adds names, an array or nil for none, to r's settled labels.
func (r *pipelineRow) settle(names chplan.Expr, define stageDefine) {
	if names == nil {
		return
	}
	if r.settled != nil {
		names = fnCall(chplan.FnArrayConcat, r.settled, names)
	}
	r.settled = define(settledLabelsPart, names)
}

// mergeNamedFields is [mergeParsedFields] for a parser that names the labels
// it extracts, `| logfmt x="..."` or `| json x="..."`, after formatted, the
// labels a `| label_format` wrote. Such a parser writes what it finds over the
// row's label. Where it finds nothing, `| json` leaves the row's label as it
// is (keepMissing) and `| logfmt` writes an empty one.
func mergeNamedFields(prev chplan.Expr, stream streamLabels, fields []parsedField, formatted []string, keepMissing bool) chplan.Expr {
	if !slices.ContainsFunc(fields, func(f parsedField) bool { return slices.Contains(formatted, f.name) }) {
		return mergeParsedFields(prev, stream, fields)
	}
	parsed := parsedFieldsMap(stream, fields)
	if keepMissing {
		found := &chplan.Binary{Op: chplan.OpNe, Left: &chplan.BareIdent{Name: projectionValueParam}, Right: &chplan.LitString{V: ""}}
		absent := notExpr(fnCall(chplan.FnMapContainsKey, chplan.CloneExpr(prev), &chplan.BareIdent{Name: projectionKeyParam}))
		parsed = mapFilterExpr(parsed, orExpr(found, absent))
	}
	return fnCall(chplan.FnMapUpdate, prev, parsed)
}
