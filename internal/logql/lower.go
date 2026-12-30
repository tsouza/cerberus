// Package logql lowers Loki LogQL queries into the shared cerberus chplan
// IR. Covers stream selectors with `=`/`!=`/`=~`/`!~` label matchers,
// the line-filter family (`|=`, `!=`, `|~`, `!~`), label filters
// (`| label="v"`), parsers (`| json`, `| logfmt`), the metric form
// (rate, count_over_time, ...), and aggregations.
package logql

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"

	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"

	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/cerbtrace"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/qlcommon"
	"github.com/tsouza/cerberus/internal/schema"
)

// tracer emits the `lower` pipeline-stage span for LogQL lowering.
var tracer = otel.Tracer("github.com/tsouza/cerberus/internal/logql")

// lowerCtx threads query-time information needed by lowering. Zero
// Start / End mean "no time window threaded" — the lowering emits a plan
// without a Timestamp BETWEEN predicate. Callers reaching LogQL through
// the API handler pass the request's [start, end] so each Scan(otel_logs)
// is filtered down to the requested wire-format window at the SQL layer
// (the previous behaviour returned every matching log row regardless of
// the requested window — a Loki wire-format contract violation).
//
// Step carries the request's `step` for /loki/api/v1/query_range metric
// queries. When > 0 (and the [Start, End] window is non-zero), the
// range-aggregation lowering sets RangeWindow.{Start,End,Step,OuterRange}
// so the emitter fans across the request's step grid via the matrix
// path (one row per anchor in [Start, End], spaced by Step) instead of
// the instant-eval shape that anchors at `now64(9)`. Without this, a
// metric query whose seeded data lies outside the last 5 minutes of
// wall-clock returns an empty matrix because the windowed-array filter
// `arrayFilter(p -> tupleElement(p,1) > now64(9) - <range>, ...)` drops
// every sample. Mirrors the PromQL LowerAtRange / lowerCtx.step shape
// in internal/promql/lower.go.
type lowerCtx struct {
	Start time.Time
	End   time.Time
	Step  time.Duration

	// OuterByLabels carries the by-clause labels of an enclosing
	// vector aggregation (`sum by (SeverityText, ServiceName) (rate(...))`)
	// down into the inner range aggregation's identity Project, as
	// [groupKeys] names them. The identity is all of a sample that
	// outlives the window, so the Project puts each of these labels
	// there with its per-row value ([pipelineRow.groupedValues]),
	// wherever that lives: a top-level OTel-CH scalar column, a
	// structured-metadata key, the stream, or what a stage wrote.
	OuterByLabels []string

	// enclosing is the vector aggregation whose operand is the range
	// aggregation being lowered, also through a binary operation with a number,
	// or nil.
	enclosing *syntax.VectorAggregationExpr

	// groupedBy is the labels the samples of the range aggregation being
	// lowered are grouped by as they are extracted ([groupedLabels]).
	groupedBy []string

	// emptyLabelsCount is set where the series of the range aggregation being
	// lowered tell a label with an empty value from no label
	// ([keepsEmptyLabels]).
	emptyLabelsCount bool

	// TextIndexLineFilter is the resolved chopt text_index_line_filter
	// verdict (cerberus issue #2773), threaded from [LowerOpts] down to
	// [lineFilterPart] — the only reader. true opts an eligible LogQL line
	// filter's chplan.LineContent node onto the ANDed LIKE strict-superset
	// prefilter; false (the default — every non-Opts entry point leaves it
	// unset) renders byte-identical to today. See
	// chplan.LineContent.TextIndexPrefilter's doc comment for the full
	// rewrite and its eligibility shape.
	TextIndexLineFilter bool

	// LogLineLimit and LogLineBackward carry Loki's request `limit` /
	// `direction` down to [logLineLimit]'s SQL-LIMIT-pushdown decision for
	// the top-level log query (cerberus issue #2829). LogLineLimit <= 0 means "do not
	// push a SQL Limit" — the zero value every non-Opts entry point
	// leaves unset, so [Lower] / [LowerAt] / [LowerAtRange] never limit a
	// log query; only [LowerAtRangeOpts] does. See [logLineLimit]'s doc comment for the full
	// eligibility rule and why it can only ever fire once per query,
	// at the top level.
	LogLineLimit    int64
	LogLineBackward bool

	// CategorizeLabels keeps the synthesized level in per-entry metadata.
	CategorizeLabels bool

	// PrewhereInWhereOrder is the logs table's
	// chplan.SchemaStrategies.PrewhereInWhereOrder, threaded from
	// [LowerOpts] down to [rowLayers.gatherAtScan] — the only reader.
	// false (the default — every non-Opts entry point leaves it unset)
	// keeps the range aggregation's row stage in the arrangement a server
	// that reorders PREWHERE conditions reads best.
	PrewhereInWhereOrder bool

	// logLineWindow marks a lowering whose top-level expression returns
	// LOG LINES rather than a numeric series, which decides whether the
	// pre-scan clamp [andFoldTimeWindow] folds treats `End` as inclusive.
	//
	// The two halves of reference Loki disagree on that, deliberately:
	//
	//   - The LOG path is `[start, end)`. The bound lands on the chunk
	//     iterator, `pkg/iter/entry_iterator.go` — "The mint is
	//     inclusive" / "The maxt is exclusive" — and again in
	//     `pkg/chunkenc/memchunk.go` (`if e.t < mint || e.t >= maxt`).
	//     `pkg/querier/queryrange/splitters.go` states it as the request
	//     property it is: `case *LokiRequest: endTimeInclusive = false`.
	//   - The METRIC path is end-INCLUSIVE. `pkg/logql/evaluator.go` adds
	//     a nanosecond to the evaluated end for exactly that reason —
	//     "add leap nanosecond to endTs to include lines exactly at
	//     endTs" — and each step then reduces over `(t - range, t]`.
	//
	// Metadata/discovery requests keep the inclusive end too
	// (`splitters.go` leaves `endTimeInclusive = true` for them), which is
	// why this is set from the expression's own shape rather than from
	// the endpoint.
	//
	// [lowerWithCtx] is the single place it is set, from
	// [IsMetricQuery] over the TOP-LEVEL expression: a metric query's
	// inner log range is part of a metric evaluation and keeps the
	// inclusive bound, so the classification cannot be re-derived per
	// recursion level.
	logLineWindow bool

	// variantArmsReadLine marks the lowering of one arm of a
	// `variants(...) of (...)` query whose arms include a range function
	// that reads the log line ([readsLogLine]). Every arm reads the same
	// log range and differs only in its range function, and
	// [fuseVariantArms] fuses arms whose row stages are identical. The log
	// line is the only table column a range function's value reads, so
	// when one arm reads it every arm carries it through its row stage,
	// which keeps a `count_over_time` arm and a `bytes_over_time` arm over
	// one range on the same row stage.
	variantArmsReadLine bool

	// variantArm marks the lowering of an arm of a `variants(...)` query.
	variantArm bool

	// labelsRead are the labels anything reads of those the pipeline
	// leaves ([labelsReadAfterPipeline]); nil when that can be any label.
	labelsRead labelNames

	// row is the row stage the pipeline's label filters are lowered
	// onto; see [filterRow].
	row filterRow
}

// filterRow is the row stage a label filter is lowered onto. level is
// the stage's normalised `detected_level` column ([defineDetectedLevel]),
// which a `detected_level` matcher compares instead of re-deriving the
// level cascade; rows is the stage a duration filter defines its parse's
// repeated values on ([rowLayers.scope]). The zero value derives the
// level and inlines every value at the filter.
type filterRow struct {
	level chplan.Expr
	// levelSource is the stage's level source column, or nil. When set,
	// a `detected_level` equality or inequality reads it through
	// [levelEqualsExpr], and a regex matcher through [levelMatchesExpr],
	// instead of level, so the filter reads only the table's columns and
	// can run where the table is read.
	levelSource chplan.Expr
	// levelState is what the stages before the filter did to
	// `detected_level`.
	levelState levelState
	// read is [pipelineRow.stagedRead] of the row the filter is on, or nil.
	read func(name string) (keyRead, bool)
	rows *rowLayers
}

// recordLevelMatches is the predicate that m, a `detected_level` matcher,
// matches the level the record gives the row.
func (f filterRow) recordLevelMatches(m *labels.Matcher, s schema.Logs) chplan.Expr {
	var args []chplan.Expr
	for _, value := range streamLevels(s) {
		args = append(args, isHeld(value), matcherOn(value, m))
	}
	return fnCall(chplan.FnMultiIf, append(args, f.derivedLevelMatches(m, s))...)
}

// streamLevels are the values the record's stream has `detected_level` under.
// The first that is not empty is the label's value, ahead of the derived
// level: the reference stores that one with the record under another name
// where the stream has the label ([labelReads]).
func streamLevels(s schema.Logs) []chplan.Expr {
	return spelledValues(&chplan.ColumnRef{Name: s.ResourceAttributesColumn}, DetectedLevelLabel)
}

// derivedLevelMatches is the predicate that m matches the derived level.
func (f filterRow) derivedLevelMatches(m *labels.Matcher, s schema.Logs) chplan.Expr {
	switch {
	case f.levelSource != nil:
		return levelSourceMatches(f.levelSource, m)
	case f.levelState.source != nil:
		return levelSourceMatches(f.levelState.source, m)
	case f.level != nil:
		return matcherOn(chplan.CloneExpr(f.level), m)
	}
	return matcherOn(detectedLevelExpr(s), m)
}

// definer returns the [defineFunc] one filter defines its values with.
func (f filterRow) definer() defineFunc {
	if f.rows == nil {
		return inlineDefine
	}
	return f.rows.scope()
}

// withOuterGrouping returns a copy of c for the operand of e, with
// OuterByLabels set to the labels read of it by name: the keys of e's by-clause
// ([groupKeys]) and, where e leaves labels of its operand, those that what is
// around e reads. Used before recursing into the inner range aggregation so the
// inner identity holds them.
func (c lowerCtx) withOuterGrouping(e *syntax.VectorAggregationExpr) lowerCtx {
	c.enclosing = e
	var around []string
	if keepsSeries(e.Operation) || excludesLabels(e.Grouping) {
		around = c.OuterByLabels
	}
	c.OuterByLabels = around
	if e.Grouping != nil && !e.Grouping.Without {
		c.OuterByLabels = append(slices.Clip(around), groupKeys(e.Grouping.Groups, holdsLevelLabel(e.Left))...)
	}
	return c
}

// readingAll returns a copy of c for the operand e of what reads all labels of
// its series, and some by name.
func (c lowerCtx) readingAll(e syntax.Expr, named ...string) lowerCtx {
	c.enclosing = nil
	if len(named) > 0 {
		c.OuterByLabels = slices.Concat(c.OuterByLabels, groupKeys(named, holdsLevelLabel(e)))
	}
	return c
}

// hasTimeWindow reports whether the context carries a non-degenerate
// [Start, End] pair to inject as a BETWEEN predicate.
func (c lowerCtx) hasTimeWindow() bool {
	return !c.Start.IsZero() && !c.End.IsZero()
}

// rangeMode reports whether the context carries a request step grid
// (a non-zero Step on top of a non-zero [Start, End] pair). The
// range-aggregation lowering switches to the matrix RangeWindow shape
// only when this is true.
func (c lowerCtx) rangeMode() bool {
	return c.Step > 0 && c.hasTimeWindow()
}

// withMatcherWindowExtension returns a copy of c with Start moved back
// by `extension`. Range-aggregation lowerings call this before threading
// the context into the inner LogSelectorExpr lowering so the pre-scan
// `Timestamp >= start AND Timestamp <= end` clamp (see andFoldTimeWindow)
// keeps the per-anchor `(anchor_ts - range, anchor_ts]` windows complete
// at the left edge of the matrix.
//
// Without the extension, the leftmost anchors of a /query_range matrix
// (anchor = Start, Start + Step, …, up to Start + range) evaluate against
// truncated windows — only the [Start, anchor] portion survives the
// outer clamp. Reference Loki / Prom evaluators read across the full
// (anchor - range, anchor] window because they have no equivalent
// pre-scan clamp. The fix mirrors that behaviour by extending the clamp
// back to `Start - max(range + offset)` whenever a range aggregation
// lowering descends into its inner selector.
//
// Both call sites pass `Interval + Offset`: an offset shifts the window
// further into the past, so it *adds* to how far back the clamp has to
// reach. A non-positive extension is a no-op, so a zero-interval
// selector needs no guard at the call site. A context with no time
// window at all is likewise a no-op — the [Lower] entry point, or a
// [LowerAt] caller that passed zero bounds. Either way no clamp was
// injected, so there is nothing for the extension to move.
func (c lowerCtx) withMatcherWindowExtension(extension time.Duration) lowerCtx {
	if extension <= 0 || !c.hasTimeWindow() {
		return c
	}
	out := c
	out.Start = c.Start.Add(-extension)
	return out
}

// Lower turns a parsed LogQL expression into a chplan tree. No time
// window is injected — callers that know the request's [start, end]
// should use [LowerAt] instead.
func Lower(ctx context.Context, expr syntax.Expr, s schema.Logs) (chplan.Node, error) {
	return lowerWithCtx(ctx, expr, s, lowerCtx{})
}

