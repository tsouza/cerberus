// Package chsql emits ClickHouse SQL from a chplan.Node tree.
//
// Emit produces a parameterized SQL string with `?` placeholders plus a
// matching args slice; the caller (api/chclient) passes both to the
// ClickHouse driver. Every node type is emitted as a self-contained SELECT
// statement and children are inlined as subqueries; PR6's optimizer is
// expected to collapse trivial single-row subqueries.
//
// Emit always renders one plan into one CH statement. The default route A
// executes exactly that statement per request. The sharded-pushdown solver
// (internal/solver, docs/solver.md) does not change this: for
// the narrow memory-unbounded anchor-fan-out class it re-anchors K deep copies
// of the same optimized plan onto disjoint anchor slices and calls Emit once
// per slice — no new SQL template, just the same per-statement emission run K
// times. The relaxed "one statement per request" invariant lives in
// docs/performance.md.
package chsql

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.opentelemetry.io/otel"

	"github.com/tsouza/cerberus/internal/cerbtrace"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/spansscan"
)

// tracer emits the `emit` pipeline-stage span.
var tracer = otel.Tracer("github.com/tsouza/cerberus/internal/chsql")

// defaultSpansScanTable is the spans table the universal emit-chokepoint guard
// matches against when the emit context carries no explicit spans table —
// PromQL / LogQL emissions and the spec/golden fixtures that never thread
// chsql.WithSpansTable. It is the schema default, so the guard still scans the
// golden lane's literal `otel_traces` SQL and the whole corpus becomes a
// boundedness proof. Non-spans heads never emit this table name, so scoping the
// fallback to it leaves them unaffected.
var defaultSpansScanTable = schema.DefaultOTelTraces().SpansTable

// attributeMapColumns names every label-Map column the three OTel-CH schemas
// expose. It is what chplan.CanonicalizeSeriesIdentityKeys resolves a
// series-identity key against at the emit chokepoint: a key that reads one of
// these raw, without chplan.CanonicalMapFunc, splits one logical series across
// the physical Map key orders the store happens to hold.
//
// The set is built from the schema DEFAULTS rather than threaded per request,
// because the chokepoint has no schema in hand and the fixture lane threads no
// context at all — defaults keep the golden corpus under the gate. A deployment
// that RENAMES an attribute column is covered by its head's lowering, which is
// schema-aware; this gate is the defence-in-depth layer behind it.
var attributeMapColumns = func() chplan.AttributeMapColumns {
	m, l, t := schema.DefaultOTelMetrics(), schema.DefaultOTelLogs(), schema.DefaultOTelTraces()
	return chplan.NewAttributeMapColumns(
		m.AttributesColumn, m.ResourceAttributesColumn, m.ScopeAttributesColumn,
		l.AttributesColumn, l.ResourceAttributesColumn, l.ScopeAttributesColumn,
		t.AttributesColumn, t.ResourceAttributesColumn, t.ScopeAttributesColumn,
	)
}()

// GuardEmittedSQL is the single universal partition-pruning backstop every
// spans-SQL string must pass before it reaches a ClickHouse querier. It scans
// the final SQL text for a physical otel_traces scan sitting in a scope where
// ClickHouse cannot push the request window into the partition pruner — a
// recursive (`WITH RECURSIVE`) arm or a pre-`TraceId IN` `GROUP BY` — yet
// carrying no co-scope `Timestamp` predicate, and returns ErrUnboundedSpansScan
// on any such finding. The matcher only fires when the statement otherwise
// carries a request window, so windowless-by-design plans are left to the
// node-level resource-bound gate.
//
// The per-site requireSpansScanWindow / fromSpansScan guards fire earlier with
// node-level precision, but they are forgettable — a new emitter or a re-routed
// plan can reach the wire without one. Scanning the final string makes a
// windowless recursive / GROUP-BY otel_traces scan impossible to emit
// regardless of which handler, builder, or fixture produced it.
//
// chsql.Emit calls this on its rendered SQL, and so must every other path that
// builds otel_traces SQL outside Emit (EmitMetricsExemplars; the Tempo head's
// guardedQuerier wrapper over the /search/tags + /search/tag/*/values + root
// lookup string queries). The spans table is resolved from ctx
// (chsql.WithSpansTable); when none is threaded — PromQL / LogQL / spec
// fixtures — it falls back to the schema default so the golden lane is still
// scanned. The matcher is a no-op on SQL that contains no otel_traces scan, so
// over-applying it across non-spans heads is safe.
func GuardEmittedSQL(ctx context.Context, sql string) error {
	guardTable := spansTableFromCtx(ctx)
	if guardTable == "" {
		guardTable = defaultSpansScanTable
	}
	if findings := spansscan.UnwindowedSpansScans(sql, guardTable); len(findings) > 0 {
		return fmt.Errorf("%w: %s", ErrUnboundedSpansScan, findings[0].Reason)
	}
	return nil
}

