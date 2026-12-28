package logql

import (
	"maps"
	"strings"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// labelReads answers what a row holds under a label name, whichever OTel
// spelling the table stores it under, given labels, the row's labels map. It
// reports false for a name that only the row's maps tell: one a
// `| pattern` extracts, or an error label, which a label filter writes to the
// labels map.
//
// Until a stage extracts names that are known only per row, a stage changes
// a label by its name and value alone, so the label at any point follows
// from the one the table stores and the stages between. A read built that
// way holds each stored spelling once; a read of the maps the stages build
// holds, for each spelling, the outcome of every stage for that key.
type labelReads func(labels chplan.Expr, name string) (keyRead, bool)

// afterStage is r on a row a stage ran on. A filter there reads the presence
// of a key as the stage's own maps do ([presenceFromKeys]).
func (r labelReads) afterStage(s schema.Logs) labelReads {
	return func(labelsMap chplan.Expr, name string) (keyRead, bool) {
		got, ok := r(labelsMap, name)
		if !ok {
			return keyRead{}, false
		}
		columns := logMapColumns(s)
		return keyRead{present: presenceFromKeys(got.present, columns), value: presenceFromKeys(got.value, columns)}, true
	}
}

// storedReads reads the maps the table stores.
func storedReads(s schema.Logs) labelReads {
	return func(_ chplan.Expr, name string) (keyRead, bool) {
		if name == syntax.ErrorLabel || name == syntax.ErrorDetailsLabel || name == syntax.PreserveErrorLabel {
			return keyRead{}, false
		}
		stream := &chplan.ColumnRef{Name: s.ResourceAttributesColumn}
		present := labelPresenceOnMap(s, stream, name)
		for _, spelling := range labelSpellings(name)[1:] {
			present = orExpr(present, liveMapPresence(stream, spelling))
		}
		return keyRead{present: present, value: structuredOrStreamLookup(s, name)}, true
	}
}

// read is what row holds under name, or false when only the row's maps tell.
func (r pipelineRow) read(name string) (keyRead, bool) {
	if r.reads == nil {
		return keyRead{}, false
	}
	return r.reads(r.labels, name)
}

// holdsWhere is k on the rows for which kept holds, and absent elsewhere.
func (k keyRead) holdsWhere(kept chplan.Expr) keyRead {
	return keyRead{
		present: foldConditions(&chplan.Binary{Op: chplan.OpAnd, Left: k.present, Right: kept}),
		value:   foldConditions(fnCall(chplan.FnIf, chplan.CloneExpr(kept), k.value, &chplan.LitString{V: ""})),
	}
}

// through is row's reads after a stage that changes what the row holds under
// a name, before, to after(name, before).
func (r pipelineRow) through(after func(name string, before keyRead) keyRead) labelReads {
	if r.reads == nil {
		return nil
	}
	return func(_ chplan.Expr, name string) (keyRead, bool) {
		before, ok := r.read(name)
		if !ok {
			return keyRead{}, false
		}
		return after(name, before), true
	}
}

// droppedReads is row's reads after a `| drop` with entries.
func (r pipelineRow) droppedReads(entries []syntax.NamedLabelMatcher) labelReads {
	return r.through(func(name string, before keyRead) keyRead {
		var dropped chplan.Expr
		for _, e := range entries {
			switch {
			case e.Matcher == nil && e.Name == name:
				return *absentKey()
			case e.Matcher != nil && e.Matcher.Name == name:
				dropped = orExpr(dropped, matcherOn(chplan.CloneExpr(before.value), e.Matcher))
			}
		}
		if dropped == nil {
			return before
		}
		return before.holdsWhere(notExpr(dropped))
	})
}

// keptReads is row's reads after a `| keep` with entries.
func (r pipelineRow) keptReads(entries []syntax.NamedLabelMatcher) labelReads {
	return r.through(func(name string, before keyRead) keyRead {
		kept, unconditional := keepPredicateForKey(entries, name, func(m *labels.Matcher) chplan.Expr {
			return matcherOn(chplan.CloneExpr(before.value), m)
		})
		switch {
		case unconditional:
			return before
		case kept == nil:
			return *absentKey()
		}
		return before.holdsWhere(kept)
	})
}

// extractedReads is row's reads after a stage that extracts names: each goes
// to the labels map under its own name, or under its name with
// [duplicateSuffix] when the record has a label of that name.
func (r pipelineRow) extractedReads(names map[string]chplan.Expr) labelReads {
	if r.reads == nil {
		return nil
	}
	return func(_ chplan.Expr, name string) (keyRead, bool) {
		if _, extracted := names[strings.TrimSuffix(name, duplicateSuffix)]; extracted {
			return keyRead{}, false
		}
		return r.read(name)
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
		out[name] = func(chplan.Expr, string) (keyRead, bool) { return *absentKey(), true }
	}
	return out
}

// deleted is f after the stage deleted name.
func (f formattedLabels) deleted(name string) formattedLabels {
	out := maps.Clone(f)
	out[name] = nil
	return out
}

// reads is what the stage leaves of row, the row it runs on. A label it
// writes is in the labels map under its own name.
func (f formattedLabels) reads(row pipelineRow) labelReads {
	if row.reads == nil {
		return nil
	}
	return func(labelsMap chplan.Expr, name string) (keyRead, bool) {
		unwritten, changed := f[name]
		switch {
		case !changed:
			return row.read(name)
		case unwritten == nil:
			return *absentKey(), true
		}
		was, ok := unwritten(row.labels, name)
		if !ok {
			return keyRead{}, false
		}
		inMap := liveMapPresence(labelsMap, name)
		return keyRead{
			present: orExpr(inMap, was.present),
			value: fnCall(chplan.FnIf, chplan.CloneExpr(inMap),
				&chplan.MapAccess{Map: chplan.CloneExpr(labelsMap), Key: &chplan.LitString{V: name}}, was.value),
		}, true
	}
}
