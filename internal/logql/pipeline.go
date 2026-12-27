package logql

import (
	"fmt"
	"slices"
	"strconv"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chplan"
	logpattern "github.com/tsouza/cerberus/internal/logql/logpattern"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/qlcommon"
	"github.com/tsouza/cerberus/internal/schema"
)

// Aliases of the columns a [rowLayers] stack defines for a pipeline: the
// labels map, the line and the structured metadata a stage produces.
const (
	pipelineLabelsAliasPrefix   = "_logql_labels_"
	pipelineLineAliasPrefix     = "_logql_line_"
	pipelineMetadataAliasPrefix = "_logql_metadata_"
)

// pipelineLabelsAlias names the column a [rowLayers] stack defines for
// the labels map stage i of a pipeline produces.
func pipelineLabelsAlias(i int) string {
	return pipelineLabelsAliasPrefix + strconv.Itoa(i)
}

// pipelineRow is what a pipeline stage reads and rewrites: the current
// line, the labels map — the stream labels with every parser-extracted
// and stage-written label folded in — and the structured metadata.
//
// The structured metadata is carried as a schema whose AttributesColumn
// names the map holding it: the stored column, or the column a stage
// defined once it deleted keys from it. Every structured-metadata read —
// a label filter's lookup, a template's field, the log projection's
// metadata column — goes through AttributesColumn, so naming the current
// map there is what makes a deleted key absent to all of them at once.
type pipelineRow struct {
	line   chplan.Expr
	labels chplan.Expr
	s      schema.Logs
	// stream is the record's stream labels, which no stage changes.
	stream streamLabels
	// synthetic are the labels the labels map does not hold.
	synthetic syntheticLabels
	// levelFiltersReadSource is set when a `detected_level` filter on the
	// level as derived compares its source ([syntheticLabel.levelSource])
	// too, so the filter reads only the table's columns and can run where
	// the table is read.
	levelFiltersReadSource bool
	// captures are the values the last stage captured when it was a
	// `| pattern` and no stage has changed the labels since: a label
	// filter on those names reads them instead of the labels map.
	captures *patternCaptures
	// grouped are the labels the samples of the row are grouped by.
	grouped []groupedLabel
	// required are the [requiredLabels] of the samples the row is for.
	required []string
	// written is set once a stage can have written a label to the labels map.
	written bool
	// deletedFrom are the labels maps, one per stage that can have deleted a
	// written label, as they were before it.
	deletedFrom []chplan.Expr
}

// patternCaptures is what a `| pattern` stage captured: the labels map
// before the stage, and each named capture's value column (NULL on a row
// the capture did not reach).
type patternCaptures struct {
	prev   chplan.Expr
	values map[string]chplan.Expr
}

// newPipelineRow is the row before the first stage, without its line: the
// stored stream labels and structured metadata, matched, the labels the stream selector
// matched through a top-level column, and level, the record's derived
// `detected_level`, the normalisation of levelSource
// ([defineDetectedLevel]).
func newPipelineRow(s schema.Logs, matched []syntheticLabel, levelSource, level chplan.Expr) pipelineRow {
	stream := storedStreamLabels(s)
	for _, m := range matched {
		stream.matched = append(stream.matched, m.name)
	}
	return pipelineRow{
		labels: &chplan.ColumnRef{Name: s.ResourceAttributesColumn},
		s:      s,
		stream: stream,
		synthetic: syntheticLabels{
			level:   syntheticLabel{name: DetectedLevelLabel, value: level, levelSource: levelSource, nonEmpty: true},
			matched: matched,
		},
	}
}

// labelReads are the places label name can be at this point of the pipeline:
// the row's label is the first one present, with reference Loki's
// LabelsBuilder precedence, parsed > structured metadata > stream.
//
//   - A synthetic label is as the stages left it.
//   - Before a stage changes the labels, [structuredOrStreamLookup].
//   - After one, the labels map answers first, under the label's own name:
//     it holds what the stages extracted and wrote, which shadows the other
//     two. A stream label it does not hold under that name can still be
//     one ResourceAttributes stores in another spelling
//     ([pipelineRow.respelled]), and what neither holds is in the structured
//     metadata or nowhere.
//
// The value of a place that does not have the label is the empty string.
func (r pipelineRow) labelReads(name string) []keyRead {
	if label, ok := r.synthetic.named(name); ok {
		return []keyRead{{present: label.presence(r.labels), value: label.lookup(r.labels)}}
	}
	if !hasParserMergedLabels(r.labels, r.s) {
		present := mapHasLabel(r.labels, name)
		if r.s.AttributesColumn != "" {
			present = orExpr(present, structuredMetadataPresence(r.s, name))
		}
		return []keyRead{{present: present, value: structuredOrStreamLookup(r.s, name)}}
	}
	reads := []keyRead{{
		present: mapHasAny(r.labels, []string{name}),
		value:   &chplan.MapAccess{Map: r.labels, Key: &chplan.LitString{V: name}},
	}}
	if respelled := r.respelled(name); respelled != nil {
		reads = append(reads, *respelled)
	}
	if r.s.AttributesColumn != "" {
		reads = append(reads, keyRead{
			present: structuredMetadataPresence(r.s, name),
			value:   attributeLookupColumn(r.s.AttributesColumn, name),
		})
	}
	return reads
}