// ErrUnsupported is returned when the emitter encounters a node or
// expression it doesn't know how to render. Test fixtures cover every
// supported case; bumping coverage means extending the switch in
// emitNode/emitExpr.
var ErrUnsupported = errors.New("chsql: unsupported")

// Emit serializes a chplan tree as a ClickHouse SQL statement plus the
// positional argument list to bind. The SQL uses `?` placeholders.
//
// The ctx parameter carries the parent OpenTelemetry span (typically
// the otelhttp request span). Emit wraps the rendering in an `emit`
// pipeline-stage span so a query's flame graph shows how long SQL
// serialization took. The emitted SQL byte length is surfaced as
// `cerberus.sql_length` on the span.
func Emit(ctx context.Context, n chplan.Node) (string, []any, error) {
	sql, args, _, err := EmitCounted(ctx, n)
	return sql, args, err
}

// EmitCounted is Emit plus the number of physical (schema) table references
// the rendered statement contains — see Builder.physicalScans's doc. On a
// multi-data-shard deployment every such reference is a `Distributed`
// wrapper that fans out DataShardCount per-shard statements, so this count
// is the per-request multiplier chclient's DataShardFanoutGate charges for
// one dispatch of the statement (cerberus issue #3128): the engine stamps it
// via chclient.WithDataShardFanoutMultiplier. It bounds the statement's
// CONCURRENT per-shard width (a recursive CTE arm is counted once and
// re-executed sequentially per iteration). Counted at render time, where the
// text is written, because the plan alone cannot know it — one Scan node is
// rendered twice by SearchTraceLimit and three times by rate()'s window
// arms.
func EmitCounted(ctx context.Context, n chplan.Node) (sql string, args []any, physicalScans int, err error) {
	_, span := tracer.Start(ctx, cerbtrace.SpanEmit)
	defer span.End()
	if n == nil {
		err := fmt.Errorf("%w: nil node", ErrUnsupported)
		span.RecordError(err)
		return "", nil, 0, err
	}
	// A statement past the emitted-statement bound renders again in the
	// compact form, then in its form with unpruned folds, and the first
	// within the bound is kept.
	e, err := emitStatement(ctx, n, fullForm)
	for form := compactForm; form <= compactUnprunedForm && (errors.Is(err, ErrEmittedSQLTooLarge) || (err == nil && e.pastBound())); form++ {
		if compact, cerr := emitStatement(ctx, n, form); cerr == nil && !compact.pastBound() {
			e, err = compact, nil
		}
	}
	if err != nil {
		span.RecordError(err)
		return "", nil, 0, err
	}
	sql = e.b.String()
	if err := GuardEmittedSQL(ctx, sql); err != nil {
		span.RecordError(err)
		return "", nil, 0, err
	}
	// Reject a statement ClickHouse would refuse to parse (issue #2733,
	// emit_size_bound.go) with a cerberus error that names the composition,
	// rather than handing the driver a statement past max_query_size and
	// letting a code 62 "failed at position 262145" reach the user. The
	// per-sub-statement check in renderNode has usually fired first for a
	// deeply-composed plan; this is the site that catches a statement whose
	// size is in the assembly rather than in any one of its parts.
	if err := e.requireEmittedSQLBounded(e.rootPlan, sql); err != nil {
		span.RecordError(err)
		return "", nil, 0, err
	}
	// chaosSleepWrap is a no-op in every build except the chaos e2e
	// lane's `chaos_sleep`-tagged image, where it splices a server-side
	// ClickHouse sleep when the request ctx carries one (see
	// chaos_sleep.go / chaos_sleep_stub.go). Production links the stub,
	// so this is the identity transform.
	sql, args = chaosSleepWrap(ctx, sql, e.args)
	span.SetAttributes(cerbtrace.AttrSQLLength.Int(len(sql)))
	return sql, args, e.physicalScans, nil
}

// statementForm is the form emitStatement renders a statement in: in full,
// in the compact form (literal_tables.go), or in the compact form whose
// folds leave out the disjunction of their operands' filters.
type statementForm int

const (
	fullForm statementForm = iota
	compactForm
	compactUnprunedForm
)

