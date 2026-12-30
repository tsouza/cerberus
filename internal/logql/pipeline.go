package logql

import (
	"fmt"
	"strconv"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/chplan"
	logpattern "github.com/tsouza/cerberus/internal/logql/logpattern"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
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
	// stream is the labels of the record's stream.
	stream streamLabels
	// level is what the stages did to `detected_level`, which labels does
	// not hold.
	level levelState
	// reads answers a label lookup from the stored maps and the stages so
	// far.
	reads labelReads
	// parsed is set once a parser ran.
	parsed bool
	// captures are the values the last stage captured when it was a
	// `| pattern` and no stage has changed the labels since: a label
	// filter on those names reads them instead of the labels map.
	captures *patternCaptures
	// grouped follows the labels the samples are grouped by, or is nil.
	grouped *groupedLabels
	// derivedLevel is what a sample is grouped by under `level` on a row that
	// still has its derived level, or nil where that is the label itself.
	derivedLevel chplan.Expr
	// emptyIsWritten is set once labels holds no empty label of the stream, so
	// that one it holds is a label a stage wrote ([pipelineRow.beforeEmptyLabels]).
	emptyIsWritten bool
}

// patternCaptures is what a `| pattern` stage captured: the labels map
// before the stage, and each named capture's value column (NULL on a row
// the capture did not reach).
type patternCaptures struct {
	prev   chplan.Expr
	values map[string]chplan.Expr
}

// newPipelineRow is the row before any stage: the stored body, the stream
// labels and the stored structured metadata.
func newPipelineRow(s schema.Logs) pipelineRow {
	return pipelineRow{
		line:   &chplan.ColumnRef{Name: s.BodyColumn},
		labels: &chplan.ColumnRef{Name: s.ResourceAttributesColumn},
		s:      s,
		stream: storedStream(s),
		reads:  storedReads(s, nil),
	}
}

// selectedBy is r, a row before any stage, of a record stream selects.
func (r pipelineRow) selectedBy(stream *syntax.MatchersExpr) pipelineRow {
	if matched := matchedLabels(stream, r.s); len(matched) > 0 {
		r.stream.matched = matched
		r.reads = storedReads(r.s, matched)
	}
	return r
}

