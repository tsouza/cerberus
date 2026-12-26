package logql

import (
	"slices"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
)

// syntheticLabel is a label whose value the lowering computes from the
// record rather than reads from one of its maps: the derived
// `detected_level`, a label the stream selector matched through a top-level
// OTel-CH column, or such a column an aggregation groups by.
// To the reference it is an ordinary label, so every stage that rewrites or
// removes labels changes what the stages after it read. The labels map
// does not hold it, so each such stage changes the syntheticLabel, and
// [syntheticLabel.lookup] is what the stages after it read.
type syntheticLabel struct {
	name string
	// value is the label's value as the record gives it.
	value chplan.Expr
	// read is what a stage reads for the label where value is in place, when
	// that is not value: the reference gives a structured-metadata key of the
	// label's name precedence over the stream label. nil reads value.
	read chplan.Expr
	// levelSource, for the derived level, is the column its value is the
	// normalisation of. A matcher then compares the source
	// ([levelEqualsExpr], [levelMatchesExpr]) instead of the value, which
	// reads the source once per level name.
	levelSource chplan.Expr
	// nonEmpty is set when value is not empty on any row.
	nonEmpty bool
	// survives is the per-row predicate that the stages so far left the
	// value in place; nil when they did on every row.
	survives chplan.Expr
	// removed is set once the stages removed or replaced the value on every
	// row.
	removed bool
	// inLabels is set when the labels map can hold the label on a row
	// without the value: a stage wrote it there.
	inLabels bool
}

// asDerived reports whether no stage has removed or replaced the value on
// any row.
func (l syntheticLabel) asDerived() bool {
	return !l.removed && l.survives == nil
}

// mayBeEmpty reports whether [syntheticLabel.lookup] can be empty.
func (l syntheticLabel) mayBeEmpty() bool {
	return !l.nonEmpty || !l.asDerived()
}

// projected is the value where the stages left it in place and the empty
// string where they did not, or nil when they removed it on every row. A
// caller splices it into a `map(<name>, <value>)` that an enclosing
// `mapFilter((k, v) -> v != ”)` prunes, so a row without the value has no
// entry.
func (l syntheticLabel) projected() chplan.Expr {
	switch {
	case l.removed:
		return nil
	case l.survives == nil:
		return chplan.CloneExpr(l.value)
	}
	return fnCall(chplan.FnIf, chplan.CloneExpr(l.survives), chplan.CloneExpr(l.value), &chplan.LitString{V: ""})
}

// lookup is the label's value at this point of the pipeline, empty where
// the row has none: the value the record gives it where the stages left
// that in place, and otherwise what a stage wrote to labels, the labels
// map.
func (l syntheticLabel) lookup(labels chplan.Expr) chplan.Expr {
	otherwise := chplan.Expr(&chplan.LitString{V: ""})
	if l.inLabels {
		otherwise = &chplan.MapAccess{Map: chplan.CloneExpr(labels), Key: &chplan.LitString{V: l.name}}
	}
	switch {
	case l.removed:
		return otherwise
	case l.inLabels:
		return foldConditions(fnCall(chplan.FnIf, l.left(), l.current(), otherwise))
	case l.survives == nil:
		return l.current()
	}
	return fnCall(chplan.FnIf, chplan.CloneExpr(l.survives), l.current(), otherwise)
}

// current is what a stage reads for the label where value is in place.
func (l syntheticLabel) current() chplan.Expr {
	if l.read != nil {
		return chplan.CloneExpr(l.read)
	}
	return chplan.CloneExpr(l.value)
}

// matches is the predicate that m matches the label at this point of the
// pipeline: [syntheticLabel.lookup] compared with m, decided at plan time on
// a row without the label.
func (l syntheticLabel) matches(m *labels.Matcher, labelsMap chplan.Expr) chplan.Expr {
	if l.asDerived() && l.nonEmpty {
		return l.valueMatches(m)
	}
	var otherwise chplan.Expr = &chplan.LitBool{V: m.Matches("")}
	if l.inLabels {
		otherwise = matcherOn(&chplan.MapAccess{Map: chplan.CloneExpr(labelsMap), Key: &chplan.LitString{V: l.name}}, m)
	}
	switch {
	case l.removed:
		return otherwise
	case l.inLabels:
		return fnCall(chplan.FnIf, l.left(), l.valueMatches(m), otherwise)
	case m.Matches(""):
		return orExpr(notExpr(l.left()), l.valueMatches(m))
	}
	return andExpr(l.left(), l.valueMatches(m))
}

// valueMatches is the predicate that m matches the label where value is in
// place.
func (l syntheticLabel) valueMatches(m *labels.Matcher) chplan.Expr {
	if l.levelSource == nil {
		return matcherOn(l.current(), m)
	}
	switch source := chplan.CloneExpr(l.levelSource); m.Type {
	case labels.MatchEqual:
		return levelEqualsExpr(source, m.Value)
	case labels.MatchNotEqual:
		return notExpr(levelEqualsExpr(source, m.Value))
	default:
		return levelMatchesExpr(source, m)
	}
}

// matcherOn is value compared as m compares a label's value.
func matcherOn(value chplan.Expr, m *labels.Matcher) chplan.Expr {
	return &chplan.Binary{Op: matchOp(m.Type), Left: value, Right: &chplan.LitString{V: m.Value}}
}