// emitStatement renders the statement for n in form.
func emitStatement(ctx context.Context, n chplan.Node, form statementForm) (*emitter, error) {
	// Establish the IR-level scan time bound on any instant windowed-array
	// leaf Scan that lacks one. In production the optimizer's
	// NormalizeScanTimeBound analyzer rule has already done this (so this is
	// a no-op read-only walk); on the test/spec lower→emit lane, which skips
	// the optimizer, this is where the bound is established so the emitted
	// SQL still prunes granules. Single mechanism, derived once in
	// chplan — emitters no longer remember it.
	n = chplan.AttachInstantScanTimeBounds(n)
	// Bound the per-trace subqueries of a TraceQL metrics pipeline (a
	// trace-scoped intrinsic's lookup or membership test, a spanset-aggregate
	// cohort) and its recursive spans scans (a structural closure's arms, the
	// nested-set numbering) by the input span of the RangeWindow wrapped around
	// it. The metrics emitters bound the metrics input only in the SELECT
	// around it, which reaches neither a subquery behind an Expr slot, nor a
	// join's lookup side, nor an arm of a WITH RECURSIVE. No-op for every plan
	// without a RangeWindow over a metrics node.
	n = chplan.BoundMetricsPerTraceSubqueries(n)
	// Enforce the spans-scan resource-bound invariant at the emit chokepoint.
	// spansTableFromCtx is "" for PromQL / metrics matrix emission (no spans
	// table under enforcement), so this is a table-scoped no-op for those
	// heads; for the Tempo plans whose context carries the spans table (root
	// lookup, structure-tab search) it rejects any otel_traces Scan that would
	// reach ClickHouse without partition pruning or a finite trace-id set.
	spansTable := spansTableFromCtx(ctx)
	if err := chplan.RequireSpansScansBounded(spansTable, n); err != nil {
		return nil, err
	}
	// Establish the Map key-order invariant on every series-identity key at the
	// same chokepoint. Each head's lowering already establishes it, so this is
	// an identity rewrite in production; it exists so a plan assembled without
	// crossing a lowering — a hand-built tree, or a refactor that repoints a
	// node past the canonicalising projection — cannot emit SQL that splits one
	// series across two Map key orders.
	n = chplan.CanonicalizeSeriesIdentityKeys(n, attributeMapColumns)
	// Collapse a structure-tab plan's repeated top-N trace-id gates onto one
	// single-evaluation scalar binding hoisted to the outermost statement
	// (#1672). No-op — returns nil, leaves the tree untouched — for every
	// plan that carries no gate at all, which is every PromQL / LogQL plan
	// and every unbounded TraceQL one.
	scope := chplan.BindBoundedTraceScope(n)
	// Pass 1 renders inline and records which sub-statements and scalar
	// subqueries render more than once; only when one does, pass 2
	// re-renders hoisting each of them onto the outermost statement once
	// (emit_shared_subplan.go).
	var mapCastFree map[chplan.Expr]bool
	if schemaStrategiesFromCtx(ctx).CanonicalMapTypeCast {
		mapCastFree = mapTypeCastFree(n)
	}
	var (
		repeated     map[sharedSubplanKey]bool
		hoistScalars map[renderedKey]bool
	)
	for {
		e := newEmitter(ctx)
		e.rootPlan = n
		e.mapCastFree = mapCastFree
		e.shared = newSharedSubplans(repeated, hoistScalars)
		if form != fullForm {
			e.literals = newLiteralTables(n, form == compactUnprunedForm)
		}
		if err := e.emitBound(scope, n); err != nil || repeated != nil {
			return e, err
		}
		hoistScalars = e.shared.repeatedScalars
		if len(hoistScalars) > 0 && mayRunUnderLegacyAnalyzer(n) {
			hoistScalars = map[renderedKey]bool{}
		}
		if len(e.shared.repeated) == 0 && len(hoistScalars) == 0 {
			return e, nil
		}
		repeated = e.shared.repeated
	}
}

// pastBound reports whether the statement e rendered is past its
// emitted-statement bound once its arguments are written in, as the client
// writes them.
func (e *emitter) pastBound() bool {
	return inlinedLength(e.b.Len(), e.args) > e.emittedSQLByteBound()
}

