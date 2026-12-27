package logql

import (
	"slices"
	"strconv"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
)

const (
	// parsedLabelsPart names the column that holds what a parser stage
	// extracted, and formattedNamePart the ones that hold the name of a label
	// a `| label_format` wrote on some rows, followed by its position.
	parsedLabelsPart  = "parsed"
	formattedNamePart = "wrote"
)

// The reference records each label a stage extracts or writes, a record no
// deletion clears, and its parsers skip a recorded label (LabelsBuilder.Set,
// ParserHint.Extracted). So a label that a `| drop`, `| keep` or
// `| label_format` deletes, writes or keeps stays that way through a later
// parser. A pipeline without such a stage before such a parser answers the
// same without the record, and has none: the row's label wins over one
// extracted again.
//
// The record is made of what each stage found, never of the labels map: that
// map depends on the record, so a record that read it would double with each
// stage once ClickHouse substitutes one stage in the next to plan a filter.

// skipsRecorded reports whether stage is a parser that leaves a label
// extracted or written before it as it is: every one but a parser that names
// the labels it extracts, `| logfmt x="..."` and `| json x="..."`.
func skipsRecorded(stage syntax.StageExpr) bool {
	switch stage.(type) {
	case *syntax.LineParserExpr, *syntax.LogfmtParserExpr:
		return true
	}
	return false
}

// settledLabels are the names stages deleted, wrote or kept.
type settledLabels struct {
	names []string
	// all reports a `| keep`, which decides on every label.
	all bool
}

// with is l and the labels stage deletes, writes or keeps, other than the
// reserved error ones, whose record a deletion resets.
func (l settledLabels) with(stage syntax.StageExpr) settledLabels {
	names := slices.Clone(l.names)
	switch st := stage.(type) {
	case *syntax.LabelFmtExpr:
		for _, f := range st.Formats {
			names = append(names, f.Name)
			if f.Rename {
				names = append(names, f.Value)
			}
		}
	case *syntax.KeepLabelsExpr:
		l.all = l.all || len(st.Matchers()) > 0
	case *syntax.DropLabelsExpr:
		for _, e := range st.Matchers() {
			name := e.Name
			if e.Matcher != nil {
				name = e.Matcher.Name
			}
			if !slices.Contains(specialLabels, name) {
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	l.names = slices.Compact(names)
	return l
}

// any reports whether l holds a label.
func (l settledLabels) any() bool { return l.all || len(l.names) > 0 }

// needRecord reports whether one of stages settles labels a later one, a
// parser, then leaves as they are.
func needRecord(stages []syntax.StageExpr) bool {
	settled := slices.IndexFunc(stages, func(s syntax.StageExpr) bool { return settledLabels{}.with(s).any() })
	return settled >= 0 && slices.ContainsFunc(stages[settled+1:], skipsRecorded)
}

// extracted is parsed, the labels a parser extracted, as a column when a later
// stage needs the record of them. found, unless nil, is the predicate that a
// parser which names its labels whatever the line holds extracted any.
func (l streamLabels) extracted(parsed, found chplan.Expr) chplan.Expr {
	if l.defineParsed == nil {
		return parsed
	}
	if found != nil {
		parsed = fnCall(chplan.FnIf, found, parsed, emptyLabelMap())
	}
	return l.defineParsed(parsed)
}

// unrecorded is parsed, the labels a parser extracted, without the settled
// ones the record holds. A recorded label no stage settled is still the row's,
// which wins over the one extracted again.
func (l streamLabels) unrecorded(parsed chplan.Expr) chplan.Expr {
	if !l.settled.any() || len(l.recorded) == 0 {
		return parsed
	}
	var skipped chplan.Expr
	for _, has := range l.recorded {
		skipped = orExpr(skipped, chplan.CloneExpr(has))
	}
	if !l.settled.all {
		skipped = chplan.AllOf(keyAmong(l.settled.names), skipped)
	}
	return mapFilterExpr(parsed, notExpr(skipped))
}

// recordOfParsed is the record of parsed, the column of what a parser
// extracted.
func recordOfParsed(parsed chplan.Expr) chplan.Expr {
	return fnCall(chplan.FnMapContainsKey, chplan.CloneExpr(parsed), &chplan.BareIdent{Name: projectionKeyParam})
}

// recordOfFormatted is the record of the labels formats write to after, the
// labels map a `| label_format` leaves. A rename writes its destination on the
// rows that have its source, a template on those it does not fail for.
func recordOfFormatted(formats []syntax.LabelFmt, after chplan.Expr, define stageDefine) []chplan.Expr {
	record := make([]chplan.Expr, 0, len(formats))
	for i, f := range formats {
		var written chplan.Expr = &chplan.LitString{V: f.Name}
		if at := (&keyResolver{}).resolve(after, f.Name); at != nil {
			written = foldConditions(fnCall(chplan.FnIf, at.present, written, &chplan.LitString{V: ""}))
		}
		if _, constant := written.(*chplan.LitString); !constant {
			written = define(formattedNamePart+strconv.Itoa(i), written)
		}
		record = append(record, &chplan.Binary{Op: chplan.OpEq, Left: &chplan.BareIdent{Name: projectionKeyParam}, Right: written})
	}
	return record
}

// mergeNamedFields is [concatParsedLabels] for a parser that names the labels
// it extracts, `| logfmt x="..."` or `| json x="..."`, after formatted, the
// labels a `| label_format` wrote. Such a parser writes what it finds over the
// row's label. Where it finds nothing, `| logfmt` writes an empty one and
// `| json`, whose line is valid where valid holds (nil for `| logfmt`), leaves
// the row's as it is.
func mergeNamedFields(prev chplan.Expr, stream streamLabels, fields []parsedField, formatted []string, valid chplan.Expr) chplan.Expr {
	parsed := stream.extracted(parsedFieldsMap(stream, fields), valid)
	if !slices.ContainsFunc(fields, func(f parsedField) bool { return slices.Contains(formatted, f.name) }) {
		return concatParsedLabels(prev, parsed)
	}
	if valid != nil {
		found := &chplan.Binary{Op: chplan.OpNe, Left: &chplan.BareIdent{Name: projectionValueParam}, Right: &chplan.LitString{V: ""}}
		absent := notExpr(fnCall(chplan.FnMapContainsKey, chplan.CloneExpr(prev), &chplan.BareIdent{Name: projectionKeyParam}))
		parsed = mapFilterExpr(parsed, orExpr(found, absent))
	}
	return fnCall(chplan.FnMapUpdate, prev, parsed)
}
