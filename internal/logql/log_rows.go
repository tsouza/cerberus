package logql

import (
	"fmt"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// lowerLogQuery lowers a log query — a bare stream selector or a pipeline
// — to the rows the streams response decodes, already in the positional
// shape the chclient cursor scans: (<String>, Attributes, TimeUnix[,
// Metadata]). A log line is a String, so it takes the first column — the
// slot a metric query fills with the metric name — under the
// [LogLineColumn] alias, and there is NO fourth Float64 column: a log
// stream has no numeric value, so projecting a placeholder would be width
// every log query pays for and then discards (issue #1430). The chclient
// cursor recognises the shape by this leading alias and binds a scan with
// no numeric destination. chclient.DecodeLogRows turns that row into the
// named chclient.LogRow the Loki streams pivot consumes.
//
// The rows are one per-row stage ([rowLayers]): the stream scan, the
// synthesized level ([defineDetectedLevel]), the pipeline's stages, the
// optional `ORDER BY … LIMIT` ([logLineLimit]) and the output projection.
// Each labels map a parser stage produces and the level are defined once
// as columns; the label filters and the Attributes column read them by
// name. [rowLayers.hoist] keeps below the limit only the values a filter
// reads, so a value only the Attributes column reads is computed for the
// rows the limit returns. The Project that reads the filtered rows — the
// projection, or the one the sort reads when there is a limit — is marked
// [chplan.Project.OneScopeRows]: the filters run in the SELECT that reads
// the table. A range aggregation's per-row stage reads the table in one
// SELECT only for the part [rowLayers.gatherAtScan] moves there, and
// renders one SELECT per layer above it.
//
// Reference Loki surfaces `detected_level` on every log query that
// returns rows whose severity can be detected from stream /
// structured-metadata labels, parser-stage extraction, or content scan
// (see [levelState.derived]'s doc comment for the upstream
// detection sources cerberus mirrors, and for how a `| drop` / `| keep`
// stage projects the label away again). It stores the level as each
// entry's structured metadata. A response without `categorize-labels`
// folds structured metadata into the stream labels, so Loki splits even a
// bare selector query into one Stream per detected_level value, and the
// Attributes column carries the synthesized label for bare selectors,
// line filters, label filters on unrelated keys and parser-stage queries
// alike. A `categorize-labels` response keys each stream on its indexed
// labels alone, so the Metadata column carries the level instead and the
// handler applies the `| drop` / `| keep` projection to it.
//
// Every pipeline stage runs in the SQL ([lowerPipelineStages]): the line
// column is the line the last stage leaves, the Attributes column the
// labels map it leaves — the bare `ResourceAttributes` column when no
// stage changes the labels — with the labels the selector matched through a
// column ([pipelineRow.answeredLabels]), so each row carries the union of
// stream-selector labels and every label a stage extracted or wrote, and
// the metadata column the structured metadata it leaves. [toStreamsWithTransform] groups by the projected
// label set, so unique (resource-label, extracted-key) tuples land in
// distinct Streams — matching reference Loki's stream-identity contract.
// Without it a query like `{cluster="c"} | logfmt` collapses hundreds of
// upstream-Loki streams into a single one.
func lowerLogQuery(sel syntax.LogSelectorExpr, s schema.Logs, lc lowerCtx) (chplan.Node, error) {
	var stream *syntax.MatchersExpr
	var pipeline *syntax.PipelineExpr
	switch e := sel.(type) {
	case *syntax.MatchersExpr:
		stream = e
	case *syntax.PipelineExpr:
		stream, pipeline = e.Left, e
	default:
		return nil, fmt.Errorf("logql: log query is %T (not MatchersExpr or PipelineExpr)", sel)
	}
	rows := newRowLayers(lowerMatchers(stream, s, lc))
	rows.maps = logMapColumns(s)
	source, level := defineDetectedLevel(rows, s)
	row := newPipelineRow(s).selectedBy(stream)
	if pipeline != nil {
		lc.row.level, lc.row.levelState.source = level, source
		var err error
		if row, err = lowerPipelineStages(pipeline, s, lc, rows); err != nil {
			return nil, err
		}
	}
	levelValue := row.level.derived(level, s)
	streamLevel := levelValue
	if lc.CategorizeLabels {
		streamLevel = nil
	}
	attrs := row.answeredLabels(streamLevel)
	projections := []chplan.Projection{
		{Expr: row.line, Alias: LogLineColumn},
		{Expr: attrs, Alias: sampleAttributesCol},
		{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: sampleTimeUnixCol},
	}
	// Keep real resource labels in Attributes. Once the two maps are
	// combined the encoder cannot distinguish an indexed detected_level
	// from the synthesized value. Categorized queries need a metadata
	// column even on schemas without LogAttributes.
	if lc.CategorizeLabels || s.AttributesColumn != "" {
		projections = append(projections, chplan.Projection{Expr: structuredMetadataExpr(logRowMetadata(row, levelValue, lc.CategorizeLabels)), Alias: logMetadataCol})
	}
	order, limit := logLineLimit(s, lc)
	if pipeline != nil && limit != nil && rows.hasFilter() {
		var err error
		if rows, err = filteredApart(rows, stream, pipeline, s, lc); err != nil {
			return nil, err
		}
	}
	rows.hoist(logMapColumns(s), order, limit)
	out := &chplan.Project{
		Roles:       logSampleRoles(),
		Input:       rows.node,
		Projections: projections,
		// With a limit the filtered rows sit under the sort, and the
		// Project the sort reads carries the mark instead.
		OneScopeRows: len(rows.passes) == 0,
	}
	rows.seal(out)
	return out, nil
}

// filteredApart returns the stack that filters the rows of pipeline over
// stream: rows, which computes every stage, or, when no filter reads the
// labels of some `| label_format`, a stack without those stages, with the
// layers of rows computing the rows it returns ([rowLayers.returned]). The
// limit lets few rows through, so the stages a filter reads are what a query
// computes for each line.
//
// The filters are nested when rows' would be ([rowLayers.nestsAll]), although
// their conditions alone may stay below [maxConditionExpansion]: ClickHouse
// plans them in one statement with the layers above the limit.
func filteredApart(rows *rowLayers, stream *syntax.MatchersExpr, pipeline *syntax.PipelineExpr, s schema.Logs, lc lowerCtx) (*rowLayers, error) {
	lc.labelsRead = labelNames{}
	if len(withoutUnreadFormats(pipeline.MultiStages, lc.labelsRead, s, lc)) == len(pipeline.MultiStages) {
		return rows, nil
	}
	filters := newRowLayers(lowerMatchers(stream, s, lc))
	filters.maps = rows.maps
	source, level := defineDetectedLevel(filters, s)
	lc.row.level, lc.row.levelState.source = level, source
	lc.labelsRead = labelNames{}
	if _, err := lowerPipelineStages(pipeline, s, lc, filters); err != nil {
		return nil, err
	}
	for _, layer := range rows.layers {
		filters.returned = append(filters.returned, chplan.CloneNode(&chplan.Project{Projections: layer.Projections}).(*chplan.Project))
	}
	filters.nestsAll = rows.nestsFilters()
	return filters, nil
}

// answeredLabels is the labels of the stream that answers the row: its labels
// map, with levelValue as `detected_level` unless it is nil, and with the labels
// the selector matched through a column, less those the stages deleted.
func (r pipelineRow) answeredLabels(levelValue chplan.Expr) chplan.Expr {
	var matched []chplan.Expr
	asStored, canBeEmpty := r.labelsAsStored(), false
	for _, m := range r.stream.matched {
		value := foldConditions(r.reads.record(m.name).value)
		if asStored && m.column != nil {
			// The labels map holds the value where the column is empty.
			value, canBeEmpty = chplan.CloneExpr(m.column), true
		}
		if lit, ok := value.(*chplan.LitString); ok && lit.V == "" {
			continue
		}
		matched = append(matched, &chplan.LitString{V: m.name}, value)
	}
	if len(matched) > 0 && asStored && !canBeEmpty {
		// The selector rejects an empty value, and no record has an empty level.
		return fnCall(chplan.FnMapUpdate, r.labels, fnCall(chplan.FnMap, levelAndColumns(levelValue, matched)...))
	}
	return withDetectedLevelAndColumns(r.labels, levelValue, matched)
}

// logRowMetadata is the structured metadata a log row returns: what the
// pipeline leaves, which a `| drop`, `| keep` or `| label_format` may have
// narrowed, and in a `categorize-labels` response the synthesized level,
// stored there as reference Loki's distributor stores it, with the
// pipeline's `| drop` / `| keep` projection applied to it. Nil when there
// is neither.
func logRowMetadata(row pipelineRow, levelValue chplan.Expr, categorize bool) chplan.Expr {
	var metadata chplan.Expr
	if row.s.AttributesColumn != "" {
		metadata = &chplan.ColumnRef{Name: row.s.AttributesColumn}
	}
	if !categorize {
		return metadata
	}
	entry := emptyLabelMap()
	if levelValue != nil {
		entry = &chplan.FuncCall{Fn: chplan.FnMap, Args: []chplan.Expr{&chplan.LitString{V: DetectedLevelLabel}, chplan.CloneExpr(levelValue)}}
	}
	if metadata == nil {
		return entry
	}
	return &chplan.FuncCall{Fn: chplan.FnMapUpdate, Args: []chplan.Expr{metadata, entry}}
}

// logMetadataCol is the alias of a log row's structured-metadata column.
const logMetadataCol = "Metadata"
