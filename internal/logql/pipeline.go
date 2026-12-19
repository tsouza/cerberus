package logql

import (
	"fmt"
	"strconv"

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
}

// newPipelineRow is the row before any stage: the stored body, the stream
// labels and the stored structured metadata.
func newPipelineRow(s schema.Logs) pipelineRow {
	return pipelineRow{
		line:   &chplan.ColumnRef{Name: s.BodyColumn},
		labels: &chplan.ColumnRef{Name: s.ResourceAttributesColumn},
		s:      s,
	}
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
// in a `mapApply` rename, and [mergeParsedFields] wraps each
// statically-known destination identifier in a per-key `if(...)`.
func lowerPipelineStages(e *syntax.PipelineExpr, s schema.Logs, lc lowerCtx, rows *rowLayers) (pipelineRow, error) {
	lc.row.rows = rows
	row := newPipelineRow(s)
	for i, stage := range e.MultiStages {
		define := func(part string, expr chplan.Expr) chplan.Expr {
			return rows.defineWide(pipelineLabelsAlias(i)+"_"+part, expr)
		}
		out, err := lowerStage(stage, row, lc, define)
		if err != nil {
			return pipelineRow{}, err
		}
		// The predicate reads the row as it stood before this stage, so
		// it lands below the layers that define the stage's own values.
		rows.filter(out.pred)
		if out.labels != nil {
			row.labels = rows.defineWide(pipelineLabelsAlias(i), out.labels)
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
	}
	return row, nil
}

// stageDefine defines an intermediate value of one stage as a column and
// returns its reference. part names the value within the stage.
type stageDefine func(part string, expr chplan.Expr) chplan.Expr

// lowerStage lowers one pipeline stage against row.
func lowerStage(stage syntax.StageExpr, row pipelineRow, lc lowerCtx, define stageDefine) (stageResult, error) {
	s := row.s
	switch st := stage.(type) {
	case *syntax.LineFilterExpr:
		if !row.lineIsStored() {
			// A text index covers the stored body, not a rewritten line.
			lc.TextIndexLineFilter = false
		}
		p, err := lowerLineFilter(st, row.line, lc)
		return stageResult{pred: p}, err
	case *syntax.LabelFilterExpr:
		pred, marks, err := labelFiltererLower(st.LabelFilterer, s, row.labels, lc.row)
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
		line, err := compileTemplate(templateKind{name: "line"}, st.Value, templateRowOf(row, lc))
		return stageResult{line: line}, err
	case *syntax.DecolorizeExpr:
		return stageResult{line: decolorizeExpr(row.line)}, nil
	case *syntax.LabelFmtExpr:
		return lowerLabelFormat(st.Formats, row, lc, define)
	case *syntax.LineParserExpr:
		switch st.Op {
		case syntax.OpParserTypePattern:
			labels, err := patternMergeLabels(row, st.Param, define)
			return stageResult{labels: labels}, err
		case syntax.OpParserTypeUnpack:
			// The labels are read from the packed payload, before the
			// stage replaces the line with its `_entry` member.
			return stageResult{
				labels: unpackMergeLabels(row.labels, s, row.line),
				line:   unpackLineExpr(row.line),
			}, nil
		case syntax.OpParserTypeJSON:
			return stageResult{labels: jsonBareMergeLabels(row.labels, s, row.line)}, nil
		case syntax.OpParserTypeRegexp:
			merged, err := regexpMergeLabels(row.labels, s, row.line, st.Param)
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
		return stageResult{labels: logfmtMergeLabels(row.labels, s, row.line)}, nil
	case *syntax.JSONExpressionParserExpr:
		// Typed `| json foo="response.code", bar="status"` — maps
		// caller-chosen local names to specific JSON paths. Resulting
		// labels expose only the named fields (no implicit merge of all
		// top-level keys).
		merged, err := jsonExpressionMergeLabels(row.labels, s, row.line, st.Expressions)
		return stageResult{labels: merged}, err
	case *syntax.LogfmtExpressionParserExpr:
		// Typed `| logfmt foo="bar", baz="qux"` — maps caller-chosen
		// local names to specific logfmt keys.
		merged, err := logfmtExpressionMergeLabels(row.labels, s, row.line, st.Expressions)
		return stageResult{labels: merged}, err
	case *syntax.DropLabelsExpr:
		return lowerDropLabels(st.Matchers(), row, lc), nil
	case *syntax.KeepLabelsExpr:
		return lowerKeepLabels(st.Matchers(), row), nil
	}
	return stageResult{}, fmt.Errorf("logql: pipeline stage %T is not yet supported", stage)
}

// labelValueOf resolves the value of label name for row the way a label
// filter does: the synthesized detected_level from the row's level, any
// other name from the labels map, then the structured metadata.
func labelValueOf(row pipelineRow, lc lowerCtx, name string) chplan.Expr {
	if isDetectedLevelLabel(name) {
		if lc.row.level != nil {
			return chplan.CloneExpr(lc.row.level)
		}
		return detectedLevelExpr(row.s)
	}
	return structuredOrStreamLookupOnMap(row.s, row.labels, name)
}

// labelPresenceOf reports whether label name exists for row, with the
// coverage of [labelValueOf]: the synthesized detected_level exists when
// the row's level is not empty.
func labelPresenceOf(row pipelineRow, lc lowerCtx, name string) chplan.Expr {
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

// keyIsLabel is the predicate, over a map lambda's key, that the key is
// label name: the name itself or one of the dotted OTel spellings a
// structured-metadata or stream key of that label can be stored under
// (the same candidates [attributeLookupExpr] reads).
func keyIsLabel(name string) chplan.Expr {
	candidates := []string{name}
	if format.PromLabelNeedsDottedFallback(name) {
		candidates = format.PromLabelToOTelCandidates(name)
	}
	var out chplan.Expr
	for _, c := range candidates {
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
	return fnCall(chplan.FnMapFilter,
		&chplan.Lambda{Params: []string{projectionKeyParam, projectionValueParam}, Body: notExpr(drop)},
		chplan.CloneExpr(m))
}

// lowerLabelFormat lowers `| label_format`, reproducing the reference's
// LabelsFormatter: the formats apply in order; a rename copies the
// source's value to the destination and deletes the source, when the
// source exists; a template sets the destination to its rendering. Every
// template of the stage reads the labels as they stood when the first
// template ran — after the renames ahead of it, before any template's
// own write. A written destination leaves the structured metadata, which
// the stage's labels now shadow, as does a renamed source.
func lowerLabelFormat(formats []syntax.LabelFmt, row pipelineRow, lc lowerCtx, define stageDefine) (stageResult, error) {
	if err := validateLabelFormats(formats); err != nil {
		return stageResult{}, err
	}
	cur := row
	var snapshot *pipelineRow
	metadataChanged := false
	for j, f := range formats {
		var labels, removed chplan.Expr
		if f.Rename {
			found := labelPresenceOf(cur, lc, f.Value)
			value := labelValueOf(cur, lc, f.Value)
			set := fnCall(chplan.FnIf, found,
				fnCall(chplan.FnMap, &chplan.LitString{V: f.Name}, value),
				emptyLabelMap())
			// Set, then delete the source: `label_format a=a` deletes a.
			labels = mapWithout(fnCall(chplan.FnMapUpdate, chplan.CloneExpr(cur.labels), set),
				&chplan.Binary{Op: chplan.OpEq, Left: &chplan.BareIdent{Name: projectionKeyParam}, Right: &chplan.LitString{V: f.Value}})
			removed = &chplan.Binary{
				Op:    chplan.OpOr,
				Left:  keyIsLabel(f.Value),
				Right: &chplan.Binary{Op: chplan.OpAnd, Left: chplan.CloneExpr(found), Right: keyIsLabel(f.Name)},
			}
		} else {
			if snapshot == nil {
				snap := cur
				snapshot = &snap
			}
			value, err := compileTemplate(templateKind{name: "label", label: f.Name}, f.Value, templateRowOf(*snapshot, lc))
			if err != nil {
				return stageResult{}, err
			}
			labels = fnCall(chplan.FnMapUpdate, chplan.CloneExpr(cur.labels), fnCall(chplan.FnMap, &chplan.LitString{V: f.Name}, value))
			removed = keyIsLabel(f.Name)
		}
		cur.labels = define(fmt.Sprintf("fmt%d", j), labels)
		if cur.s.AttributesColumn != "" {
			metadata, ok := define(fmt.Sprintf("fmt%d_md", j), mapWithout(&chplan.ColumnRef{Name: cur.s.AttributesColumn}, removed)).(*chplan.ColumnRef)
			if !ok {
				return stageResult{}, fmt.Errorf("logql: `| label_format` structured metadata after format %d is not a column", j)
			}
			cur.s.AttributesColumn = metadata.Name
			metadataChanged = true
		}
	}
	out := stageResult{labels: cur.labels}
	if metadataChanged {
		out.metadata = &chplan.ColumnRef{Name: cur.s.AttributesColumn}
	}
	return out, nil
}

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
func lowerDropLabels(entries []syntax.NamedLabelMatcher, row pipelineRow, lc lowerCtx) stageResult {
	var drop chplan.Expr
	for _, e := range entries {
		var this chplan.Expr
		if e.Matcher == nil {
			this = keyIsLabel(e.Name)
		} else {
			this = &chplan.Binary{
				Op:    chplan.OpAnd,
				Left:  keyIsLabel(e.Matcher.Name),
				Right: syntheticValueMatches(e, labelValueOf(row, lc, e.Matcher.Name)),
			}
		}
		drop = orExpr(drop, this)
	}
	if drop == nil {
		return stageResult{}
	}
	out := stageResult{labels: mapWithout(row.labels, drop)}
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
		keep = orExpr(keep, &chplan.Binary{
			Op:    chplan.OpAnd,
			Left:  keyIsLabel(e.Matcher.Name),
			Right: syntheticValueMatches(e, &chplan.BareIdent{Name: projectionValueParam}),
		})
	}
	labels := mapWithout(row.labels, notExpr(&chplan.Binary{Op: chplan.OpOr, Left: specialLabelKeyPredicate(), Right: keep}))
	out := stageResult{labels: labels}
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

// Parameters of the `| pattern` fold's lambda.
const (
	patternAccParam     = "_pat_acc"
	patternLiteralParam = "_pat_lit"
)

// patternMergeLabels lowers `| pattern`: the reference matcher's captures
// folded into the labels map.
//
// The reference matches without backtracking: the line must start with
// the pattern's leading literal; then each capture extends to the first
// occurrence of the literal that follows it, and when that literal is
// absent, or the capture ends the pattern, the capture takes the rest of
// the line and matching stops — so a line can yield a prefix of the
// captures. That is a left fold over the literals that end the captures,
// carrying the position reached, whether matching stopped, and the
// captured values. An empty line, or one without the leading literal,
// yields nothing.
//
// A capture named like a stream label or a structured-metadata key lands
// under `<name>_extracted`. The values are written as parsed labels, over
// any parsed label of the same name.
func patternMergeLabels(row pipelineRow, src string, define stageDefine) (chplan.Expr, error) {
	m, err := patternMatcher(src)
	if err != nil {
		return nil, err
	}
	line := func() chplan.Expr { return chplan.CloneExpr(row.line) }
	acc := &chplan.BareIdent{Name: patternAccParam}
	lit := &chplan.BareIdent{Name: patternLiteralParam}
	field := func(i int) chplan.Expr {
		return fnCall(chplan.FnTupleElement, chplan.CloneExpr(acc), &chplan.LitInt{V: int64(i)})
	}
	const (
		posField    = 1
		stopField   = 2
		valuesField = 3
	)
	at := fnCall(chplan.FnStringPosition, line(), chplan.CloneExpr(lit), field(posField))
	stopped := fnCall(chplan.FnTuple, field(posField), &chplan.LitBool{V: true},
		fnCall(chplan.FnArrayPushBack, field(valuesField), fnCall(chplan.FnSubstring, line(), field(posField))))
	advanced := fnCall(chplan.FnTuple,
		fnCall(chplan.FnToUInt64, &chplan.Binary{Op: chplan.OpAdd, Left: chplan.CloneExpr(at), Right: fnCall(chplan.FnLength, chplan.CloneExpr(lit))}),
		&chplan.LitBool{V: false},
		fnCall(chplan.FnArrayPushBack, field(valuesField),
			fnCall(chplan.FnSubstring, line(), field(posField), &chplan.Binary{Op: chplan.OpSub, Left: chplan.CloneExpr(at), Right: field(posField)})))
	step := fnCall(chplan.FnMultiIf,
		field(stopField), chplan.CloneExpr(acc),
		&chplan.Binary{
			Op:    chplan.OpOr,
			Left:  &chplan.Binary{Op: chplan.OpEq, Left: chplan.CloneExpr(lit), Right: &chplan.LitString{V: ""}},
			Right: &chplan.Binary{Op: chplan.OpEq, Left: at, Right: &chplan.LitInt{V: 0}},
		},
		stopped,
		advanced)
	literals := make([]chplan.Expr, len(m.ends))
	for i, e := range m.ends {
		literals[i] = &chplan.LitString{V: e}
	}
	start := fnCall(chplan.FnTuple,
		fnCall(chplan.FnToUInt64, &chplan.LitInt{V: int64(len(m.lead)) + 1}),
		&chplan.LitBool{V: false},
		fnCall(chplan.FnCast, fnCall(chplan.FnArray), &chplan.LitString{V: "Array(String)"}))
	values := fnCall(chplan.FnTupleElement,
		fnCall(chplan.FnArrayFold,
			&chplan.Lambda{Params: []string{patternAccParam, patternLiteralParam}, Body: step},
			fnCall(chplan.FnArray, literals...),
			start),
		&chplan.LitInt{V: valuesField})
	// The extracted value of capture i, when the line reached it.
	matches := &chplan.Binary{
		Op:    chplan.OpAnd,
		Left:  &chplan.Binary{Op: chplan.OpNe, Left: line(), Right: &chplan.LitString{V: ""}},
		Right: fnCall(chplan.FnStartsWith, line(), &chplan.LitString{V: m.lead}),
	}
	captures := fnCall(chplan.FnIf, matches, values, fnCall(chplan.FnCast, fnCall(chplan.FnArray), &chplan.LitString{V: "Array(String)"}))
	return patternLabels(row, m.names, define("captures", captures)), nil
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

// patternUnnamed is the name of the capture that matches without
// extracting.
const patternUnnamed = "_"

// patternLabels writes the captured values onto row's labels: the value
// of capture i, when the line reached it, under the capture's name —
// suffixed `_extracted` when a stream label or a structured-metadata key
// has that name.
func patternLabels(row pipelineRow, names []string, captures chplan.Expr) chplan.Expr {
	keys := make([]chplan.Expr, len(names))
	for i, n := range names {
		if n == patternUnnamed {
			keys[i] = &chplan.LitString{V: n}
			continue
		}
		collides := fnCall(chplan.FnMapContainsKey, &chplan.ColumnRef{Name: row.s.ResourceAttributesColumn}, &chplan.LitString{V: n})
		if row.s.AttributesColumn != "" {
			collides = &chplan.Binary{Op: chplan.OpOr, Left: collides, Right: structuredMetadataPresence(row.s, n)}
		}
		keys[i] = fnCall(chplan.FnIf, collides, &chplan.LitString{V: n + duplicateSuffix}, &chplan.LitString{V: n})
	}
	reached := fnCall(chplan.FnMapFromArrays,
		fnCall(chplan.FnArraySlice, fnCall(chplan.FnArray, keys...), &chplan.LitInt{V: 1}, fnCall(chplan.FnLength, chplan.CloneExpr(captures))),
		chplan.CloneExpr(captures))
	named := mapWithout(reached, &chplan.Binary{Op: chplan.OpEq, Left: &chplan.BareIdent{Name: projectionKeyParam}, Right: &chplan.LitString{V: patternUnnamed}})
	return fnCall(chplan.FnMapUpdate, chplan.CloneExpr(row.labels), named)
}