// emitBound renders the plan, hoisting the shared top-N trace-id binding,
// the hoisted shared subplans and the compact form's lists of literals
// (literal_tables.go) onto the outermost statement when there are any.
//
// With none of them, and no argument to keep read, this is exactly emitNode —
// the whole non-TraceQL corpus keeps a byte-identical emission. With the
// binding, the plan
// renders as a subquery under a wrapper that carries it:
//
//	WITH (SELECT groupArray(`TraceId`) FROM (<top-N newest root traces>)) AS _cerberus_trace_scope
//	SELECT * FROM (<plan>)
//
// The wrapper exists because a ClickHouse WITH alias is visible only in the
// statement that declares it and the subqueries nested inside it, while the
// gates that reference the alias sit arbitrarily deep — inside recursive CTE
// arms, union legs and join branches that the per-node emitters assemble
// independently. Declaring it once at the top is the only placement that
// reaches all of them, and a `SELECT * FROM (<plan>)` wrapper is the typed
// way to get there: the alternative — prefixing the rendered string — is the
// raw-SQL composition the emitter forbids.
//
// The wrapper also carries the condition that keeps the scalar arguments that
// can fail read ([emitter.raisingScalarsRead]), where the plan has any.
//
// `SELECT *` forwards the plan's own column names and row shape unchanged,
// and every clause that shapes the result (ORDER BY, LIMIT, LIMIT n BY) stays
// inside the subquery where it already was.
func (e *emitter) emitBound(scope *chplan.BoundedTraceScope, n chplan.Node) error {
	hoisting := e.shared != nil && e.shared.hoist != nil
	if scope == nil && !hoisting && e.literals == nil {
		if err := e.emitNode(n); err != nil {
			return err
		}
		read := e.raisingScalarsRead(n)
		if read == nil {
			return nil
		}
		plan := PreRenderedSQL{SQL: e.b.String(), Args: e.args, PhysicalScans: e.physicalScans}
		e.b.Reset()
		e.args, e.physicalScans = nil, 0
		return e.emitSelect(NewQuery().From(Subquery(plan)).Where(read))
	}
	planFrag, err := e.subqueryFrag(n)
	if err != nil {
		return err
	}
	q := NewQuery()
	// The compact form's lists of literals, which the plan's rendering
	// above has just named, are declared first: a hoisted body may read
	// them too.
	if e.literals != nil {
		e.literals.declare(q)
	}
	if scope != nil {
		q.WithScalar(chplan.BoundedTraceScopeAlias, boundedRootScopeIDsQuery(scope))
	}
	if hoisting {
		e.shared.withSharedSubplans(q)
	}
	if read := e.raisingScalarsRead(n); read != nil {
		q.Where(read)
	}
	return e.emitSelect(q.From(planFrag))
}

// boundedRootScopeIDsQuery is the scalar-CTE body backing
// chplan.BoundedTraceScopeAlias: the top-N trace ids the gates test against,
// collected into one array so the alias binds a value ClickHouse evaluates
// once.
//
// The inner relation is boundedRootScopeFrag — the SAME self-contained top-N
// subquery an unbound gate renders inline and the NestedSetAnnotate numbering
// scope renders for itself. Deriving all three from one function is what keeps
// the numbering scope and the row-source gate on a byte-identical trace set
// even when only one of them is bound; the ranking is total (the `TraceId ASC`
// tie-break), so independent evaluations agree on the N-boundary.
func boundedRootScopeIDsQuery(s *chplan.BoundedTraceScope) *QueryBuilder {
	return NewQuery().
		Select(Call("groupArray", Col(s.TraceIDColumn))).
		From(boundedRootScopeFrag(s))
}

