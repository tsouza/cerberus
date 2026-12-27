package logql

import (
	"slices"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// streamLabels is what a parser stage needs to know of a record's labels
// besides the labels map: its stream labels, whatever has happened to them
// since, as the stage renames an extracted key that is the name of one, and
// the record of what earlier stages extracted and wrote.
type streamLabels struct {
	// column is the ResourceAttributes map.
	column string
	// matched are the names of the labels the stream selector matched
	// through a top-level column ([selectorMatchedLabels]), which the
	// column need not hold.
	matched []string
	// recorded are the predicates, over a map lambda's key parameter, that
	// the label of that name is one a stage extracted or wrote: a parser that
	// does not name its labels leaves it as it is when one holds. It is empty
	// for a pipeline whose answer does not depend on it ([needRecord]).
	recorded []chplan.Expr
	// settled are the labels earlier stages deleted, wrote or kept.
	settled settledLabels
	// defineParsed defines what the current stage extracts as a column, for
	// the record; nil when no later stage needs it.
	defineParsed func(chplan.Expr) chplan.Expr
}

// storedStreamLabels is the stream labels of a query without matched
// labels: the ResourceAttributes map alone.
func storedStreamLabels(s schema.Logs) streamLabels {
	return streamLabels{column: s.ResourceAttributesColumn}
}

// selectorMatchedLabels returns every label the stream selector matched
// through a top-level OTel-CH column ([resourceFallbackColumn]) and could not
// have matched without, at the value the matcher read.
//
// Such a matcher reads the column and falls back to
// `ResourceAttributes[<label>]` only when the column is unset
// ([resourceAttributeFallbackLHS]), so it selects a row that carries the
// value only in the column. Loki answers a selector only with streams
// whose labels satisfy every matcher, and a stream without the label
// satisfies only a matcher that accepts the empty value. So each matcher
// that rejects the empty value — an equality on a non-empty value,
// `!= ""`, a regular expression that needs a character — contributes its
// label, and the value is never empty. A matcher that accepts the empty
// value (`!=`, `!~`, `=~ ".*"`) is satisfied by the labels as they are,
// and contributes nothing.
//
// An equality read its own literal, so the literal is the value; any
// other matcher contributes the expression it compared.
func selectorMatchedLabels(stream *syntax.MatchersExpr, s schema.Logs) []syntheticLabel {
	values := map[string]chplan.Expr{}
	var names []string
	for _, m := range stream.Mts {
		if m.Matches("") || !matchesThroughTopLevelColumn(m.Name, s) {
			continue
		}
		if _, seen := values[m.Name]; !seen {
			names = append(names, m.Name)
			values[m.Name] = matcherLHS(m.Name, s)
		}
		if m.Type == labels.MatchEqual {
			values[m.Name] = &chplan.LitString{V: m.Value}
		}
	}
	matched := make([]syntheticLabel, 0, len(names))
	for _, name := range names {
		matched = append(matched, syntheticLabel{name: name, value: values[name], read: structuredOver(s, name, values[name]), nonEmpty: true})
	}
	return matched
}

// matchesThroughTopLevelColumn reports whether a stream matcher on label
// reads a top-level OTel-CH column, in [matcherLHS]'s precedence: the
// `detected_level` family and the exporter-MATERIALIZED k8s.* columns
// are resolved before the top-level fallback, and neither leaves the row
// without the label.
func matchesThroughTopLevelColumn(label string, s schema.Logs) bool {
	if isDetectedLevelLabel(label) {
		return false
	}
	if _, ok := materializedColumnFor(label, s); ok {
		return false
	}
	return resourceFallbackColumn(s, label) != ""
}

// withoutMatched is m, a map keyed as ResourceAttributes is, without the
// entries that are a matched label in any spelling. A series identity takes
// the matched labels from [pipelineRow.withSynthesized] instead: the HTTP
// response answers every spelling as one label, so a record that stores
// `service.name` beside the matched `service_name` is of the same series as
// one that does not.
func (l streamLabels) withoutMatched(m chplan.Expr) chplan.Expr {
	if len(l.matched) == 0 {
		return m
	}
	var keys []string
	for _, name := range l.matched {
		keys = append(keys, labelSpellings(name)...)
	}
	return &chplan.MapWithoutKeys{Map: m, Keys: keys}
}

// withMatchedLabelsWhere is r with only those of the matched labels whose name
// reads accepts.
func (r pipelineRow) withMatchedLabelsWhere(reads func(name string) bool) pipelineRow {
	unread := func(name string) bool { return !reads(name) }
	if !slices.ContainsFunc(r.stream.matched, unread) {
		return r
	}
	r.stream.matched = slices.DeleteFunc(slices.Clone(r.stream.matched), unread)
	r.synthetic.matched = slices.DeleteFunc(slices.Clone(r.synthetic.matched), func(l syntheticLabel) bool { return unread(l.name) })
	return r
}

// labelSpellings is every key a map of OTel attributes can hold label name
// under: the name itself, and the dotted OTel spellings of a name with an
// underscore.
func labelSpellings(name string) []string {
	if format.PromLabelNeedsDottedFallback(name) {
		return format.PromLabelToOTelCandidates(name)
	}
	return []string{name}
}

// has reports whether name is a matched label.
func (l streamLabels) has(name string) bool {
	return slices.Contains(l.matched, name)
}

// collides is the predicate that a parser stage's key is the name of a
// stream label, which the reference then extracts as `<key>_extracted`.
func (l streamLabels) collides(key chplan.Expr) chplan.Expr {
	stored := fnCall(chplan.FnMapContainsKey, &chplan.ColumnRef{Name: l.column}, key)
	if len(l.matched) == 0 {
		return stored
	}
	names := make([]chplan.Expr, len(l.matched))
	for i, name := range l.matched {
		names[i] = &chplan.LitString{V: name}
	}
	return foldConditions(&chplan.Binary{
		Op: chplan.OpOr, Left: &chplan.InList{Left: chplan.CloneExpr(key), List: names}, Right: stored,
	})
}
