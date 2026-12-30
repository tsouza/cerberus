package logql

import (
	"slices"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// The series of a range aggregation are the label sets the pipeline leaves, as
// the reference's sample extractor keys them. The window holds state for each,
// so what reads the range aggregation decides what the key holds:
//
//   - a vector aggregation that merges its series ([lowerCtx.mergesSeries])
//     needs the labels it groups by alone;
//   - one that needs its series apart but answers only its groups
//     ([lowerCtx.readsOnlyGroups]) needs those labels and something as distinct
//     as the label set, which is its hash ([hashedIdentity]);
//   - any other reader answers the series, with every label.

// mergesSeries reports whether the vector aggregation around the range
// aggregation being lowered answers the same whether that keeps two series of
// one group apart or merges them: a `sum` of what adds up over the samples
// ([addsUp]), grouped by names or not at all.
func (c lowerCtx) mergesSeries() bool {
	return c.enclosing != nil && c.enclosing.Operation == syntax.OpTypeSum && !excludesLabels(c.enclosing.Grouping) && addsUp(c.enclosing.Left)
}

// addsUp reports whether the value e has over the samples of two series is the
// sum of those it has over each: a range aggregation whose grouping the
// reference pushes into the sample extractor
// (pkg/logql/syntax/ast.go::canInjectVectorGrouping), the same times a number,
// or compared with zero where it is always more.
func addsUp(e syntax.SampleExpr) bool {
	switch e := e.(type) {
	case *syntax.RangeAggregationExpr:
		switch e.Operation {
		case syntax.OpRangeTypeBytes, syntax.OpRangeTypeBytesRate, syntax.OpRangeTypeSum, syntax.OpRangeTypeRate, syntax.OpRangeTypeCount:
			return true
		}
	case *syntax.BinOpExpr:
		if _, ok := e.SampleExpr.(*syntax.LiteralExpr); ok {
			return e.Op == syntax.OpTypeMul && addsUp(e.RHS)
		}
		number, ok := e.RHS.(*syntax.LiteralExpr)
		if !ok {
			return false
		}
		switch e.Op {
		case syntax.OpTypeMul:
			return addsUp(e.SampleExpr)
		case syntax.OpTypeDiv:
			return number.Val != 0 && addsUp(e.SampleExpr)
		case syntax.OpTypeGT, syntax.OpTypeGTE, syntax.OpTypeNEQ:
			return number.Val == 0 && !e.Opts.ReturnBool && countsLines(e.SampleExpr)
		}
	}
	return false
}

// countsLines reports whether e is a range aggregation that has a value above
// zero for every series it has.
func countsLines(e syntax.SampleExpr) bool {
	r, ok := e.(*syntax.RangeAggregationExpr)
	return ok && (r.Operation == syntax.OpRangeTypeCount || r.Operation == syntax.OpRangeTypeRate && r.Left.Unwrap == nil)
}

// readsOnlyGroups reports whether the vector aggregation around the range
// aggregation being lowered keeps its series apart and answers one sample per
// group of them, labelled with the `by (...)` labels alone.
func (c lowerCtx) readsOnlyGroups() bool {
	if c.enclosing == nil || c.mergesSeries() || excludesLabels(c.enclosing.Grouping) {
		return false
	}
	return !keepsSeries(c.enclosing.Operation)
}

// keepsSeries reports whether the vector aggregation op answers series of its
// operand, with all their labels.
func keepsSeries(op string) bool {
	switch op {
	case syntax.OpTypeTopK, syntax.OpTypeBottomK, syntax.OpTypeApproxTopK, syntax.OpTypeSort, syntax.OpTypeSortDesc:
		return true
	}
	return false
}

func excludesLabels(g *syntax.Grouping) bool { return g != nil && g.Without }

// keepsEmptyLabels reports whether a series of e, a range aggregation in lc, can
// have a label with an empty value, which tells it from the series without that
// label. The identity of series that are merged or grouped has no such label.
func keepsEmptyLabels(e *syntax.RangeAggregationExpr, lc lowerCtx) bool {
	return !lc.mergesSeries() && (e.Grouping == nil || e.Grouping.Without) && writesEmptyLabels(e.Left.Left)
}

// writesEmptyLabels reports whether a stage of sel can write a label with an empty
// value.
func writesEmptyLabels(sel syntax.LogSelectorExpr) bool {
	pipe, ok := sel.(*syntax.PipelineExpr)
	return ok && slices.ContainsFunc(pipe.MultiStages, writesEmptyLabel)
}

// writesEmptyLabel reports whether stage can write a label with an empty value.
// The reference keeps such a label (pkg/logql/log/labels.go::LabelsBuilder.Set): of
// its stages that write labels, only a `| logfmt` without `--keep-empty` skips an
// empty value.
func writesEmptyLabel(stage syntax.StageExpr) bool {
	switch st := stage.(type) {
	case *syntax.LogfmtParserExpr:
		return st.KeepEmpty
	case *syntax.LineParserExpr, *syntax.JSONExpressionParserExpr, *syntax.LogfmtExpressionParserExpr, *syntax.LabelFmtExpr:
		return true
	}
	return false
}

// answersEmptyLabels reports whether two series that e answers can differ in a
// label with an empty value alone. It is so of the groups of a `without (...)`,
// too, whose labels do not name the label ([AnswersEmptyLabels]).
func answersEmptyLabels(e syntax.SampleExpr) bool {
	switch e := e.(type) {
	case *syntax.RangeAggregationExpr:
		return e.Operation != syntax.OpRangeTypeAbsent && (e.Grouping == nil || e.Grouping.Without) && writesEmptyLabels(e.Left.Left)
	case *syntax.VectorAggregationExpr:
		return (keepsSeries(e.Operation) || excludesLabels(e.Grouping)) && answersEmptyLabels(e.Left)
	case *syntax.LabelReplaceExpr:
		return answersEmptyLabels(e.Left)
	case *syntax.BinOpExpr:
		return answersEmptyLabels(e.SampleExpr) || answersEmptyLabels(e.RHS)
	}
	return false
}

// AnswersEmptyLabels reports whether the answer to e names a label with an empty
// value that a stage wrote. The reference builds the labels of a `without (...)`
// and of a pair of matched series without such a label. In an answer that names
// none, an empty value stands for no label.
func AnswersEmptyLabels(e syntax.Expr) bool {
	switch e := e.(type) {
	case *syntax.RangeAggregationExpr:
		return answersEmptyLabels(e)
	case *syntax.VectorAggregationExpr:
		return keepsSeries(e.Operation) && AnswersEmptyLabels(e.Left)
	case *syntax.LabelReplaceExpr:
		return AnswersEmptyLabels(e.Left)
	case *syntax.BinOpExpr:
		left, right := AnswersEmptyLabels(e.SampleExpr), AnswersEmptyLabels(e.RHS)
		if e.Op == syntax.OpTypeOr || isLiteral(e.SampleExpr) || isLiteral(e.RHS) {
			return left || right
		}
		return left && (e.Op == syntax.OpTypeAnd || e.Op == syntax.OpTypeUnless)
	}
	return false
}

func isLiteral(e syntax.SampleExpr) bool {
	_, ok := e.(*syntax.LiteralExpr)
	return ok
}

// seriesHashKey is the entry of a [hashedIdentity] that holds the hash. No
// label has an empty name.
const seriesHashKey = ""

// hashedIdentity is a series identity that holds the hash of labels, a labels
// map, and grouped, the names and values of the labels its reader groups by.
// The hash is of the map in key order, as text, which quotes names and values.
func hashedIdentity(labels chplan.Expr, grouped []chplan.Expr) chplan.Expr {
	hash := fnCall(chplan.FnToString, fnCall(chplan.FnSipHash128, fnCall(chplan.FnToString, canonicalIdentityExpr(labels))))
	return fnCall(chplan.FnMap, append([]chplan.Expr{&chplan.LitString{V: seriesHashKey}, hash}, grouped...)...)
}

// groupedLabels follows the labels that samples are grouped by as the sample
// extractor makes them. The reference leaves such a label out of a sample whose
// record a stage deleted it from, also where a later stage wrote it again
// (pkg/logql/log/labels.go::LabelsBuilder.withResult). A nil *groupedLabels
// follows none.
type groupedLabels struct{ labels []groupedLabel }

type groupedLabel struct {
	name string
	// deleted is the predicate that a stage deleted the label, or nil.
	deleted chplan.Expr
	// rewritten is set once a stage after that can have written it.
	rewritten bool
}

func newGroupedLabels(names []string) *groupedLabels {
	if len(names) == 0 {
		return nil
	}
	g := &groupedLabels{labels: make([]groupedLabel, len(names))}
	for i, name := range names {
		g.labels[i].name = name
	}
	return g
}

// write notes a stage that can have written name, or any label when name is
// empty.
func (g *groupedLabels) write(name string) {
	if g == nil {
		return
	}
	for i := range g.labels {
		l := &g.labels[i]
		if l.deleted != nil && (name == "" || l.name == name) {
			l.rewritten = true
		}
	}
}

// delete notes a stage that deleted each label on the rows of where, given its
// name; a nil predicate is no row.
func (g *groupedLabels) delete(where func(name string) chplan.Expr) {
	if g == nil {
		return
	}
	for i := range g.labels {
		if cond := where(g.labels[i].name); cond != nil {
			g.labels[i].deleted = orExpr(g.labels[i].deleted, chplan.CloneExpr(cond))
		}
	}
}

// value is value, what the pipeline leaves of name, on the rows whose sample
// is grouped by it. A nil value, of a label no row has, stays nil.
func (g *groupedLabels) value(name string, value chplan.Expr) chplan.Expr {
	if g == nil || value == nil {
		return value
	}
	i := slices.IndexFunc(g.labels, func(l groupedLabel) bool { return l.name == name })
	if i < 0 || !g.labels[i].rewritten {
		return value
	}
	return foldConditions(fnCall(chplan.FnIf, g.labels[i].deleted, &chplan.LitString{V: ""}, value))
}

// oneSpelling is labelsMap, the labels sel leaves, holding once each label that a
// `| label_format` of sel wrote or that is of grouped, whose values are added to
// it. The record can store such a label under a dotted key
// ([labelSpellings]), which is the same label under another spelling.
func oneSpelling(labelsMap chplan.Expr, sel syntax.LogSelectorExpr, grouped []string) chplan.Expr {
	var second chplan.Expr
	var keys []string
	for _, name := range grouped {
		for _, dotted := range labelSpellings(name)[1:] {
			if !slices.Contains(keys, dotted) {
				keys = append(keys, dotted)
			}
		}
	}
	if len(keys) > 0 {
		second = keyIn(keys)
	}
	if pipe, ok := sel.(*syntax.PipelineExpr); ok {
		for _, stage := range pipe.MultiStages {
			format, ok := stage.(*syntax.LabelFmtExpr)
			if !ok {
				continue
			}
			for _, f := range format.Formats {
				if dotted := labelSpellings(f.Name)[1:]; len(dotted) > 0 {
					// The stage writes the label on some rows, or on all.
					written := fnCall(chplan.FnMapContainsKey, chplan.CloneExpr(labelsMap), &chplan.LitString{V: f.Name})
					second = orExpr(second, andExpr(keyIn(dotted), written))
				}
			}
		}
	}
	if second == nil {
		return labelsMap
	}
	return mapWithout(labelsMap, second)
}

// labelsAsStored reports whether no stage changed a label of the record. The
// labels map can still hold an error a filter or an unwrap marked.
func (r pipelineRow) labelsAsStored() bool { return !r.parsed && !r.reads.changed }

// groupedValue is what a sample of row is grouped by under name, a key of
// [groupKeys], where newLevelValue is the `detected_level` the pipeline leaves.
func (r pipelineRow) groupedValue(name string, newLevelValue func() chplan.Expr) chplan.Expr {
	var value chplan.Expr
	if isDetectedLevelLabel(name) {
		if value = newLevelValue(); value == nil {
			return &chplan.LitString{V: ""}
		}
	} else if col, ok := topLevelLogColumnFor(name, r.s); ok && !r.stream.holds(name) {
		value = topLevelColumnRef(col)
	} else if got, ok := r.read(name); ok {
		value = foldConditions(got.value)
	} else {
		value = structuredOrStreamLookupOnMap(r.s, r.labels, name)
	}
	if name == levelLabelAlias && r.derivedLevel != nil {
		value = foldConditions(fnCall(chplan.FnIf, r.level.left(), r.derivedLevel, value))
	}
	return r.grouped.value(name, value)
}

// groupedValues is the names and the values, as strings, of the labels an
// enclosing `by (...)` reads of row under keys, for a map, each key once.
// `detected_level`, which every identity holds, is not among them.
func (r pipelineRow) groupedValues(keys []string, newLevelValue func() chplan.Expr) []chplan.Expr {
	var out []chplan.Expr
	for _, col := range topLevelColumnsReferencedBy(keys, r.s) {
		out = append(out, &chplan.LitString{V: col}, fnCall(chplan.FnToString, r.groupedValue(col, newLevelValue)))
	}
	for _, key := range structuredOuterByKeys(keys, r.s) {
		out = append(out, &chplan.LitString{V: key}, r.groupedValue(key, newLevelValue))
	}
	return out
}

// besideStream is the names and the values of the labels names that the record
// can hold elsewhere than under those names in its stream labels, which win over
// them, and whether that holds of every one of names: none is read from a column
// or an error mark. No stage changed the labels of the records, which are those
// that matchers select. The level, which every identity holds, is not among them.
func (r pipelineRow) besideStream(names []string, matchers []*labels.Matcher) (beside []chplan.Expr, ok bool) {
	if len(r.stream.matched) > 0 {
		return nil, false
	}
	stream, metadata := &chplan.ColumnRef{Name: r.s.ResourceAttributesColumn}, &chplan.ColumnRef{Name: r.s.AttributesColumn}
	var seen []string
	for _, name := range names {
		if _, column := topLevelLogColumnFor(name, r.s); column || isErrorLabel(name) {
			return nil, false
		}
		if name == DetectedLevelLabel || slices.Contains(seen, name) {
			continue
		}
		seen = append(seen, name)
		values := spelledValues(stream, name)[1:]
		if metadata.Name != "" && !storesLabel(matchers, name, r.s) {
			values = append(values, spelledValues(metadata, name)...)
		}
		if len(values) > 0 {
			beside = append(beside, &chplan.LitString{V: name}, firstHeld(values))
		}
	}
	return beside, true
}

// deletedByDrop is the predicate that a `| drop` with entries deletes the label
// name from row, or nil when it names it nowhere.
func deletedByDrop(entries []syntax.NamedLabelMatcher, row pipelineRow, lc lowerCtx, name string) chplan.Expr {
	var deleted chplan.Expr
	for _, e := range entries {
		switch {
		case e.Matcher == nil && e.Name == name:
			deleted = orExpr(deleted, labelPresenceOf(row, lc, name))
		case e.Matcher != nil && e.Matcher.Name == name:
			deleted = orExpr(deleted, labelMatches(row, lc, e.Matcher))
		}
	}
	return deleted
}

// deletedByKeep is [deletedByDrop] of a `| keep`.
func deletedByKeep(entries []syntax.NamedLabelMatcher, row pipelineRow, lc lowerCtx, name string) chplan.Expr {
	kept, unconditional := keepPredicateForKey(entries, name, func(m *labels.Matcher) chplan.Expr { return labelMatches(row, lc, m) })
	if unconditional {
		return nil
	}
	present := labelPresenceOf(row, lc, name)
	if kept == nil {
		return present
	}
	return andExpr(present, notExpr(kept))
}

// groupKeys is the labels that what is grouped holds groups under. `level` names
// the derived level, unless holdsLevel: a label of that name is there
// ([holdsLevelLabel], [stagesTouchLevel]).
func groupKeys(groups []string, holdsLevel bool) []string {
	if holdsLevel || !slices.Contains(groups, levelLabelAlias) {
		return groups
	}
	out := slices.Clone(groups)
	for i, g := range out {
		if g == levelLabelAlias {
			out[i] = DetectedLevelLabel
		}
	}
	return out
}

// excludedKeys is every key a series can hold a label of groups, a
// `without (...)`, under, where holdsLevel is that of [groupKeys].
func excludedKeys(groups []string, holdsLevel bool) []string {
	var out []string
	for i, key := range groupKeys(groups, holdsLevel) {
		out = append(out, labelSpellings(key)...)
		if key != groups[i] {
			out = append(out, groups[i])
		}
	}
	return out
}

// holdsLevelLabel reports whether `level` is a label of its own in the series of
// e: a stage touched it or the derived level, or an aggregation groups by it.
// What a record holds under that name is a source of the derived level
// ([detectedLevelSourceExpr]) and is otherwise grouped as that.
func holdsLevelLabel(e syntax.Expr) bool {
	switch e := e.(type) {
	case *syntax.RangeAggregationExpr:
		if g := e.Grouping; g != nil && !g.Without {
			return slices.Contains(g.Groups, levelLabelAlias)
		}
		return e.Left != nil && stagesTouchLevel(e.Left.Left)
	case *syntax.VectorAggregationExpr:
		if g := e.Grouping; !keepsSeries(e.Operation) && !excludesLabels(g) {
			return g != nil && slices.Contains(g.Groups, levelLabelAlias)
		}
		return holdsLevelLabel(e.Left)
	case *syntax.BinOpExpr:
		if _, literal := e.SampleExpr.(*syntax.LiteralExpr); literal {
			return holdsLevelLabel(e.RHS)
		}
		return holdsLevelLabel(e.SampleExpr)
	case *syntax.LabelReplaceExpr:
		return e.Dst == levelLabelAlias || holdsLevelLabel(e.Left)
	}
	return false
}

// stagesTouchLevel reports whether a stage of sel deletes, keeps or writes the
// label `level` or `detected_level` by name. The two then are labels of their
// own; elsewhere `level` is another name of the derived level.
func stagesTouchLevel(sel syntax.LogSelectorExpr) bool {
	return stagesName(sel, levelLabelAlias) || stagesName(sel, DetectedLevelLabel)
}

// stagesName reports whether a stage of sel deletes, keeps or writes the label
// name by its name.
func stagesName(sel syntax.LogSelectorExpr, name string) bool {
	pipe, ok := sel.(*syntax.PipelineExpr)
	if !ok {
		return false
	}
	named := func(entries []syntax.NamedLabelMatcher) bool {
		return slices.ContainsFunc(entries, func(e syntax.NamedLabelMatcher) bool {
			return e.Name == name || e.Matcher != nil && e.Matcher.Name == name
		})
	}
	return slices.ContainsFunc(pipe.MultiStages, func(stage syntax.StageExpr) bool {
		switch st := stage.(type) {
		case *syntax.DropLabelsExpr:
			return named(st.Matchers())
		case *syntax.KeepLabelsExpr:
			return named(st.Matchers())
		case *syntax.LabelFmtExpr:
			return slices.ContainsFunc(st.Formats, func(f syntax.LabelFmt) bool {
				return f.Name == name || f.Rename && f.Value == name
			})
		}
		return false
	})
}

// groupSamples sets the labels that the samples of e, a range aggregation in lc,
// are grouped by as they are made, and returns the labels that the enclosing
// `by (...)` reads of the series of e.
func (c *lowerCtx) groupSamples(e *syntax.RangeAggregationExpr, lc lowerCtx) (outerBy []string) {
	outerBy = lc.OuterByLabels
	switch {
	case e.Grouping != nil && !e.Grouping.Without:
		c.groupedBy = groupKeys(e.Grouping.Groups, stagesTouchLevel(e.Left.Left))
	case lc.mergesSeries() && lc.enclosing.Left == syntax.SampleExpr(e):
		// The reference groups the samples themselves.
		c.groupedBy = outerBy
	case e.Left.Unwrap != nil:
		// The label the value came from is not in the series.
		outerBy = slices.DeleteFunc(slices.Clone(outerBy), func(name string) bool { return name == e.Left.Unwrap.Identifier })
	}
	return outerBy
}

// rangeSeries makes the identity of the series of the range aggregation e, the
// label set the pipeline leaves, from the rows that its window reads.
type rangeSeries struct {
	e   *syntax.RangeAggregationExpr
	s   schema.Logs
	lc  lowerCtx
	row pipelineRow
	// merged is [lowerCtx.mergesSeries].
	merged bool

	// base is the labels map of the identity: the one the stages produced, or
	// the raw ResourceAttributes column where raw is set.
	base chplan.Expr
	raw  bool
	// errorBypass is the labels of a row that an unwrap marked, or nil.
	errorBypass chplan.Expr
	// matched and varies are those of [pipelineRow.seriesMatched].
	matched []string
	varies  bool

	// level is the `detected_level` the pipeline leaves, or nil where the
	// identity has none.
	level chplan.Expr
	// streamLevel is set where the stream's own `detected_level` wins over level
	// in the identity: its labels map has that label of the stream or none.
	streamLevel bool
	// beside is the names and the values of [pipelineRow.besideStream].
	beside []chplan.Expr
}

// readLabels sets the labels map of the identity.
//
// An aggregation that merges the series reads no label but those it groups by,
// which [rangeSeries.identity] adds, so the identity stays the raw column: the
// labels a stage added would only multiply the series the window keeps. It keeps
// out what the stages deleted, so that two streams that differ in a deleted label
// alone share a series.
func (r *rangeSeries) readLabels(unwrapHasErrorMarks bool) {
	pipeline, unwrap := r.e.Left.Left, r.e.Left.Unwrap
	r.base = &chplan.ColumnRef{Name: r.s.ResourceAttributesColumn}
	r.raw = unwrap == nil && (r.merged || len(r.lc.OuterByLabels) == 0 && !hasParserMergedLabels(r.row.labels, r.s))
	if !r.merged {
		r.matched, r.varies = r.row.seriesMatched(r.e, r.lc)
	}
	switch {
	case unwrapHasErrorMarks && r.marksAnySeries():
		// The labels of a marked row and of any other differ in the unwrap target
		// alone, and the identity adds the same to both.
		r.base = oneSpelling(r.row.labels, pipeline, nil)
		stripped, marked := unwrapSeriesIdentity(r.e, r.base, r.row.labels, true)
		r.base = r.row.stream.withoutMatched(fnCall(chplan.FnIf, markedError(marked), marked, stripped))
		return
	case !r.raw:
		r.base = oneSpelling(r.row.labels, pipeline, slices.Concat(r.lc.OuterByLabels, r.row.stream.matchedNames()))
	case !r.merged:
		r.base = r.row.stream.withoutMatched(r.base)
	}
	if unwrap != nil {
		r.base, r.errorBypass = unwrapSeriesIdentity(r.e, r.base, r.row.labels, unwrapHasErrorMarks)
	}
	if r.merged {
		r.base = narrowIdentityByProjection(r.base, pipeline)
	}
}

// marksAnySeries reports whether the identity of a row that an unwrap marked has
// the labels added that the one of any other row has: it is of the whole label
// set, and no enclosing aggregation reads a label by name.
func (r *rangeSeries) marksAnySeries() bool {
	return !r.merged && r.e.Grouping == nil && len(r.lc.OuterByLabels) == 0 &&
		slices.Equal(r.matched, r.row.stream.matchedNames())
}

// readLevel sets the level of the identity, where derived is the level of the
// record, a column of rows: each severity is a series, as the reference carries
// the level as structured metadata of every record.
func (r *rangeSeries) readLevel(rows *rowLayers, derived chplan.Expr) {
	pipeline, state := r.e.Left.Left, r.row.level
	if !stagesName(pipeline, levelLabelAlias) {
		r.row.derivedLevel = derived
	}
	byLevel := slices.Contains(r.lc.OuterByLabels, DetectedLevelLabel)
	if r.merged && !byLevel {
		if state.asDerived() {
			r.level = state.value(derived, r.row.labels, r.s)
		}
		// A level the stages wrote would only multiply the series, too.
		return
	}
	r.level = state.value(derived, r.row.labels, r.s)
	if !state.asDerived() {
		return
	}
	named := r.readBeside()
	r.streamLevel = r.keepsStreamLevel(named)
	// A `detected_level` read by name can be stored under a dotted key, which is
	// not in the labels map then.
	if !r.streamLevel || named && byLevel {
		held := func(level chplan.Expr) chplan.Expr { return firstHeld(append(streamLevels(r.s), level)) }
		if r.readsRecordLevel() {
			r.level = held(r.level)
			return
		}
		r.level = rows.redefine(r.level, held)
	}
}

// readsRecordLevel reports whether a grouping holds groups under `level`, which
// reads the level of the record itself ([pipelineRow.derivedLevel]).
func (r *rangeSeries) readsRecordLevel() bool {
	keys := r.lc.OuterByLabels
	if r.e.Grouping != nil {
		keys = slices.Concat(keys, groupKeys(r.e.Grouping.Groups, stagesTouchLevel(r.e.Left.Left)))
	}
	return slices.Contains(keys, levelLabelAlias)
}

// readBeside sets the labels the enclosing aggregation reads that the record can
// hold beside its stream labels, and reports whether that is known of each.
func (r *rangeSeries) readBeside() (named bool) {
	if len(r.lc.OuterByLabels) > 0 && !r.merged && r.e.Left.Unwrap == nil && !hasParserMergedLabels(r.row.labels, r.s) {
		r.beside, named = r.row.besideStream(r.lc.OuterByLabels, r.e.Left.Left.Matchers())
	}
	return named
}

// keepsStreamLevel reports whether the labels map of the identity holds the
// stream's own `detected_level` and no other, where named is that of
// [rangeSeries.readBeside].
func (r *rangeSeries) keepsStreamLevel(named bool) bool {
	if r.e.Grouping != nil || len(r.matched) > 0 {
		return false
	}
	if named {
		return true
	}
	whole := r.e.Left.Unwrap == nil && !r.row.parsed && len(r.lc.OuterByLabels) == 0 && !r.lc.readsOnlyGroups()
	namesOther := slices.ContainsFunc(r.lc.OuterByLabels, func(name string) bool { return name != DetectedLevelLabel })
	return (r.raw || whole) && !namesOther
}

// identity is the label set each row's sample belongs to, or the group where e
// has a grouping. outerBy is the labels that the enclosing `by (...)` reads, and
// level reads r.level.
func (r *rangeSeries) identity(outerBy []string, level func() chplan.Expr) (chplan.Expr, error) {
	if r.merged && r.raw && r.row.labelsAsStored() {
		outerBy = slices.DeleteFunc(slices.Clone(outerBy), r.inStreamMap)
	}
	added := r.row.groupedValues(slices.Concat(outerBy, r.matched), level)
	group, err := rangeAggregationGroupBy(r.e, r.row, r.base, added, level)
	if err != nil {
		return nil, err
	}
	identity := group
	if group == nil {
		identity = r.ungroupedIdentity(outerBy, added, level)
	}
	if r.errorBypass != nil {
		identity = errorBypassIdentityExpr(r.row, r.errorBypass, identity, level)
	}
	return identity, nil
}

// ungroupedIdentity is the identity where e has no grouping: with one, what the
// query groups by is the identity, and the level is only in it when named. added
// is the names and the values of the labels to add to those of r.base.
func (r *rangeSeries) ungroupedIdentity(outerBy []string, added []chplan.Expr, level func() chplan.Expr) chplan.Expr {
	newLevel := r.row.grouped.value(DetectedLevelLabel, level())
	switch {
	case r.lc.readsOnlyGroups() && (r.varies || r.e.Left.Unwrap == nil && hasParserMergedLabels(r.row.labels, r.s)):
		grouped := r.row.groupedValues(outerBy, level)
		if newLevel != nil && slices.Contains(r.lc.OuterByLabels, DetectedLevelLabel) {
			grouped = append(slices.Clip(grouped), &chplan.LitString{V: DetectedLevelLabel}, newLevel)
		}
		return hashedIdentity(r.row.labelSetOf(r.base, newLevel, added), grouped)
	case r.streamLevel:
		under := fnCall(chplan.FnMap, levelAndColumns(newLevel, r.beside)...)
		if len(r.beside) > 0 {
			under = withoutEmptyLabels(under)
		}
		return fnCall(chplan.FnMapUpdate, under, r.row.heldLabels(r.base))
	case r.raw && r.merged && newLevel != nil && r.noneEmpty(outerBy):
		return fnCall(chplan.FnMapUpdate, r.base, fnCall(chplan.FnMap, levelAndColumns(newLevel, added)...))
	case r.raw && r.merged:
		return withDetectedLevelAndColumns(r.base, newLevel, added)
	}
	return r.row.labelSetOf(r.base, newLevel, added)
}

// inStreamMap reports whether every record the selector selects has a value for
// the label name in its ResourceAttributes map, under that key.
func (r *rangeSeries) inStreamMap(name string) bool {
	return len(labelSpellings(name)) == 1 && storesLabel(r.e.Left.Left.Matchers(), name, r.s)
}

// noneEmpty reports whether each label the identity adds has a value on every
// row: the level, which a record always has until a stage changes it, and the
// matched labels, whose matchers reject the empty value.
func (r *rangeSeries) noneEmpty(outerBy []string) bool {
	return r.row.level.asDerived() && r.row.labelsAsStored() &&
		!slices.ContainsFunc(outerBy, func(name string) bool { return name != DetectedLevelLabel && !r.row.stream.holds(name) })
}