type emitter struct {
	b    strings.Builder
	args []any
	// physicalScans accumulates the physical table references of every
	// statement spliced into b (emitSelect / splice), including those carried
	// by pre-rendered subqueries — see Builder.physicalScans's doc.
	physicalScans int

	// spansTable is the TraceQL spans table under resource-bound enforcement,
	// or "" when none (PromQL / metrics matrix emit). When non-empty, the
	// per-site fromSpansScan helper rejects any FROM <spansTable> rendered
	// without a declared resource bound. It is seeded from the emit context
	// (chsql.Emit) and re-asserted by the whole-trace emitters
	// (emitNestedSetAnnotate / emitStructuralJoin) from the node's own table
	// so the structure-tab synthetic recursive scans are gated even when the
	// caller did not thread WithSpansTable.
	spansTable string

	// ctxSpansTable is the spans table threaded purely from the emit context
	// (chsql.WithSpansTable), captured before the whole-trace emitters
	// (emitStructuralJoin / emitNestedSetAnnotate) overwrite spansTable from
	// the node's own table. It is the genuine "this is a production Tempo
	// request under enforcement" signal: the spec/golden lane never threads
	// WithSpansTable, so ctxSpansTable stays "" there even while spansTable is
	// force-set by the recursive emitters. The request-window fail-closed
	// (requireSpansScanWindow) keys on it so the partition-prune window is
	// required only on the real Tempo path and the golden lane stays
	// byte-identical (no window-bearing fixtures churn).
	ctxSpansTable string

	// deltaPrefixLookbackNS bounds, in nanoseconds, how far before a
	// rate()/increase() window's start instantDeltaPrefixSource /
	// emitWindowedArrayExtrapolatedMatrix's DELTA-temporality prefix
	// reconstruction is allowed to read (see WithDeltaPrefixLookback /
	// deltaPrefixLookbackFromCtx in range_window.go, and
	// config.Config.DeltaPrefixLookback's doc, for the full tradeoff). Seeded
	// from the emit context once here so every delta-prefix emitter reads the
	// same resolved bound without re-deriving it from ctx per call. 0 means
	// "no lower bound" — the explicit-disable value, not "unset" (the caller
	// never threading WithDeltaPrefixLookback resolves to
	// defaultDeltaPrefixLookback via deltaPrefixLookbackFromCtx, not to 0).
	deltaPrefixLookbackNS int64

	// deltaPrefixReadEnabled is the resolved query-path consumption gate
	// for the exact DELTA-prefix aggregate mechanism (cerberus issue
	// #2389; see WithDeltaPrefixReadEnabled / deltaPrefixReadEnabledFromCtx
	// in range_window.go). false — its zero value AND the default when
	// nothing threads WithDeltaPrefixReadEnabled at all — keeps
	// emitWindowedArrayExtrapolated on today's instantDeltaPrefixSource
	// path unconditionally, so a deployment that hasn't opted in (or
	// hasn't threaded the new config through internal/engine at all) sees
	// byte-identical SQL to before this field existed.
	deltaPrefixReadEnabled bool

	// rangeBucketFanoutMaxRows / rangeLWRFanoutMaxRows / rateWindowFanoutMaxRows
	// resolve the three sample-fanout resource bounds this package enforces
	// upstream of a blocking GROUP BY (issue #2667):
	// RangeBucketFanout's collapse (lwr_fanout_bound.go), RangeLWR's collapse
	// (same file), and emitWindowedArrayExtrapolatedMatrix's regroup
	// (rate_window_fanout_bound.go). Each is seeded here, once per Emit
	// call, from its own *FromCtx reader — rangeBucketFanoutMaxRowsFromCtx /
	// rangeLWRFanoutMaxRowsFromCtx / rateWindowFanoutMaxRowsFromCtx — which
	// returns the operator's CERBERUS_CH_*_MAX_ROWS override threaded via
	// internal/engine (WithRangeBucketFanoutMaxRows / WithRangeLWRFanoutMaxRows
	// / WithRateWindowFanoutMaxRows) or, when none was threaded, that bound's
	// own compiled-in, calibrated default constant. Mirrors
	// deltaPrefixLookbackNS's "seed once here, read off e per call site"
	// shape — with one deliberate difference: unlike deltaPrefixLookbackNS,
	// whose Go zero value (0, "no lower bound") is itself a legitimate
	// value, a maxRows of 0 read literally would reject every row outright,
	// which several internal round-trip tests in this package that
	// construct &emitter{} directly — bypassing this seeding entirely, e.g.
	// range_window_fused_chdb_test.go — would otherwise hit. Every call
	// site therefore reads these three fields ONLY through their own
	// rangeBucketFanoutRowBound() / rangeLWRFanoutRowBound() /
	// rateWindowFanoutRowBound() accessor (lwr_fanout_bound.go,
	// rate_window_fanout_bound.go), never directly, so a zero field falls
	// back to the compiled-in default there too.
	rangeBucketFanoutMaxRows int64
	rangeLWRFanoutMaxRows    int64
	rateWindowFanoutMaxRows  int64

	// rangeBucketFanoutFoldCostMaxUnits resolves RangeBucketFanout's collapse
	// OUTPUT fold-cost bound (issue #3468, lwr_fanout_bound.go's
	// rangeBucketFanoutFoldCostUnitsPerGiB) — a second, independent axis from
	// rangeBucketFanoutMaxRows above (that one bounds the PRE-collapse
	// sample fanout). Seeded and read the identical way: once here from
	// rangeBucketFanoutFoldCostMaxUnitsFromCtx — which carries the
	// RESOLVED ceiling, override or derived from the deployment's memory
	// cap — accessed only through rangeBucketFanoutFoldCostBound() so a
	// direct &emitter{} in an internal round-trip test falls back to the
	// 1 GiB calibration rather than reading a literal zero.
	rangeBucketFanoutFoldCostMaxUnits int64

	// rangeBucketGridNativeMaxRows / rangeBucketGridNativeMaxDensityUnits
	// are RangeBucketGridNative's own two resource-bound ceilings (axis1 /
	// axis2), resolved from ctx once here — see
	// rangeBucketGridNativeMaxRowsFromCtx / …MaxDensityUnitsFromCtx and
	// range_bucket_grid_native_bound.go's own "Operator override" doc for
	// why these are ctx-threaded rather than plain package consts.
	rangeBucketGridNativeMaxRows         int64
	rangeBucketGridNativeMaxDensityUnits int64

	// emittedSQLMaxBytes is the ceiling on the bytes of SQL one statement may
	// render to before the emitter refuses it (issue #2733,
	// emit_size_bound.go), seeded here once per Emit call from
	// maxEmittedSQLBytesFromCtx — the operator's
	// CERBERUS_CH_MAX_EMITTED_SQL_BYTES override threaded via internal/engine
	// (WithMaxEmittedSQLBytes) or, when none was threaded, ClickHouse's own
	// max_query_size default. Read only through emittedSQLByteBound(), never
	// directly, for the same zero-value reason the three fanout bounds above
	// document: a direct &emitter{} — which many tests in this package build —
	// leaves it 0, and 0 read literally would reject every statement.
	emittedSQLMaxBytes int64

	// rootPlan is the whole plan this emitter was started on, stamped once by
	// Emit purely so an emitted-SQL-size rejection can name the composition the
	// USER wrote rather than whichever sub-statement happened to cross the
	// ceiling first (see requireEmittedSQLBounded). Nothing reads it on the
	// success path, and an emitter built outside Emit leaves it nil.
	rootPlan chplan.Node

	// strategies is the SchemaStrategies every statement this emitter
	// renders carries. Seeded once per Emit call from the context
	// (WithSchemaStrategies, which internal/engine sets per request) and
	// stamped by emitSelect onto every per-node QueryBuilder before it
	// renders, so a plan composed of many nested Scan/Filter/Aggregate node
	// emits — each building its own Builder — renders under one value
	// throughout. The zero value (an emitter built outside Emit, or a ctx
	// that never carried one) renders for the default schema.
	strategies SchemaStrategies

	// storedStrategies is the SchemaStrategies the emission was seeded
	// with, for the stored columns. emitNode renders each node under the
	// strategies of the scope it reads (scopeStrategies), derived from
	// these, and sets strategies to them for the node's own SELECT.
	storedStrategies SchemaStrategies

	// mapCastFree holds the Map expressions of the plan this emission
	// renders that render without the parsed-Map-type cast under
	// SchemaStrategies.CanonicalMapTypeCast: their value reaches no
	// operator that can spill ([mapTypeCastFree]). nil casts every one.
	mapCastFree map[chplan.Expr]bool

	// cteSeq is a monotonic counter handed out to every emitter that
	// registers a named CTE, so each one gets a unique name: the
	// recursive structural-join closure (`_struct_closure_<n>`) and the
	// `&&` set-op arms (`_setand_{l,r}_<n>`). Nested structural joins
	// (`A << B << C`) embed an inner closure inside the outer closure's
	// recursive arm (via the #77 seed-trace-id pushdown subquery);
	// without unique names CH binds the inner same-named CTE in the
	// outer scope and rejects the outer as "not recursive" (error 49).
	// Nested `&&` (`A && B && C`) has the same shape: the inner set-op
	// renders as a subquery of the outer one, and CH would bind the
	// inner arm CTE in the outer scope. One counter across both
	// emitters keeps every name in a single statement distinct.
	// It is a POINTER so a sub-emitter (sub, below) shares the outer
	// emission's counter rather than restarting at 0: a ScalarSubquery /
	// InSubquery renders its plan through its own emitter, but the SQL it
	// produces is spliced into the SAME statement, where a repeated
	// `_struct_closure_1` is ClickHouse error 49 — the exact collision this
	// counter exists to prevent (cerberus issue #3186). nil is the ordinary
	// zero value; nextCTESeq allocates on first use so an emitter built
	// without newEmitter still hands out unique names within itself.
	cteSeq *int

	// scanTables remembers scanTable's answer for each node it walked, and
	// setOperationRows rowType's for each set operation it read.
	scanTables       map[chplan.Node]string
	setOperationRows map[*chplan.SetOperation]chplan.Schema

	// renderingSpansetChain marks the relational rendering of a chain of
	// spanset operations the fold may render instead, and
	// unfoldableSpansetChains the relations of chains it cannot
	// (emitSpansetOperation).
	renderingSpansetChain   bool
	unfoldableSpansetChains map[chplan.Node]bool

	// shared is the statement's shared-subplan hoisting state
	// (emit_shared_subplan.go), set by EmitCounted and carried by pointer to
	// every sub-emitter, since their text lands in the same statement. nil —
	// every emitter built outside EmitCounted — renders every node inline.
	shared *sharedSubplans

	// localRefs maps a stand-in plan node a statement declares the relation
	// of itself (a complemented ChosenTraces' candidate ids) to the reference
	// renderNode renders in its place.
	localRefs map[chplan.Node]sharedSubplanRef

	// literals, set by EmitCounted for a statement past the
	// emitted-statement bound and carried by pointer to every sub-emitter,
	// holds the lists of literals the statement's compact form reads
	// (literal_tables.go); nil renders the full form.
	literals *literalTables

	// inRightOperand is set, and carried to every sub-emitter, while the plan
	// rendered is under a vector join's right operand
	// (emitter.rightOperand).
	inRightOperand bool
}

