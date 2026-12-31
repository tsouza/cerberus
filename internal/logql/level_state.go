package logql

import (
	"slices"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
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
	// deletes is set once a stage deleted the label, on some rows or on all.
	deletes bool
	// extracted is set once a parser wrote it there.
	extracted bool
	// mention is a predicate, read before that parser runs, that holds on
	// every row whose labels map can hold the label, or nil when none is
	// known.
	mention chplan.Expr
	// written is what the labels map holds under the label once a stage
	// deleted it on some rows, over the map that stage ran on, or nil when
	// the map as it is holds the label.
	written *keyRead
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
//
// The [streamLevels] come ahead of level: the labels map holds the label's
// value there, and level would replace it.
func (l levelState) derived(level chplan.Expr, s schema.Logs) chplan.Expr {
	switch {
	case l.removed:
		return nil
	case l.survives == nil:
		return level
	}
	return fnCall(chplan.FnIf, l.left(), firstHeld(append(streamLevels(s), chplan.CloneExpr(level))), &chplan.LitString{V: ""})
}

// grouped is the label's value a sample is grouped by, or nil when no row has
// it, where level is the derived level. The reference leaves a label out of a
// sample whose record a stage deleted it from, also where a later one wrote it
// (pkg/logql/log/labels.go::LabelsBuilder.withResult), so what such a stage
// wrote does not show.
func (l levelState) grouped(level, labelsMap chplan.Expr, s schema.Logs) chplan.Expr {
	if l.asDerived() || l.deletes || !l.inLabels {
		return l.derived(level, s)
	}
	derived := firstHeld(append(streamLevels(s), chplan.CloneExpr(level)))
	if l.removed {
		return l.lookup(derived, labelsMap)
	}
	// ClickHouse evaluates the arms of an `if` lazily, and then computes what
	// the level is derived from again for each level it compares. The elements
	// of an array are evaluated once.
	return fnCall(chplan.FnArrayElement,
		fnCall(chplan.FnArray, l.held(labelsMap).value, derived),
		fnCall(chplan.FnIf, l.left(), &chplan.LitInt{V: 2}, &chplan.LitInt{V: 1}))
}

// held is what labelsMap, the labels map, holds under the label: the label
// of a row without the derived level, absent where no stage wrote one.
func (l levelState) held(labelsMap chplan.Expr) keyRead {
	switch {
	case !l.inLabels:
		return *absentKey()
	case l.written != nil:
		return keyRead{present: chplan.CloneExpr(l.written.present), value: chplan.CloneExpr(l.written.value)}
	}
	return keyRead{
		present: liveMapPresence(chplan.CloneExpr(labelsMap), DetectedLevelLabel),
		value:   &chplan.MapAccess{Map: chplan.CloneExpr(labelsMap), Key: &chplan.LitString{V: DetectedLevelLabel}},
	}
}

// lookup is the label's value at this point of the pipeline, where level is
// the derived level.
func (l levelState) lookup(level, labelsMap chplan.Expr) chplan.Expr {
	return foldConditions(fnCall(chplan.FnIf, l.left(), chplan.CloneExpr(level), l.held(labelsMap).value))
}

// presence is the predicate that a row has the label at this point of the
// pipeline.
func (l levelState) presence(labelsMap chplan.Expr) chplan.Expr {
	return foldConditions(&chplan.Binary{Op: chplan.OpOr, Left: l.left(), Right: l.held(labelsMap).present})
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
	return foldConditions(fnCall(chplan.FnIf, l.left(), derived, matcherOn(l.held(labelsMap).value, m)))
}

// settles is what matches implies of a row before a parser builds the labels
// map, or nil when that is nothing. A row that still has its derived level
// matches by it, and another row can match a value other than the empty one
// only where mention holds. ClickHouse evaluates it ahead of the parser, which
// then reads the lines of the rows left.
//
// It holds on every row whose stream names the level, and reads no value of
// the stream's map: ClickHouse orders the conditions it evaluates in the scan
// by the size of the columns each reads, and one that reads the map beside its
// keys would come after the parser.
func (l levelState) settles(m *labels.Matcher, derived func() chplan.Expr, s schema.Logs) chplan.Expr {
	if !l.extracted {
		return nil
	}
	mention := l.mention
	if m.Matches("") {
		mention = nil
	}
	switch {
	case l.survives == nil:
		return mention
	case mention == nil:
		return orStreamLevel(&chplan.Binary{Op: chplan.OpOr, Left: notExpr(l.left()), Right: derived()}, s)
	}
	return orStreamLevel(fnCall(chplan.FnIf, l.left(), derived(), chplan.CloneExpr(mention)), s)
}

// orStreamLevel is the predicate that the record's stream has a key for
// `detected_level`, or that cond holds on a row where it has none.
func orStreamLevel(cond chplan.Expr, s schema.Logs) chplan.Expr {
	spellings := labelSpellings(DetectedLevelLabel)
	var named chplan.Expr
	for _, spelling := range spellings {
		named = orExpr(named, fnCall(chplan.FnMapKeysContain, &chplan.ColumnRef{Name: s.ResourceAttributesColumn}, &chplan.LitString{V: spelling}))
	}
	stream := []string{s.ResourceAttributesColumn}
	return orExpr(named, foldConditions(rewriteMapReads(cond, stream, nil, func(read chplan.Expr) chplan.Expr {
		switch v := read.(type) {
		case *chplan.MapAccess:
			if _, key, ok := constantKeyOf(v.Map, v.Key, stream); ok && slices.Contains(spellings, key) {
				return &chplan.LitString{V: ""}
			}
		case *chplan.FuncCall:
			if _, key, ok := constantKeyOf(v.Args[0], v.Args[1], stream); ok && slices.Contains(spellings, key) {
				return &chplan.LitBool{V: false}
			}
		}
		return nil
	})))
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
	l.inLabels, l.deletes = false, true
	return l
}

// set is l after a stage wrote the label to the labels map on the rows for
// which cond holds; a nil cond holds on every row.
func (l levelState) set(cond chplan.Expr) levelState {
	l = l.removeWhere(cond)
	l.inLabels, l.written, l.mention = true, nil, nil
	return l
}

// heldWhere is l after a stage deleted the label from labelsMap, the labels
// map, but on the rows for which kept, of the value the map holds, is true.
func (l levelState) heldWhere(labelsMap chplan.Expr, kept func(value chplan.Expr) chplan.Expr) levelState {
	if l.inLabels {
		held := l.held(labelsMap)
		held = held.holdsWhere(kept(chplan.CloneExpr(held.value)))
		l.written = &held
	}
	return l
}

// drop is l after a `| drop` with entries, on a row whose labels map is
// labelsMap; matches is the predicate that a matcher matches the derived
// level.
func (l levelState) drop(entries []syntax.NamedLabelMatcher, labelsMap chplan.Expr, matches func(*labels.Matcher) chplan.Expr) levelState {
	for _, e := range entries {
		switch {
		case e.Matcher == nil && e.Name == DetectedLevelLabel:
			l = l.deleted()
		case e.Matcher != nil && e.Matcher.Name == DetectedLevelLabel:
			l.deletes = true
			l = l.removeWhere(matches(e.Matcher)).heldWhere(labelsMap, func(value chplan.Expr) chplan.Expr {
				return notExpr(matcherOn(value, e.Matcher))
			})
		}
	}
	return l
}

// keep is l after a `| keep` with entries, labelsMap and matches being those
// of [levelState.drop]; an empty list keeps every label.
func (l levelState) keep(entries []syntax.NamedLabelMatcher, labelsMap chplan.Expr, matches func(*labels.Matcher) chplan.Expr) levelState {
	kept, unconditional := keepPredicateForKey(entries, DetectedLevelLabel, matches)
	switch {
	case unconditional:
		return l
	case kept == nil:
		return l.deleted()
	case !l.removed:
		l.survives = andExpr(l.survives, kept)
	}
	l.deletes = true
	return l.heldWhere(labelsMap, func(value chplan.Expr) chplan.Expr {
		kept, _ := keepPredicateForKey(entries, DetectedLevelLabel, func(m *labels.Matcher) chplan.Expr {
			return matcherOn(chplan.CloneExpr(value), m)
		})
		return kept
	})
}

// parsed is l after a parser stage. The reference extracts a key that a
// label of the record holds as `<key>_extracted`, so the stage writes the
// label itself only on a row without the derived level. mention is the
// predicate [levelState.mention] describes, or nil.
func (l levelState) parsed(mention chplan.Expr) levelState {
	if !l.asDerived() {
		l.inLabels, l.extracted, l.written, l.mention = true, true, nil, mention
	}
	return l
}