// labelValue is the value of label name at this point of the pipeline
// ([pipelineRow.labelReads]), the empty string where the row does not have it.
func (r pipelineRow) labelValue(name string) chplan.Expr {
	reads := r.labelReads(name)
	last := len(reads) - 1
	out := reads[last].value
	for _, read := range slices.Backward(reads[:last]) {
		out = fnCall(chplan.FnIf, read.present, read.value, out)
	}
	return out
}

// respelled is the stream label name as ResourceAttributes holds it under
// one of its dotted OTel spellings, as the stages left it, or nil when no row
// can still have it.
//
// The labels map holds it under that spelling too, but only as a stream
// label, since a stage writes a label under its own name; read from
// ResourceAttributes the lookup needs no part of what a parser stage computed.
func (r pipelineRow) respelled(name string) *keyRead {
	spellings := slices.DeleteFunc(slices.Clone(labelSpellings(name)), func(c string) bool { return c == name })
	if len(spellings) == 0 {
		return nil
	}
	resource := &chplan.ColumnRef{Name: r.s.ResourceAttributesColumn}
	label := r.synthetic.replayed(syntheticLabel{name: name, value: qlcommon.OTelDottedFallbackChain(resource, spellings)})
	if label.removed {
		return nil
	}
	present := mapHasAny(resource, spellings)
	if label.survives != nil {
		present = andExpr(present, label.survives)
	}
	return &keyRead{present: present, value: label.value}
}

// labelMatches is the predicate that m matches the row's label of its name
// at this point of the pipeline.
func (r pipelineRow) labelMatches(m *labels.Matcher) chplan.Expr {
	if label, ok := r.synthetic.named(m.Name); ok {
		return label.matches(m, r.labels)
	}
	return matcherOn(r.labelValue(m.Name), m)
}

// filterMatches is [pipelineRow.labelMatches] for a label filter, which
// compares the level as derived itself unless levelFiltersReadSource is set.
func (r pipelineRow) filterMatches(m *labels.Matcher) chplan.Expr {
	if level := r.synthetic.level; isDetectedLevelLabel(m.Name) && level.asDerived() && !r.levelFiltersReadSource {
		return matcherOn(chplan.CloneExpr(level.value), m)
	}
	return r.labelMatches(m)
}

// labelPresence is the predicate that the row has label name at this point
// of the pipeline ([pipelineRow.labelReads]).
func (r pipelineRow) labelPresence(name string) chplan.Expr {
	var has chplan.Expr
	for _, read := range r.labelReads(name) {
		has = orExpr(has, read.present)
	}
	return has
}

// lineIsStored reports whether the row's line is still the stored body.
func (r pipelineRow) lineIsStored() bool {
	col, ok := r.line.(*chplan.ColumnRef)
	return ok && col.Name == r.s.BodyColumn
}

// stageResult is what one stage contributes: a predicate rows must pass,
// and the replacement line, labels map and structured metadata. A nil
// field leaves that part of the row unchanged.
type stageResult struct {
	pred     chplan.Expr
	line     chplan.Expr
	labels   chplan.Expr
	metadata chplan.Expr
	captures *patternCaptures
	// synthetic are the row's synthetic labels after the stage, or nil when
	// the stage leaves them as they were.
	synthetic *syntheticLabels
	// grouped are the row's grouped labels after the stage, or nil when the
	// stage leaves them as they were.
	grouped []groupedLabel
}

// checksKeyPresence reports whether stage defines its line, its labels map
// or its structured metadata from the presence of a key in the maps before
// it: a template's field, a rename's source, a capture's collision, or the
// key `| drop` or `| keep` tests.
func checksKeyPresence(stage syntax.StageExpr) bool {
	switch st := stage.(type) {
	case *syntax.LineFmtExpr, *syntax.LabelFmtExpr, *syntax.DropLabelsExpr, *syntax.KeepLabelsExpr:
		return true
	case *syntax.LineParserExpr:
		return st.Op == syntax.OpParserTypePattern
	}
	return false
}

// changesLabels reports whether stage can write labels to the labels map, and
// whether it can delete some from it.
func changesLabels(stage syntax.StageExpr) (writes, deletes bool) {
	switch st := stage.(type) {
	case *syntax.DropLabelsExpr, *syntax.KeepLabelsExpr:
		return false, true
	case *syntax.LabelFmtExpr:
		return true, slices.ContainsFunc(st.Formats, func(f syntax.LabelFmt) bool { return f.Rename })
	}
	return parsesLine(stage), false
}