// newEmitter seeds an emitter from the emit context: the spans table under
// resource-bound enforcement, the delta-prefix lookback and read gate, the
// three sample-fanout ceilings, RangeBucketGridNative's two, the emitted-SQL
// byte ceiling, and the resolved attribute-map strategies.
//
// It is the ONLY constructor any production emission path uses. Four sites
// used to build a bare `&emitter{}` instead — exprScalarSubquery,
// exprInSubquery, EmitMetricsExemplars and EmitCompareRootLeg — and each
// therefore discarded every one of those bounds: a rate() over a DELTA
// counter inside scalar(...) read the metric's whole retention because a
// zero deltaPrefixLookbackNS is the explicit "no lower bound" opt-out, a
// JSON-typed attribute column rendered Map syntax and failed at query time,
// and the operator's CERBERUS_CH_* overrides did not apply (cerberus issue
// #3186).
//
// rootPlan is NOT seeded here: it is the whole plan a top-level Emit was
// started on, stamped by that caller so an emitted-SQL-size rejection can
// name the composition the USER wrote. A sub-emitter has no such plan of its
// own and leaves it nil, exactly as before.
func newEmitter(ctx context.Context) *emitter {
	spansTable := spansTableFromCtx(ctx)
	strategies := schemaStrategiesFromCtx(ctx)
	return &emitter{
		spansTable:             spansTable,
		ctxSpansTable:          spansTable,
		deltaPrefixLookbackNS:  deltaPrefixLookbackFromCtx(ctx).Nanoseconds(),
		deltaPrefixReadEnabled: deltaPrefixReadEnabledFromCtx(ctx),

		rangeBucketFanoutMaxRows:          rangeBucketFanoutMaxRowsFromCtx(ctx),
		rangeLWRFanoutMaxRows:             rangeLWRFanoutMaxRowsFromCtx(ctx),
		rateWindowFanoutMaxRows:           rateWindowFanoutMaxRowsFromCtx(ctx),
		rangeBucketFanoutFoldCostMaxUnits: rangeBucketFanoutFoldCostMaxUnitsFromCtx(ctx),

		rangeBucketGridNativeMaxRows:         rangeBucketGridNativeMaxRowsFromCtx(ctx),
		rangeBucketGridNativeMaxDensityUnits: rangeBucketGridNativeMaxDensityUnitsFromCtx(ctx),

		emittedSQLMaxBytes: maxEmittedSQLBytesFromCtx(ctx),
		strategies:         strategies,
		storedStrategies:   strategies,
		cteSeq:             new(int),
	}
}