// LowerAt is the time-aware variant of [Lower]: it AND-folds a
// `<TimestampColumn> >= start AND <TimestampColumn> {< | <=} end`
// predicate above every Scan(LogsTable) the lowering produces, so the
// emitted SQL honours the request's window. The upper bound is strict
// for a log-line query and inclusive for a metric one, matching
// reference Loki's own split ([andFoldTimeWindow]). For an instant query the caller
// passes start == end == ts (or [time-step, time] per Loki convention).
func LowerAt(ctx context.Context, expr syntax.Expr, s schema.Logs, start, end time.Time) (chplan.Node, error) {
	return lowerWithCtx(ctx, expr, s, lowerCtx{Start: start, End: end})
}

// LowerAtRange is the range-mode variant of [LowerAt]: it threads a
// step duration alongside [start, end] so range-aggregation lowerings
// can emit the matrix RangeWindow shape (one row per anchor across
// [start, end] spaced by step). Mirrors PromQL's LowerAtRange. Step ≤ 0
// falls back to the instant shape (same as LowerAt).
func LowerAtRange(ctx context.Context, expr syntax.Expr, s schema.Logs, start, end time.Time, step time.Duration) (chplan.Node, error) {
	return lowerWithCtx(ctx, expr, s, lowerCtx{Start: start, End: end, Step: step})
}

// LowerOpts carries the resolved chopt verdicts a caller opts into —
// mirrors internal/promql.LowerOpts, kept deliberately smaller: LogQL has
// no boot-wired polymorphic strategy table today, only the single boolean
// below.
type LowerOpts struct {
	// TextIndexLineFilter is chopt text_index_line_filter's resolved
	// verdict (cerberus issue #2773) — see lowerCtx.TextIndexLineFilter's
	// doc comment for what it does and its default-off, byte-identical
	// posture.
	TextIndexLineFilter bool

	// LogLineLimit and LogLineBackward carry Loki's request `limit` /
	// `direction` — see lowerCtx.LogLineLimit's doc comment.
	LogLineLimit    int64
	LogLineBackward bool

	// CategorizeLabels keeps the synthesized level in per-entry metadata.
	CategorizeLabels bool

	// PrewhereInWhereOrder is the logs table's
	// chplan.SchemaStrategies.PrewhereInWhereOrder — see
	// lowerCtx.PrewhereInWhereOrder's doc comment.
	PrewhereInWhereOrder bool
}

// LowerAtRangeOpts is the options-carrying variant of [LowerAtRange]. The
// loki handler adapter (internal/logql.Lang) passes a populated LowerOpts
// so the resolved chopt verdicts reach the lowering; every other caller
// uses [Lower] / [LowerAt] / [LowerAtRange] and gets the zero-options
// (default, byte-identical) behaviour.
func LowerAtRangeOpts(ctx context.Context, expr syntax.Expr, s schema.Logs, start, end time.Time, step time.Duration, opts LowerOpts) (chplan.Node, error) {
	return lowerWithCtx(ctx, expr, s, lowerCtx{
		Start:                start,
		End:                  end,
		Step:                 step,
		TextIndexLineFilter:  opts.TextIndexLineFilter,
		LogLineLimit:         opts.LogLineLimit,
		LogLineBackward:      opts.LogLineBackward,
		CategorizeLabels:     opts.CategorizeLabels,
		PrewhereInWhereOrder: opts.PrewhereInWhereOrder,
	})
}

func lowerWithCtx(ctx context.Context, expr syntax.Expr, s schema.Logs, lc lowerCtx) (chplan.Node, error) {
	_, span := tracer.Start(ctx, cerbtrace.SpanLower, trace.WithAttributes(cerbtrace.AttrQL.String("logql")))
	defer span.End()
	lc.logLineWindow = !IsMetricQuery(expr)
	plan, err := lower(expr, s, lc)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}
	span.SetAttributes(cerbtrace.AttrPlanNodeCount.Int(cerbtrace.CountNodes(plan)))
	return plan, nil
}

// logLineLimit returns the `ORDER BY Timestamp {DESC|ASC} LIMIT N` — a
// Limit over an OrderBy, inputs unset — that [lowerLogQuery] places over
// the filtered rows of sel, a Loki log-LINE query (a bare stream selector
// or a pipeline, every stage of which runs in the SQL), letting
// ClickHouse itself truncate the result set instead of cerberus
// decoding and discarding every row in the window. This is what makes the
// shape eligible for query_plan_optimize_lazy_materialization
// (internal/engine's EligibleForLazyMaterialization walks for exactly this
// Limit(OrderBy(...)) shape) — cerberus issue #2829. It returns nil when
// the request carries no limit, and the rows go unlimited.
//
// Only the top-level log query of a lowering is limited: lc.logLineWindow
// is set by [lowerWithCtx] alone, and only for a query that returns log
// lines, so a metric query's inner selector (RangeAggregationExpr.Left,
// lowered by [lowerLogRange]) never reaches here. lc.LogLineLimit is
// threaded unconditionally by internal/api/loki's Lang.Parse — including
// for a metric query, since the handler doesn't know which shape it's
// building until the lowering classifies the parsed expression.
//
// This is a strictly ADDITIVE fast path: internal/api/loki/handler.go's
// clampLogRows keeps sorting + truncating every decoded row exactly as it
// always has, on whatever rows come back (the whole window when
// LogLineLimit<=0, or the SQL-truncated top-N otherwise).
func logLineLimit(s schema.Logs, lc lowerCtx) (*chplan.OrderBy, *chplan.Limit) {
	if lc.LogLineLimit <= 0 || !lc.logLineWindow {
		return nil, nil
	}
	order := &chplan.OrderBy{
		Keys: []chplan.OrderKey{
			{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Desc: lc.LogLineBackward},
		},
	}
	return order, &chplan.Limit{Count: lc.LogLineLimit}
}

func lower(expr syntax.Expr, s schema.Logs, lc lowerCtx) (chplan.Node, error) {
	switch e := expr.(type) {
	case *syntax.MatchersExpr:
		return lowerLogQuery(e, s, lc)
	case *syntax.PipelineExpr:
		return lowerLogQuery(e, s, lc)
	case *syntax.RangeAggregationExpr:
		return lowerRangeAggregation(e, s, lc)
	case *syntax.VectorAggregationExpr:
		return lowerVectorAggregation(e, s, lc)
	case *syntax.LiteralExpr:
		return lowerLiteral(e, s)
	case *syntax.VectorExpr:
		return lowerVector(e, s, lc)
	case *syntax.BinOpExpr:
		return lowerBinary(e, s, lc)
	case *syntax.LabelReplaceExpr:
		return lowerLabelReplace(e, s, lc)
	case *syntax.MultiVariantExpr:
		return lowerMultiVariant(e, s, lc)
	default:
		return nil, fmt.Errorf("logql: unsupported expression %T", expr)
	}
}

// lowerMatchers turns `{job="api", env=~"prod|stg"}` into Scan + Filter.
// Stream-selector label matchers go against the ResourceAttributes map
// since OTel-CH stores stream-identity labels there. When the context
// carries a [start, end] window, a `TimestampColumn >= start AND
// TimestampColumn {< | <=} end` predicate is AND-folded above the Scan so
// the emitted SQL honours the request's wire-format window — see
// [andFoldTimeWindow] for which upper bound each query shape gets.
func lowerMatchers(e *syntax.MatchersExpr, s schema.Logs, lc lowerCtx) chplan.Node {
	scan := &chplan.Scan{Table: s.LogsTable, Roles: []chplan.Column{
		{Name: s.ResourceAttributesColumn, Role: chplan.RoleAttributes},
		{Name: s.TimestampColumn, Role: chplan.RoleTimestamp},
		{Name: s.TraceIDColumn, Role: chplan.RoleTraceID},
		{Name: s.SpanIDColumn, Role: chplan.RoleSpanID},
	}}
	pred := buildMatchersPredicate(e.Mts, s)
	pred = andFoldTimeWindow(pred, s, lc)
	if pred == nil {
		return scan
	}
	return &chplan.Filter{Input: scan, Predicate: pred}
}

// duplicateSuffix mirrors `loglib.duplicateSuffix` (unexported in
// upstream Loki). When a parser-extracted key would shadow a
// stream-selector label, Loki appends this suffix to the extracted
// key so the stream label wins on collision and the extracted value
// is still reachable under the suffixed name. Cerberus mirrors that
// disambiguation contract for every parser stage (see
// [logfmtMergeLabels], [logfmtExpressionMergeLabels] and
// [patternLabels]).
const duplicateSuffix = "_extracted"

// logfmtMergeLabels wraps the current labelsExpr with a
// `mapConcat(<prev>, <renamed extracted>)` so subsequent label filters
// see the union of stream-selector labels and logfmt-parsed key/value
// pairs — with stream-selector labels winning on key collisions.
//
// The renamed-extracted form is
//
//	mapApply(
//	    (k, v) -> (if(has(<stream keys>, k), concat(k, '_extracted'), k), v),
//	    extractKeyValuePairs(Body, '=', ' ', '"'))
//
// where `<stream>` is the schema's ResourceAttributes column (NOT
// `prev`, which may itself include parser-extracted keys from an
// earlier parser stage in the same pipeline). Loki's reference
// implementation (`LabelsBuilder.Add` → `BaseHas`) only suffixes when
// the parsed name collides with a stream label, not when it collides
// with another parser stage's output — cerberus matches that.
// extractKeyValuePairs is the CH built-in that lifts arbitrary
// `key=value` text into a `Map(String, String)`; the separator /
// pair-delimiter / quote arguments mirror Loki's logfmt parser
// defaults.
func logfmtMergeLabels(prev chplan.Expr, stream streamLabels, line chplan.Expr) chplan.Expr {
	return concatParsedLabels(prev, logfmtParsedLabels(stream, line))
}

// LogfmtParsedLabels returns the `Map(String, String)` of labels a bare
// `| logfmt` stage contributes to the label set — the CH-side extraction
// with Loki's stream-label collision rename already applied, but WITHOUT
// the merge onto the running labels map.
//
// It is exported because the Loki metadata surface has to answer "which
// fields can a `| logfmt` query actually read?" and the only answer that
// cannot drift is the expression the query path itself runs.
// `/loki/api/v1/detected_fields` projects this very expression into its
// peek SQL rather than re-deriving the field set with a second, Go-side
// extractor: a second derivation is what advertised logfmt keys the
// query path could never produce (issue #1888). Cerberus's `| logfmt`
// lowers to ClickHouse's `extractKeyValuePairs`, whose key grammar skips
// characters Loki's own decoder would rewrite to `_`, so the two
// extractors genuinely disagree on the KEY NAMES — `(method='GET')`
// yields `method` here and `_method` under a Loki-shaped decoder.
func logfmtParsedLabels(stream streamLabels, line chplan.Expr) chplan.Expr {
	return renameExtractedOnCollision(stream, extractKVPairs(line))
}

// JSONParsedLabels is the `| json` counterpart of [LogfmtParsedLabels]:
// the top-level key/value pairs a bare `| json` stage contributes, with
// the collision rename applied. Same single-source-of-truth contract —
// `/detected_fields` projects it instead of re-parsing bodies in Go.
func jsonParsedLabels(stream streamLabels, line chplan.Expr) chplan.Expr {
	return renameExtractedOnCollision(stream, jsonFlattenedMap(line))
}

// LogfmtParsedLabels is [logfmtParsedLabels] over the stored body.
func LogfmtParsedLabels(s schema.Logs) chplan.Expr {
	return logfmtParsedLabels(storedStream(s), &chplan.ColumnRef{Name: s.BodyColumn})
}

// JSONParsedLabels is [jsonParsedLabels] over the stored body.
func JSONParsedLabels(s schema.Logs) chplan.Expr {
	return jsonParsedLabels(storedStream(s), &chplan.ColumnRef{Name: s.BodyColumn})
}

// concatParsedLabels merges an already-renamed parsed-label map onto the
// running labels map. Stream-selector labels win on collision because
// the renamed map has had its colliding keys suffixed already.
//
// Together with [parsedFieldMap] this is one of the only two ways to
// build a parser-stage labels merge, and its argument comes from
// [LogfmtParsedLabels] or [JSONParsedLabels] — the two constructors that
// apply the collision policy. No parser family can therefore merge
// extracted keys without the rename: the divergence that let `| json` /
// `| regexp` extracted keys silently overwrite stream labels is closed
// by construction rather than by repeating the rename at each call site.
func concatParsedLabels(prev, renamedParsed chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{
		Fn:   chplan.FnMapMerge,
		Args: []chplan.Expr{prev, renamedParsed},
	}
}

// parsedField pairs a parser stage's statically-known destination label
// name with the expression that yields the label's value.
type parsedField struct {
	name  string
	value chplan.Expr
	// found is the predicate that the line has the value, or nil for a parser
	// that writes every field.
	found chplan.Expr
}