// beforeEmptyLabels is r, the row before the first stage that can write a label
// with an empty value, without the empty labels its stream stores, which are no
// labels: a parser does not find one held, and an empty label that a later labels
// map holds is one a stage wrote.
func (r pipelineRow) beforeEmptyLabels(rows *rowLayers) pipelineRow {
	stored := &chplan.ColumnRef{Name: r.stream.column}
	held, ok := rows.defineWide(pipelineLabelsAliasPrefix+"held", withoutEmptyLabels(stored)).(*chplan.ColumnRef)
	if !ok {
		return r
	}
	if labels, ok := r.labels.(*chplan.ColumnRef); ok && labels.Name == stored.Name {
		r.labels = held
	} else {
		r.labels = rows.defineWide(pipelineLabelsAliasPrefix+"left", withoutEmptyLabels(r.labels))
	}
	r.stream.column = held.Name
	r.emptyIsWritten = true
	return r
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
	// level is what the row's stages did to `detected_level`, this one
	// included, or nil when this one leaves it as it was.
	level *levelState
	// reads are the row's label reads after the stage, or nil when this one
	// leaves them as they were.
	reads *labelReads
	// parsed is set when the stage is a parser.
	parsed bool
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

// lowerPipelineStages lowers e's stages onto rows, which already holds
// the stream selector, and returns the row the last stage leaves. Each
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
// in a `mapApply` rename, and [parsedFieldMap] wraps each
// statically-known destination identifier in a per-key `if(...)`.
func lowerPipelineStages(e *syntax.PipelineExpr, s schema.Logs, lc lowerCtx, rows *rowLayers) (pipelineRow, error) {
	lc.row.rows = rows
	row := newPipelineRow(s).selectedBy(e.Left)
	row.level = lc.row.levelState
	row.grouped = newGroupedLabels(lc.groupedBy)
	stages := withoutUnreadFormats(reorderLineFilters(e.MultiStages), lc.labelsRead, s, lc)
	// A label filter reads the row's maps as the stages of the query, computed
	// or not, leave them.
	row.reads.changed = len(stages) < len(e.MultiStages)
	for i, stage := range stages {
		if lc.emptyLabelsCount && !row.emptyIsWritten && writesEmptyLabel(stage) {
			row = row.beforeEmptyLabels(rows)
		}
		define := func(part string, expr chplan.Expr) chplan.Expr {
			return rows.defineWide(pipelineLabelsAlias(i)+"_"+part, expr)
		}
		out, err := lowerStage(stage, row, lc, define)
		if err != nil {
			return pipelineRow{}, err
		}
		rows.keyPresence = rows.keyPresence || checksKeyPresence(stage)
		// The predicate reads the row as it stood before this stage, so
		// it lands below the layers that define the stage's own values.
		rows.filter(out.pred)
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
		if out.level != nil {
			row.level = *out.level
		}
		row.parsed = row.parsed || out.parsed
		if out.reads != nil {
			row.reads = *out.reads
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

// levelMention is a predicate that holds on every row whose labels map holds
// `detected_level` after stage, a parser, or nil when only running the parsers
// tells. A bare `| logfmt` takes its keys from the line as they are written
// there, so it adds the label only where the line holds the name. Before it,
// the map holds the label only where the record stored it, unless a parser ran
// or a stage wrote it. It reads the keys subcolumn and not the map, so the test
// runs in the table scan ([rowLayers.gatherAtScan]), ahead of the parser.
func levelMention(stage syntax.StageExpr, row pipelineRow) chplan.Expr {
	if _, ok := stage.(*syntax.LogfmtParserExpr); !ok || row.parsed || row.level.inLabels {
		return nil
	}
	return orExpr(
		&chplan.LineContent{Source: chplan.CloneExpr(row.line), Pattern: DetectedLevelLabel},
		presenceFromKeys(liveMapPresence(&chplan.ColumnRef{Name: row.s.ResourceAttributesColumn}, DetectedLevelLabel), logMapColumns(row.s)),
	)
}

// lowerStage lowers one pipeline stage against row.
func lowerStage(stage syntax.StageExpr, row pipelineRow, lc lowerCtx, define stageDefine) (stageResult, error) {
	s := row.s
	switch stage.(type) {
	case *syntax.LineParserExpr, *syntax.LogfmtParserExpr, *syntax.JSONExpressionParserExpr, *syntax.LogfmtExpressionParserExpr:
		row.grouped.write("")
		out, err := lowerParserStage(stage, row, lc, define)
		level := row.level.parsed(levelMention(stage, row))
		out.level, out.parsed = &level, true
		if out.reads == nil {
			out.reads = row.parsedReads(nil)
		}
		if bare, ok := stage.(*syntax.LogfmtParserExpr); ok && !bare.KeepEmpty {
			out.reads.empty = row.reads.empty
		}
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
		lc.row.levelState, lc.row.read = row.level, read.stagedRead
		pred, marks, err := labelFiltererLower(st.LabelFilterer, s, read.labels, lc.row)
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
		line, failure, err := compileTemplate(templateKind{name: "line"}, st.Value, templateRowOf(row, lc))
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
		return lowerLabelFormat(st.Formats, row, lc, define)
	case *syntax.DropLabelsExpr:
		row.grouped.delete(func(name string) chplan.Expr { return deletedByDrop(st.Matchers(), row, lc, name) })
		return lowerDropLabels(st.Matchers(), row, lc), nil
	case *syntax.KeepLabelsExpr:
		row.grouped.delete(func(name string) chplan.Expr { return deletedByKeep(st.Matchers(), row, lc, name) })
		return lowerKeepLabels(st.Matchers(), row, lc), nil
	}
	return stageResult{}, fmt.Errorf("logql: pipeline stage %T is not yet supported", stage)
}

// lowerParserStage lowers one parser stage against row.
func lowerParserStage(stage syntax.StageExpr, row pipelineRow, lc lowerCtx, define stageDefine) (stageResult, error) {
	switch st := stage.(type) {
	case *syntax.LineParserExpr:
		switch st.Op {
		case syntax.OpParserTypePattern:
			labels, caps, err := patternMergeLabels(row, st.Param, define)
			if err != nil {
				return stageResult{}, err
			}
			return stageResult{labels: labels, captures: caps, reads: row.parsedReads(caps.values)}, nil
		case syntax.OpParserTypeUnpack:
			// The labels are read from the packed payload, before the
			// stage replaces the line with its `_entry` member.
			return stageResult{
				labels: unpackMergeLabels(row.labels, row.stream, row.line),
				line:   unpackLineExpr(row.line),
			}, nil
		case syntax.OpParserTypeJSON:
			return stageResult{labels: jsonBareMergeLabels(row.labels, row.stream, row.line)}, nil
		case syntax.OpParserTypeRegexp:
			merged, err := regexpMergeLabels(row.labels, row.stream, row.line, st.Param)
			return stageResult{labels: merged}, err
		}
		return stageResult{}, fmt.Errorf("logql: parser stage `| %s` is not yet supported", st.Op)
	case *syntax.LogfmtParserExpr:
		// Bare `| logfmt` — extracts all `key=value` pairs from the
		// line. CH's extractKeyValuePairs is lenient, as Loki is without
		// `--strict`, and drops bare keys. It keeps a key with an empty
		// value, which Loki does with `--keep-empty` alone. Where such a
		// label is one of the series, it is left out without the flag.
		parsed := logfmtParsedLabels(row.stream, row.line)
		if lc.emptyLabelsCount && !st.KeepEmpty {
			parsed = withoutEmptyLabels(parsed)
		}
		return stageResult{labels: concatParsedLabels(row.labels, parsed)}, nil
	case *syntax.JSONExpressionParserExpr:
		// Typed `| json foo="response.code", bar="status"` — maps
		// caller-chosen local names to specific JSON paths. Resulting
		// labels expose only the named fields (no implicit merge of all
		// top-level keys).
		merged, err := jsonExpressionMergeLabels(row.labels, row.stream, row.line, st.Expressions, lc.emptyLabelsCount)
		return stageResult{labels: merged}, err
	case *syntax.LogfmtExpressionParserExpr:
		// Typed `| logfmt foo="bar", baz="qux"` — maps caller-chosen
		// local names to specific logfmt keys.
		merged, err := logfmtExpressionMergeLabels(row.labels, row.stream, row.line, st.Expressions, lc.emptyLabelsCount)
		return stageResult{labels: merged}, err
	}
	return stageResult{}, fmt.Errorf("logql: pipeline stage %T is not yet supported", stage)
}

// recordLevel is the `detected_level` the record gives row, whatever the
// stages did to the label.
func recordLevel(row pipelineRow, lc lowerCtx) chplan.Expr {
	level := detectedLevelExpr(row.s)
	if lc.row.level != nil {
		level = chplan.CloneExpr(lc.row.level)
	}
	return firstHeld(append(streamLevels(row.s), level))
}

// labelValueOf resolves the value of label name for row the way a label
// filter does: detected_level from the row's level as the stages left it,
// any other name from the row's maps.
func labelValueOf(row pipelineRow, lc lowerCtx, name string) chplan.Expr {
	if isDetectedLevelLabel(name) {
		return row.level.lookup(recordLevel(row, lc), row.labels)
	}
	if got, ok := row.read(name); ok {
		return got.value
	}
	return structuredOrStreamLookupOnMap(row.s, row.labels, name)
}

// recordLevelMatches is [filterRow.recordLevelMatches] on row.
func recordLevelMatches(row pipelineRow, lc lowerCtx) func(*labels.Matcher) chplan.Expr {
	return func(m *labels.Matcher) chplan.Expr { return lc.row.recordLevelMatches(m, row.s) }
}

// labelMatches is the predicate that m matches row's label of its name.
func labelMatches(row pipelineRow, lc lowerCtx, m *labels.Matcher) chplan.Expr {
	if isDetectedLevelLabel(m.Name) && !row.level.asDerived() {
		return row.level.matches(m, lc.row.recordLevelMatches(m, row.s), row.labels)
	}
	return matcherOn(labelValueOf(row, lc, m.Name), m)
}

// labelPresenceOf reports whether label name exists for row, with the
// coverage of [labelValueOf]: the synthesized detected_level exists when
// the row's level is not empty.
func labelPresenceOf(row pipelineRow, lc lowerCtx, name string) chplan.Expr {
	if isDetectedLevelLabel(name) && !row.level.asDerived() {
		return row.level.presence(row.labels)
	}
	if got, ok := row.read(name); ok && !isDetectedLevelLabel(name) {
		return got.present
	}
	present := labelPresenceOnMap(row.s, row.labels, name)
	if isDetectedLevelLabel(name) && lc.row.level != nil {
		return &chplan.Binary{
			Op: chplan.OpOr, Left: present,
			Right: &chplan.Binary{Op: chplan.OpNe, Left: chplan.CloneExpr(lc.row.level), Right: &chplan.LitString{V: ""}},
		}
	}
	return present
}

// templateRowOf is what a template reads from row.
func templateRowOf(row pipelineRow, lc lowerCtx) templateRow {
	return templateRow{
		field: func(name string) chplan.Expr { return labelValueOf(row, lc, name) },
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

// labelSpellings is every key a map of OTel attributes can hold label name
// under: the name itself, then the dotted OTel spellings of a name with an
// underscore.
func labelSpellings(name string) []string {
	if format.PromLabelNeedsDottedFallback(name) {
		return format.PromLabelToOTelCandidates(name)
	}
	return []string{name}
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
func lowerLabelFormat(formats []syntax.LabelFmt, row pipelineRow, lc lowerCtx, define stageDefine) (stageResult, error) {
	if err := validateLabelFormats(formats); err != nil {
		return stageResult{}, err
	}
	cur := row
	cur.reads = row.incoming()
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
		var where, drop chplan.Expr
		if f.Rename {
			if err := settle(); err != nil {
				return stageResult{}, err
			}
			where, drop = renameLabel(&cur, lc, f)
			cur.reads = cur.reads.written(f.Name, where).without(f.Value)
			cur.grouped.write(f.Name)
			cur.grouped.delete(func(name string) chplan.Expr {
				if name != f.Value {
					return nil
				}
				return where
			})
		} else {
			if err := snapshotOnce(); err != nil {
				return stageResult{}, err
			}
			var err error
			if where, drop, err = templateLabel(&cur, *snapshot, lc, f, defineFailure); err != nil {
				return stageResult{}, err
			}
			cur.reads = cur.reads.written(f.Name, where)
			cur.grouped.write(f.Name)
		}
		if cur.s.AttributesColumn != "" {
			removed = orExpr(removed, drop)
			metadataChanged = true
		}
	}
	out := stageResult{labels: cur.labels, level: &cur.level, reads: &cur.reads}
	if metadataChanged {
		out.metadata = &chplan.ColumnRef{Name: cur.s.AttributesColumn}
		if removed != nil {
			out.metadata = mapWithout(out.metadata, removed)
		}
	}
	return out, nil
}

// renameLabel applies the rename `f.Name=f.Value` to cur's labels and
// returns the predicate of the rows it writes the label on and that of the
// structured-metadata keys it deletes.
func renameLabel(cur *pipelineRow, lc lowerCtx, f syntax.LabelFmt) (where, drop chplan.Expr) {
	value := labelValueOf(*cur, lc, f.Value)
	found := labelPresenceOf(*cur, lc, f.Value)
	if cur.reads.absentIfEmpty(f.Value) {
		switch {
		case !isDetectedLevelLabel(f.Value):
			found = isHeld(value)
		case !cur.level.asDerived():
			found = foldConditions(orExpr(cur.level.left(), isHeld(cur.level.held(cur.labels).value)))
		}
	}
	set := fnCall(chplan.FnIf, found,
		fnCall(chplan.FnMap, &chplan.LitString{V: f.Name}, value),
		emptyLabelMap())
	// Set, then delete the source: `label_format a=a` deletes a.
	cur.labels = mapWithout(fnCall(chplan.FnMapUpdate, chplan.CloneExpr(cur.labels), set), keyIsLabel(f.Value))
	if isDetectedLevelLabel(f.Name) {
		cur.level = cur.level.set(chplan.CloneExpr(found))
	}
	if isDetectedLevelLabel(f.Value) {
		cur.level = cur.level.deleted()
	}
	return found, &chplan.Binary{
		Op:    chplan.OpOr,
		Left:  keyIsLabel(f.Value),
		Right: &chplan.Binary{Op: chplan.OpAnd, Left: chplan.CloneExpr(found), Right: keyIsLabel(f.Name)},
	}
}

// templateLabel writes the template `f.Name=f.Value`, rendered over the
// snapshot, to cur's labels and returns the predicate of the rows it writes
// the label on, nil when that is every row, and that of the
// structured-metadata keys it deletes. A row the template fails for
// leaves the label unset and carries the error; defineFailure names the
// failure text as a column.
func templateLabel(cur *pipelineRow, snapshot pipelineRow, lc lowerCtx, f syntax.LabelFmt, defineFailure func(chplan.Expr) chplan.Expr) (where, drop chplan.Expr, err error) {
	value, failure, err := compileTemplate(templateKind{name: "label", label: f.Name}, f.Value, templateRowOf(snapshot, lc))
	if err != nil {
		return nil, nil, err
	}
	set := fnCall(chplan.FnMap, &chplan.LitString{V: f.Name}, value)
	drop = keyIsLabel(f.Name)
	if failure != nil {
		failure = defineFailure(failure)
		where = templateSucceeded(failure)
		set = fnCall(chplan.FnIf, templateSucceeded(failure), set, templateFailureLabels(failure))
		drop = chplan.AllOf(templateSucceeded(failure), drop)
	}
	if isDetectedLevelLabel(f.Name) {
		cur.level = cur.level.set(where)
	}
	cur.labels = fnCall(chplan.FnMapUpdate, chplan.CloneExpr(cur.labels), set)
	return where, drop, nil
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

// lowerDropLabels lowers `| drop`: a bare name deletes the label; a matcher
// deletes it when the label's value matches. The label goes from the labels
// map and from the structured metadata alike, whichever holds its value.
func lowerDropLabels(entries []syntax.NamedLabelMatcher, row pipelineRow, lc lowerCtx) stageResult {
	var drop, dropMetadata chplan.Expr
	for _, e := range entries {
		dropped := entryHolds(e, func(m *labels.Matcher) chplan.Expr { return labelMatches(row, lc, m) })
		drop = orExpr(drop, dropped)
		dropMetadata = row.orShadowed(orExpr(dropMetadata, dropped), e)
	}
	if drop == nil {
		return stageResult{}
	}
	level := row.level.drop(entries, row.labels, recordLevelMatches(row, lc))
	return row.without(drop, dropMetadata, stageResult{level: &level, reads: row.droppedReads(entries)})
}

// lowerKeepLabels lowers `| keep`: with no entries every label stays;
// otherwise a label stays when an entry names it, or a matcher entry
// names it and matches its value, and the reserved error labels always
// stay.
func lowerKeepLabels(entries []syntax.NamedLabelMatcher, row pipelineRow, lc lowerCtx) stageResult {
	if len(entries) == 0 {
		return stageResult{}
	}
	var keep chplan.Expr
	for _, e := range entries {
		keep = orExpr(keep, entryHolds(e, func(m *labels.Matcher) chplan.Expr {
			return labelMatches(row, lc, m)
		}))
	}
	dropMetadata := notExpr(keep)
	for _, e := range entries {
		dropMetadata = row.orShadowed(dropMetadata, e)
	}
	level := row.level.keep(entries, row.labels, recordLevelMatches(row, lc))
	return row.without(notExpr(orExpr(specialLabelKeyPredicate(), keep)), dropMetadata, stageResult{level: &level, reads: row.keptReads(entries)})
}

// orShadowed is drop, a predicate over a map lambda's key, extended with the
// structured metadata entries that are a second copy of the label e compares:
// the record's stream has the label, and the reference has the metadata's
// under the name with [duplicateSuffix], which e does not name.
func (r pipelineRow) orShadowed(drop chplan.Expr, e syntax.NamedLabelMatcher) chplan.Expr {
	if e.Matcher == nil {
		return drop
	}
	stream := spelledValues(&chplan.ColumnRef{Name: r.s.ResourceAttributesColumn}, e.Matcher.Name)
	return orExpr(chplan.CloneExpr(drop), andExpr(keyIsLabel(e.Matcher.Name), anyHeld(stream)))
}

// entryHolds is the predicate, over a map lambda's key, that a drop or keep
// entry names the label and matches its value; matches is the predicate that a
// matcher does.
func entryHolds(e syntax.NamedLabelMatcher, matches func(*labels.Matcher) chplan.Expr) chplan.Expr {
	if e.Matcher == nil {
		return keyIsLabel(e.Name)
	}
	return andExpr(keyIsLabel(e.Matcher.Name), matches(e.Matcher))
}

// without is out with r's labels map less the entries for which drop holds, and
// its structured metadata less those for which dropMetadata does.
func (r pipelineRow) without(drop, dropMetadata chplan.Expr, out stageResult) stageResult {
	out.labels = mapWithout(r.labels, drop)
	if r.s.AttributesColumn != "" {
		out.metadata = mapWithout(&chplan.ColumnRef{Name: r.s.AttributesColumn}, chplan.CloneExpr(dropMetadata))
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
	if _, matched := row.stream.find(n); matched {
		return &chplan.LitBool{V: true}
	}
	collides := fnCall(chplan.FnMapContainsKey, &chplan.ColumnRef{Name: row.stream.column}, &chplan.LitString{V: n})
	if row.s.AttributesColumn != "" {
		collides = &chplan.Binary{Op: chplan.OpOr, Left: collides, Right: structuredMetadataPresence(row.s, n)}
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
			&chplan.Binary{Op: chplan.OpAnd, Left: notExpr(patternNameCollides(row, n)), Right: fnCall(chplan.FnIsNotNull, chplan.CloneExpr(value))},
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
	return fnCall(chplan.FnMapUpdate, captured, chplan.CloneExpr(row.labels))
}
