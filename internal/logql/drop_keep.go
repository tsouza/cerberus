package logql

import (
	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
)

// The `mapFilter` lambda binds each map entry to these two parameters.
// They are lambda-local, so the names only have to avoid colliding with
// a column identifier in the same scope.
const (
	projectionKeyParam   = "k"
	projectionValueParam = "v"
)

// narrowIdentityByProjection applies a pipeline's `| drop` / `| keep`
// stages, and the stream labels a `| label_format` renames away or
// overwrites, to a SERIES-IDENTITY map expression, in pipeline order.
//
// The pipeline lowering applies the stages to the labels map in order
// ([lowerDropLabels] / [lowerKeepLabels]); a METRIC query's series
// identity is the raw stream-label column, not that map, so the same
// projection is applied to it here — the identity map is also the
// RangeWindow's grouping key, so a `| drop` that erases the only label
// distinguishing two streams has to erase it BEFORE the group-by, or
// ClickHouse aggregates the streams separately and the caller gets two
// series where Loki returns one (issue #1491). The rules, as a ClickHouse
// `mapFilter` predicate:
//
//   - `| drop`: a bare entry removes the named key; a matcher entry
//     (`| drop x="v"`) removes it only when the value also matches.
//   - `| keep`: an empty list keeps everything; otherwise a key survives
//     only if it matches an entry, with the `__error__` family always
//     retained.
//
// A selector with no projection stage returns identity unchanged, so
// every existing plan is byte-identical.
func narrowIdentityByProjection(identity chplan.Expr, sel syntax.LogSelectorExpr) chplan.Expr {
	pipe, ok := sel.(*syntax.PipelineExpr)
	if !ok {
		return identity
	}
	return narrowIdentityByStages(identity, pipe.MultiStages)
}

// narrowIdentityByStages is [narrowIdentityByProjection] over stages.
func narrowIdentityByStages(identity chplan.Expr, stages []syntax.StageExpr) chplan.Expr {
	for _, stage := range stages {
		switch st := stage.(type) {
		case *syntax.DropLabelsExpr:
			if pred := anyProjectionEntryMatches(st.Matchers()); pred != nil {
				identity = mapFilterExpr(identity, &chplan.FuncCall{
					Fn:   chplan.FnNot,
					Args: []chplan.Expr{pred},
				})
			}
		case *syntax.LabelFmtExpr:
			// A renamed-away source leaves the stream labels, and a
			// written destination no longer holds its stream value: the
			// pipeline's labels map carries the stage's outcome, and an
			// enclosing `by (...)` reads it from there.
			var names []string
			for _, f := range st.Formats {
				names = append(names, f.Name)
				if f.Rename {
					names = append(names, f.Value)
				}
			}
			identity = mapFilterExpr(identity, &chplan.FuncCall{
				Fn:   chplan.FnNot,
				Args: []chplan.Expr{keyIn(names)},
			})
		case *syntax.KeepLabelsExpr:
			// An empty keep list is upstream's "keep everything", not
			// "keep nothing" — leaving identity untouched is the whole
			// behaviour.
			if pred := anyProjectionEntryMatches(st.Matchers()); pred != nil {
				identity = mapFilterExpr(identity, &chplan.Binary{
					Op:    chplan.OpOr,
					Left:  specialLabelKeyPredicate(),
					Right: pred,
				})
			}
		}
	}
	return identity
}

// stagesParsedOver returns the `| drop`, `| keep` and `| label_format` stages
// of sel whose outcome a later parser, one that extracts whatever the line
// holds, can undo by extracting a label again. The reference extracts no label
// twice, so the label stays as the stage left it; the labels map does not
// record that (#5118), and a series identity taken from it is narrowed by
// these stages. A `| drop` or `| keep` ahead of every parser decides nothing
// about the labels the parsers extract.
func stagesParsedOver(sel syntax.LogSelectorExpr) []syntax.StageExpr {
	pipe, ok := sel.(*syntax.PipelineExpr)
	if !ok {
		return nil
	}
	var undone, since []syntax.StageExpr
	parsed := false
	for _, stage := range pipe.MultiStages {
		switch stage.(type) {
		case *syntax.LabelFmtExpr:
			since = append(since, stage)
		case *syntax.DropLabelsExpr, *syntax.KeepLabelsExpr:
			if parsed {
				since = append(since, stage)
			}
		case *syntax.LineParserExpr, *syntax.LogfmtParserExpr:
			undone, since, parsed = append(undone, since...), nil, true
		case *syntax.LogfmtExpressionParserExpr, *syntax.JSONExpressionParserExpr:
			parsed = true
		}
	}
	return undone
}