// lowerPipelineStages lowers e's stages onto rows, which already holds
// the stream selector, from row, the row before the first stage, and
// returns the row the last stage leaves. Each
// stage's predicate is filtered onto rows; each line, labels map and
// structured-metadata map a stage produces is defined on rows as a column
// ([rowLayers.defineWide]), so the stack computes it once per row and
// every later stage reads the column.
//
// Every stage runs here, in the emitted SQL, for log and metric queries
// alike. A stage reads the line the stages before it left — so a parser
// after `| line_format` parses the formatted line, and a line filter after
// `| decolorize` matches the stripped one — and the labels they left.
//
// Parser stages fold their extracted labels into the labels map. Loki's
// contract is "parsed labels appended; on conflict the stream label wins
// and parsed gets `_extracted` suffix". Cerberus enforces that for every
// parser family: [LogfmtParsedLabels] wraps a query-time-unknown key set
// in a `mapApply` rename, and [parsedFieldLabels] wraps each
// statically-known destination identifier in a per-key `if(...)`.
func lowerPipelineStages(e *syntax.PipelineExpr, row pipelineRow, lc lowerCtx, rows *rowLayers) (pipelineRow, error) {
	for i, stage := range reorderLineFilters(e.MultiStages) {
		define := func(part string, expr chplan.Expr) chplan.Expr {
			return rows.defineWide(pipelineLabelsAlias(i)+"_"+part, expr)
		}
		out, err := lowerStage(stage, row, lc, define, rows.scope)
		if err != nil {
			return pipelineRow{}, err
		}
		rows.keyPresence = rows.keyPresence || checksKeyPresence(stage)
		// The predicate reads the row as it stood before this stage, so
		// it lands below the layers that define the stage's own values.
		rows.filter(out.pred)
		writes, deletes := changesLabels(stage)
		if deletes && row.written {
			row.deletedFrom = append(slices.Clip(row.deletedFrom), row.labels)
		}
		row.written = row.written || writes
		if out.labels != nil {
			row.labels = rows.defineWide(pipelineLabelsAlias(i), out.labels)
			row.captures = out.captures
		}
		if out.line != nil {
			row.line = rows.defineWide(pipelineLineAliasPrefix+strconv.Itoa(i), out.line)
		}
		if out.metadata != nil {
			col := rows.defineWide(pipelineMetadataAliasPrefix+strconv.Itoa(i), out.metadata)
			ref, ok := col.(*chplan.ColumnRef)
			if !ok {
				return pipelineRow{}, fmt.Errorf("logql: structured metadata of stage %d is not a column", i)
			}
			row.s.AttributesColumn = ref.Name
		}
		if out.synthetic != nil {
			row.synthetic = *out.synthetic
		}
		if out.grouped != nil {
			row.grouped = out.grouped
		}
	}
	return row, nil
}

// reorderLineFilters returns stages in the order the reference runs them:
// a line filter moves ahead of every stage before it back to the nearest
// label filter, `| line_format` or `| unpack` — the stages it may not
// cross. A `| decolorize` therefore does not reach the line filters after
// it: they match the line as it stood before the stage.
func reorderLineFilters(stages syntax.MultiStageExpr) []syntax.StageExpr {
	out := make([]syntax.StageExpr, 0, len(stages))
	var lineFilters, others []syntax.StageExpr
	flush := func() {
		out = append(out, lineFilters...)
		out = append(out, others...)
		lineFilters, others = nil, nil
	}
	for _, st := range stages {
		switch v := st.(type) {
		case *syntax.LabelFilterExpr:
			flush()
			out = append(out, v)
		case *syntax.LineFilterExpr:
			lineFilters = append(lineFilters, v)
		case *syntax.LineFmtExpr:
			others = append(others, v)
			flush()
		case *syntax.LineParserExpr:
			others = append(others, v)
			if v.Op == syntax.OpParserTypeUnpack {
				flush()
			}
		default:
			others = append(others, v)
		}
	}
	flush()
	return out
}

// stageDefine defines an intermediate value of one stage as a column and
// returns its reference. part names the value within the stage.
type stageDefine func(part string, expr chplan.Expr) chplan.Expr

// lowerStage lowers one pipeline stage against row. A label filter defines
// its values with the [defineFunc] filterDefine yields.
func lowerStage(stage syntax.StageExpr, row pipelineRow, lc lowerCtx, define stageDefine, filterDefine func() defineFunc) (stageResult, error) {
	if parsesLine(stage) {
		out, err := lowerParserStage(stage, row, define)
		out.synthetic = row.synthetic.each(syntheticLabel.parsed)
		out.grouped = row.writtenBy(func(string) bool { return true })
		return out, err
	}
	switch st := stage.(type) {
	case *syntax.LineFilterExpr:
		if !row.lineIsStored() {
			// A text index covers the stored body, not a rewritten line.
			lc.TextIndexLineFilter = false
		}
		p, err := lowerLineFilter(st, row.line, lc)
		return stageResult{pred: p}, err
	case *syntax.LabelFilterExpr:
		read := row
		read.labels = filterLabels(row, st.LabelFilterer)
		pred, marks, err := labelFiltererLower(st.LabelFilterer, read, filterDefine)
		if err != nil {
			return stageResult{}, err
		}
		// Duration filters stamp `__error__` / `__error_details__` on
		// rows whose label value Go's time.ParseDuration rejects (the
		// row is KEPT — see durationLabelFilterExpr). Thread the
		// conditionally-stamped labels map forward so later stages
		// (`| __error__ = ""`, groupings, the stream projection) see
		// the same labels the reference engine's LabelsBuilder carries.
		out := stageResult{pred: pred}
		if len(marks) > 0 {
			out.labels = wrapLabelsWithMarks(row.labels, marks)
		}
		return out, nil
	case *syntax.LineFmtExpr:
		line, failure, err := compileTemplate(templateKind{name: "line"}, st.Value, templateRowOf(row))
		if err != nil || failure == nil {
			return stageResult{line: line}, err
		}
		// A row the template fails for keeps its line and carries the
		// error.
		failure = define("tplerr", failure)
		return stageResult{
			line:   fnCall(chplan.FnIf, templateSucceeded(failure), line, chplan.CloneExpr(row.line)),
			labels: fnCall(chplan.FnMapUpdate, chplan.CloneExpr(row.labels), templateFailureLabels(failure)),
		}, nil
	case *syntax.DecolorizeExpr:
		return stageResult{line: decolorizeExpr(row.line)}, nil
	case *syntax.LabelFmtExpr:
		return lowerLabelFormat(st.Formats, row, define)
	case *syntax.DropLabelsExpr:
		return lowerDropLabels(st.Matchers(), row), nil
	case *syntax.KeepLabelsExpr:
		return lowerKeepLabels(st.Matchers(), row), nil
	}
	return stageResult{}, fmt.Errorf("logql: pipeline stage %T is not yet supported", stage)
}

