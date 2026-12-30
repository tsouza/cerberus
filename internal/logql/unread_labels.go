package logql

import (
	"maps"
	"slices"
	"strings"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// labelNames is a set of label names.
type labelNames map[string]bool

// labelsReadAfterPipeline returns the labels the lowering of e reads from the
// labels its pipeline leaves, or nil when it can read any of them. The
// identity of a metric query's series is the stream's own labels, which the
// lowering narrows from the text of the query
// ([narrowIdentityByProjection]), and the labels a `by` names. After an
// `| unwrap` it is every label.
//
// This relies on an ungrouped series carrying only the stream's labels. Once
// it carries the labels a parser or a `| label_format` adds, as reference
// Loki's does (#4973), an ungrouped query reads every label, and this must
// return nil for it.
func labelsReadAfterPipeline(e *syntax.RangeAggregationExpr, lc lowerCtx) labelNames {
	// The arms of a `variants` share one row stage only when they read the
	// same labels.
	if lc.variantArm || e.Left.Unwrap != nil {
		return nil
	}
	read := labelNames{}
	read.add(lc.OuterByLabels...)
	return read
}

func (n labelNames) add(names ...string) {
	for _, name := range names {
		n[name] = true
	}
}

// addFiltered adds the labels f reads, and reports whether it knows them.
func (n labelNames) addFiltered(f syntax.LabelFilterer) bool {
	switch v := f.(type) {
	case *syntax.StringLabelFilter:
		n.add(v.Name)
	case *syntax.NumericLabelFilter:
		n.add(v.Name)
	case *syntax.DurationLabelFilter:
		n.add(v.Name)
	case *syntax.BytesLabelFilter:
		n.add(v.Name)
	case *syntax.IPLabelFilter:
		n.add(v.Label)
	case *syntax.BinaryLabelFilter:
		return n.addFiltered(v.Left) && n.addFiltered(v.Right)
	default:
		return false
	}
	return true
}

// withoutUnreadFormats returns stages without each `| label_format` that
// changes only labels nothing reads: neither a stage after it nor what
// follows the pipeline, whose reads are read. A nil read keeps every stage.
// A format ahead of every parser stays: a label the stream and the structured
// metadata both hold is read from the metadata until a stage has made a labels
// map, and from the map after it ([structuredOrStreamLookupOnMap]).
func withoutUnreadFormats(stages []syntax.StageExpr, read labelNames, s schema.Logs, lc lowerCtx) []syntax.StageExpr {
	if read == nil {
		return stages
	}
	parser := slices.IndexFunc(stages, isParser)
	kept := make([]syntax.StageExpr, len(stages))
	first := len(stages)
	for i := len(stages) - 1; i >= 0; i-- {
		if f, ok := stages[i].(*syntax.LabelFmtExpr); ok && parser >= 0 && i > parser && formatUnread(f.Formats, read, s, lc) {
			continue
		}
		if !read.addStage(stages[i], s, lc) {
			return append(append(kept[:0:0], stages[:i+1]...), kept[first:]...)
		}
		first--
		kept[first] = stages[i]
	}
	return kept[first:]
}

// isParser reports whether stage extracts labels from the line.
func isParser(stage syntax.StageExpr) bool {
	switch stage.(type) {
	case *syntax.LineParserExpr, *syntax.LogfmtParserExpr, *syntax.JSONExpressionParserExpr, *syntax.LogfmtExpressionParserExpr:
		return true
	}
	return false
}

// formatUnread reports whether a `| label_format` of formats leaves every
// label in read as it was: it neither writes nor renames away one of them,
// and no template of it can fail, which would mark the row with an error.
func formatUnread(formats []syntax.LabelFmt, read labelNames, s schema.Logs, lc lowerCtx) bool {
	if validateLabelFormats(formats) != nil {
		return false
	}
	for _, f := range formats {
		if read[f.Name] || synthesized(f.Name) {
			return false
		}
		if f.Rename {
			if read[f.Value] || synthesized(f.Value) {
				return false
			}
			continue
		}
		_, failure, err := compileTemplate(templateKind{name: "label", label: f.Name}, f.Value, templateRowOf(newPipelineRow(s), lc))
		if err != nil || failure != nil {
			return false
		}
	}
	return true
}

// synthesized reports whether the lowering reads name without a stage that
// names it: the level, and the error labels a conversion marks a row with.
func synthesized(name string) bool {
	return isDetectedLevelLabel(name) || name == syntax.ErrorLabel || name == syntax.ErrorDetailsLabel
}

// addStage adds the labels stage reads, given that n are the ones read after
// it, and reports whether it knows them.
func (n labelNames) addStage(stage syntax.StageExpr, s schema.Logs, lc lowerCtx) bool {
	switch st := stage.(type) {
	case *syntax.LineFilterExpr, *syntax.DecolorizeExpr:
		return true
	case *syntax.LabelFilterExpr:
		return n.addFiltered(st.LabelFilterer)
	case *syntax.LineFmtExpr:
		return n.addTemplate(templateKind{name: "line"}, st.Value, s, lc)
	case *syntax.LabelFmtExpr:
		for _, f := range st.Formats {
			if f.Rename {
				// A row without the source keeps the destination it had, which
				// what follows reads: n holds it then.
				n.add(f.Value)
			} else if !n.addTemplate(templateKind{name: "label", label: f.Name}, f.Value, s, lc) {
				return false
			}
		}
		return true
	case *syntax.LineParserExpr, *syntax.LogfmtParserExpr, *syntax.JSONExpressionParserExpr, *syntax.LogfmtExpressionParserExpr:
		// A parser puts a value under `x_extracted` when the row has an x.
		for _, name := range slices.Collect(maps.Keys(n)) {
			for x, renamed := strings.CutSuffix(name, duplicateSuffix); renamed; x, renamed = strings.CutSuffix(x, duplicateSuffix) {
				n.add(x)
			}
		}
		return true
	case *syntax.DropLabelsExpr:
		n.addMatchers(st.Matchers())
		return true
	case *syntax.KeepLabelsExpr:
		n.addMatchers(st.Matchers())
		return true
	}
	return false
}

func (n labelNames) addMatchers(entries []syntax.NamedLabelMatcher) {
	for _, e := range entries {
		if e.Matcher != nil {
			n.add(e.Matcher.Name)
		}
	}
}

// addTemplate adds the fields a template reads, and reports whether it
// compiles.
func (n labelNames) addTemplate(kind templateKind, src string, s schema.Logs, lc lowerCtx) bool {
	row := templateRowOf(newPipelineRow(s), lc)
	field := row.field
	row.field = func(name string) chplan.Expr {
		n.add(name)
		return field(name)
	}
	_, _, err := compileTemplate(kind, src, row)
	return err == nil
}
