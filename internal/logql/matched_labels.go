package logql

import (
	"slices"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// matchedLabel is a label the stream selector matched through a top-level
// OTel-CH column ([resourceFallbackColumn]). The record can hold it in that
// column alone, where the ResourceAttributes map lacks it.
type matchedLabel struct {
	name string
	// value is what the matcher read, never empty.
	value chplan.Expr
	// column is the column, empty on a row whose ResourceAttributes map holds
	// the label instead, or nil where value is constant or the column a number.
	column chplan.Expr
}

// constant reports whether every record the selector answers has the same value.
func (l matchedLabel) constant() bool {
	_, ok := l.value.(*chplan.LitString)
	return ok
}

// matchedLabels returns the labels stream matched through a top-level column and
// could not have matched without.
//
// The reference answers a selector with streams whose labels satisfy every
// matcher, and a stream without the label satisfies one that accepts the empty
// value. So each matcher that rejects it (`="x"`, `!=""`, `=~".+"`) tells of a
// label its streams have, and one that accepts it (`!="x"`, `=~".*"`) of none.
func matchedLabels(stream *syntax.MatchersExpr, s schema.Logs) []matchedLabel {
	var out []matchedLabel
	for _, m := range stream.Mts {
		if m.Matches("") || !matchesThroughColumn(m.Name, s) {
			continue
		}
		i := slices.IndexFunc(out, func(l matchedLabel) bool { return l.name == m.Name })
		if i < 0 {
			i = len(out)
			l := matchedLabel{name: m.Name, value: matcherLHS(m.Name, s)}
			if col := resourceFallbackColumn(s, m.Name); !topLevelLogColumnIsNumeric(col, s) {
				l.column = &chplan.ColumnRef{Name: col}
			}
			out = append(out, l)
		}
		if m.Type == labels.MatchEqual {
			out[i].value, out[i].column = &chplan.LitString{V: m.Value}, nil
		}
	}
	return out
}

// storesLabel reports whether every record that matchers select has a value for
// the label name in its ResourceAttributes map: one of them rejects the empty
// value and reads that map alone.
func storesLabel(matchers []*labels.Matcher, name string, s schema.Logs) bool {
	return !isDetectedLevelLabel(name) && !matchesThroughColumn(name, s) &&
		slices.ContainsFunc(matchers, func(m *labels.Matcher) bool { return m.Name == name && !m.Matches("") })
}

// matchesThroughColumn reports whether [matcherLHS] reads a top-level column that
// holds a label of its own: the level is none, and what a materialized column
// holds the map does too.
func matchesThroughColumn(label string, s schema.Logs) bool {
	if isDetectedLevelLabel(label) {
		return false
	}
	if _, ok := materializedColumnFor(label, s); ok {
		return false
	}
	return resourceFallbackColumn(s, label) != ""
}

// streamLabels is the labels of a record's stream, whatever the stages did to
// them since: a parser names a key it extracts otherwise where the stream has a
// label of that name.
type streamLabels struct {
	// column is the ResourceAttributes map.
	column string
	// matched are the labels the stream has beside those of column.
	matched []matchedLabel
}

func storedStream(s schema.Logs) streamLabels {
	return streamLabels{column: s.ResourceAttributesColumn}
}

// find is the matched label name.
func (l streamLabels) find(name string) (matchedLabel, bool) {
	i := slices.IndexFunc(l.matched, func(m matchedLabel) bool { return m.name == name })
	if i < 0 {
		return matchedLabel{}, false
	}
	return l.matched[i], true
}

// holds reports whether name is a matched label.
func (l streamLabels) holds(name string) bool {
	_, matched := l.find(name)
	return matched
}

// has is the predicate that the stream has a label of the name key, the
// parameter of a lambda.
func (l streamLabels) has(key chplan.Expr) chplan.Expr {
	held := fnCall(chplan.FnArrayHas, fnCall(chplan.FnCast,
		fnCall(chplan.FnMapKeys, &chplan.ColumnRef{Name: l.column}),
		&chplan.LitString{V: labelNamesType}), key)
	if len(l.matched) == 0 {
		return held
	}
	names := make([]chplan.Expr, len(l.matched))
	for i, m := range l.matched {
		names[i] = &chplan.LitString{V: m.name}
	}
	return orExpr(&chplan.InList{Left: chplan.CloneExpr(key), List: names}, held)
}

// seriesMatched is the names of the matched labels to add to the identity of a
// series, whose labels map need not hold them, and whether they tell two series
// apart. One that is the same for every record, which a reader of the groups
// alone sees nothing of, is not among them.
func (r pipelineRow) seriesMatched(e *syntax.RangeAggregationExpr, lc lowerCtx) (names []string, varies bool) {
	for _, m := range r.stream.matched {
		same := m.constant() && r.labelsAsStored()
		varies = varies || !same
		if e.Left.Unwrap != nil && e.Left.Unwrap.Identifier == m.name || same && lc.readsOnlyGroups() {
			continue
		}
		names = append(names, m.name)
	}
	return names, varies
}

// matchedNames is the names of the matched labels.
func (l streamLabels) matchedNames() []string {
	var names []string
	for _, m := range l.matched {
		names = append(names, m.name)
	}
	return names
}

// withoutMatched is m, a map keyed as column is, less the matched labels in every
// spelling: the HTTP response answers them as one label.
func (l streamLabels) withoutMatched(m chplan.Expr) chplan.Expr {
	var keys []string
	for _, name := range l.matchedNames() {
		keys = append(keys, labelSpellings(name)...)
	}
	if keys == nil {
		return m
	}
	return &chplan.MapWithoutKeys{Map: m, Keys: keys}
}
