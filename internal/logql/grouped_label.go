package logql

import (
	"slices"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
)

// groupedLabel is a label the reference groups a pipeline's samples by where
// it extracts them ([lowerCtx.groupsSamples], or a range aggregation's own
// `by (...)`). There a label some stage deleted from the row groups as empty,
// even when a later stage writes it again: the reference's
// LabelsBuilder.withResult skips each name in its deleted set, which a write
// does not clear.
type groupedLabel struct {
	name string
	// deleted is the per-row predicate that a stage so far deleted the
	// label; nil when none can have.
	deleted chplan.Expr
	// rewritten is set when a stage after such a deletion can have written
	// the label. Until then a row the label was deleted from has no value for
	// it, and the deletion needs no test.
	rewritten bool
	// formatted is set when a `| label_format` can have written the label.
	formatted bool
	// failed is the per-row predicate that a `| json` stage failed on the row
	// before the last stage that can have written the label, an error the labels
	// map does not record (#4971); nil when none can have. lastFailed is the
	// same for the stages since, which wrote nothing where they failed.
	failed, lastFailed chplan.Expr
	// parsed is what the parser stages do to the label under a range
	// aggregation's own `by (...)` ([pipelineRow.ownGrouping]).
	parsed parsedLabel
}

// newGroupedLabels are the labels names groups by. A reserved error label is
// not among them: `| drop` resets it rather than deletes it.
func newGroupedLabels(names []string) []groupedLabel {
	var out []groupedLabel
	for _, name := range names {
		if slices.Contains(specialLabels, name) {
			continue
		}
		out = append(out, groupedLabel{name: groupedName(name)})
	}
	return out
}

// groupedName is the label a grouping by name reads.
func groupedName(name string) string {
	if isDetectedLevelGroupingLabel(name) {
		return DetectedLevelLabel
	}
	return name
}

// deletedWhere is the grouped labels after a stage deleted each one on the
// rows for which cond holds; a nil cond holds on none.
func (r pipelineRow) deletedWhere(cond func(name string) chplan.Expr) []groupedLabel {
	out := slices.Clone(r.grouped)
	for i := range out {
		where := cond(out[i].name)
		if where == nil {
			continue
		}
		if settled, ok := where.(*chplan.LitBool); ok && !settled.V {
			continue
		}
		out[i].deleted = orExpr(out[i].deleted, where)
	}
	return out
}

// hasDeletable is the predicate that the row has label name for a stage to
// delete: that it is present ([pipelineRow.labelPresence]), and not merely as
// a stream attribute stored with an empty value, which to the reference is no
// label. A parser does not write that label either, since a key of its name
// collides with the attribute, but a `| label_format` does.
func (r pipelineRow) hasDeletable(name string) chplan.Expr {
	_, synthetic := r.synthetic.named(name)
	if synthetic || slices.ContainsFunc(r.grouped, func(g groupedLabel) bool { return g.formatted && g.name == name }) {
		return r.labelPresence(name)
	}
	var has chplan.Expr = &chplan.Binary{Op: chplan.OpNe, Left: r.labelValue(name), Right: &chplan.LitString{V: ""}}
	if r.s.AttributesColumn != "" {
		has = orExpr(has, structuredMetadataPresence(r.s, name))
	}
	if hasParserMergedLabels(r.labels, r.s) {
		stored := mapHasLabel(&chplan.ColumnRef{Name: r.s.ResourceAttributesColumn}, name)
		has = orExpr(has, andExpr(mapHasAny(r.labels, []string{name}), notExpr(stored)))
	}
	return has
}

// parsedBy is the grouped labels after the parser stage. Only the test of a
// deletion reads whether it failed, so a statement without one does not grow.
func (r pipelineRow) parsedBy(stage syntax.StageExpr) []groupedLabel {
	out := r.writtenBy(func(string) bool { return true })
	json := false
	switch st := stage.(type) {
	case *syntax.LineParserExpr:
		json = st.Op == syntax.OpParserTypeJSON
	case *syntax.JSONExpressionParserExpr:
		json = true
	}
	if json {
		for i := range out {
			out[i].lastFailed = orExpr(out[i].lastFailed, notJSONObject(r.line))
		}
	}
	return out
}