// namedFieldMap is [parsedFieldMap] of a typed `| logfmt foo="..."` or
// `| json foo="..."` stage, which writes an empty label for a name it does not
// find. Under `<name>_extracted` it writes what it finds alone
// (pkg/logql/log/parser.go::LogfmtExpressionParser.Process), so where
// emptyLabelsCount is set ([lowerCtx.emptyLabelsCount]) such a field that is not
// found goes under the empty name, which is that of no label.
func namedFieldMap(stream streamLabels, fields []parsedField, emptyLabelsCount bool) chplan.Expr {
	if !emptyLabelsCount {
		return parsedFieldMap(stream, fields)
	}
	args := make([]chplan.Expr, 0, len(fields)*2)
	for _, f := range fields {
		extracted := fnCall(chplan.FnIf, f.found, &chplan.LitString{V: f.name + duplicateSuffix}, &chplan.LitString{V: ""})
		name := extracted
		if held := heldByStream(stream, f.name); held != nil {
			name = fnCall(chplan.FnIf, held, extracted, &chplan.LitString{V: f.name})
		}
		args = append(args, name, f.value)
	}
	named := &chplan.Binary{Op: chplan.OpNe, Left: &chplan.BareIdent{Name: projectionKeyParam}, Right: &chplan.LitString{V: ""}}
	return mapFilterExpr(fnCall(chplan.FnMap, args...), named)
}

// parsedFieldMap is the map a parser stage extracts fields into, for the parser
// forms whose destination identifiers are fixed at SQL-emit time: typed
// `| logfmt foo="..."`, typed `| json foo="..."` and `| regexp`. Each field is
// under its name or, where the stream has a label of that name, under
// `<name>_extracted`, a per-key `if(mapContains(<stream>, '<id>'), ...)`
// evaluated once per row instead of via `mapApply`.
//
// Callers hand over the raw identifier, never a pre-built key expression:
// the rename is this constructor's job, so a new parser family cannot
// forget it. See [LogfmtParsedLabels] / [JSONParsedLabels] for the
// dynamic-key counterparts.
func parsedFieldMap(stream streamLabels, fields []parsedField) chplan.Expr {
	args := make([]chplan.Expr, 0, len(fields)*2)
	for _, f := range fields {
		args = append(args, renameIdentifierOnCollision(stream, f.name), f.value)
	}
	return fnCall(chplan.FnMap, args...)
}

// logfmtExpressionMergeLabels wraps labelsExpr with a `mapConcat` that
// stitches in only the named extractions (identifier => extracted
// value). Each expression is `<identifier>="<key-path>"` — for logfmt
// the path is a top-level key, so the lowering is
// `extractKeyValuePairs(Body, ...)[<key-path>]`. The result is a
// `map(<rename(id1)>, <val1>, <rename(id2)>, <val2>, …)` where
// `<rename(id)>` is `if(mapContains(<stream>, '<id>'), '<id>_extracted',
// '<id>')` — same conflict-resolution contract as [logfmtMergeLabels],
// applied at SQL-emit time for each user-chosen identifier since the
// identifier set is known statically.
func logfmtExpressionMergeLabels(prev chplan.Expr, stream streamLabels, line chplan.Expr, exprs []syntax.LabelExtractionExpr, emptyLabelsCount bool) (chplan.Expr, error) {
	if len(exprs) == 0 {
		// Defensive: a parser-emitted empty list is shaped like the
		// bare `| logfmt` form. Treat it as such so we don't drop the
		// stage entirely.
		return logfmtMergeLabels(prev, stream, line), nil
	}
	kvBase := extractKVPairs(line)
	fields := make([]parsedField, 0, len(exprs))
	for _, ext := range exprs {
		if ext.Identifier == "" {
			return nil, fmt.Errorf("logql: `| logfmt` expression has empty identifier")
		}
		// `Expression` is the source key in the logfmt-parsed map.
		// When the user writes `| logfmt foo` (no `="..."`), Loki's
		// parser fills `Expression == Identifier` so both forms
		// resolve identically.
		key := ext.Expression
		if key == "" {
			key = ext.Identifier
		}
		fields = append(fields, parsedField{
			name: ext.Identifier,
			value: &chplan.MapAccess{
				Map: kvBase,
				Key: &chplan.LitString{V: key},
			},
			found: fnCall(chplan.FnMapContainsKey, kvBase, &chplan.LitString{V: key}),
		})
	}
	return fnCall(chplan.FnMapMerge, prev, namedFieldMap(stream, fields, emptyLabelsCount)), nil
}

// labelNamesType is the type of a list of label names, with plain String
// elements whatever the key type of the map they come from.
const labelNamesType = "Array(String)"

// renameExtractedOnCollision wraps a Map(String,String) expression with
// a `mapApply` that renames any key that already exists in the stream's
// label set. The CH shape is
//
//	mapApply(
//	    (k, v) -> (if(has(<stream keys>, k), concat(k, '_extracted'), k), v),
//	    <extracted>)
//
// Applied by [LogfmtParsedLabels] and [JSONParsedLabels] for the bare
// `| logfmt` and bare `| json`
// forms, where the extracted-key set is unknown at SQL-emit time so the
// rename has to happen per-key inside the lambda.
//
// The lambda looks the key up in a list of the stream's keys as plain Strings.
// ClickHouse computes what of a lambda does not depend on its parameters once
// per row, ahead of it, and copies the result once per element: copying the
// stream's map, with its LowCardinality keys, takes longer than the extraction.
func renameExtractedOnCollision(stream streamLabels, extracted chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{
		Fn: chplan.FnMapApply,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{"k", "v"},
				Body: &chplan.FuncCall{
					Fn: chplan.FnTuple,
					Args: []chplan.Expr{
						&chplan.FuncCall{
							Fn: chplan.FnIf,
							Args: []chplan.Expr{
								stream.has(&chplan.BareIdent{Name: "k"}),
								&chplan.FuncCall{
									Fn: chplan.FnConcat,
									Args: []chplan.Expr{
										&chplan.BareIdent{Name: "k"},
										&chplan.LitString{V: duplicateSuffix},
									},
								},
								&chplan.BareIdent{Name: "k"},
							},
						},
						&chplan.BareIdent{Name: "v"},
					},
				},
			},
			extracted,
		},
	}
}

// renameIdentifierOnCollision is the name a parser with fixed names writes id
// under: `<id>_extracted` where the stream has a label of that name, and id
// elsewhere. A label the stream stores under a dotted spelling of id is one of
// that name unless its value is empty.
func renameIdentifierOnCollision(stream streamLabels, id string) chplan.Expr {
	extracted := &chplan.LitString{V: id + duplicateSuffix}
	held := heldByStream(stream, id)
	if held == nil {
		return extracted
	}
	return fnCall(chplan.FnIf, held, extracted, &chplan.LitString{V: id})
}

// heldByStream is the predicate that the stream has a label id, or nil where a
// matcher tells that it does.
func heldByStream(stream streamLabels, id string) chplan.Expr {
	if _, matched := stream.find(id); matched {
		return nil
	}
	column := &chplan.ColumnRef{Name: stream.column}
	held := fnCall(chplan.FnMapContainsKey, column, &chplan.LitString{V: id})
	for _, spelling := range labelSpellings(id) {
		if spelling != id {
			held = orExpr(held, isHeld(&chplan.MapAccess{Map: column, Key: &chplan.LitString{V: spelling}}))
		}
	}
	return held
}

// extractKVPairs renders the CH built-in
// `extractKeyValuePairs(<Body>, '=', ' ', '"')` — the Map(String,String)
// that the `| logfmt` parser stage exposes to downstream label filters.
// The three delimiter arguments are Loki's logfmt defaults: `=` between
// key and value, space between pairs, double-quote as the quoting
// character.
func extractKVPairs(line chplan.Expr) chplan.Expr {
	pairs := &chplan.FuncCall{
		Fn: chplan.FnExtractKeyValuePairs,
		Args: []chplan.Expr{
			chplan.CloneExpr(line),
			&chplan.LitString{V: "="},
			&chplan.LitString{V: " "},
			&chplan.LitString{V: "\""},
		},
	}
	// `dup=1 dup=2` yields a Map carrying BOTH entries, and a CH Map
	// lookup resolves to the first, so the pairs are reduced before the
	// map is built and every consumer of a logfmt label set, bare or by
	// expression, reads the same value. The typed form keeps the last
	// occurrence, as upstream does; the bare form keeps it too, where
	// upstream keeps the first non-empty one (#5025).
	return castToLabelMap(lastKeyWins(castToLabelPairArray(pairs)))
}

// jsonNestedKeySpacer joins the segments of a nested JSON key into one
// flat label name — `{"user":{"id":…}}` becomes `user_id`. It doubles as
// the replacement byte for every character Loki's key sanitisation
// rejects, because upstream uses `_` for both (`jsonSpacer` and
// `sanitizeLabelKey` in pkg/logql/log/parser.go).
const jsonNestedKeySpacer = "_"

// jsonKeyInvalidCharClass is the RE2 class of bytes Loki's
// sanitizeLabelKey rewrites to [jsonNestedKeySpacer]: everything outside
// the Prometheus label-name alphabet.
const jsonKeyInvalidCharClass = `[^A-Za-z0-9_]`

// jsonKeyLeadingDigit / jsonKeyLeadingDigitFix prepend `_` to a key that
// starts with a digit, so the result is a legal label name. Loki applies
// the rule only where the accumulated prefix is still empty
// (`appendSanitized`), which is why the flattening applies it to the
// JOINED key: once a non-empty prefix is in front, the joined key starts
// with the prefix's own already-fixed first byte and the rewrite is a
// no-op. `{"1a":{"2b":…}}` therefore yields `_1a_2b`, not `_1a__2b`.
//
// Spelling this as a capturing rewrite rather than an `if(match(…))`
// keeps the key expression referenced once instead of three times, which
// matters: this expression is inlined at every use of the labels map.
const (
	jsonKeyLeadingDigit    = `^([0-9])`
	jsonKeyLeadingDigitFix = `_\1`
)

// jsonScalarLeafPrefix matches the first byte of every raw JSON value
// Loki's parseObject extracts — a string, `true`/`false`, or a number.
// Objects (`{`), arrays (`[`) and `null` are the complement, and are
// exactly the values upstream drops. One anchored match replaces three
// separate prefix tests over the same value.
const jsonScalarLeafPrefix = `^["tf0-9-]`

// jsonKeyTrimWhitespace strips the leading and trailing whitespace Loki's
// key sanitisation trims before the character rewrite. Trimming first is
// load-bearing: without it the surrounding spaces would survive as
// `_` bytes in the label name.
const jsonKeyTrimWhitespace = `^[\t\n\v\f\r ]+|[\t\n\v\f\r ]+$`

// The first byte of a raw JSON value discriminates its type, which is
// all the flattening needs: objects recurse, arrays and nulls are
// dropped, strings are unescaped, and everything else (numbers,
// booleans) is already in its final textual form.
const (
	jsonObjectPrefix = "{"
	jsonStringPrefix = `"`
)

// jsonBareMergeLabels wraps the current labelsExpr with a
// `mapConcat(<prev>, mapApply(<rename>, CAST(JSONExtractKeysAndValues(
// Body, 'String') AS Map(String,String))))` so subsequent label filters
// see the union of stream-selector labels and JSON-parsed top-level
// key/value pairs — with stream-selector labels winning on key
// collisions and the shadowed JSON value reachable under the
// `_extracted`-suffixed name (see [LogfmtParsedLabels]).
//
// JSONExtractKeysAndValues(json, 'String') returns
// `Array(Tuple(String, String))` for the top-level object keys with each
// value cast to String. CAST to Map(String, String) gives the same shape
// the rest of the pipeline expects (mirrors the `| logfmt` lowering).
// Nested objects stringify to their JSON form rather than flattening to
// `parent_child` keys — that's an approximation of Loki's bare `| json`
// semantics; the common flat-object case is exact.
func jsonBareMergeLabels(prev chplan.Expr, stream streamLabels, line chplan.Expr) chplan.Expr {
	return concatParsedLabels(prev, jsonParsedLabels(stream, line))
}

// jsonFlattenedMap renders the `Map(String, String)` of every scalar leaf
// in the row's JSON body, keyed by its `parent_child` flattened name.
//
// The shape is a fold over a work list of `(flattened key, raw value)`
// pairs. `JSONExtractKeysAndValuesRaw` splits one object into its
// immediate members without interpreting their values, so each fold step
// replaces every member that is itself an object by that object's own
// members — carrying the parent's already-sanitised key down as a
// prefix — and leaves every scalar untouched. After enough steps no
// object remains and the fold is a fixpoint.
//
// "Enough steps" is the document's own nesting depth, which is bounded
// by its count of `{`: one step consumes one level, and a document
// cannot nest deeper than the number of objects it contains. Deriving
// the bound from the row rather than pinning a constant is what keeps
// this exact at any depth — a fixed cap would silently truncate deep
// documents, which is the class of approximation this expression exists
// to remove. Steps past the fixpoint are no-ops, so over-counting `{`
// (a brace inside a string literal, say) costs iterations, never
// correctness.
func jsonFlattenedMap(line chplan.Expr) chplan.Expr {
	body := chplan.CloneExpr(line)

	// Seed: the body's top-level members, keyed by the sanitised
	// top-level key. Loki applies its leading-digit rule here because the
	// accumulated prefix is still empty.
	seed := &chplan.FuncCall{
		Fn: chplan.FnArrayMap,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{jsonMemberParam},
				Body: jsonPair(
					jsonJoinKey(&chplan.LitString{V: ""}, jsonMemberKey()),
					jsonMemberValue(),
				),
			},
			jsonMembersOf(body),
		},
	}

	folded := &chplan.FuncCall{
		Fn: chplan.FnArrayFold,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{jsonAccParam, jsonStepParam},
				Body:   jsonExpandObjects(),
			},
			&chplan.FuncCall{
				Fn: chplan.FnRange,
				Args: []chplan.Expr{
					&chplan.FuncCall{
						Fn:   chplan.FnCountSubstrings,
						Args: []chplan.Expr{body, &chplan.LitString{V: jsonObjectPrefix}},
					},
				},
			},
			seed,
		},
	}

	return castToLabelMap(firstKeyWins(jsonReadLeaves(folded)))
}