// parsesLine reports whether stage extracts labels from the line.
func parsesLine(stage syntax.StageExpr) bool {
	switch stage.(type) {
	case *syntax.LineParserExpr, *syntax.LogfmtParserExpr, *syntax.JSONExpressionParserExpr, *syntax.LogfmtExpressionParserExpr:
		return true
	}
	return false
}

// lowerParserStage lowers a stage that extracts labels from row's line.
func lowerParserStage(stage syntax.StageExpr, row pipelineRow, define stageDefine) (stageResult, error) {
	switch st := stage.(type) {
	case *syntax.LineParserExpr:
		switch st.Op {
		case syntax.OpParserTypePattern:
			labels, caps, err := patternMergeLabels(row, st.Param, define)
			return stageResult{labels: labels, captures: caps}, err
		case syntax.OpParserTypeUnpack:
			// The labels are read from the packed payload, before the
			// stage replaces the line with its `_entry` member.
			before := row.before()
			return stageResult{
				labels: before.unlessComplete(before.labels, unpackMergeLabels(before, row.line)),
				line:   before.unlessComplete(row.line, unpackLineExpr(row.line)),
			}, nil
		case syntax.OpParserTypeJSON:
			return stageResult{labels: jsonBareMergeLabels(row.before(), row.line)}, nil
		case syntax.OpParserTypeRegexp:
			merged, err := regexpMergeLabels(row.before(), row.line, st.Param)
			return stageResult{labels: merged}, err
		}
		return stageResult{}, fmt.Errorf("logql: parser stage `| %s` is not yet supported", st.Op)
	case *syntax.LogfmtParserExpr:
		// Bare `| logfmt` — extracts all `key=value` pairs from the
		// line. Strict / KeepEmpty flags are intentionally ignored:
		// CH's extractKeyValuePairs is lenient (no Strict equivalent)
		// and always drops bare keys (no KeepEmpty equivalent), which
		// matches Loki's non-strict default semantics for the common
		// case.
		return stageResult{labels: logfmtMergeLabels(row.before(), row.line)}, nil
	case *syntax.JSONExpressionParserExpr:
		// Typed `| json foo="response.code", bar="status"` — maps
		// caller-chosen local names to specific JSON paths. Resulting
		// labels expose only the named fields (no implicit merge of all
		// top-level keys).
		merged, err := jsonExpressionMergeLabels(row.before(), row.line, st.Expressions)
		return stageResult{labels: merged}, err
	case *syntax.LogfmtExpressionParserExpr:
		// Typed `| logfmt foo="bar", baz="qux"` — maps caller-chosen
		// local names to specific logfmt keys.
		merged, err := logfmtExpressionMergeLabels(row.before(), row.line, st.Expressions)
		return stageResult{labels: merged}, err
	}
	return stageResult{}, fmt.Errorf("logql: parser stage %T is not yet supported", stage)
}

// templateRowOf is what a template reads from row.
func templateRowOf(row pipelineRow) templateRow {
	return templateRow{
		field: func(name string) chplan.Expr { return row.labelValue(name) },
		line:  row.line,
		ts:    &chplan.ColumnRef{Name: row.s.TimestampColumn},
	}
}

// ansiEscapePattern is the reference's `| decolorize` expression: an
// ESC or CSI introducer followed by an operating-system command ended by
// BEL, or by a control sequence's parameters and final byte.
const ansiEscapePattern = "[\u001B\u009B][[\\]()#;?]*(?:(?:(?:[a-zA-Z\\d]*(?:;[a-zA-Z\\d]*)*)?\u0007)|(?:(?:\\d{1,4}(?:;\\d{0,4})*)?[\\dA-PRZcf-ntqry=><~]))"

// decolorizeExpr is line with every ANSI escape sequence removed.
func decolorizeExpr(line chplan.Expr) chplan.Expr {
	return fnCall(chplan.FnRegexReplaceAll, chplan.CloneExpr(line), &chplan.LitString{V: ansiEscapePattern}, &chplan.LitString{V: ""})
}