// nextCTESeq returns the next unique CTE sequence number, advancing the
// counter.
func (e *emitter) nextCTESeq() int {
	if e.cteSeq == nil {
		e.cteSeq = new(int)
	}
	*e.cteSeq++
	return *e.cteSeq
}

// sub returns a fresh emitter for a plan subtree that renders into its own
// buffer but belongs to THIS emission: it carries every ctx-seeded bound and
// strategy over and SHARES the CTE-name counter, so names stay unique across
// the whole statement the two halves are spliced into.
//
// rootPlan is deliberately not carried: it names the composition the user
// wrote for an emitted-SQL-size rejection, and a subtree is not that
// composition.
func (e *emitter) sub() *emitter {
	if e.cteSeq == nil {
		e.cteSeq = new(int)
	}
	return &emitter{
		spansTable:             e.spansTable,
		ctxSpansTable:          e.ctxSpansTable,
		deltaPrefixLookbackNS:  e.deltaPrefixLookbackNS,
		deltaPrefixReadEnabled: e.deltaPrefixReadEnabled,

		rangeBucketFanoutMaxRows:          e.rangeBucketFanoutMaxRows,
		rangeLWRFanoutMaxRows:             e.rangeLWRFanoutMaxRows,
		rateWindowFanoutMaxRows:           e.rateWindowFanoutMaxRows,
		rangeBucketFanoutFoldCostMaxUnits: e.rangeBucketFanoutFoldCostMaxUnits,

		rangeBucketGridNativeMaxRows:         e.rangeBucketGridNativeMaxRows,
		rangeBucketGridNativeMaxDensityUnits: e.rangeBucketGridNativeMaxDensityUnits,

		emittedSQLMaxBytes: e.emittedSQLMaxBytes,
		strategies:         e.strategies,
		storedStrategies:   e.storedStrategies,
		mapCastFree:        e.mapCastFree,
		cteSeq:             e.cteSeq,
		shared:             e.shared,
		localRefs:          e.localRefs,
		literals:           e.literals,
		inRightOperand:     e.inRightOperand,
	}
}

// emitNode writes a `SELECT ...` statement for n into e.b, under the
// strategies of the scope n reads (scopeStrategies).
func (e *emitter) emitNode(n chplan.Node) error {
	enclosing := e.strategies
	e.strategies = e.scopeStrategies(n)
	defer func() { e.strategies = enclosing }()
	return e.emitNodeInScope(n)
}