// Lambda parameter names for the flattening fold. They are emitted
// verbatim into the SQL, so they are named to be unmistakable in a
// golden and impossible to confuse with a column.
const (
	jsonAccParam       = "__json_acc"
	jsonStepParam      = "__json_step"
	jsonEntryParam     = "__json_entry"
	jsonMemberParam    = "__json_member"
	jsonPartParam      = "__json_part"
	jsonSeenParam      = "__json_seen"
	jsonSeenEntryParam = "__json_seen_entry"
)

// jsonMembersOf renders `JSONExtractKeysAndValuesRaw(<json>)` — the
// immediate members of one JSON object as `Array(Tuple(String, String))`
// with values left as raw JSON text. A non-object (or unparseable) input
// yields an empty array rather than an error, which is what lets a
// malformed body flow through the fold as "no extracted labels".
func jsonMembersOf(json chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnJSONExtractKeysAndValuesRaw, Args: []chplan.Expr{json}}
}

func jsonPair(key, value chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{key, value}}
}

func jsonTupleField(tuple chplan.Expr, index int64) chplan.Expr {
	return &chplan.FuncCall{
		Fn:   chplan.FnTupleElement,
		Args: []chplan.Expr{tuple, &chplan.LitInt{V: index}},
	}
}

// The work-list pairs are (key, raw value); these name the two fields at
// the point of use so the callers below read as prose.
const (
	jsonPairKeyField   = 1
	jsonPairValueField = 2
)

func jsonMemberKey() chplan.Expr {
	return jsonTupleField(&chplan.BareIdent{Name: jsonMemberParam}, jsonPairKeyField)
}

func jsonMemberValue() chplan.Expr {
	return jsonTupleField(&chplan.BareIdent{Name: jsonMemberParam}, jsonPairValueField)
}

func jsonEntryKey() chplan.Expr {
	return jsonTupleField(&chplan.BareIdent{Name: jsonEntryParam}, jsonPairKeyField)
}

func jsonEntryValue() chplan.Expr {
	return jsonTupleField(&chplan.BareIdent{Name: jsonEntryParam}, jsonPairValueField)
}

// jsonExpandObjects is one fold step: every work-list entry whose raw
// value is an object is replaced by that object's members (their keys
// prefixed with the entry's key), and every other entry is passed
// through unchanged. `arrayFlatten` splices the two cases back into a
// single work list.
func jsonExpandObjects() chplan.Expr {
	expanded := &chplan.FuncCall{
		Fn: chplan.FnArrayMap,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{jsonMemberParam},
				Body: jsonPair(
					jsonJoinKey(jsonEntryKey(), jsonMemberKey()),
					jsonMemberValue(),
				),
			},
			jsonMembersOf(jsonEntryValue()),
		},
	}
	return &chplan.FuncCall{
		Fn: chplan.FnArrayFlatten,
		Args: []chplan.Expr{
			&chplan.FuncCall{
				Fn: chplan.FnArrayMap,
				Args: []chplan.Expr{
					&chplan.Lambda{
						Params: []string{jsonEntryParam},
						Body: &chplan.FuncCall{
							Fn: chplan.FnIf,
							Args: []chplan.Expr{
								jsonStartsWith(jsonEntryValue(), jsonObjectPrefix),
								expanded,
								&chplan.FuncCall{
									Fn:   chplan.FnArray,
									Args: []chplan.Expr{&chplan.BareIdent{Name: jsonEntryParam}},
								},
							},
						},
					},
					&chplan.BareIdent{Name: jsonAccParam},
				},
			},
		},
	}
}

// jsonJoinKey appends one nested segment to an accumulated flattened
// key, mirroring upstream's buildSanitizedPrefixFromBuffer: parts that
// are empty after sanitisation are skipped rather than contributing a
// separator, and the surviving parts are joined with
// [jsonNestedKeySpacer]. Filtering an `[prefix, segment]` array states
// that skip rule directly and keeps both operands referenced once.
//
// The leading-digit rule is applied to the joined result — see
// [jsonKeyLeadingDigit] for why that is equivalent to upstream applying
// it only to the first surviving part.
func jsonJoinKey(prefix, rawSegment chplan.Expr) chplan.Expr {
	parts := &chplan.FuncCall{
		Fn:   chplan.FnArray,
		Args: []chplan.Expr{prefix, jsonSanitizeKey(rawSegment)},
	}
	nonEmpty := &chplan.FuncCall{
		Fn: chplan.FnArrayFilter,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{jsonPartParam},
				Body: &chplan.Binary{
					Op:    chplan.OpNe,
					Left:  &chplan.BareIdent{Name: jsonPartParam},
					Right: &chplan.LitString{V: ""},
				},
			},
			parts,
		},
	}
	return jsonApplyLeadingDigitRule(&chplan.FuncCall{
		Fn:   chplan.FnArrayStringConcat,
		Args: []chplan.Expr{nonEmpty, &chplan.LitString{V: jsonNestedKeySpacer}},
	})
}

// jsonSanitizeKey renders Loki's sanitizeLabelKey for one raw key
// segment: trim surrounding whitespace, then rewrite every byte outside
// the label alphabet. The trim has to precede the rewrite, or the
// surrounding whitespace would survive as `_` bytes in the label name.
func jsonSanitizeKey(rawKey chplan.Expr) chplan.Expr {
	trimmed := &chplan.FuncCall{
		Fn: chplan.FnRegexReplaceAll,
		Args: []chplan.Expr{
			rawKey,
			&chplan.LitString{V: jsonKeyTrimWhitespace},
			&chplan.LitString{V: ""},
		},
	}
	return &chplan.FuncCall{
		Fn: chplan.FnRegexReplaceAll,
		Args: []chplan.Expr{
			trimmed,
			&chplan.LitString{V: jsonKeyInvalidCharClass},
			&chplan.LitString{V: jsonNestedKeySpacer},
		},
	}
}

func jsonApplyLeadingDigitRule(key chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{
		Fn: chplan.FnRegexReplaceFirst,
		Args: []chplan.Expr{
			key,
			&chplan.LitString{V: jsonKeyLeadingDigit},
			&chplan.LitString{V: jsonKeyLeadingDigitFix},
		},
	}
}

// jsonReadLeaves keeps the work-list entries that are extractable scalars
// and renders each value the way upstream's readValue does. Arrays,
// nulls, and any object left unexpanded are dropped — upstream's
// parseObject only ever emits String, Number, Boolean and Object, and an
// Object is never a leaf. An entry whose key sanitised to empty is
// dropped too, matching the `if sk == ""` guard on upstream's top-level
// scalar path.
func jsonReadLeaves(workList chplan.Expr) chplan.Expr {
	isScalar := &chplan.FuncCall{
		Fn:   chplan.FnRegexMatch,
		Args: []chplan.Expr{jsonEntryValue(), &chplan.LitString{V: jsonScalarLeafPrefix}},
	}
	keyPresent := &chplan.Binary{
		Op:    chplan.OpNe,
		Left:  jsonEntryKey(),
		Right: &chplan.LitString{V: ""},
	}
	kept := &chplan.FuncCall{
		Fn: chplan.FnArrayFilter,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{jsonEntryParam},
				Body:   &chplan.Binary{Op: chplan.OpAnd, Left: keyPresent, Right: isScalar},
			},
			workList,
		},
	}
	return &chplan.FuncCall{
		Fn: chplan.FnArrayMap,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{jsonEntryParam},
				Body:   jsonPair(jsonEntryKey(), jsonReadValue()),
			},
			kept,
		},
	}
}

// jsonReadValue unescapes a raw JSON string into its textual value and
// leaves every other scalar as the text it already is — numbers and
// booleans need no rewriting. `JSONExtractString` applied to a bare JSON
// string value performs exactly the unescape upstream's readValue does.
func jsonReadValue() chplan.Expr {
	return &chplan.FuncCall{
		Fn: chplan.FnIf,
		Args: []chplan.Expr{
			jsonStartsWith(jsonEntryValue(), jsonStringPrefix),
			&chplan.FuncCall{Fn: chplan.FnJSONExtractString, Args: []chplan.Expr{jsonEntryValue()}},
			jsonEntryValue(),
		},
	}
}

func jsonStartsWith(e chplan.Expr, prefix string) chplan.Expr {
	return &chplan.FuncCall{
		Fn:   chplan.FnStartsWith,
		Args: []chplan.Expr{e, &chplan.LitString{V: prefix}},
	}
}

// firstKeyWins reduces a `(key, value)` array to one entry per key,
// keeping the FIRST occurrence, in the original order. A JSON object may
// state a key twice, and a nested JSON key may flatten onto the same
// label name as a sibling. The bare `| json` stage keeps the first value:
// upstream's LabelsBuilder records every parsed label it sets in the
// parser hints, and JSONParser skips a key the hints already record, so
// a later occurrence is never assigned.
//
// ClickHouse's Map retains duplicate entries and resolves a lookup to the
// first, but every other consumer — `mapApply`, `mapFilter`, the rows'
// decoding into a label set — sees both, so the reduction runs before the
// map is built rather than relying on the lookup.
//
// The reduction folds the list front to back, keeping an entry only if
// its key has not been kept already. Folding rather than
// filtering-by-index is what keeps the (large) input expression
// referenced once.
//
// The `__json_*` lambda parameter names are the ones the JSON flattening
// fold introduced, shared rather than duplicated: they name a pair and
// an accumulator, which is what every caller passes.
func firstKeyWins(pairs chplan.Expr) chplan.Expr {
	seen := &chplan.BareIdent{Name: jsonSeenParam}
	// A distinct parameter name: this lambda is nested inside the fold's
	// own `__json_entry` scope, and reusing the name would shadow it —
	// legal SQL, but it would read as though the `has(…)` needle and the
	// haystack keys came from the same value.
	seenKeys := &chplan.FuncCall{
		Fn: chplan.FnArrayMap,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{jsonSeenEntryParam},
				Body: jsonTupleField(
					&chplan.BareIdent{Name: jsonSeenEntryParam},
					jsonPairKeyField,
				),
			},
			seen,
		},
	}
	keepFirstUnseen := &chplan.Lambda{
		Params: []string{jsonSeenParam, jsonEntryParam},
		Body: &chplan.FuncCall{
			Fn: chplan.FnIf,
			Args: []chplan.Expr{
				&chplan.FuncCall{Fn: chplan.FnArrayHas, Args: []chplan.Expr{seenKeys, jsonEntryKey()}},
				seen,
				&chplan.FuncCall{
					Fn:   chplan.FnArrayPushBack,
					Args: []chplan.Expr{seen, &chplan.BareIdent{Name: jsonEntryParam}},
				},
			},
		},
	}
	return &chplan.FuncCall{
		Fn: chplan.FnArrayFold,
		Args: []chplan.Expr{
			keepFirstUnseen,
			pairs,
			castToLabelPairArray(&chplan.FuncCall{Fn: chplan.FnArray}),
		},
	}
}

// lastKeyWins is [firstKeyWins] keeping the LAST occurrence of a key
// instead, in the original order: it runs [firstKeyWins] over the
// reversed list and restores the original direction. `| unpack` uses it:
// upstream's UnpackParser buffers a packed object's members and sets
// them all once the object is read, so the last write is the one left
// standing. The `| logfmt` stages use it too; #5025 tracks the bare
// form, where upstream keeps the first non-empty value as `| json`
// keeps the first.
func lastKeyWins(pairs chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{
		Fn: chplan.FnArrayReverse,
		Args: []chplan.Expr{
			firstKeyWins(&chplan.FuncCall{Fn: chplan.FnArrayReverse, Args: []chplan.Expr{pairs}}),
		},
	}
}

// packedEntryKey is the member Promtail's `pack` stage writes the
// original log line under. `| unpack` treats it as the line rather than
// as a label, and its presence is what arms the stage: an object without
// it contributes nothing at all.
const packedEntryKey = "_entry"

// JSONParserErrValue is the `__error__` value Loki stamps for every
// failure of a JSON-family parser stage, `| unpack` included. Exported
// because the SQL side is where it is now produced, and
// internal/api/loki's post-processing recognises rows carrying it.
const JSONParserErrValue = "JSONParserErr"

// UnexpectedJSONObjectDetail reproduces Loki's `__error_details__` text
// for a payload whose first byte is not `{`. Upstream builds it as
// `fmt.Errorf("expecting json object(%d), but it is not", jsoniter.ObjectValue)`
// and json-iterator's ObjectValue ordinal is 6, so the rendered text is
// part of the wire contract rather than an internal diagnostic.
const UnexpectedJSONObjectDetail = "expecting json object(6), but it is not"