// keyIsLabel is the predicate, over a map lambda's key, that the key is
// label name: the name itself or one of the dotted OTel spellings a
// structured-metadata or stream key of that label can be stored under
// (the same candidates [attributeLookupExpr] reads).
func keyIsLabel(name string) chplan.Expr {
	var out chplan.Expr
	for _, c := range labelSpellings(name) {
		eq := &chplan.Binary{Op: chplan.OpEq, Left: &chplan.BareIdent{Name: projectionKeyParam}, Right: &chplan.LitString{V: c}}
		if out == nil {
			out = eq
			continue
		}
		out = &chplan.Binary{Op: chplan.OpOr, Left: out, Right: eq}
	}
	return out
}

// mapWithout is m without the entries for which drop holds; drop reads
// the lambda's key and value parameters.
func mapWithout(m, drop chplan.Expr) chplan.Expr {
	return mapFilterExpr(chplan.CloneExpr(m), notExpr(drop))
}

// lowerLabelFormat lowers `| label_format`, reproducing the reference's
// LabelsFormatter: the formats apply in order; a rename copies the
// source's value to the destination and deletes the source, when the
// source exists; a template sets the destination to its rendering. Every
// template of the stage reads the labels as they stood when the first
// template ran — after the renames ahead of it, before any template's
// own write. A written destination leaves the structured metadata, which
// the stage's labels now shadow, as does a renamed source.
//
// A format reads the row only through a rename's source lookup and a
// template's fields, so the labels map and the structured metadata are
// defined as columns ([stageDefine]) only ahead of such a read that
// would otherwise see a value built inline; a stage of templates over the
// incoming row, or of one rename, defines nothing of its own.
func lowerLabelFormat(formats []syntax.LabelFmt, row pipelineRow, define stageDefine) (stageResult, error) {
	if err := validateLabelFormats(formats); err != nil {
		return stageResult{}, err
	}
	cur := row
	// removed is the structured-metadata entries the formats so far
	// delete, not yet applied to cur's metadata column.
	var removed chplan.Expr
	metadataChanged := false
	defined := 0
	// settle makes cur's labels and structured metadata columns, so a
	// lookup reads them as they stand.
	settle := func() error {
		if _, ok := cur.labels.(*chplan.ColumnRef); !ok {
			cur.labels = define(fmt.Sprintf("fmt%d", defined), cur.labels)
		}
		if removed != nil {
			md, ok := define(fmt.Sprintf("fmt%d_md", defined), mapWithout(&chplan.ColumnRef{Name: cur.s.AttributesColumn}, removed)).(*chplan.ColumnRef)
			if !ok {
				return fmt.Errorf("logql: `| label_format` structured metadata is not a column")
			}
			cur.s.AttributesColumn = md.Name
			removed = nil
		}
		defined++
		return nil
	}
	var snapshot *pipelineRow
	// snapshotOnce settles and records the labels every template of the
	// stage reads: those of the first template's turn.
	snapshotOnce := func() error {
		if snapshot != nil {
			return nil
		}
		if err := settle(); err != nil {
			return err
		}
		snap := cur
		snapshot = &snap
		return nil
	}
	defineFailure := func(failure chplan.Expr) chplan.Expr {
		ref := define(fmt.Sprintf("fmt%d_err", defined), failure)
		defined++
		return ref
	}
	for _, f := range formats {
		var drop chplan.Expr
		if f.Rename {
			if err := settle(); err != nil {
				return stageResult{}, err
			}
			drop = renameLabel(&cur, f)
		} else {
			if err := snapshotOnce(); err != nil {
				return stageResult{}, err
			}
			var err error
			if drop, err = templateLabel(&cur, *snapshot, f, defineFailure); err != nil {
				return stageResult{}, err
			}
		}
		if cur.s.AttributesColumn != "" {
			removed = orExpr(removed, drop)
			metadataChanged = true
		}
	}
	out := stageResult{labels: cur.labels, synthetic: &cur.synthetic, grouped: cur.grouped}
	if metadataChanged {
		out.metadata = &chplan.ColumnRef{Name: cur.s.AttributesColumn}
		if removed != nil {
			out.metadata = mapWithout(out.metadata, removed)
		}
	}
	return out, nil
}

// renameLabel applies the rename `f.Name=f.Value` to cur's labels and
// returns the predicate of the structured-metadata keys it deletes.
func renameLabel(cur *pipelineRow, f syntax.LabelFmt) chplan.Expr {
	found := cur.labelPresence(f.Value)
	value := cur.labelValue(f.Value)
	set := foldConditions(fnCall(chplan.FnIf, found,
		fnCall(chplan.FnMap, &chplan.LitString{V: f.Name}, value),
		emptyLabelMap()))
	cur.synthetic = *cur.synthetic.each(func(l syntheticLabel) syntheticLabel {
		return l.written(f.Name, found).renamedAway(f.Value)
	})
	// Set, then delete the source: `label_format a=a` deletes a.
	cur.grouped = cur.writtenBy(func(name string) bool { return name == f.Name })
	cur.grouped = cur.deletedWhere(func(name string) chplan.Expr {
		if name != f.Value {
			return nil
		}
		return found
	})
	cur.labels = mapWithout(fnCall(chplan.FnMapUpdate, chplan.CloneExpr(cur.labels), set),
		keyIsLabel(f.Value))
	return &chplan.Binary{
		Op:    chplan.OpOr,
		Left:  keyIsLabel(f.Value),
		Right: foldConditions(&chplan.Binary{Op: chplan.OpAnd, Left: chplan.CloneExpr(found), Right: keyIsLabel(f.Name)}),
	}
}

