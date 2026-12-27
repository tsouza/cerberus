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

// writtenBy is the grouped labels after a stage that can write each label
// writes holds for.
func (r pipelineRow) writtenBy(writes func(name string) bool) []groupedLabel {
	out := slices.Clone(r.grouped)
	for i := range out {
		out[i].rewritten = out[i].rewritten || out[i].deleted != nil && writes(out[i].name)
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
// name, or nil when no later stage can have written it again.
func (r pipelineRow) deletedRewritten(name string) chplan.Expr {
	for _, g := range r.grouped {
		if g.rewritten && g.name == groupedName(name) {
			return g.deleted
		}
	}
	return nil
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