// unpackMergeLabels lowers `| unpack` to a labels-map merge, so the
// stage's extracted keys are visible to everything downstream of the
// scan — label filters, and (the reason this exists) metric-mode
// `by (...)` grouping, which never runs a Go-side pass at all.
//
// The three rules that are easy to get backwards are all upstream's:
//
//   - The extraction is armed by a top-level string `_entry` member. A
//     well-formed object without one contributes NO labels, rather than
//     contributing its other members.
//   - Only string-valued members become labels; numbers, booleans,
//     arrays and nested objects are skipped. `| unpack` is deliberately
//     shallower than `| json`, which flattens nested objects.
//   - A payload that is not a readable JSON object is an ERROR, not a
//     silent pass-through: it carries `__error__` so that `| __error__=""`
//     — the usual way callers ask for "only the lines that parsed" —
//     excludes it instead of matching everything.
//
// The extracted keys go through [mergeParsedMap], so one that shadows a
// stream label lands under `<key>_extracted` and the stream label wins.
// The error markers are concatenated OUTSIDE that merge: they are the
// stage's own diagnostics rather than payload-derived keys, so renaming
// them on collision would hide them from the very filter that looks for
// them.
func unpackMergeLabels(prev chplan.Expr, stream streamLabels, line chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{
		Fn: chplan.FnMapMerge,
		Args: []chplan.Expr{
			concatParsedLabels(prev, unpackParsedLabels(stream, line)),
			unpackErrorMarkers(line),
		},
	}
}

// UnpackParsedLabels is the `| unpack` counterpart of
// [LogfmtParsedLabels] and [JSONParsedLabels]: the labels a packed
// payload contributes, with the collision rename applied and without the
// merge onto the running map. Same single-source-of-truth contract, so
// the field surface and the query path read one expression.
func unpackParsedLabels(stream streamLabels, line chplan.Expr) chplan.Expr {
	return renameExtractedOnCollision(stream, unpackExtractedMap(line))
}

// UnpackParsedLabels is [unpackParsedLabels] over the stored body.
func UnpackParsedLabels(s schema.Logs) chplan.Expr {
	return unpackParsedLabels(storedStream(s), &chplan.ColumnRef{Name: s.BodyColumn})
}

// unpackLineExpr renders the line `| unpack` yields: the unescaped
// `_entry` member when the payload is packed, and the original body
// otherwise — including on the error paths, where upstream returns the
// line untouched.
func unpackLineExpr(line chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{
		Fn: chplan.FnIf,
		Args: []chplan.Expr{
			unpackIsPacked(line),
			&chplan.FuncCall{
				Fn: chplan.FnJSONExtractString,
				Args: []chplan.Expr{
					chplan.CloneExpr(line),
					&chplan.LitString{V: packedEntryKey},
				},
			},
			chplan.CloneExpr(line),
		},
	}
}

// unpackExtractedMap renders the label set `| unpack` contributes, or an
// empty map when the payload is not packed. Keys are sanitised with the
// same rules the `| json` lowering uses, and `_entry` is excluded because
// it becomes the line rather than a label.
func unpackExtractedMap(line chplan.Expr) chplan.Expr {
	labelMembers := &chplan.FuncCall{
		Fn: chplan.FnArrayFilter,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{jsonMemberParam},
				Body: &chplan.Binary{
					Op:   chplan.OpAnd,
					Left: jsonStartsWith(jsonMemberValue(), jsonStringPrefix),
					Right: &chplan.Binary{
						Op:    chplan.OpNe,
						Left:  jsonMemberKey(),
						Right: &chplan.LitString{V: packedEntryKey},
					},
				},
			},
			jsonMembersOf(chplan.CloneExpr(line)),
		},
	}
	pairs := &chplan.FuncCall{
		Fn: chplan.FnArrayMap,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{jsonMemberParam},
				Body: jsonPair(
					jsonApplyLeadingDigitRule(jsonSanitizeKey(jsonMemberKey())),
					&chplan.FuncCall{
						Fn:   chplan.FnJSONExtractString,
						Args: []chplan.Expr{jsonMemberValue()},
					},
				),
			},
			labelMembers,
		},
	}
	return &chplan.FuncCall{
		Fn: chplan.FnIf,
		Args: []chplan.Expr{
			unpackIsPacked(line),
			castToLabelMap(lastKeyWins(pairs)),
			emptyLabelMap(),
		},
	}
}

// unpackIsPacked reports whether the body carries a top-level string
// `_entry` member — the gate that arms the whole stage.
func unpackIsPacked(line chplan.Expr) chplan.Expr {
	stringMembers := &chplan.FuncCall{
		Fn: chplan.FnArrayFilter,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{jsonMemberParam},
				Body:   jsonStartsWith(jsonMemberValue(), jsonStringPrefix),
			},
			jsonMembersOf(chplan.CloneExpr(line)),
		},
	}
	keys := &chplan.FuncCall{
		Fn: chplan.FnArrayMap,
		Args: []chplan.Expr{
			&chplan.Lambda{Params: []string{jsonMemberParam}, Body: jsonMemberKey()},
			stringMembers,
		},
	}
	return &chplan.FuncCall{
		Fn:   chplan.FnArrayHas,
		Args: []chplan.Expr{keys, &chplan.LitString{V: packedEntryKey}},
	}
}

// unpackErrorMarkers renders the `__error__` / `__error_details__` pair
// for a payload `| unpack` cannot read, and an empty map otherwise.
//
// An empty body is not an error — upstream returns it unchanged — so the
// non-empty test comes first. Everything else that is not a readable JSON
// object is: a body whose first byte is not `{` carries upstream's exact
// sentinel text, and a `{`-prefixed body that does not parse carries the
// error label without a detail, because that detail is the Go JSON
// reader's own parse-position message and no property of the input
// yields it (see [internal/api/loki.unpackParseDetailStep], which
// supplies it on the log-stream path).
func unpackErrorMarkers(line chplan.Expr) chplan.Expr {
	body := chplan.CloneExpr(line)
	nonEmpty := &chplan.Binary{
		Op:    chplan.OpNe,
		Left:  body,
		Right: &chplan.LitString{V: ""},
	}
	// Two independent ways to not be a readable JSON object, and neither
	// test subsumes the other: `["a"]` is valid JSON that is not an object,
	// and `{"a":` is object-shaped but does not parse.
	notObjectShaped := &chplan.FuncCall{
		Fn:   chplan.FnNot,
		Args: []chplan.Expr{jsonStartsWith(body, jsonObjectPrefix)},
	}
	doesNotParse := &chplan.FuncCall{
		Fn: chplan.FnNot,
		Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnIsValidJSON, Args: []chplan.Expr{body}},
		},
	}
	unreadable := &chplan.Binary{
		Op:    chplan.OpOr,
		Left:  notObjectShaped,
		Right: doesNotParse,
	}
	markers := &chplan.FuncCall{
		Fn: chplan.FnMap,
		Args: []chplan.Expr{
			&chplan.LitString{V: syntax.ErrorLabel},
			&chplan.LitString{V: JSONParserErrValue},
			&chplan.LitString{V: syntax.ErrorDetailsLabel},
			&chplan.FuncCall{
				Fn: chplan.FnIf,
				Args: []chplan.Expr{
					jsonStartsWith(body, jsonObjectPrefix),
					&chplan.LitString{V: ""},
					&chplan.LitString{V: UnexpectedJSONObjectDetail},
				},
			},
		},
	}
	return &chplan.FuncCall{
		Fn: chplan.FnIf,
		Args: []chplan.Expr{
			chplan.AllOf(nonEmpty, unreadable),
			markers,
			emptyLabelMap(),
		},
	}
}

// labelMapType is the ClickHouse type every parser stage's extracted
// label set is cast to before it is merged onto the running labels map.
const labelMapType = "Map(String,String)"

// labelPairArrayType is the same label set in its ordered form. A
// stage's extracted pairs pass through it whenever their order carries
// meaning — which is whenever a key can repeat, because [firstKeyWins]
// and [lastKeyWins] resolve the repeat by position and a Map has already
// lost it.
const labelPairArrayType = "Array(Tuple(String,String))"

func castToLabelMap(pairs chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{
		Fn:   chplan.FnCast,
		Args: []chplan.Expr{pairs, &chplan.LitString{V: labelMapType}},
	}
}

func castToLabelPairArray(pairs chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{
		Fn:   chplan.FnCast,
		Args: []chplan.Expr{pairs, &chplan.LitString{V: labelPairArrayType}},
	}
}

// emptyLabelMap renders an empty Map(String,String). A bare `map()`
// would leave CH to infer the key and value types from nothing, which
// makes the surrounding `if` branches disagree on type.
func emptyLabelMap() chplan.Expr {
	return castToLabelMap(&chplan.FuncCall{Fn: chplan.FnArray})
}

// jsonExpressionMergeLabels wraps labelsExpr with a `mapConcat` that
// stitches in only the named JSON extractions (identifier => extracted
// value). Each expression is `<identifier>="<json-path>"`. The lowering
// parses each JSON path via the in-house jsonPathParse (matching Loki's
// supported syntax: dot-notation, `[index]` bracket, quoted keys) and
// renders `JSONExtractString(Body, <segment...>)` with one variadic
// argument per path segment — CH treats string segments as object keys
// and integer segments as array indexes, the same shape Loki's runtime
// expects. Each destination identifier goes through [parsedFieldMap],
// so one that collides with a stream label lands under
// `<id>_extracted` and the stream label wins.
func jsonExpressionMergeLabels(prev chplan.Expr, stream streamLabels, line chplan.Expr, exprs []syntax.LabelExtractionExpr, emptyLabelsCount bool) (chplan.Expr, error) {
	if len(exprs) == 0 {
		// Defensive: a parser-emitted empty list is shaped like the
		// bare `| json` form. Treat it as such so we don't drop the
		// stage entirely.
		return jsonBareMergeLabels(prev, stream, line), nil
	}
	// The reference extracts nothing from a line that does not start as JSON,
	// and every named label, empty where the path is not there, from one that
	// does (pkg/logql/log/parser.go::isValidJSONStart).
	var startsJSON chplan.Expr
	for _, lead := range []string{"{", "[", `"`} {
		startsJSON = orExpr(startsJSON, fnCall(chplan.FnStartsWith, chplan.CloneExpr(line), &chplan.LitString{V: lead}))
	}
	fields := make([]parsedField, 0, len(exprs))
	for _, ext := range exprs {
		if ext.Identifier == "" {
			return nil, fmt.Errorf("logql: `| json` expression has empty identifier")
		}
		path := ext.Expression
		if path == "" {
			// Loki fills Expression == Identifier when the user writes
			// the bare-identifier form `| json foo`.
			path = ext.Identifier
		}
		extract, err := jsonExtractStringExpr(line, path)
		if err != nil {
			return nil, err
		}
		fields = append(fields, parsedField{name: ext.Identifier, value: extract, found: fnCall(chplan.FnJSONHas, extract.Args...)})
	}
	return fnCall(chplan.FnMapMerge, prev, fnCall(chplan.FnIf, startsJSON, namedFieldMap(stream, fields, emptyLabelsCount), emptyLabelMap())), nil
}

// jsonExtractStringExpr renders `JSONExtractString(Body, segment1,
// segment2, ...)` for a Loki JSON path string. Segments come from the
// jsonPathParse as `[]any` — strings for object keys, ints
// for array indexes. CH's JSONExtractString accepts that exact variadic
// shape natively.
func jsonExtractStringExpr(line chplan.Expr, path string) (*chplan.FuncCall, error) {
	segments, err := jsonPathParse(path)
	if err != nil {
		return nil, fmt.Errorf("logql: invalid `| json` path %q: %w", path, err)
	}
	args := make([]chplan.Expr, 0, len(segments)+1)
	args = append(args, chplan.CloneExpr(line))
	for _, seg := range segments {
		switch v := seg.(type) {
		case string:
			args = append(args, &chplan.LitString{V: v})
		case int:
			args = append(args, &chplan.LitInt{V: int64(v)})
		default:
			return nil, fmt.Errorf("logql: unsupported JSON path segment type %T in %q", seg, path)
		}
	}
	return &chplan.FuncCall{Fn: chplan.FnJSONExtractString, Args: args}, nil
}

// regexpMergeLabels lowers a `| regexp "<pattern>"` stage to a label-map
// merge. The pattern is compiled in Go so we can discover the
// named-capture positions (Go's regexp/syntax matches RE2 — the same
// engine CH uses for extractGroups). Each named capture becomes a key in a
// `map(<name>, extractGroups(Body, <pattern>)[<i>], ...)` literal.
// extractGroups reads the leftmost-first match only — Loki's regexp parser
// records only the first match per group on each line — so an every-match
// function, which diverges from Go on a pattern that can match the empty string,
// is never needed. ClickHouse evaluates the one call once for all its readers.
//
// A line the pattern does not match gives no label. In one it matches, a group
// that took no part gives an empty label, as in the reference. A capture named
// like a stream label lands under `<name>_extracted`, and a label the row holds
// under the resulting name keeps its value: the reference skips a name an
// earlier stage extracted.
func regexpMergeLabels(prev chplan.Expr, stream streamLabels, line chplan.Expr, pattern string) (chplan.Expr, error) {
	if pattern == "" {
		return nil, fmt.Errorf("logql: `| regexp` requires a non-empty pattern")
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("logql: invalid `| regexp` pattern %q: %w", pattern, err)
	}
	type namedGroup struct {
		index int
		name  string
	}
	var named []namedGroup
	seen := map[string]struct{}{}
	for i, n := range re.SubexpNames() {
		if i == 0 || n == "" {
			continue
		}
		if _, dup := seen[n]; dup {
			return nil, fmt.Errorf("logql: `| regexp` pattern has duplicate named capture %q", n)
		}
		seen[n] = struct{}{}
		named = append(named, namedGroup{index: i, name: n})
	}
	if len(named) == 0 {
		return nil, fmt.Errorf("logql: `| regexp` pattern %q has no named captures", pattern)
	}
	groups := func() chplan.Expr {
		return fnCall(chplan.FnRegexExtractGroups, chplan.CloneExpr(line), &chplan.LitString{V: pattern})
	}
	fields := make([]parsedField, 0, len(named))
	for _, g := range named {
		fields = append(fields, parsedField{name: g.name, value: fnCall(chplan.FnArrayElement, groups(), &chplan.LitInt{V: int64(g.index)})})
	}
	matched := &chplan.Binary{Op: chplan.OpNe, Left: fnCall(chplan.FnLength, groups()), Right: &chplan.LitInt{V: 0}}
	return fnCall(chplan.FnMapUpdate, fnCall(chplan.FnIf, matched, parsedFieldMap(stream, fields), emptyLabelMap()), prev), nil
}