// templateLabel writes the template `f.Name=f.Value`, rendered over the
// snapshot, to cur's labels and returns the predicate of the
// structured-metadata keys it deletes. A row the template fails for
// leaves the label unset and carries the error; defineFailure names the
// failure text as a column.
func templateLabel(cur *pipelineRow, snapshot pipelineRow, f syntax.LabelFmt, defineFailure func(chplan.Expr) chplan.Expr) (chplan.Expr, error) {
	value, failure, err := compileTemplate(templateKind{name: "label", label: f.Name}, f.Value, templateRowOf(snapshot))
	if err != nil {
		return nil, err
	}
	set := fnCall(chplan.FnMap, &chplan.LitString{V: f.Name}, value)
	drop := keyIsLabel(f.Name)
	var succeeded chplan.Expr
	if failure != nil {
		failure = defineFailure(failure)
		succeeded = templateSucceeded(failure)
		set = fnCall(chplan.FnIf, succeeded, set, templateFailureLabels(failure))
		drop = chplan.AllOf(chplan.CloneExpr(succeeded), drop)
	}
	cur.synthetic = *cur.synthetic.each(func(l syntheticLabel) syntheticLabel { return l.written(f.Name, succeeded) })
	cur.grouped = cur.writtenBy(func(name string) bool { return name == f.Name })
	cur.labels = fnCall(chplan.FnMapUpdate, chplan.CloneExpr(cur.labels), set)
	return drop, nil
}

// templateSucceeded is the predicate that a template's failure text (see
// [compileTemplate]) reports no error.
func templateSucceeded(failure chplan.Expr) chplan.Expr {
	return &chplan.Binary{Op: chplan.OpEq, Left: chplan.CloneExpr(failure), Right: &chplan.LitString{V: ""}}
}

// templateFailureLabels is what the reference writes when a template
// fails for a row: `__error__` set to TemplateFormatErr and
// `__error_details__` to the execution error, nothing when the template
// succeeds.
func templateFailureLabels(failure chplan.Expr) chplan.Expr {
	return fnCall(chplan.FnIf, templateSucceeded(failure),
		fnCall(chplan.FnMap),
		fnCall(chplan.FnMap,
			&chplan.LitString{V: syntax.ErrorLabel}, &chplan.LitString{V: templateFormatErr},
			&chplan.LitString{V: syntax.ErrorDetailsLabel}, chplan.CloneExpr(failure)))
}

// templateFormatErr is the `__error__` value of a row a template fails
// for.
const templateFormatErr = "TemplateFormatErr"

// validateLabelFormats applies the reference's rules for one
// `| label_format` stage: `__error__` cannot be a destination, and no
// destination may appear twice.
func validateLabelFormats(formats []syntax.LabelFmt) error {
	seen := make(map[string]bool, len(formats))
	for _, f := range formats {
		if f.Name == syntax.ErrorLabel {
			return &TemplateError{msg: fmt.Sprintf("%s cannot be formatted", f.Name)}
		}
		if seen[f.Name] {
			return &TemplateError{msg: fmt.Sprintf("multiple label name '%s' not allowed in a single format operation", f.Name)}
		}
		seen[f.Name] = true
	}
	return nil
}

// lowerDropLabels lowers `| drop`: a bare name deletes the label; a
// matcher deletes it when the label's value — read with the usual
// precedence — matches. The deletion reaches the structured metadata too.
func lowerDropLabels(entries []syntax.NamedLabelMatcher, row pipelineRow) stageResult {
	var drop chplan.Expr
	for _, e := range entries {
		var this chplan.Expr
		if e.Matcher == nil {
			this = keyIsLabel(e.Name)
		} else {
			this = &chplan.Binary{
				Op:    chplan.OpAnd,
				Left:  keyIsLabel(e.Matcher.Name),
				Right: row.labelMatches(e.Matcher),
			}
		}
		drop = orExpr(drop, this)
	}
	if drop == nil {
		return stageResult{}
	}
	out := stageResult{
		labels:    mapWithout(row.labels, drop),
		synthetic: row.synthetic.each(func(l syntheticLabel) syntheticLabel { return l.drop(entries) }),
		grouped:   row.droppedGrouped(entries),
	}
	if row.s.AttributesColumn != "" {
		out.metadata = mapWithout(&chplan.ColumnRef{Name: row.s.AttributesColumn}, chplan.CloneExpr(drop))
	}
	return out
}

