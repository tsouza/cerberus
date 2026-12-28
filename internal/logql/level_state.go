package logql

import (
	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
)

// levelState is what the pipeline stages so far did to `detected_level`.
//
// The reference stores the level with the record, so to a pipeline it is an
// ordinary label that a stage can delete or write. Cerberus derives it
// beside the labels map ([defineDetectedLevel]): a row still has the derived
// level where survives holds, and elsewhere what a stage wrote to the labels
// map, if anything. The zero value is a record no stage has touched, whose
// readers take the derived level directly.
type levelState struct {
	// source is the stage's level source column, or nil. A predicate on what
	// a stage left reads it in place of the level: it compares the level
	// several times, and each read of the level holds the source once for
	// every level there is.
	source chplan.Expr
	// survives is the per-row predicate that the stages left the derived
	// level in place; nil when they did on every row.
	survives chplan.Expr
	// removed is set once the stages deleted or replaced the derived level
	// on every row.
	removed bool
	// inLabels is set when the labels map can hold the label on a row
	// without the derived level: a stage wrote it there.
	inLabels bool
}

// asDerived reports whether every row still has its derived level.
func (l levelState) asDerived() bool {
	return !l.removed && l.survives == nil
}

// left is the predicate that a row still has its derived level.
func (l levelState) left() chplan.Expr {
	if l.survives == nil {
		return &chplan.LitBool{V: !l.removed}
	}
	return chplan.CloneExpr(l.survives)
}

// derived is what the output holds as the label's derived value: level, the
// derived level, on the rows that still have it and empty on the others, or
// nil when no row has it. The label is put on the output beside the labels
// map, without its empty values, so a row a stage wrote the label on shows
// what the map holds.
//
// The reference detects a level from a label of the record named after it
// (`detected_level`, `level`, `severity` and the others
// [detectedLevelSourceExpr] reads) and otherwise from the line, which
// cerberus does not scan: such a record has the level `unknown`. Every record
// has a level either way, so a query that never names the label answers one
// stream for each.
func (l levelState) derived(level chplan.Expr) chplan.Expr {
	switch {
	case l.removed:
		return nil
	case l.survives == nil:
		return level
	}
	return fnCall(chplan.FnIf, l.left(), chplan.CloneExpr(level), &chplan.LitString{V: ""})
}

// written is the label's value in labels, the labels map: the value of a row
// without the derived level, empty where no stage wrote one.
func (l levelState) written(labelsMap chplan.Expr) chplan.Expr {
	if !l.inLabels {
		return &chplan.LitString{V: ""}
	}
	return &chplan.MapAccess{Map: chplan.CloneExpr(labelsMap), Key: &chplan.LitString{V: DetectedLevelLabel}}
}

// lookup is the label's value at this point of the pipeline, where level is
// the derived level.
func (l levelState) lookup(level, labelsMap chplan.Expr) chplan.Expr {
	return foldConditions(fnCall(chplan.FnIf, l.left(), chplan.CloneExpr(level), l.written(labelsMap)))
}

// presence is the predicate that a row has the label at this point of the
// pipeline.
func (l levelState) presence(labelsMap chplan.Expr) chplan.Expr {
	if !l.inLabels {
		return l.left()
	}
	return foldConditions(&chplan.Binary{
		Op: chplan.OpOr, Left: l.left(),
		Right: fnCall(chplan.FnMapContainsKey, chplan.CloneExpr(labelsMap), &chplan.LitString{V: DetectedLevelLabel}),
	})
}

// matches is the predicate that m matches the label at this point of the
// pipeline, where derived is the predicate that it matches the derived level.
func (l levelState) matches(m *labels.Matcher, derived, labelsMap chplan.Expr) chplan.Expr {
	if !l.inLabels {
		// A row without the label compares as the empty string.
		if m.Matches("") {
			return foldConditions(&chplan.Binary{Op: chplan.OpOr, Left: foldConditions(notExpr(l.left())), Right: derived})
		}
		return foldConditions(&chplan.Binary{Op: chplan.OpAnd, Left: l.left(), Right: derived})
	}
	return foldConditions(fnCall(chplan.FnIf, l.left(), derived, matcherOn(l.written(labelsMap), m)))
}

// removeWhere is l after a stage took the derived level off the rows for
// which cond holds; a nil cond holds on every row.
func (l levelState) removeWhere(cond chplan.Expr) levelState {
	switch {
	case l.removed:
	case cond == nil:
		l.removed, l.survives = true, nil
	default:
		l.survives = andExpr(l.survives, notExpr(cond))
	}
	return l
}

// deleted is l after a stage deleted the label.
func (l levelState) deleted() levelState {
	l = l.removeWhere(nil)
	l.inLabels = false
	return l
}

// set is l after a stage wrote the label to the labels map on the rows for
// which cond holds; a nil cond holds on every row.
func (l levelState) set(cond chplan.Expr) levelState {
	l = l.removeWhere(cond)
	l.inLabels = true
	return l
}

// drop is l after a `| drop` with entries, which deletes the label from the
// labels map itself; matches is the predicate that a matcher matches the
// derived level.
func (l levelState) drop(entries []syntax.NamedLabelMatcher, matches func(*labels.Matcher) chplan.Expr) levelState {
	for _, e := range entries {
		switch {
		case e.Matcher == nil && e.Name == DetectedLevelLabel:
			l = l.deleted()
		case e.Matcher != nil && e.Matcher.Name == DetectedLevelLabel:
			l = l.removeWhere(matches(e.Matcher))
		}
	}
	return l
}

// keep is l after a `| keep` with entries, matches being that of
// [levelState.drop]; an empty list keeps every label.
func (l levelState) keep(entries []syntax.NamedLabelMatcher, matches func(*labels.Matcher) chplan.Expr) levelState {
	kept, unconditional := keepPredicateForKey(entries, DetectedLevelLabel, matches)
	switch {
	case unconditional:
	case kept == nil:
		l = l.deleted()
	case !l.removed:
		l.survives = andExpr(l.survives, kept)
	}
	return l
}

// parsed is l after a parser stage. The reference extracts a key that a
// label of the record holds as `<key>_extracted`, so the stage writes the
// label itself only on a row without the derived level.
func (l levelState) parsed() levelState {
	l.inLabels = l.inLabels || !l.asDerived()
	return l
}