// labelFiltererLower handles `| label="val"` / `| label=~"regex"` and
// the boolean conjunctions Loki packs into BinaryLabelFilter, lowering
// one label-filterer tree to (predicate, `__error__` marks). The named
// label is resolved against labelsExpr — initially the schema's
// ResourceAttributes column, but after a `| logfmt` parser stage a
// `mapConcat(ResourceAttributes, extractKeyValuePairs(Body, ...))`
// wrapper so parsed keys are also visible. The schema is threaded so
// the synthesized `detected_level` label can short-circuit the
// MapAccess resolution and emit a SeverityText normalisation instead.
//
// The marks mirror reference Loki's per-row error
// stamping (pkg/logql/log/label_filter.go) including the engine's
// short-circuit reachability:
//
//   - `a or b` — BinaryLabelFilter.Process returns as soon as the left
//     side passes (which includes "left errored": an unparseable value
//     KEEPS the row), so the right side's marks only fire on rows where
//     the left predicate is false.
//   - `a , b` (and) — both sides always Process, so both sides' marks
//     are reachable; "don't overwrite" ordering (left first) is
//     preserved by mark order, which [wrapLabelsWithMarks] folds into a
//     first-match-wins multiIf.
//
// Duration, numeric, and bytes filters all produce marks: each parses
// its label value with a conversion that reference Loki keeps-and-marks
// on rejection (time.ParseDuration / strconv.ParseFloat /
// humanize.ParseBytes — see durationLabelFilterExpr /
// numericLabelFilterExpr / bytesLabelFilterExpr). String filters never
// error in reference Loki, so they contribute no mark.
func labelFiltererLower(lf syntax.LabelFilterer, s schema.Logs, labelsExpr chplan.Expr, row filterRow) (chplan.Expr, []labelFilterMark, error) {
	switch v := lf.(type) {
	case *syntax.StringLabelFilter:
		return row.stringFilter(labelFilterMatcher(v.Matcher), s, labelsExpr), nil, nil
	case *syntax.BinaryLabelFilter:
		if levels, ok := detectedLevelEqualities(lf); ok && row.levelSource != nil && row.levelState.asDerived() {
			return levelEqualsExpr(row.levelSource, levels...), nil, nil
		}
		left, leftMarks, err := labelFiltererLower(v.Left, s, labelsExpr, row)
		if err != nil {
			return nil, nil, err
		}
		right, rightMarks, err := labelFiltererLower(v.Right, s, labelsExpr, row)
		if err != nil {
			return nil, nil, err
		}
		op := chplan.OpAnd
		if !v.And {
			op = chplan.OpOr
			// OR short-circuits in the reference engine: the right
			// side only runs (and only marks) when the left predicate
			// is false.
			gated := make([]labelFilterMark, 0, len(rightMarks))
			for _, m := range rightMarks {
				gated = append(gated, gateMark(m, notExpr(left)))
			}
			rightMarks = gated
		}
		return &chplan.Binary{Op: op, Left: left, Right: right},
			append(leftMarks, rightMarks...), nil
	case *syntax.NumericLabelFilter:
		pred, mark := numericLabelFilterExpr(v, row.label(v.Name, s, labelsExpr))
		return pred, []labelFilterMark{mark}, nil
	case *syntax.DurationLabelFilter:
		pred, mark := durationLabelFilterExpr(v, row.label(v.Name, s, labelsExpr), row.definer())
		return pred, []labelFilterMark{mark}, nil
	case *syntax.BytesLabelFilter:
		pred, mark := bytesLabelFilterExpr(v, row.label(v.Name, s, labelsExpr), row.definer())
		return pred, []labelFilterMark{mark}, nil
	case *syntax.IPLabelFilter:
		// `| addr = ip("...")` / `!= ip("...")` — no marks: reference
		// Loki's IPLabelFilter never stamps `__error__` itself (its
		// only failure mode is an invalid pattern, rejected at
		// lowering). See internal/logql/ip.go.
		pred, err := ipLabelFilterExpr(v, row.ipLabel(v.Label, labelsExpr), labelsExpr)
		return pred, nil, err
	}
	return nil, nil, fmt.Errorf("logql: unsupported label filterer %T", lf)
}

// stringFilter is the predicate that m matches the row's label of its name.
func (f filterRow) stringFilter(m *labels.Matcher, s schema.Logs, labelsExpr chplan.Expr) chplan.Expr {
	switch {
	case !isDetectedLevelLabel(m.Name):
	case !f.levelState.asDerived():
		derived := func() chplan.Expr { return f.recordLevelMatches(m, s) }
		return andExpr(f.levelState.settles(m, derived, s), f.levelState.matches(m, derived(), labelsExpr))
	case f.levelSource != nil:
		return levelSourceMatches(f.levelSource, m)
	}
	if f.read != nil && !isDetectedLevelLabel(m.Name) {
		if got, ok := f.read(m.Name); ok {
			return foldConditions(matcherOn(got.value, m))
		}
	}
	return labelMatcherToExpr(m, s, labelsExpr, f.level)
}

// label is what the row holds under name, for a filter that parses the value.
func (f filterRow) label(name string, s schema.Logs, labelsExpr chplan.Expr) keyRead {
	if got, ok := f.spelled(name); ok {
		return got
	}
	return keyRead{present: labelPresenceOnMap(s, labelsExpr, name), value: structuredOrStreamLookupOnMap(s, labelsExpr, name)}
}

// ipLabel is what labelsExpr holds under name, or the row's label where a
// parser may have written it and the record can store it under another spelling.
func (f filterRow) ipLabel(name string, labelsExpr chplan.Expr) keyRead {
	if got, ok := f.spelled(name); ok && got.inMap != nil {
		return got
	}
	return keyRead{present: liveMapPresence(labelsExpr, name), value: &chplan.MapAccess{Map: labelsExpr, Key: &chplan.LitString{V: name}}}
}

// spelled is [filterRow.read] of a label the record can store under more than
// one spelling.
func (f filterRow) spelled(name string) (keyRead, bool) {
	if f.read == nil || isDetectedLevelLabel(name) || !hasOtherSpellings(name) {
		return keyRead{}, false
	}
	got, ok := f.read(name)
	return keyRead{present: foldConditions(got.present), value: foldConditions(got.value), inMap: got.inMap}, ok
}

// detectedLevelEqualities returns the levels lf compares `detected_level`
// against when lf is a `detected_level` equality or an OR of them, and
// false otherwise.
func detectedLevelEqualities(lf syntax.LabelFilterer) ([]string, bool) {
	switch v := lf.(type) {
	case *syntax.StringLabelFilter:
		if m := v.Matcher; isDetectedLevelLabel(m.Name) && m.Type == labels.MatchEqual {
			return []string{m.Value}, true
		}
	case *syntax.BinaryLabelFilter:
		if v.And {
			return nil, false
		}
		left, ok := detectedLevelEqualities(v.Left)
		if !ok {
			return nil, false
		}
		right, ok := detectedLevelEqualities(v.Right)
		return append(left, right...), ok
	}
	return nil, false
}

// numericLabelFilterExpr lowers `| field > 5` / `>= 5` / `< 5` / `<= 5`
// / `= 5` / `!= 5` to a numeric comparison on the parsed Float64 value
// of the named label.
//
// Reference per-row semantics
// (pkg/logql/log/label_filter.go::(*NumericLabelFilter).Process, which
// calls strconv.ParseFloat) mirror the duration filter exactly:
//
//   - label absent → the row is DROPPED (predicate false), no error.
//   - label present but strconv.ParseFloat rejects the value → the row
//     is KEPT (predicate true) and `__error__="LabelFilterErr"` +
//     `__error_details__` are stamped — the returned mark carries that
//     stamping event for [wrapLabelsWithMarks].
//   - otherwise → compare the parsed value against the literal.
//
// The parse is the regex-gated [newNumericParse] shape so an
// unparseable value keeps-and-marks the row instead of silently
// falling through as 0 (the prior `toFloat64OrZero` behaviour diverged
// from reference, which stamps LabelFilterErr).
func numericLabelFilterExpr(f *syntax.NumericLabelFilter, label keyRead) (chplan.Expr, labelFilterMark) {
	parse := newNumericParse(label.value)
	exists := label.presentAs(label.value)
	pred := &chplan.FuncCall{
		Fn: chplan.FnMultiIf,
		Args: []chplan.Expr{
			notExpr(exists), &chplan.LitBool{V: false},
			notExpr(parse.valid), &chplan.LitBool{V: true},
			&chplan.Binary{
				Op:    labelFilterOp(f.Type),
				Left:  parse.value,
				Right: &chplan.LitFloat{V: f.Value},
			},
		},
	}
	mark := labelFilterMark{
		cond:    chplan.AllOf(exists, notExpr(parse.valid)),
		kind:    errLabelFilterKind,
		details: parse.details,
	}
	return pred, mark
}

// durationLabelFilterExpr lowers `| field > 5s` and friends. Loki's
// parser has already converted the right-hand-side spec to a
// time.Duration; we compare the parsed-from-string seconds against the
// duration converted to seconds.
//
// Reference per-row semantics
// (pkg/logql/log/label_filter.go::(*DurationLabelFilter).Process):
//
//   - label absent → the row is DROPPED (predicate false), no error.
//   - label present but time.ParseDuration rejects the value → the row
//     is KEPT (predicate true) and `__error__="LabelFilterErr"` +
//     `__error_details__` are stamped — the returned mark carries that
//     stamping event for [wrapLabelsWithMarks].
//   - otherwise → compare parsed seconds against the literal.
//
// The parse itself is the regex-gated [newDurationParse] shape, NOT a
// bare `parseTimeDelta(...)`: CH's parseTimeDelta throws (code 36) on
// the first row it can't parse — including Go-valid shapes like
// `291.792µs` on CH 24.8 — aborting the whole query where reference
// Loki degrades per-row.
func durationLabelFilterExpr(f *syntax.DurationLabelFilter, label keyRead, define defineFunc) (chplan.Expr, labelFilterMark) {
	access := define("source", label.source())
	parse := newDurationParse(access, define)
	exists := label.presentAs(access)
	pred := &chplan.FuncCall{
		Fn: chplan.FnMultiIf,
		Args: []chplan.Expr{
			notExpr(exists), &chplan.LitBool{V: false},
			notExpr(parse.valid), &chplan.LitBool{V: true},
			&chplan.Binary{
				Op:    labelFilterOp(f.Type),
				Left:  parse.seconds,
				Right: &chplan.LitFloat{V: f.Value.Seconds()},
			},
		},
	}
	mark := labelFilterMark{
		cond:    chplan.AllOf(exists, notExpr(parse.valid)),
		kind:    errLabelFilterKind,
		details: parse.details,
	}
	return pred, mark
}

// bytesLabelFilterExpr lowers `| field > 1KB` and friends. Loki's
// parser has already converted the right-hand-side spec to a `uint64`
// byte count; we compare the parsed-from-string byte count against the
// literal.
//
// Reference per-row semantics
// (pkg/logql/log/label_filter.go::(*BytesLabelFilter).Process, which
// calls humanize.ParseBytes) mirror the duration filter exactly:
//
//   - label absent → the row is DROPPED (predicate false), no error.
//   - label present but humanize.ParseBytes rejects the value → the row
//     is KEPT (predicate true) and `__error__="LabelFilterErr"` +
//     `__error_details__` are stamped — the returned mark carries that
//     stamping event for [wrapLabelsWithMarks].
//   - otherwise → compare the parsed byte count against the literal.
//
// The parse is the regex-gated [newBytesParse] shape (replicating
// humanize.ParseBytes's number/unit split) so an unparseable value
// keeps-and-marks the row instead of silently falling through as 0 (the
// prior bare `parseReadableSize` behaviour diverged from reference,
// which stamps LabelFilterErr). The value branch is humanize's own
// `f * multiplier` arithmetic rather than CH's `parseReadableSize`,
// which threw on four shapes humanize accepts and rounded where
// humanize truncates — see [newBytesParse].
func bytesLabelFilterExpr(f *syntax.BytesLabelFilter, label keyRead, define defineFunc) (chplan.Expr, labelFilterMark) {
	access := define("source", label.source())
	parse := newBytesParse(access, define)
	exists := label.presentAs(access)
	pred := &chplan.FuncCall{
		Fn: chplan.FnMultiIf,
		Args: []chplan.Expr{
			notExpr(exists), &chplan.LitBool{V: false},
			notExpr(parse.valid), &chplan.LitBool{V: true},
			&chplan.Binary{
				Op:    labelFilterOp(f.Type),
				Left:  parse.value,
				Right: &chplan.LitFloat{V: float64(f.Value)},
			},
		},
	}
	mark := labelFilterMark{
		cond:    chplan.AllOf(exists, notExpr(parse.valid)),
		kind:    errLabelFilterKind,
		details: parse.details,
	}
	return pred, mark
}