// lowerKeepLabels lowers `| keep`: with no entries every label stays;
// otherwise a label stays when an entry names it, or a matcher entry
// names it and matches its value, and the reserved error labels always
// stay.
func lowerKeepLabels(entries []syntax.NamedLabelMatcher, row pipelineRow) stageResult {
	if len(entries) == 0 {
		return stageResult{}
	}
	var keep chplan.Expr
	for _, e := range entries {
		if e.Matcher == nil {
			keep = orExpr(keep, keyIsLabel(e.Name))
			continue
		}
		matches := matcherOn(&chplan.BareIdent{Name: projectionValueParam}, e.Matcher)
		if _, ok := row.synthetic.named(e.Matcher.Name); ok {
			matches = row.labelMatches(e.Matcher)
		}
		keep = orExpr(keep, &chplan.Binary{
			Op:    chplan.OpAnd,
			Left:  keyIsLabel(e.Matcher.Name),
			Right: matches,
		})
	}
	labels := mapWithout(row.labels, notExpr(&chplan.Binary{Op: chplan.OpOr, Left: specialLabelKeyPredicate(), Right: keep}))
	out := stageResult{
		labels:    labels,
		synthetic: row.synthetic.each(func(l syntheticLabel) syntheticLabel { return l.keep(entries) }),
		grouped:   row.keptGrouped(entries),
	}
	if row.s.AttributesColumn != "" {
		out.metadata = mapWithout(&chplan.ColumnRef{Name: row.s.AttributesColumn}, notExpr(chplan.CloneExpr(keep)))
	}
	return out
}

// orExpr OR-folds next onto pred, treating a nil pred as "no condition
// yet".
func orExpr(pred, next chplan.Expr) chplan.Expr {
	if pred == nil {
		return next
	}
	return &chplan.Binary{Op: chplan.OpOr, Left: pred, Right: next}
}

// patternMergeLabels lowers `| pattern`: the reference matcher's captures
// written onto the labels map.
//
// The reference matches without backtracking: the line must start with
// the pattern's leading literal; then each capture extends to the first
// occurrence of the literal that follows it, and when that literal is
// absent, or the capture ends the pattern, the capture takes the rest of
// the line and matching stops — so a line can yield a prefix of the
// captures. An empty line, or one without the leading literal, yields
// nothing.
//
// That is a chain of positions, each searched from where the previous
// literal ended. A position is NULL once matching has stopped, and NULL
// propagates through `position` and `+`, so each link reads the previous
// one once and the chain grows linearly with the pattern.
//
// A capture named like a stream label or a structured-metadata key lands
// under `<name>_extracted`. A name an earlier parser already extracted
// keeps that parser's value.
func patternMergeLabels(row pipelineRow, src string, define stageDefine) (chplan.Expr, *patternCaptures, error) {
	m, err := patternMatcher(src)
	if err != nil {
		return nil, nil, err
	}
	line := func() chplan.Expr { return chplan.CloneExpr(row.line) }
	matched := &chplan.Binary{
		Op:    chplan.OpAnd,
		Left:  &chplan.Binary{Op: chplan.OpNe, Left: line(), Right: &chplan.LitString{V: ""}},
		Right: fnCall(chplan.FnStartsWith, line(), &chplan.LitString{V: m.lead}),
	}
	// start is where the current capture begins, NULL once unreached.
	start := fnCall(chplan.FnIf, matched,
		fnCall(chplan.FnToNullable, fnCall(chplan.FnToUInt64, &chplan.LitInt{V: int64(len(m.lead)) + 1})),
		&chplan.LitNull{})
	values := make([]chplan.Expr, len(m.names))
	for i, end := range m.ends {
		// The rest of the line, which is what a capture that ends the
		// pattern — the last one — takes. substring over a NULL start is
		// NULL, an unreached capture.
		capture := []chplan.Expr{line(), chplan.CloneExpr(start)}
		if end != "" {
			// at is where the capture's closing literal begins, NULL when
			// it is absent or the capture is unreached. The capture runs
			// from start to at, or to the end of the line without at.
			at := fnCall(chplan.FnNullIf, fnCall(chplan.FnStringPosition, line(), &chplan.LitString{V: end}, chplan.CloneExpr(start)), &chplan.LitInt{V: 0})
			capture = append(capture, fnCall(chplan.FnIfNull,
				&chplan.Binary{Op: chplan.OpSub, Left: chplan.CloneExpr(at), Right: chplan.CloneExpr(start)},
				fnCall(chplan.FnLength, line())))
			start = &chplan.Binary{Op: chplan.OpAdd, Left: at, Right: &chplan.LitInt{V: int64(len(end))}}
		}
		values[i] = fnCall(chplan.FnSubstring, capture...)
	}
	caps := &patternCaptures{prev: row.labels, values: map[string]chplan.Expr{}}
	for i, n := range m.names {
		if n == patternUnnamed {
			continue
		}
		values[i] = define(fmt.Sprintf("cap%d", i), values[i])
		caps.values[n] = values[i]
	}
	return patternLabels(row, m.names, values), caps, nil
}

// compiledPattern is a `| pattern` expression as the fold reads it: the
// leading literal, and each capture's name (`_` for an unnamed one) with
// the literal that ends it.
type compiledPattern struct {
	lead  string
	names []string
	ends  []string
}