// keepPredicateForKey reduces a `| keep` stage's entries to the
// condition under which `key` survives it. The second return reports an
// UNCONDITIONAL survival — a bare entry naming the key, or an empty list,
// upstream's "keep everything" — in which case the predicate is
// meaningless and the stage is a no-op for this key.
// A nil predicate with `false` means no entry can ever match, i.e. the
// stage drops the key on every row.
//
// Reserved error labels are not consulted: [specialLabelKeyPredicate]'s
// always-kept set is real map keys, and no synthetic identity key is a
// member of it.
func keepPredicateForKey(entries []syntax.NamedLabelMatcher, key string, matches func(*labels.Matcher) chplan.Expr) (chplan.Expr, bool) {
	if len(entries) == 0 {
		return nil, true
	}
	var pred chplan.Expr
	for _, e := range entries {
		if e.Matcher == nil {
			if e.Name == key {
				return nil, true
			}
			continue
		}
		if e.Matcher.Name != key {
			continue
		}
		next := matches(e.Matcher)
		if pred == nil {
			pred = next
			continue
		}
		pred = &chplan.Binary{Op: chplan.OpOr, Left: pred, Right: next}
	}
	return pred, false
}

// andExpr AND-folds `next` onto `pred`, treating a nil `pred` as "no
// condition yet".
func andExpr(pred, next chplan.Expr) chplan.Expr {
	if pred == nil {
		return next
	}
	return &chplan.Binary{Op: chplan.OpAnd, Left: pred, Right: next}
}

// mapFilterExpr builds `mapFilter((k, v) -> <pred>, <m>)`.
func mapFilterExpr(m, pred chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{
		Fn: chplan.FnMapFilter,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{projectionKeyParam, projectionValueParam},
				Body:   pred,
			},
			m,
		},
	}
}

// anyProjectionEntryMatches OR-folds one predicate per drop/keep entry,
// or returns nil when there are no entries.
func anyProjectionEntryMatches(entries []syntax.NamedLabelMatcher) chplan.Expr {
	var pred chplan.Expr
	for _, e := range entries {
		next := projectionEntryMatches(e)
		if next == nil {
			continue
		}
		if pred == nil {
			pred = next
			continue
		}
		pred = &chplan.Binary{Op: chplan.OpOr, Left: pred, Right: next}
	}
	return pred
}

// projectionEntryMatches builds the predicate identifying the map entry
// a single drop/keep entry targets.
//
// The two entry forms are mutually exclusive — the parser leaves `Name`
// empty for a matcher entry and `Matcher` nil for a bare one (see
// [syntax.DropLabelsExpr.Names]) — so the key comes from whichever is
// populated, and only the matcher form constrains the value.
func projectionEntryMatches(e syntax.NamedLabelMatcher) chplan.Expr {
	if e.Matcher == nil {
		if e.Name == "" {
			return nil
		}
		return keyIsLabel(e.Name)
	}
	return &chplan.Binary{
		Op:    chplan.OpAnd,
		Left:  keyIsLabel(e.Matcher.Name),
		Right: matcherOn(&chplan.BareIdent{Name: projectionValueParam}, e.Matcher),
	}
}

// specialLabelKeyPredicate matches the reserved error labels `| keep`
// always retains.
func specialLabelKeyPredicate() chplan.Expr {
	list := make([]chplan.Expr, len(specialLabels))
	for i, name := range specialLabels {
		list[i] = &chplan.LitString{V: name}
	}
	return &chplan.InList{Left: &chplan.BareIdent{Name: projectionKeyParam}, List: list}
}

// specialLabels are the reserved error labels.
var specialLabels = []string{syntax.ErrorLabel, syntax.ErrorDetailsLabel, syntax.PreserveErrorLabel}

// keyIn matches a map entry whose key is one of names, in any spelling.
func keyIn(names []string) chplan.Expr {
	var list []chplan.Expr
	for _, n := range names {
		for _, c := range labelSpellings(n) {
			list = append(list, &chplan.LitString{V: c})
		}
	}
	return &chplan.InList{Left: &chplan.BareIdent{Name: projectionKeyParam}, List: list}
}