// labelFilterOp maps a LogQL LabelFilterType (the value-comparison enum
// for numeric / duration / bytes filters) onto a chplan BinaryOp.
func labelFilterOp(t syntax.LabelFilterType) chplan.BinaryOp {
	switch t {
	case syntax.LabelFilterEqual:
		return chplan.OpEq
	case syntax.LabelFilterNotEqual:
		return chplan.OpNe
	case syntax.LabelFilterGreaterThan:
		return chplan.OpGt
	case syntax.LabelFilterGreaterThanOrEqual:
		return chplan.OpGe
	case syntax.LabelFilterLesserThan:
		return chplan.OpLt
	case syntax.LabelFilterLesserThanOrEqual:
		return chplan.OpLe
	}
	return chplan.OpEq
}

// labelMatcherToExpr renders a Prometheus-style label Matcher against
// labelsExpr — the live "labels map" for the current point in the
// pipeline. Shared between StringLabelFilter and the short-circuit-
// friendly LineFilterLabelFilter (both embed the same *labels.Matcher).
//
// The synthesized `detected_level` label short-circuits the standard
// MapAccess resolution: instead of reading `<labels>[detected_level]`,
// the LHS is level — the row stage's normalised level column — or, when
// level is nil, the `multiIf(...)` normalisation of SeverityText that
// matches upstream Loki's `normalizeLogLevel` mapping.
func labelMatcherToExpr(m *labels.Matcher, s schema.Logs, labelsExpr, level chplan.Expr) chplan.Expr {
	var lhs chplan.Expr
	switch {
	case isDetectedLevelLabel(m.Name) && level != nil:
		lhs = level
	case isDetectedLevelLabel(m.Name):
		lhs = detectedLevelExpr(s)
	default:
		lhs = structuredOrStreamLookupOnMap(s, labelsExpr, m.Name)
	}
	return &chplan.Binary{
		Op:    matchOp(m.Type),
		Left:  lhs,
		Right: &chplan.LitString{V: m.Value},
	}
}

// attributeLookupExpr returns the chplan.Expr that resolves an
// underscored Loki label `key` against the live `labelsMap` (the
// schema's ResourceAttributes column or a `mapConcat(...)` wrapping it
// after a parser stage). For names with no rewritable underscore (e.g.
// `job`, `__error__`) it returns a plain MapAccess — the byte-stable
// emit shape the fixtures match.
//
// For names with at least one rewritable underscore (e.g.
// `cerberus_ql`) it emits a left-associative `if(mapContains(m, k1),
// m[k1], m[k2])` chain over every candidate from
// [format.PromLabelToOTelCandidates]. CH's `Attributes['missing']`
// returns the value-type default (empty string) rather than NULL, so
// `coalesce` would short-circuit on the first lookup even when the
// row's actual key is the dotted form; `mapContains` cleanly
// distinguishes "present with empty value" from "absent".
//
// Mirrors `internal/promql/lower.go::attributeLookup`. The two heads
// share the [format.PromLabelToOTelCandidates] heuristic so a Grafana
// dashboard mixing Prom + Loki panels by `{cerberus_ql=...}` /
// `cerberus_ql{...}` gets symmetric resolution.
func attributeLookupExpr(labelsMap chplan.Expr, key string) chplan.Expr {
	if !format.PromLabelNeedsDottedFallback(key) {
		return &chplan.MapAccess{Map: labelsMap, Key: &chplan.LitString{V: key}}
	}
	// Dotted-fallback is meaningful only when `labelsMap` points at an
	// OTel-shaped map column directly — that's where keys can be stored
	// in dotted form. After a parser stage (`| logfmt`, `| json`) the
	// labels map is a mapConcat(...) / mapApply(...) wrapper, or the
	// column a row layer defines for it ([pipelineLabelsAlias]), whose
	// extracted keys come from the log payload, NOT from OTel semantic
	// conventions, so dotted-fallback would only add lookups of the
	// payload map under spellings the parser never writes. Restrict the
	// fallback to bare ColumnRef carriers other than a pipeline labels
	// column; everything else takes the single-MapAccess fast path.
	if col, isBareCol := labelsMap.(*chplan.ColumnRef); !isBareCol || strings.HasPrefix(col.Name, pipelineLabelsAliasPrefix) {
		return &chplan.MapAccess{Map: labelsMap, Key: &chplan.LitString{V: key}}
	}
	candidates := format.PromLabelToOTelCandidates(key)
	if len(candidates) <= 1 {
		return &chplan.MapAccess{Map: labelsMap, Key: &chplan.LitString{V: key}}
	}
	return qlcommon.OTelDottedFallbackChain(labelsMap, candidates)
}

// attributeLookupColumn is the column-name convenience wrapper for
// attributeLookupExpr — re-uses the same dotted-fallback chain against
// a bare ColumnRef. Used by stream-selector matchers and the metric-
// form aggregation group-by where the labels map is always the
// schema's ResourceAttributes column.
func attributeLookupColumn(col, key string) chplan.Expr {
	return attributeLookupExpr(&chplan.ColumnRef{Name: col}, key)
}

// structuredOrStreamLookup resolves a bare LogQL label `key` for the
// OTel-CH logs mapping with reference-Loki LabelsBuilder precedence,
// restricted to the categories cerberus surfaces at the points it is
// called from (pipeline label-filters + by/without groupings — NOT
// stream-selector matchers).
//
// Reference Loki resolves a bare label across categories in the order
// parsed > structured-metadata > stream (pkg/logql/log/labels.go::
// LabelsBuilder.Get). cerberus stores those categories as:
//
//	stream labels        → ResourceAttributes map  (the index — what a
//	                       `{k="v"}` selector matches)
//	structured metadata  → LogAttributes map       (per-log-record
//	                       attributes)
//	top-level scalars    → dedicated columns (ServiceName, SeverityText,
//	                       ScopeName, TraceId, ...) — see
//	                       [topLevelLogColumnFor].
//
// There are no parsed labels at the call sites that route through this
// helper (parser stages thread their own `mapConcat(...)` labels map),
// so the effective precedence collapses to:
//
//	top-level scalar column  >  structured metadata (LogAttributes)
//	                         >  stream label (ResourceAttributes)
//
// Top-level columns are handled by the callers BEFORE this helper (they
// consult [topLevelLogColumnFor] first and short-circuit), so this
// helper only resolves the structured-metadata-over-stream tail. The
// emitted shape is
//
//	if(mapContains(LogAttributes, k),
//	   LogAttributes[k],
//	   <ResourceAttributes dotted-fallback chain>)
//
// i.e. structured metadata SHADOWS the stream label on a key conflict
// (matching Loki, where a structured-metadata value overrides a stream
// value of the same name), while a key present only in
// ResourceAttributes still resolves via the fallback (so existing
// stream-label / dashboard behaviour is preserved — regression-safe).
// A key present only in LogAttributes now resolves (the fix for task
// #59: OTel structured-metadata attributes like `query_duration_ms` /
// `query_kind` were previously invisible to `| k op v` filters and
// `by (k)` groupings).
//
// The `mapContains` guard (rather than a bare coalesce on the value)
// is deliberate: CH's `LogAttributes['missing']` returns the value-type
// default (empty string), so a plain `coalesce` could not distinguish
// "present with empty value" from "absent" — `mapContains` cleanly
// resolves the precedence even when the structured-metadata value is
// the empty string.
//
// Dotted-fallback ([attributeLookupExpr]) is applied to BOTH the
// LogAttributes side and the ResourceAttributes side, so a label like
// `cerberus_ql` whose OTel key is the dotted `cerberus.ql` resolves in
// either map.
//
// IMPORTANT — this does NOT touch stream-selector matchers. A selector
// `{k="v"}` matches the index (stream labels) only; reference Loki does
// NOT consult structured metadata in the selector. So [matcherToExpr] /
// [buildMatchersPredicate] keep resolving against ResourceAttributes
// alone — only pipeline label-filters and groupings coalesce.
func structuredOrStreamLookup(s schema.Logs, key string) chplan.Expr {
	streamSide := attributeLookupColumn(s.ResourceAttributesColumn, key)
	if s.AttributesColumn == "" {
		// Custom schema with no structured-metadata column: nothing to
		// coalesce, fall back to the stream-label lookup unchanged.
		return streamSide
	}
	structuredSide := attributeLookupColumn(s.AttributesColumn, key)
	return &chplan.FuncCall{
		Fn: chplan.FnIf,
		Args: []chplan.Expr{
			structuredMetadataPresence(s, key),
			structuredSide,
			streamSide,
		},
	}
}

// structuredMetadataPresence returns the boolean "is `key` present in the
// structured-metadata (LogAttributes) map" guard for
// [structuredOrStreamLookup]. It mirrors [attributeLookupExpr]'s
// dotted-fallback candidate set: a label such as `cerberus_ql` is
// considered present when EITHER the underscored form OR any dotted OTel
// candidate (`cerberus.ql`) is a key in the map, so the value-side
// lookup and the presence guard agree on which candidate they read.
func structuredMetadataPresence(s schema.Logs, key string) chplan.Expr {
	col := &chplan.ColumnRef{Name: s.AttributesColumn}
	candidates := []string{key}
	if format.PromLabelNeedsDottedFallback(key) {
		candidates = format.PromLabelToOTelCandidates(key)
	}
	var out chplan.Expr
	for _, c := range candidates {
		has := &chplan.FuncCall{
			Fn:   chplan.FnMapContainsKey,
			Args: []chplan.Expr{col, &chplan.LitString{V: c}},
		}
		if out == nil {
			out = has
			continue
		}
		out = &chplan.Binary{Op: chplan.OpOr, Left: out, Right: has}
	}
	return out
}

// structuredOrStreamLookupOnMap is the labels-map-carrier variant of
// [structuredOrStreamLookup] used by the pipeline label-filter sites,
// where the live labels map (`labelsExpr`) may already be a
// parser-stage `mapConcat(...)` wrapper rather than the bare
// ResourceAttributes column.
//
//   - No parser stage ran (labelsExpr is the bare ResourceAttributes
//     column): resolve with full precedence
//     structured-metadata > stream via [structuredOrStreamLookup].
//   - A parser stage ran (labelsExpr is a mapConcat wrapper whose
//     extracted keys are the parsed labels, which already SHADOW the
//     stream labels): parsed labels must win over structured metadata
//     (reference precedence parsed > structured > stream), so resolve
//     the parsed/stream side from the live map first and only fall back
//     to structured metadata when the live map does NOT carry the key.
func structuredOrStreamLookupOnMap(s schema.Logs, labelsExpr chplan.Expr, key string) chplan.Expr {
	if col, ok := labelsExpr.(*chplan.ColumnRef); ok && col.Name == s.ResourceAttributesColumn {
		return structuredOrStreamLookup(s, key)
	}
	// Parser-merged labels map: parsed (and stream, folded into the
	// merge base) keys take precedence; structured metadata fills the
	// gap for keys the parser did not extract.
	parsedOrStream := attributeLookupExpr(labelsExpr, key)
	if s.AttributesColumn == "" {
		return parsedOrStream
	}
	return &chplan.FuncCall{
		Fn: chplan.FnIf,
		Args: []chplan.Expr{
			liveMapPresence(labelsExpr, key),
			parsedOrStream,
			attributeLookupColumn(s.AttributesColumn, key),
		},
	}
}

// liveMapPresence returns the "is `key` present in the live labels map"
// guard for [structuredOrStreamLookupOnMap]'s parser-merged branch. The
// live map already folds stream labels (the merge base) under any
// parser-extracted keys, so presence here means "the parsed-or-stream
// resolution has a value" — and only its absence defers to structured
// metadata.
func liveMapPresence(labelsExpr chplan.Expr, key string) chplan.Expr {
	return &chplan.FuncCall{
		Fn:   chplan.FnMapContainsKey,
		Args: []chplan.Expr{labelsExpr, &chplan.LitString{V: key}},
	}
}

// labelPresenceOnMap returns the "is `key` resolvable as a label at this
// point in the pipeline" guard, with the SAME category coverage as
// [structuredOrStreamLookupOnMap]: present in the live labels map
// (stream label or parser-extracted) OR present in the structured-
// metadata (LogAttributes) map. Used by [durationLabelFilterExpr], where
// reference Loki DROPS the row when the named label is absent — and a
// structured-metadata-only key must now count as present so the
// duration comparison runs against its value rather than the row being
// dropped.
func labelPresenceOnMap(s schema.Logs, labelsExpr chplan.Expr, key string) chplan.Expr {
	live := liveMapPresence(labelsExpr, key)
	if s.AttributesColumn == "" {
		return live
	}
	// Present in the live map (stream label, or parser-extracted when a
	// parser stage wrapped it) OR present in structured metadata.
	return &chplan.Binary{
		Op:    chplan.OpOr,
		Left:  live,
		Right: structuredMetadataPresence(s, key),
	}
}