// emitNodeInScope is emitNode's dispatch, run under n's scope strategies.
func (e *emitter) emitNodeInScope(n chplan.Node) error {
	switch v := n.(type) {
	case *chplan.Scan:
		return e.emitScan(v)
	case *chplan.OneRow:
		return e.emitOneRow(v)
	case *chplan.StepGrid:
		return e.emitStepGrid(v)
	case *chplan.Filter:
		return e.emitFilter(v)
	case *chplan.Project:
		return e.emitProject(v)
	case *chplan.Aggregate:
		return e.emitAggregate(v)
	case *chplan.Limit:
		return e.emitLimit(v)
	case *chplan.OrderBy:
		return e.emitOrderBy(v)
	case *chplan.TopK:
		return e.emitTopK(v)
	case *chplan.VectorJoin:
		return e.emitVectorJoin(v)
	case *chplan.HistogramVectorJoin:
		return e.emitHistogramVectorJoin(v)
	case *chplan.HistogramFloatVectorJoin:
		return e.emitHistogramFloatVectorJoin(v)
	case *chplan.MixedVectorJoin:
		return e.emitMixedVectorJoin(v)
	case *chplan.VectorSetOp:
		return e.emitVectorSetOp(v)
	case *chplan.NaryVectorSetOp:
		return e.emitNaryVectorSetOp(v)
	case *chplan.InfoJoin:
		return e.emitInfoJoin(v)
	case *chplan.StructuralJoin:
		return e.emitSpansetOperation(v, func() error { return e.emitStructuralJoin(v) })
	case *chplan.NestedSetAnnotate:
		return e.emitNestedSetAnnotate(v)
	case *chplan.TraceLookupFilter:
		return e.emitTraceLookupFilter(v)
	case *chplan.SearchTraceLimit:
		return e.emitSearchTraceLimit(v)
	case *chplan.ChosenTraces:
		return e.emitChosenTraces(v)
	case *chplan.CrossJoin:
		return e.emitCrossJoin(v)
	case *chplan.SetOperation:
		return e.emitSpansetOperation(v, func() error { return e.emitSetOperation(v) })
	case *chplan.UnionAll:
		return e.emitUnionAll(v)
	default:
		if handled, err := e.emitMetricNode(n); handled {
			return err
		}
		return fmt.Errorf("%w: node %T", ErrUnsupported, n)
	}
}

// emitMetricNode dispatches the metric / range-window / histogram node
// family — the analytical nodes the PromQL & TraceQL metrics pipelines
// produce. Split out of emitNode so that switch stays under the cyclop
// complexity budget as new relational nodes are added; returns handled=false
// for any node it doesn't own so emitNode falls through to ErrUnsupported.
func (e *emitter) emitMetricNode(n chplan.Node) (bool, error) {
	switch v := n.(type) {
	case *chplan.MetricsAggregate:
		return true, e.emitMetricsAggregate(v)
	case *chplan.MetricsSecondStage:
		return true, e.emitMetricsSecondStage(v)
	case *chplan.MetricsHistogramOverTime:
		return true, e.emitMetricsHistogramOverTime(v)
	case *chplan.MetricsCompare:
		return true, e.emitMetricsCompare(v)
	case *chplan.RangeWindow:
		return true, e.emitRangeWindow(v)
	case *chplan.RangeWindowGridNative:
		return true, e.emitRangeWindowGridNative(v)
	case *chplan.RangeWindowGridNativeVectorAgg:
		return true, e.emitRangeWindowGridNativeVectorAgg(v)
	case *chplan.RangeWindowGridNativeInstant:
		return true, e.emitRangeWindowGridNativeInstant(v)
	case *chplan.RangeLWR:
		return true, e.emitRangeLWR(v)
	case *chplan.RangeWindowStaleResample:
		return true, e.emitRangeWindowStaleResample(v)
	case *chplan.RangeBucketFanout:
		return true, e.emitRangeBucketFanout(v)
	case *chplan.RangeBucketGridNative:
		return true, e.emitRangeBucketGridNative(v)
	case *chplan.AbsentOverTime:
		return true, e.emitAbsentOverTime(v)
	case *chplan.HistogramQuantile:
		return true, e.emitHistogramQuantile(v)
	case *chplan.HistogramQuantileNative:
		return true, e.emitHistogramQuantileNative(v)
	case *chplan.HistogramQuantiles:
		return true, e.emitHistogramQuantiles(v)
	case *chplan.HistogramQuantilesNative:
		return true, e.emitHistogramQuantilesNative(v)
	case *chplan.HistogramProjection:
		return true, e.emitHistogramProjection(v)
	}
	return false, nil
}

// emitSubquery wraps emitNode(n) in parentheses, used wherever a node feeds
// a parent SELECT's FROM clause.
func (e *emitter) emitSubquery(n chplan.Node) error {
	e.b.WriteByte('(')
	if err := e.emitNode(n); err != nil {
		return err
	}
	e.b.WriteByte(')')
	return nil
}

// subEmitter returns the emitter a chplan.ScalarSubquery / chplan.InSubquery
// embedded in this Builder renders its plan subtree through: a sub-emitter of
// the emission this Builder belongs to, so the subtree inherits its
// ctx-seeded bounds and strategies and shares its CTE-name counter.
//
// A free-standing Builder — an ad-hoc query composed outside any emitter, or
// a test — has no emission to inherit from and gets a bare emitter, which is
// exactly what every such site got before this existed.
func (b *Builder) subEmitter() *emitter {
	if b.env != nil {
		return b.env.sub()
	}
	return &emitter{}
}