// writtenBy is the grouped labels after a stage that can write each label
// writes holds for.
func (r pipelineRow) writtenBy(writes func(name string) bool) []groupedLabel {
	out := slices.Clone(r.grouped)
	for i := range out {
		if !writes(out[i].name) {
			continue
		}
		out[i].rewritten = out[i].rewritten || out[i].deleted != nil
		if out[i].lastFailed != nil {
			out[i].failed, out[i].lastFailed = orExpr(out[i].failed, out[i].lastFailed), nil
		}
	}
	return out
}

// formattedAs is the grouped labels after a `| label_format` wrote name.
func (r pipelineRow) formattedAs(name string) []groupedLabel {
	out := r.writtenBy(func(written string) bool { return written == name })
	for i := range out {
		out[i].formatted = out[i].formatted || out[i].name == name
	}
	return out
}

// droppedGrouped is the grouped labels after a `| drop` with entries.
func (r pipelineRow) droppedGrouped(entries []syntax.NamedLabelMatcher) []groupedLabel {
	if slices.ContainsFunc(entries, func(e syntax.NamedLabelMatcher) bool { return e.Matcher == nil && e.Name == syntax.ErrorLabel }) {
		r.grouped = slices.Clone(r.grouped)
		for i := range r.grouped {
			r.grouped[i].failed, r.grouped[i].lastFailed = nil, nil
		}
	}
	return r.deletedWhere(func(name string) chplan.Expr {
		var deleted chplan.Expr
		for _, e := range entries {
			switch {
			case e.Matcher == nil && e.Name == name:
				return r.hasDeletable(name)
			case e.Matcher != nil && e.Matcher.Name == name:
				deleted = orExpr(deleted, r.labelMatches(e.Matcher))
			}
		}
		return deleted
	})
}

// keptGrouped is the grouped labels after a `| keep` with entries.
func (r pipelineRow) keptGrouped(entries []syntax.NamedLabelMatcher) []groupedLabel {
	return r.deletedWhere(func(name string) chplan.Expr {
		kept, unconditional := keepPredicateForKey(entries, name, r.labelMatches)
		switch {
		case unconditional:
			return nil
		case kept == nil:
			return r.hasDeletable(name)
		}
		return andExpr(r.hasDeletable(name), notExpr(kept))
	})
}

// groupedValue is value, the label name at the end of the pipeline, as the
// reference groups by it: empty on a row a stage deleted the label from
// ([groupedLabel]). A row that carries an error keeps the value, since the
// reference returns its labels ungrouped.
func (r pipelineRow) groupedValue(name string, value chplan.Expr) chplan.Expr {
	if i := slices.IndexFunc(r.grouped, func(g groupedLabel) bool { return g.name == groupedName(name) }); i >= 0 && value != nil {
		value = r.parsedValue(r.grouped[i], value)
	}
	deleted := r.deletedRewritten(name)
	if deleted == nil || value == nil {
		return value
	}
	return foldConditions(fnCall(chplan.FnIf, andExpr(notExpr(r.hasError()), chplan.CloneExpr(deleted)), &chplan.LitString{V: ""}, value))
}

// hasError is the predicate that the row carries an error, whose labels the
// reference returns ungrouped (LabelsBuilder.GroupedLabels).
func (r pipelineRow) hasError() chplan.Expr {
	return fnCall(chplan.FnMapContainsKey, chplan.CloneExpr(r.labels), &chplan.LitString{V: syntax.ErrorLabel})
}

// deletedRewritten is the predicate that a stage deleted the grouped label
// name from a row on which no `| json` failed, or nil when no later stage can
// have written it again.
func (r pipelineRow) deletedRewritten(name string) chplan.Expr {
	for _, g := range r.grouped {
		if !g.rewritten || g.name != groupedName(name) {
			continue
		}
		if g.failed == nil {
			return g.deleted
		}
		return andExpr(g.deleted, notExpr(g.failed))
	}
	return nil
}