// lowerLineFilter handles `|=`, `!=`, `|~`, `!~` against the Body column.
//
// Loki packs chained line filters in the same pipeline into one
// `LineFilterExpr`: `Left` walks the previous filter (older chained
// clauses) and `Or` walks alternates joined by `or`. We AND the Left
// chain and OR the Or chain so the final predicate matches Loki's
// evaluation order.
func lowerLineFilter(f *syntax.LineFilterExpr, line chplan.Expr, lc lowerCtx) (chplan.Expr, error) {
	body := line
	return lowerLineFilterChain(f, body, lc)
}

func lowerLineFilterChain(f *syntax.LineFilterExpr, body chplan.Expr, lc lowerCtx) (chplan.Expr, error) {
	current, err := lineFilterPart(&f.LineFilter, body, lc)
	if err != nil {
		return nil, err
	}
	// `or` alternates fold into a disjunction with the head clause.
	for or := f.Or; or != nil; or = or.Or {
		next, err := lineFilterPart(&or.LineFilter, body, lc)
		if err != nil {
			return nil, err
		}
		current = &chplan.Binary{Op: chplan.OpOr, Left: current, Right: next}
	}
	// Older filters in the same pipeline live on `Left`. AND them in.
	if f.Left != nil {
		prev, err := lowerLineFilterChain(f.Left, body, lc)
		if err != nil {
			return nil, err
		}
		current = &chplan.Binary{Op: chplan.OpAnd, Left: prev, Right: current}
	}
	return current, nil
}

func lineFilterPart(lf *syntax.LineFilter, body chplan.Expr, lc lowerCtx) (chplan.Expr, error) {
	if lf.Op == syntax.OpFilterIP {
		// `|= ip("192.168.0.0/16")` matches lines containing an IP
		// inside the CIDR / range / single-IP match set — see
		// internal/logql/ip.go for the reference-semantics walk-through.
		return ipLineFilterExpr(lf, body)
	}
	// `|>` / `!>` pattern filters carry Loki's pattern syntax
	// (literals + `<_>` wildcards) — see internal/logql/
	// pattern_filter.go for the reference-semantics walk-through.
	switch lf.Ty {
	case syntax.LineMatchPattern:
		return patternLineFilterExpr(lf.Match, false, body)
	case syntax.LineMatchNotPattern:
		return patternLineFilterExpr(lf.Match, true, body)
	}
	isRegex, negated, err := lineFilterOp(lf.Ty)
	if err != nil {
		return nil, err
	}
	return &chplan.LineContent{
		Source:  body,
		Pattern: lf.Match,
		IsRegex: isRegex,
		Negated: negated,
		// TextIndexPrefilter (cerberus issue #2773): the chopt verdict is
		// necessary but not sufficient — a negated filter has no sound
		// prefilter dual, so it is excluded here at the one call site that
		// knows Negated, rather than re-checked in every emitter path. The
		// emitter (internal/chsql's exprLineContent) makes the remaining,
		// SQL-shape-dependent eligibility calls (regex-literal extraction,
		// per-token length filtering).
		TextIndexPrefilter: lc.TextIndexLineFilter && !negated,
	}, nil
}

func lineFilterOp(t syntax.LineMatchType) (isRegex, negated bool, err error) {
	switch t {
	case syntax.LineMatchEqual:
		return false, false, nil
	case syntax.LineMatchNotEqual:
		return false, true, nil
	case syntax.LineMatchRegexp:
		return true, false, nil
	case syntax.LineMatchNotRegexp:
		return true, true, nil
	}
	return false, false, fmt.Errorf("logql: unknown line-filter match type %s", t)
}

// SelectorPredicate is the exported entry point for callers that need
// just the stream-selector predicate without lowering the full
// expression — e.g. the /index/stats and /index/volume handlers, which
// only care about the matchers, not the pipeline stages.
//
// Returns nil if matchers is empty.
func SelectorPredicate(matchers []*labels.Matcher, s schema.Logs) chplan.Expr {
	return buildMatchersPredicate(matchers, s)
}

// buildMatchersPredicate AND-folds the stream-selector matchers into a
// chplan.Expr. Each matcher targets `ResourceAttributes[<label>]`.
func buildMatchersPredicate(matchers []*labels.Matcher, s schema.Logs) chplan.Expr {
	var out chplan.Expr
	for _, m := range matchers {
		cond := matcherToExpr(m, s)
		if out == nil {
			out = cond
			continue
		}
		out = &chplan.Binary{Op: chplan.OpAnd, Left: out, Right: cond}
	}
	return out
}

func matcherToExpr(m *labels.Matcher, s schema.Logs) chplan.Expr {
	lhs := matcherLHS(m.Name, s)
	return &chplan.Binary{
		Op:    matchOp(m.Type),
		Left:  lhs,
		Right: &chplan.LitString{V: m.Value},
	}
}

// matcherLHS resolves the left-hand side expression a stream-selector
// matcher on `label` compares against, in reference-Loki precedence:
//
//  1. the `detected_level` family → the SeverityText-derived expression;
//  2. an exporter-MATERIALIZED k8s.* resource column → a bare ColumnRef.
//     The column's MATERIALIZED expression IS `ResourceAttributes[<key>]`,
//     so the bare reference is byte-for-byte equivalent to the map access
//     (including the empty-string default a missing key yields) while
//     avoiding the wide ResourceAttributes Map decompression. The k8s.*
//     keys are disjoint from the top-level scalar columns
//     (SeverityText / ServiceName / …), so this never collides with the
//     resourceFallbackColumn coalesce below;
//  3. a top-level scalar column (ServiceName / SeverityText / …) →
//     `coalesce(nullIf(<col>, ”), ResourceAttributes[<label>])`;
//  4. otherwise the plain `ResourceAttributes[<label>]` map access.
func matcherLHS(label string, s schema.Logs) chplan.Expr {
	if isDetectedLevelLabel(label) {
		return detectedLevelExpr(s)
	}
	if matCol, ok := materializedColumnFor(label, s); ok {
		return &chplan.ColumnRef{Name: matCol}
	}
	mapLookup := attributeLookupColumn(s.ResourceAttributesColumn, label)
	if col := resourceFallbackColumn(s, label); col != "" {
		return resourceAttributeFallbackLHS(col, mapLookup, topLevelLogColumnIsNumeric(col, s))
	}
	return mapLookup
}

// resourceFallbackColumn returns the dedicated top-level CH column name
// that mirrors a Prom/Loki resource-attribute label, or "" if the label
// has no such fallback. The OTel ClickHouse Exporter hoists a fixed set
// of OTel semantic-convention resource attributes out of the
// ResourceAttributes map into named columns (most prominently
// `service.name` → `ServiceName`, but also SeverityText, SeverityNumber,
// ScopeName, ScopeVersion, EventName, TraceId, SpanId, TraceFlags — every
// scalar top-level column the OTel-CH default schema dedicates). Rows
// ingested through that path carry the value ONLY in the top-level
// column, leaving `ResourceAttributes[<label>]` empty. A matcher
// lowering that reads from the map alone misses every such row.
//
// Task #240 widened the fallback from `service_name` only (initial #217
// fix) to the full top-level scalar set: `{SeverityText="DEBUG"}` and
// the matcher-path twins on the other 8 columns were silently returning
// zero rows because their values lived in the top-level columns while
// the matcher consulted the empty ResourceAttributes map. The
// group-by path (`levelAwareGroupKey`) had already routed all 9 columns
// via [topLevelLogColumnFor] when #218 was fixed; this helper now
// delegates to the same table so the two parse paths can't drift again.
//
// Custom-schema users who clear the corresponding schema.Logs field
// (e.g. `ServiceNameColumn=""`) opt out: the helper returns "" so the
// lowering stays map-only.
func resourceFallbackColumn(s schema.Logs, labelName string) string {
	if col, ok := topLevelLogColumnFor(labelName, s); ok {
		return col
	}
	// Prom/Loki convention spells `service.name` as the OTel-CH
	// `ServiceName` column's stream attribute as `service_name`. The
	// other 8 top-level columns surface under their literal column
	// name (no Prom/Loki underscore alias is in idiomatic use), but
	// `service_name` is the form Grafana panels + the
	// `matcher_self_service` fixture both emit, so this alias stays.
	if labelName == "service_name" {
		return s.ServiceNameColumn
	}
	return ""
}

// resourceAttributeFallbackLHS wraps a ResourceAttributes-lookup chain
// in a coalesce that prefers the dedicated top-level column when it
// carries a non-empty value. The CH idiom is
// `coalesce(nullIf(<col>, ”), <map lookup>)`: `nullIf` rewrites the
// String-default-empty sentinel back to NULL so `coalesce` selects the
// map fallback when the top-level column was unpopulated. The full
// shape lands on the lhs of every match operator (=, !=, =~, !~) so the
// matcher's logical contract holds regardless of which storage shape
// the row used — both presence and ABSENCE of `service.name=cerberus`
// resolve correctly when the producer wrote it to either side.
func resourceAttributeFallbackLHS(topCol string, mapLookup chplan.Expr, numeric bool) chplan.Expr {
	var col chplan.Expr = &chplan.ColumnRef{Name: topCol}
	// unset is the value that means "this row did not carry the label",
	// i.e. the one the coalesce falls THROUGH to the map on.
	unset := ""
	if numeric {
		// Every Loki label value is a string and the matcher compares
		// against one, so a numeric top-level column is rendered before
		// it is compared or NULLed out — see
		// [topLevelLogColumnIsNumeric] for why only those two columns
		// are wrapped.
		//
		// Their "unset" is the numeric zero, not the empty string: both
		// are UInt8 columns the OTel-CH exporter always writes, and the
		// value it writes for an absent field is 0 — which is also what
		// OTel itself calls unset (SEVERITY_NUMBER_UNSPECIFIED, and no
		// trace flags). Rendering that as `"0"` and treating it as a
		// present value would make the map fallback unreachable for
		// every row ingested without the field.
		col = &chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{col}}
		unset = numericTopLevelColumnUnset
	}
	return &chplan.FuncCall{
		Fn: chplan.FnCoalesce,
		Args: []chplan.Expr{
			&chplan.FuncCall{
				Fn:   chplan.FnNullIf,
				Args: []chplan.Expr{col, &chplan.LitString{V: unset}},
			},
			mapLookup,
		},
	}
}

// numericTopLevelColumnUnset is the rendered form of the value a numeric
// top-level OTel-CH column carries when the field was never set. See
// [resourceAttributeFallbackLHS].
const numericTopLevelColumnUnset = "0"

func matchOp(t labels.MatchType) chplan.BinaryOp {
	switch t {
	case labels.MatchEqual:
		return chplan.OpEq
	case labels.MatchNotEqual:
		return chplan.OpNe
	case labels.MatchRegexp:
		return chplan.OpMatch
	case labels.MatchNotRegexp:
		return chplan.OpNotMatch
	}
	return chplan.OpEq
}

// andFoldTimeWindow AND-folds a `<TimestampColumn> >= start AND
// <TimestampColumn> {<|<=} end` predicate onto pred when the lowering
// context carries a non-zero window. The bounds render as the canonical
// [chplan.TimeLiteral], a DateTime64(9) like the Timestamp column, so the
// comparison needs no implicit conversion. Mirror of the prom-side anchor
// rendering in internal/promql/modifiers.go::anchorBaseExpr.
//
// The upper bound is STRICT for a log-line query and inclusive for a
// metric one, because reference Loki's two paths differ exactly there —
// see [lowerCtx.logLineWindow] for the upstream sites. A log-line query
// that kept the inclusive bound returned one extra line, the one whose
// timestamp equals `end` — and since a BACKWARD-paging `/query_range`
// client feeds the previous page's last (oldest) timestamp back as the
// next page's `end`, that line is the one it then sees TWICE. (Forward
// paging feeds the last timestamp back as `start`, whose bound is
// inclusive on both paths, so it repeats a line whichever way `end` is
// bounded; the exclusive `end` is what the backward direction needs.)
func andFoldTimeWindow(pred chplan.Expr, s schema.Logs, lc lowerCtx) chplan.Expr {
	if !lc.hasTimeWindow() {
		return pred
	}
	tsCol := &chplan.ColumnRef{Name: s.TimestampColumn}
	lowerBound := &chplan.Binary{
		Op:    chplan.OpGe,
		Left:  tsCol,
		Right: timeLiteralExpr(lc.Start),
	}
	upperOp := chplan.OpLe
	if lc.logLineWindow {
		upperOp = chplan.OpLt
	}
	upperBound := &chplan.Binary{
		Op:    upperOp,
		Left:  tsCol,
		Right: timeLiteralExpr(lc.End),
	}
	window := &chplan.Binary{Op: chplan.OpAnd, Left: lowerBound, Right: upperBound}
	if pred == nil {
		return window
	}
	return &chplan.Binary{Op: chplan.OpAnd, Left: pred, Right: window}
}

// timeLiteralExpr renders an absolute timestamp as the canonical
// [chplan.TimeLiteral], the same literal prom's anchorBaseExpr emits.
func timeLiteralExpr(t time.Time) chplan.Expr {
	return chplan.TimeLiteral(t)
}