func patternMatcher(src string) (compiledPattern, error) {
	m, err := logpattern.New(src)
	if err != nil {
		return compiledPattern{}, err
	}
	names, ends := m.Captures()
	out := compiledPattern{lead: string(m.Lead()), names: names}
	for _, e := range ends {
		out.ends = append(out.ends, string(e))
	}
	return out, nil
}

// patternNameCollides reports whether capture name n lands under
// `<n>_extracted`: a stream label or a structured-metadata key has it.
func patternNameCollides(row pipelineRow, n string) chplan.Expr {
	collides := row.stream.collides(&chplan.LitString{V: n})
	if row.s.AttributesColumn != "" {
		collides = foldConditions(&chplan.Binary{Op: chplan.OpOr, Left: collides, Right: structuredMetadataPresence(row.s, n)})
	}
	return collides
}

// filterLabels is the labels map a label filter of row reads. Right after
// a `| pattern`, a filter that names only captured labels reads a map of
// just those labels, built from the capture columns, rather than the
// stage's whole labels map — the same values: a name an earlier stage
// already held keeps that value, a name a stream label or a
// structured-metadata key holds is not the capture's, and a capture the
// row did not reach is absent. The map is a value the filter reads, so its
// presence checks read the table maps' keys subcolumns ([presenceFromKeys])
// and the filter alone reads no map whole.
func filterLabels(row pipelineRow, lf syntax.LabelFilterer) chplan.Expr {
	if row.captures == nil {
		return row.labels
	}
	names := labelFiltererNames(lf)
	if len(names) == 0 {
		return row.labels
	}
	entries := make([]chplan.Expr, 0, len(names))
	for _, n := range names {
		value, ok := row.captures.values[n]
		if !ok {
			return row.labels
		}
		prev := row.captures.prev
		inPrev := fnCall(chplan.FnMapContainsKey, chplan.CloneExpr(prev), &chplan.LitString{V: n})
		entry := fnCall(chplan.FnMultiIf,
			inPrev, fnCall(chplan.FnMap, &chplan.LitString{V: n}, &chplan.MapAccess{Map: chplan.CloneExpr(prev), Key: &chplan.LitString{V: n}}),
			&chplan.Binary{Op: chplan.OpAnd, Left: notExpr(orExpr(row.before().deleted(&chplan.LitString{V: n}), patternNameCollides(row, n))), Right: fnCall(chplan.FnIsNotNull, chplan.CloneExpr(value))},
			fnCall(chplan.FnMap, &chplan.LitString{V: n}, fnCall(chplan.FnAssumeNotNull, chplan.CloneExpr(value))),
			emptyLabelMap())
		entries = append(entries, presenceFromKeys(entry, logMapColumns(row.s)))
	}
	if len(entries) == 1 {
		return entries[0]
	}
	return fnCall(chplan.FnMapMerge, entries...)
}

// labelFiltererNames is every label name lf reads, or nil when it reads
// one this file cannot name (which keeps the filter on the labels map).
func labelFiltererNames(lf syntax.LabelFilterer) []string {
	switch f := lf.(type) {
	case *syntax.StringLabelFilter:
		return []string{f.Name}
	case *syntax.NumericLabelFilter:
		return []string{f.Name}
	case *syntax.DurationLabelFilter:
		return []string{f.Name}
	case *syntax.BytesLabelFilter:
		return []string{f.Name}
	case *syntax.IPLabelFilter:
		return []string{f.Label}
	case *syntax.BinaryLabelFilter:
		left, right := labelFiltererNames(f.Left), labelFiltererNames(f.Right)
		if left == nil || right == nil {
			return nil
		}
		return append(left, right...)
	}
	return nil
}

// patternUnnamed is the name of the capture that matches without
// extracting.
const patternUnnamed = "_"

// patternLabels adds the captured values to row's labels: each capture's
// value, when the line reached it (a non-NULL value), under the capture's
// name — suffixed `_extracted` when a stream label or a structured-metadata
// key has that name. The unnamed capture extracts nothing.
func patternLabels(row pipelineRow, names []string, values []chplan.Expr) chplan.Expr {
	var reached []chplan.Expr
	for i, n := range names {
		if n == patternUnnamed {
			continue
		}
		key := fnCall(chplan.FnIf, patternNameCollides(row, n), &chplan.LitString{V: n + duplicateSuffix}, &chplan.LitString{V: n})
		reached = append(reached, fnCall(chplan.FnIf, fnCall(chplan.FnIsNotNull, chplan.CloneExpr(values[i])),
			fnCall(chplan.FnMap, key, fnCall(chplan.FnAssumeNotNull, chplan.CloneExpr(values[i]))),
			emptyLabelMap()))
	}
	captured := emptyLabelMap()
	switch len(reached) {
	case 0:
	case 1:
		captured = reached[0]
	default:
		captured = fnCall(chplan.FnMapMerge, reached...)
	}
	// An earlier parser's label of the same name stands: the reference
	// records every parsed label as extracted and skips it here. A stream
	// label of the name cannot be in the way — the capture moved to
	// `<name>_extracted` — so the labels map wins every collision.
	return fnCall(chplan.FnMapUpdate, row.before().withoutDeleted(captured), chplan.CloneExpr(row.labels))
}
