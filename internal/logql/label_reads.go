package logql

import (
	"strings"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// labelReads answers what a row holds under a label name. The label is the
// record's own, the first value that is not empty of those the stream and
// then the structured metadata store under any spelling of the name, or else
// the one a stage put in the labels map: the reference extracts a key that a
// label of the record holds under another name ([duplicateSuffix]), as it
// does a structured-metadata key the stream has, and a `| label_format`
// deletes the record's label where it writes its own.
//
// A stage that is not a parser changes a label by its name and value alone, so
// the label at any point follows from the stored one, or from the one a parser
// left in the maps, and the stages between. A read built that way holds the
// label's own expression once for each such stage; a read of the maps the
// stages build holds the outcome of every stage for every spelling, which
// ClickHouse expands at each reference.
type labelReads struct {
	// record is what the stages left of the record's own label.
	record func(name string) keyRead
	// label is what the row holds, given labels, its labels map.
	label func(labels chplan.Expr, name string) keyRead
	// parsed reports whether a parser can have put name in the labels map.
	parsed func(name string) bool
	// empty reports whether the row can have the label name with an empty
	// value. The reference's bare `| logfmt` extracts no such label, and
	// cerberus's puts one in the labels map ([labelReads.absentIfEmpty]).
	empty func(name string) bool
	// changed is set once a stage other than a parser changed a label.
	changed bool
}

// isErrorLabel reports whether name is one of the labels the reference keeps
// the errors of a line under.
func isErrorLabel(name string) bool {
	return name == syntax.ErrorLabel || name == syntax.ErrorDetailsLabel || name == syntax.PreserveErrorLabel
}

// storedReads is the reads of a row no stage changed, whose stream has matched
// beside the labels it stores. The reference has no label whose value is empty,
// so neither has the record.
func storedReads(s schema.Logs, matched []matchedLabel) labelReads {
	record := func(name string) keyRead {
		if l, ok := (streamLabels{matched: matched}).find(name); ok {
			return keyRead{present: &chplan.LitBool{V: true}, value: chplan.CloneExpr(l.value)}
		}
		values := spelledValues(&chplan.ColumnRef{Name: s.ResourceAttributesColumn}, name)
		if s.AttributesColumn != "" {
			values = append(values, spelledValues(&chplan.ColumnRef{Name: s.AttributesColumn}, name)...)
		}
		return keyRead{present: anyHeld(values), value: firstHeld(values)}
	}
	return labelReads{
		record: record,
		label:  func(_ chplan.Expr, name string) keyRead { return record(name) },
		parsed: func(string) bool { return false },
		empty:  func(string) bool { return false },
	}
}

// read is what row holds under name. It reports false for an error label,
// which a label filter writes to the labels map.
func (r pipelineRow) read(name string) (keyRead, bool) {
	if isErrorLabel(name) {
		return keyRead{}, false
	}
	if r.reads.label == nil {
		// A query without a pipeline.
		return storedReads(r.s, r.stream.matched).record(name), true
	}
	return r.reads.label(r.labels, name), true
}

// stagedRead is [pipelineRow.read] for a label filter, a grouping and the source
// of an unwrap. It reports false where no stage but a parser changed the label
// and a record can store it under its own name alone:
// [structuredOrStreamLookupOnMap] reads that one, and does not find the stream's
// label under another spelling.
func (r pipelineRow) stagedRead(name string) (keyRead, bool) {
	if _, matched := r.stream.find(name); matched {
		return r.read(name)
	}
	if col, ok := r.labels.(*chplan.ColumnRef); ok && col.Name == r.s.ResourceAttributesColumn {
		return keyRead{}, false
	}
	if r.reads.parsed(name) && !r.reads.changed && !hasOtherSpellings(name) {
		return keyRead{}, false
	}
	return r.read(name)
}

// hasOtherSpellings reports whether a map of OTel attributes can hold label
// name under a key that is not the name.
func hasOtherSpellings(name string) bool { return len(labelSpellings(name)) > 1 }

// orInMap is k, or what labelsMap holds under name on a row that k is absent
// from.
func (k keyRead) orInMap(labelsMap chplan.Expr, name string) keyRead {
	inMap := liveMapPresence(chplan.CloneExpr(labelsMap), name)
	value := &chplan.MapAccess{Map: chplan.CloneExpr(labelsMap), Key: &chplan.LitString{V: name}}
	if lit, ok := k.value.(*chplan.LitString); ok && lit.V == "" {
		return keyRead{present: inMap, value: value}
	}
	values := []chplan.Expr{k.value}
	if chain, ok := k.value.(*chplan.FuncCall); ok && chain.Fn == chplan.FnMultiIf {
		// The record's values stay one chain of [firstHeld].
		values = nil
		for i := 1; i < len(chain.Args); i += 2 {
			values = append(values, chain.Args[i])
		}
		values = append(values, chain.Args[len(chain.Args)-1])
	}
	return keyRead{present: orExpr(k.present, inMap), value: firstHeld(append(values, value)), inMap: chplan.CloneExpr(inMap)}
}

// spelledValues are the values m holds under each spelling of name.
func spelledValues(m chplan.Expr, name string) []chplan.Expr {
	var values []chplan.Expr
	for _, spelling := range labelSpellings(name) {
		values = append(values, &chplan.MapAccess{Map: chplan.CloneExpr(m), Key: &chplan.LitString{V: spelling}})
	}
	return values
}

// firstHeld is the first of values that is not empty, or empty.
func firstHeld(values []chplan.Expr) chplan.Expr {
	last := len(values) - 1
	if last == 0 {
		return values[0]
	}
	var args []chplan.Expr
	for _, value := range values[:last] {
		args = append(args, isHeld(value), value)
	}
	return fnCall(chplan.FnMultiIf, append(args, values[last])...)
}

// anyHeld is the predicate that one of values is not empty.
func anyHeld(values []chplan.Expr) chplan.Expr {
	var held chplan.Expr
	for _, value := range values {
		held = orExpr(held, isHeld(value))
	}
	return held
}

// isHeld is the predicate that value is not empty.
func isHeld(value chplan.Expr) chplan.Expr {
	return &chplan.Binary{Op: chplan.OpNe, Left: chplan.CloneExpr(value), Right: &chplan.LitString{V: ""}}
}

// holdsWhere is k on the rows for which kept holds, and absent elsewhere.
func (k keyRead) holdsWhere(kept chplan.Expr) keyRead {
	return keyRead{
		present: foldConditions(&chplan.Binary{Op: chplan.OpAnd, Left: k.present, Right: kept}),
		value:   foldConditions(fnCall(chplan.FnIf, chplan.CloneExpr(kept), k.value, &chplan.LitString{V: ""})),
	}
}

// through is row's reads after a stage that is no parser and changes what a
// name holds, before, to after(name, before).
func (r pipelineRow) through(after func(name string, before keyRead) keyRead) *labelReads {
	return &labelReads{
		record:  func(name string) keyRead { return after(name, r.reads.record(name)) },
		label:   func(_ chplan.Expr, name string) keyRead { return after(name, r.reads.label(r.labels, name)) },
		parsed:  r.reads.parsed,
		empty:   r.reads.empty,
		changed: true,
	}
}

// incoming is row's reads for a stage that defines more than one labels map:
// what it does not change is read as row holds it.
func (r pipelineRow) incoming() labelReads {
	return *r.through(func(_ string, before keyRead) keyRead { return before })
}

// droppedReads is row's reads after a `| drop` with entries.
func (r pipelineRow) droppedReads(entries []syntax.NamedLabelMatcher) *labelReads {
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
func (r pipelineRow) keptReads(entries []syntax.NamedLabelMatcher) *labelReads {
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

// written is r, the reads a `| label_format` has left so far, after a format
// wrote name to the labels map on the rows for which where holds, or on every
// row when it is nil.
func (r labelReads) written(name string, where chplan.Expr) labelReads {
	out := r.without(name)
	out.empty = func(read string) bool { return read == name || r.empty(read) }
	if where != nil {
		out.record = func(read string) keyRead {
			if read != name {
				return r.record(read)
			}
			return r.record(name).holdsWhere(notExpr(chplan.CloneExpr(where)))
		}
	}
	out.label = func(labelsMap chplan.Expr, read string) keyRead {
		before := r.label(labelsMap, read)
		if read != name {
			return before
		}
		value := &chplan.MapAccess{Map: chplan.CloneExpr(labelsMap), Key: &chplan.LitString{V: name}}
		if where == nil {
			return keyRead{present: &chplan.LitBool{V: true}, value: value}
		}
		return keyRead{
			present: orExpr(chplan.CloneExpr(where), before.present),
			value:   fnCall(chplan.FnIf, chplan.CloneExpr(where), value, before.value),
		}
	}
	return out
}

// without is r after a format deleted name.
func (r labelReads) without(name string) labelReads {
	return labelReads{
		record: func(read string) keyRead {
			if read == name {
				return *absentKey()
			}
			return r.record(read)
		},
		label: func(labelsMap chplan.Expr, read string) keyRead {
			if read == name {
				return *absentKey()
			}
			return r.label(labelsMap, read)
		},
		parsed:  r.parsed,
		empty:   r.empty,
		changed: true,
	}
}

// parsedReads is row's reads after a parser that writes names to the labels
// map, or names known only per row when names is nil. A name the record has a
// label of is written with [duplicateSuffix].
func (r pipelineRow) parsedReads(names map[string]chplan.Expr) *labelReads {
	writes := func(name string) bool {
		_, extracted := names[strings.TrimSuffix(name, duplicateSuffix)]
		return names == nil || extracted
	}
	return &labelReads{
		record: r.reads.record,
		label: func(labelsMap chplan.Expr, name string) keyRead {
			if !writes(name) {
				return r.reads.label(r.labels, name)
			}
			return r.reads.record(name).orInMap(labelsMap, name)
		},
		parsed:  func(name string) bool { return writes(name) || r.reads.parsed(name) },
		empty:   func(name string) bool { return writes(name) || r.reads.empty(name) },
		changed: r.reads.changed,
	}
}

// absentIfEmpty reports whether name is in the labels map from a bare
// `| logfmt` alone, so that an empty value there stands for no label.
func (r labelReads) absentIfEmpty(name string) bool {
	return r.parsed(name) && !r.empty(name)
}