// parsedLabel is what the parser stages of a pipeline can have done to a label
// that no later `| label_format` writes.
type parsedLabel int

const (
	// labelNotParsed is a label no parser stage extracts over a stored one.
	labelNotParsed parsedLabel = iota
	// labelKeptStored is one a parser stage can have extracted under its own
	// name although the row stores it under a dotted one.
	labelKeptStored
	// labelLeftEmpty is one a typed `| logfmt` names.
	labelLeftEmpty
)

// ownGrouping is the row for the `by (...)` of the range aggregation over sel
// itself, whose labels the reference takes from each sample as it extracts it.
//
//   - A parser stage extracts nothing over a stream label or structured
//     metadata, whichever way ResourceAttributes and LogAttributes spell it.
//   - A typed `| logfmt` sets every label it names to the empty string first,
//     which counts as extracting it, and stops once each label the query
//     requires is extracted. So a label it names groups as empty. That the
//     reference reads such a label when the query requires another one too is
//     part of its parser hints (#5022).
func (r pipelineRow) ownGrouping(sel syntax.LogSelectorExpr) pipelineRow {
	r.grouped = slices.Clone(r.grouped)
	for i, g := range r.grouped {
		_, synthetic := r.synthetic.named(g.name)
		if _, column := topLevelLogColumnFor(g.name, r.s); synthetic || column {
			continue
		}
		r.grouped[i].parsed = parsedIn(sel, g.name)
		if r.grouped[i].parsed != labelNotParsed {
			// The stored value does not show that a stage deleted the label.
			r.grouped[i].rewritten = g.deleted != nil
		}
	}
	return r
}

// parsedIn is what the parser stages of sel can have done to label name.
func parsedIn(sel syntax.LogSelectorExpr, name string) parsedLabel {
	pipe, ok := sel.(*syntax.PipelineExpr)
	if !ok {
		return labelNotParsed
	}
	out := labelNotParsed
	for _, stage := range pipe.MultiStages {
		if parsesLine(stage) && out == labelNotParsed && len(labelSpellings(name)) > 1 {
			out = labelKeptStored
		}
		switch st := stage.(type) {
		case *syntax.LogfmtExpressionParserExpr:
			if slices.ContainsFunc(st.Expressions, func(e syntax.LabelExtractionExpr) bool { return e.Identifier == name }) {
				out = labelLeftEmpty
			}
		case *syntax.LabelFmtExpr:
			if slices.ContainsFunc(st.Formats, func(f syntax.LabelFmt) bool { return f.Name == name }) {
				out = labelNotParsed
			}
		}
	}
	return out
}

// parsedValue is value, the label g names at the end of the pipeline, as
// [pipelineRow.ownGrouping] reads it.
func (r pipelineRow) parsedValue(g groupedLabel, value chplan.Expr) chplan.Expr {
	if g.parsed == labelNotParsed {
		return value
	}
	if g.parsed == labelLeftEmpty {
		value = &chplan.LitString{V: ""}
	}
	stored := mapHasLabel(&chplan.ColumnRef{Name: r.s.ResourceAttributesColumn}, g.name)
	if r.s.AttributesColumn != "" {
		stored = orExpr(stored, structuredMetadataPresence(r.s, g.name))
	}
	return fnCall(chplan.FnIf, stored, structuredOrStreamLookup(r.s, g.name), value)
}

// withoutRewritten is identity, a map keyed as ResourceAttributes is,
// without the grouped labels a stage wrote after another deleted them: each
// is among the entries added to it, at its [pipelineRow.groupedValue].
func (r pipelineRow) withoutRewritten(identity chplan.Expr) chplan.Expr {
	var keys []string
	for _, g := range r.grouped {
		if g.rewritten {
			keys = append(keys, labelSpellings(g.name)...)
		}
	}
	if keys == nil {
		return identity
	}
	return &chplan.MapWithoutKeys{Map: identity, Keys: keys}
}
