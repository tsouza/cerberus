package logql

import (
	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
)

// labelsBefore is what a parser stage finds: the labels it adds its own to,
// and which labels the stages before it extracted or wrote. The reference
// records each of those in its parser hints (LabelsBuilder.Set,
// ParserHint.Extracted), and no parser extracts a recorded label again: not
// over the value it has, and not once a stage deleted it either.
type labelsBefore struct {
	labels chplan.Expr
	stream streamLabels
	// written is set when labels can hold a label a stage extracted or wrote.
	written bool
	// deletedFrom are the labels maps before each stage that can have deleted
	// such a label.
	deletedFrom []chplan.Expr
	// required are the [requiredLabels].
	required []string
}

// before is what a parser stage finds in r.
func (r pipelineRow) before() labelsBefore {
	return labelsBefore{labels: r.labels, stream: r.stream, written: r.written, deletedFrom: r.deletedFrom, required: r.required}
}

// deleted is the predicate that a stage before deleted key after another
// extracted or wrote it, or nil when none can have. key is a name a parser
// stage gives a label, which is never that of a stream label.
func (b labelsBefore) deleted(key chplan.Expr) chplan.Expr {
	var deleted chplan.Expr
	for _, m := range b.deletedFrom {
		deleted = orExpr(deleted, fnCall(chplan.FnMapContainsKey, chplan.CloneExpr(m), chplan.CloneExpr(key)))
	}
	return deleted
}

// extracted is the predicate that a stage before extracted or wrote key, or
// nil when none can have.
func (b labelsBefore) extracted(key chplan.Expr) chplan.Expr {
	deleted := b.deleted(key)
	if !b.written {
		return deleted
	}
	return orExpr(deleted, fnCall(chplan.FnMapContainsKey, chplan.CloneExpr(b.labels), chplan.CloneExpr(key)))
}

// withoutDeleted is parsed, the labels a parser stage extracts, without those
// a stage before deleted.
func (b labelsBefore) withoutDeleted(parsed chplan.Expr) chplan.Expr {
	if deleted := b.deleted(&chplan.BareIdent{Name: projectionKeyParam}); deleted != nil {
		return mapFilterExpr(parsed, notExpr(deleted))
	}
	return parsed
}

// add is the labels after a parser stage that extracts parsed and skips each
// label extracted before: `| logfmt`, `| json`, `| unpack` and `| regexp`.
// parsed has the collision rename applied, so it names no stream label.
func (b labelsBefore) add(parsed chplan.Expr) chplan.Expr {
	if !b.written {
		return fnCall(chplan.FnMapMerge, b.labels, parsed)
	}
	return fnCall(chplan.FnMapUpdate, b.withoutDeleted(parsed), b.labels)
}

// setFound is the labels after a typed `| json`, which sets each of parsed it
// finds a value for, whatever was extracted before.
func (b labelsBefore) setFound(parsed chplan.Expr) chplan.Expr {
	if !b.written {
		return fnCall(chplan.FnMapMerge, b.labels, parsed)
	}
	return b.unlessComplete(b.labels, fnCall(chplan.FnMapUpdate, b.labels, mapFilterExpr(parsed, &chplan.Binary{
		Op:    chplan.OpOr,
		Left:  &chplan.Binary{Op: chplan.OpNe, Left: &chplan.BareIdent{Name: projectionValueParam}, Right: &chplan.LitString{V: ""}},
		Right: notExpr(fnCall(chplan.FnMapContainsKey, chplan.CloneExpr(b.labels), &chplan.BareIdent{Name: projectionKeyParam})),
	})))
}

// setNamed is the labels after a typed `| logfmt` with exprs, which sets every
// label it names, to the empty string where it finds no value. Only a name a
// stream label moved to `<name>_extracted` is skipped once extracted.
func (b labelsBefore) setNamed(parsed chplan.Expr, exprs []syntax.LabelExtractionExpr) chplan.Expr {
	if !b.written {
		return fnCall(chplan.FnMapMerge, b.labels, parsed)
	}
	key := &chplan.BareIdent{Name: projectionKeyParam}
	moved := make([]chplan.Expr, len(exprs))
	for i, e := range exprs {
		moved[i] = &chplan.LitString{V: e.Identifier + duplicateSuffix}
	}
	return b.unlessComplete(b.labels, fnCall(chplan.FnMapUpdate, b.labels, mapFilterExpr(parsed, notExpr(andExpr(
		&chplan.InList{Left: key, List: moved}, b.extracted(key),
	)))))
}

// unlessComplete is after, what a parser stage makes of a row, but before, what
// it found, on a row every required label was extracted from: there the
// reference runs no parser (Hints.NoLabels), and none fails.
func (b labelsBefore) unlessComplete(before, after chplan.Expr) chplan.Expr {
	complete := b.extractedAll(func(string) bool { return false })
	if complete == nil {
		return after
	}
	return fnCall(chplan.FnIf, complete, chplan.CloneExpr(before), after)
}

// extractedAll is the predicate that every required label is extracted, by a
// stage before or because named reports that this one names it. It is nil when
// that is so on no row. No stage extracts a stream label, whose name a parser
// moves out of the way, nor an error label.
func (b labelsBefore) extractedAll(named func(name string) bool) chplan.Expr {
	var all chplan.Expr
	for _, name := range b.required {
		if b.stream.has(name) || name == syntax.ErrorLabel || name == syntax.ErrorDetailsLabel {
			return nil
		}
		key := &chplan.LitString{V: name}
		if !named(name) {
			extracted := b.extracted(key)
			if extracted == nil {
				return nil
			}
			all = andExpr(all, extracted)
		}
		all = andExpr(all, notExpr(b.stream.collides(key)))
	}
	return all
}
