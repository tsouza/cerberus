package logql

import (
	"maps"
	"strings"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/qlcommon"
	"github.com/tsouza/cerberus/internal/schema"
)

// labelReads answers what a row holds under a label name, given labels, the
// row's labels map. It reports false for a name to read in the row's maps: one
// the last stage extracted or wrote there, or an error label, which a label
// filter writes to the labels map.
//
// A stage that extracts no names changes a label by its name and value
// alone, so the label at any point follows from the one the table stores, or
// from the one a parser left in the maps, and the stages between. A read
// built that way holds the label's own expression once for each such stage;
// a read of the maps the stages build holds the outcome of every stage for
// every spelling, which ClickHouse expands at each reference.
type labelReads func(labels chplan.Expr, name string) (keyRead, bool)

// isErrorLabel reports whether name is one of the labels the reference keeps
// the errors of a line under.
func isErrorLabel(name string) bool {
	return name == syntax.ErrorLabel || name == syntax.ErrorDetailsLabel || name == syntax.PreserveErrorLabel
}

// storedReads reads the maps the table stores, under every OTel spelling of
// the name, as a stage's own maps are read ([mapRead]): the stream label ahead
// of structured metadata of the same name, which the reference renames with
// [duplicateSuffix].
func storedReads(s schema.Logs) labelReads {
	return func(_ chplan.Expr, name string) (keyRead, bool) {
		if isErrorLabel(name) {
			return keyRead{}, false
		}
		stream := &chplan.ColumnRef{Name: s.ResourceAttributesColumn}
		present := labelPresenceOnMap(s, stream, name)
		for _, spelling := range labelSpellings(name)[1:] {
			present = orExpr(present, liveMapPresence(stream, spelling))
		}
		return keyRead{present: present, value: mapRead(s, stream, name).value}, true
	}
}

// read is what row holds under name, or false when only the row's maps tell.
func (r pipelineRow) read(name string) (keyRead, bool) {
	if r.reads == nil {
		return keyRead{}, false
	}
	return r.reads(r.labels, name)
}

// followed is what row holds under name for the reads of a later stage:
// [pipelineRow.read], or else what the row's maps hold. It reports false for
// an error label.
func (r pipelineRow) followed(name string) (keyRead, bool) {
	if got, ok := r.read(name); ok {
		return got, true
	}
	if isErrorLabel(name) {
		return keyRead{}, false
	}
	return mapRead(r.s, r.labels, name), true
}

// mapRead is what labels, a map a stage built, and then the structured
// metadata hold under name. A parser keeps a stream label under the spelling
// the table stores it under, so every spelling is read.
func mapRead(s schema.Logs, labelsMap chplan.Expr, name string) keyRead {
	spellings := labelSpellings(name)
	inLabels := liveMapPresence(labelsMap, name)
	for _, spelling := range spellings[1:] {
		inLabels = orExpr(inLabels, liveMapPresence(chplan.CloneExpr(labelsMap), spelling))
	}
	value := qlcommon.OTelDottedFallbackChain(labelsMap, spellings)
	if s.AttributesColumn == "" {
		return keyRead{present: inLabels, value: value}
	}
	return keyRead{
		present: orExpr(inLabels, structuredMetadataPresence(s, name)),
		value:   fnCall(chplan.FnIf, chplan.CloneExpr(inLabels), value, attributeLookupColumn(s.AttributesColumn, name)),
	}
}

// staged is [pipelineRow.read] on a row whose labels a stage changed. It
// reports false on any other row, whose labels [structuredOrStreamLookup] reads.
func (r pipelineRow) staged(name string) (keyRead, bool) {
	if col, ok := r.labels.(*chplan.ColumnRef); ok && col.Name == r.s.ResourceAttributesColumn {
		return keyRead{}, false
	}
	return r.read(name)
}

// filterRead is [pipelineRow.staged] for a label filter, which reads which map
// holds the label as the stage's own maps do ([presenceFromKeys]).
func (r pipelineRow) filterRead(name string) (keyRead, bool) {
	got, ok := r.staged(name)
	if ok && r.keyed != nil {
		got.value = presenceFromKeys(got.value, r.keyed)
	}
	return got, ok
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
	return func(_ chplan.Expr, name string) (keyRead, bool) {
		before, ok := r.followed(name)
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
type formattedLabels map[string]func(name string) (keyRead, bool)

// written is f after the stage wrote name, on some rows or on all, over
// before, the reads of the row it runs on.
func (f formattedLabels) written(name string, before func(string) (keyRead, bool)) formattedLabels {
	out := maps.Clone(f)
	switch unwritten, changed := f[name]; {
	case !changed:
		out[name] = before
	case unwritten == nil:
		out[name] = func(string) (keyRead, bool) { return *absentKey(), true }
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
// writes is in the labels map under its own name; over a label that is read
// in row's maps, it is read in the maps the stage leaves.
func (f formattedLabels) reads(row pipelineRow) labelReads {
	return func(labelsMap chplan.Expr, name string) (keyRead, bool) {
		unwritten, changed := f[name]
		switch {
		case !changed:
			return row.followed(name)
		case unwritten == nil:
			return *absentKey(), true
		}
		was, ok := unwritten(name)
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
