package logql

import (
	"maps"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// labelReads answers what a row holds under a label name, whichever OTel
// spelling the table stores it under, given labels, the row's labels map.
//
// Until a parser stage runs, a stage changes a label by its name and value
// alone, so the label at any point follows from the one the table stores and
// the stages between. A read built that way holds each stored spelling once;
// a read of the maps the stages build holds, for each spelling, the outcome
// of every stage for that key.
type labelReads func(labels chplan.Expr, name string) keyRead

// afterStage is r on a row a stage ran on. A filter there reads the presence
// of a key as the stage's own maps do ([presenceFromKeys]).
func (r labelReads) afterStage(s schema.Logs) labelReads {
	return func(labelsMap chplan.Expr, name string) keyRead {
		got, columns := r(labelsMap, name), logMapColumns(s)
		return keyRead{present: presenceFromKeys(got.present, columns), value: presenceFromKeys(got.value, columns)}
	}
}

// storedReads reads the maps the table stores.
func storedReads(s schema.Logs) labelReads {
	return func(_ chplan.Expr, name string) keyRead {
		present := labelPresenceOnMap(s, &chplan.ColumnRef{Name: s.ResourceAttributesColumn}, name)
		for _, spelling := range labelSpellings(name)[1:] {
			present = orExpr(present, liveMapPresence(&chplan.ColumnRef{Name: s.ResourceAttributesColumn}, spelling))
		}
		return keyRead{present: present, value: structuredOrStreamLookup(s, name)}
	}
}

// read is what row holds under name, or false when only the row's maps tell:
// after a parser stage, and for the error labels, which a label filter
// writes to the labels map.
func (r pipelineRow) read(name string) (keyRead, bool) {
	if r.reads == nil || isReservedErrorLabel(name) {
		return keyRead{}, false
	}
	return r.reads(r.labels, name), true
}

// isReservedErrorLabel reports whether name is one of the labels
// [specialLabelKeyPredicate] matches.
func isReservedErrorLabel(name string) bool {
	return name == syntax.ErrorLabel || name == syntax.ErrorDetailsLabel || name == syntax.PreserveErrorLabel
}

// holdsWhere is k on the rows for which kept holds, and absent elsewhere.
func (k keyRead) holdsWhere(kept chplan.Expr) keyRead {
	return keyRead{
		present: foldConditions(&chplan.Binary{Op: chplan.OpAnd, Left: k.present, Right: kept}),
		value:   foldConditions(fnCall(chplan.FnIf, chplan.CloneExpr(kept), k.value, &chplan.LitString{V: ""})),
	}
}

// droppedReads is row's reads after a `| drop` with entries.
func (r pipelineRow) droppedReads(entries []syntax.NamedLabelMatcher) labelReads {
	if r.reads == nil {
		return nil
	}
	return func(_ chplan.Expr, name string) keyRead {
		out := r.reads(r.labels, name)
		var dropped chplan.Expr
		for _, e := range entries {
			switch {
			case e.Matcher == nil && e.Name == name:
				return *absentKey()
			case e.Matcher != nil && e.Matcher.Name == name:
				dropped = orExpr(dropped, matcherOn(chplan.CloneExpr(out.value), e.Matcher))
			}
		}
		if dropped == nil {
			return out
		}
		return out.holdsWhere(notExpr(dropped))
	}
}

// keptReads is row's reads after a `| keep` with entries.
func (r pipelineRow) keptReads(entries []syntax.NamedLabelMatcher) labelReads {
	if r.reads == nil {
		return nil
	}
	return func(_ chplan.Expr, name string) keyRead {
		out := r.reads(r.labels, name)
		kept, unconditional := keepPredicateForKey(entries, name, func(m *labels.Matcher) chplan.Expr { return matcherOn(chplan.CloneExpr(out.value), m) })
		switch {
		case unconditional:
			return out
		case kept == nil:
			return *absentKey()
		}
		return out.holdsWhere(kept)
	}
}

// formattedLabels are the labels a `| label_format` changes, by name: what a
// row holds under the name where the stage did not write it, nil when the
// stage only deleted it.
type formattedLabels map[string]labelReads

// written is f after the stage wrote name, on some rows or on all, over
// before, the reads of the row it runs on.
func (f formattedLabels) written(name string, before labelReads) formattedLabels {
	out := maps.Clone(f)
	switch unwritten, changed := f[name]; {
	case !changed:
		out[name] = before
	case unwritten == nil:
		out[name] = func(chplan.Expr, string) keyRead { return *absentKey() }
	}
	return out
}

// deleted is f after the stage deleted name.
func (f formattedLabels) deleted(name string) formattedLabels {
	out := maps.Clone(f)
	out[name] = nil
	return out
}

// reads is what the stage leaves of before, the reads of the row it runs on.
// A label it writes is in the labels map under its own name.
func (f formattedLabels) reads(row pipelineRow) labelReads {
	if row.reads == nil {
		return nil
	}
	return func(labelsMap chplan.Expr, name string) keyRead {
		unwritten, changed := f[name]
		switch {
		case !changed:
			return row.reads(row.labels, name)
		case unwritten == nil:
			return *absentKey()
		}
		was := unwritten(row.labels, name)
		inMap := liveMapPresence(labelsMap, name)
		return keyRead{
			present: orExpr(inMap, was.present),
			value: fnCall(chplan.FnIf, chplan.CloneExpr(inMap),
				&chplan.MapAccess{Map: chplan.CloneExpr(labelsMap), Key: &chplan.LitString{V: name}}, was.value),
		}
	}
}