// left is the predicate that the row still has the value the record gives
// the label.
func (l syntheticLabel) left() chplan.Expr {
	if l.removed {
		return &chplan.LitBool{V: false}
	}
	var left chplan.Expr = &chplan.LitBool{V: true}
	if !l.nonEmpty {
		left = &chplan.Binary{Op: chplan.OpNe, Left: chplan.CloneExpr(l.value), Right: &chplan.LitString{V: ""}}
	}
	if l.survives != nil {
		left = foldConditions(&chplan.Binary{Op: chplan.OpAnd, Left: chplan.CloneExpr(l.survives), Right: left})
	}
	return left
}

// presence is the predicate that the row has the label at this point of
// the pipeline.
func (l syntheticLabel) presence(labels chplan.Expr) chplan.Expr {
	if !l.inLabels {
		return l.left()
	}
	return foldConditions(&chplan.Binary{
		Op: chplan.OpOr, Left: l.left(),
		Right: fnCall(chplan.FnMapContainsKey, chplan.CloneExpr(labels), &chplan.LitString{V: l.name}),
	})
}

// removeWhere is l after a stage removed the value on the rows for which
// cond holds; a nil cond holds on every row.
func (l syntheticLabel) removeWhere(cond chplan.Expr) syntheticLabel {
	if l.removed {
		return l
	}
	if settled, ok := cond.(*chplan.LitBool); ok {
		if !settled.V {
			return l
		}
		cond = nil
	}
	if cond == nil {
		l.removed, l.survives = true, nil
		return l
	}
	l.survives = andExpr(l.survives, notExpr(cond))
	return l
}

// drop is l after a `| drop` with entries. The stage removes the label from
// the labels map itself, so the map can hold it afterwards only where a
// matcher kept it.
func (l syntheticLabel) drop(entries []syntax.NamedLabelMatcher) syntheticLabel {
	for _, e := range entries {
		switch {
		case e.Matcher == nil && e.Name == l.name:
			l = l.removeWhere(nil)
			l.inLabels = false
		case e.Matcher != nil && e.Matcher.Name == l.name && !l.removed:
			l = l.removeWhere(l.valueMatches(e.Matcher))
		}
	}
	return l
}

// keep is l after a `| keep` with entries; an empty list keeps every label.
func (l syntheticLabel) keep(entries []syntax.NamedLabelMatcher) syntheticLabel {
	if len(entries) == 0 {
		return l
	}
	kept, unconditional := keepPredicateForKey(entries, l.name, l.valueMatches)
	switch {
	case unconditional:
	case kept == nil:
		l = l.removeWhere(nil)
		l.inLabels = false
	case !l.removed:
		l.survives = andExpr(l.survives, kept)
	}
	return l
}

// parsed is l after a parser stage. The reference extracts a key that a
// label of the record holds as `<key>_extracted`, so the stage writes the
// label itself only on a row without the value.
func (l syntheticLabel) parsed() syntheticLabel {
	l.inLabels = l.inLabels || !l.asDerived()
	return l
}

// written is l after a stage set the label name in the labels map on the
// rows for which cond holds, every row for a nil cond.
func (l syntheticLabel) written(name string, cond chplan.Expr) syntheticLabel {
	if name != l.name {
		return l
	}
	l = l.removeWhere(cond)
	l.inLabels = true
	return l
}

// renamedAway is l after a stage deleted the label name.
func (l syntheticLabel) renamedAway(name string) syntheticLabel {
	if name != l.name {
		return l
	}
	l = l.removeWhere(nil)
	l.inLabels = false
	return l
}

// syntheticLabels are the synthetic labels of a row: the derived level, the
// labels the stream selector matched through a top-level column
// ([selectorMatchedLabels]), and the top-level columns an aggregation over
// the pipeline groups by.
type syntheticLabels struct {
	level   syntheticLabel
	matched []syntheticLabel
	columns []syntheticLabel
	// changes are what the stages so far did to a synthetic label, in
	// pipeline order.
	changes []func(syntheticLabel) syntheticLabel
}

// replayed is label, one the record holds, after the stages so far.
func (l syntheticLabels) replayed(label syntheticLabel) syntheticLabel {
	for _, change := range l.changes {
		label = change(label)
	}
	return label
}

// named returns the level or the matched label called name.
func (l syntheticLabels) named(name string) (syntheticLabel, bool) {
	if isDetectedLevelLabel(name) {
		return l.level, true
	}
	for _, m := range l.matched {
		if m.name == name {
			return m, true
		}
	}
	return syntheticLabel{}, false
}

// each returns the labels after a stage that does change to every one of
// them.
func (l syntheticLabels) each(change func(syntheticLabel) syntheticLabel) *syntheticLabels {
	changed := func(labels []syntheticLabel) []syntheticLabel {
		out := make([]syntheticLabel, len(labels))
		for i, label := range labels {
			out[i] = change(label)
		}
		return out
	}
	return &syntheticLabels{
		level: change(l.level), matched: changed(l.matched), columns: changed(l.columns),
		changes: append(slices.Clip(l.changes), change),
	}
}
