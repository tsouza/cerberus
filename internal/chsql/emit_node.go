package chsql

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
)

// renderNode renders n as a statement of its own — the same SQL emitNode
// writes, paired with exactly the args that text binds, in the order it
// binds them. The render happens against an isolated buffer + arg slice so
// the pair is self-contained and any chplan error surfaces synchronously,
// before the result is spliced anywhere.
//
// It is the single place that isolated-render dance lives. subqueryFrag
// below wraps the pair in parens for splicing into an enclosing statement,
// and compareRootLeg (metrics_compare.go) hands the same pair to
// EmitCompareRootLeg, which returns it to a caller that runs the relation
// standalone. Both renderings come from this one function, so a sub-relation
// rendered on its own is byte-identical to the one the enclosing statement
// embeds.
//
// The returned physicalScans is how many physical table references the
// rendered text contains (Builder.physicalScans's doc). It is NOT added to
// the emitter's own running count here: the caller wraps the text in a
// PreRenderedSQL carrying it, and the count lands on whichever Builder that
// text is spliced into, once per splice — so a sub-statement embedded twice
// is counted twice, matching what ClickHouse executes.
func (e *emitter) renderNode(n chplan.Node) (sql string, args []any, physicalScans int, err error) {
	if ref, ok := e.localRefs[n]; ok {
		sql, args, err = sharedSubplanRefSQL(ref.name)
		return sql, args, ref.physicalScans, err
	}
	if sql, args, physicalScans, handled, err := e.renderShared(n); handled {
		return sql, args, physicalScans, err
	}
	return e.renderInline(n)
}

// renderInline is renderNode without shared-subplan hoisting
// (emit_shared_subplan.go): n's own statement text, always.
func (e *emitter) renderInline(n chplan.Node) (sql string, args []any, physicalScans int, err error) {
	saveB, saveArgs, saveScans := e.b, e.args, e.physicalScans
	e.b = strings.Builder{}
	e.args = nil
	e.physicalScans = 0
	err = e.emitNode(n)
	sql, args, physicalScans = e.b.String(), e.args, e.physicalScans
	e.b = saveB
	e.args = saveArgs
	e.physicalScans = saveScans
	if err != nil {
		return "", nil, 0, err
	}
	// The enclosing statement embeds this text verbatim, so a sub-statement
	// already past the emitted-SQL byte bound proves the whole statement is
	// past it too. Checking here rather than only on the finished statement is
	// what keeps rejecting a deeply-composed plan cheap — see
	// emit_size_bound.go's "The two call sites".
	if err := e.requireEmittedSQLBounded(n, sql); err != nil {
		return "", nil, 0, err
	}
	return sql, args, physicalScans, nil
}

// subqueryFrag returns a Frag that renders n as a parenthesised
// subquery into the receiving Builder. Used to plug a child plan into
// QueryBuilder.From without flattening to a string: the args bound
// by the recursive emit walk land in the receiving Builder's args
// slice at the position the Frag is written.
//
// The child is pre-rendered (renderNode) so a chplan error surfaces here
// rather than at splice time, and the captured (sql, args) pair replays
// cheaply on each Frag invocation via the PreRenderedSQL adapter.
func (e *emitter) subqueryFrag(n chplan.Node) (Frag, error) {
	sql, args, scans, err := e.renderNode(n)
	if err != nil {
		return nil, err
	}
	return Subquery(PreRenderedSQL{SQL: sql, Args: args, PhysicalScans: scans}), nil
}

// emitSelect runs the assembled QueryBuilder and splices its rendered
// SQL + args into the emitter's output. Centralises the splice
// boilerplate so the per-node emitters stay focused on slot assembly.
//
// sb's SchemaStrategies are stamped from e.strategies before rendering,
// unconditionally: every per-node emitter builds its OWN fresh
// QueryBuilder and this is the one chokepoint every one of them funnels
// through to render it, so this single line is what makes the emitter's
// resolved strategies (seeded once from ctx by Emit) reach every
// Scan/Filter/Aggregate/... node's attribute-map and metrics timestamp
// rendering without each per-node emitter function having to know this
// mechanism exists.
//
// Returns sb's sticky first-error (see Builder.err, #1449) instead of
// silently dropping it — callers propagate it via `return e.emitSelect(sb)`
// rather than the old pre-flight-render-then-discard-and-render-again
// pattern.
func (e *emitter) emitSelect(sb *QueryBuilder) error {
	sb.WithSchemaStrategies(e.strategies)
	sb.env = e
	sql, args, err := sb.subquerySQL()
	if err != nil {
		return err
	}
	e.b.WriteString(sql)
	e.args = append(e.args, args...)
	e.physicalScans += sb.physicalScans()
	return nil
}

// splice drains b's accumulated SQL + args into the emitter. Retained
// for the emitters in vector_join.go / structural_join.go that still
// compose SQL fragments through a free-standing *Builder before
// flushing to the shared emitter state. Returns b's sticky first-error
// (see Builder.err, #1449).
func (e *emitter) splice(b *Builder) error {
	sql, args, err := b.Build()
	if err != nil {
		return err
	}
	e.b.WriteString(sql)
	e.args = append(e.args, args...)
	e.physicalScans += b.physicalScans
	return nil
}

func (e *emitter) emitScan(s *chplan.Scan) error {
	sb, err := scanQuery(s)
	if err != nil {
		return err
	}
	return e.emitSelect(sb)
}

// scanQuery assembles the bare `SELECT [cols] FROM <table>` QueryBuilder
// for a predicate-less Scan, returned unrendered so a caller can hang
// further slots off it — the unfiltered-arm case of the `&&` single-pass
// gate (set_op.go), where every arm matches every span and there is no
// disjunction to restrict the scan by.
func scanQuery(s *chplan.Scan) (*QueryBuilder, error) {
	if err := validateScanShape(s); err != nil {
		return nil, err
	}
	from, err := scanSourceFrag(s)
	if err != nil {
		return nil, err
	}
	sb := NewQuery().From(from)
	// An empty Columns slice appends nothing to the SELECT list, which
	// the QueryBuilder renders as the bare `SELECT *` — matching the
	// pre-builder emitter's behaviour for a column-less Scan. No
	// length guard is needed: Select(...) is a no-op on an empty slice.
	cols := make([]Frag, 0, len(s.Columns))
	for _, c := range s.Columns {
		cols = append(cols, Col(c))
	}
	sb.Select(cols...)
	return sb, nil
}

// validateScanShape enforces the mutual exclusion between Scan.Table and
// Scan.UnionTables. Both empty is also rejected — the emitter has no
// table to read from.
func validateScanShape(s *chplan.Scan) error {
	if s.Table == "" && len(s.UnionTables) == 0 {
		return fmt.Errorf("chsql: Scan has neither Table nor UnionTables set")
	}
	if s.Table != "" && len(s.UnionTables) > 0 {
		return fmt.Errorf("chsql: Scan has both Table=%q and UnionTables=%v set; pick one", s.Table, s.UnionTables)
	}
	return nil
}

// emitOneRow renders `SELECT 1` — a no-FROM SELECT that ClickHouse
// evaluates to a single literal row. Used by chplan.Project over
// chplan.OneRow to materialise PromQL `time()` / `vector(scalar)` /
// folded scalar-only binops as a synthetic 1-row vector.
//
// The literal `1` is emitted via InlineLit (no `?` placeholder) because
// it is part of the query shape — the row's value never reaches the
// caller; the surrounding Project replaces it with the per-call
// expressions for MetricName / Attributes / TimeUnix / Value.
func (e *emitter) emitOneRow(_ *chplan.OneRow) error {
	sb := NewQuery().Select(InlineLit(int64(1)))
	return e.emitSelect(sb)
}

// emitStepGrid renders a single-column SELECT that fans out one row
// per Prom query_range step in `[Start, End]` spaced by Step:
//
//	SELECT arrayJoin(arrayMap(i -> parseDateTime64BestEffort('<start>Z', 9) + toIntervalNanosecond(i * <step_ns>), range(0, <N>))) AS anchor_ts
//
// where N = (End-Start)/Step + 1 (end-inclusive). The output column is
// named `anchor_ts` — the PromQL no-driving-vector lowerings
// (`time()`, `vector(N)`, zero-arg date fns, `absent(...)`) consume
// it through the surrounding Project's TimeUnix projection so each
// emitted Sample lands at the right step bucket.
//
// The step / numAnchors / start time are emitted as inline SQL
// literals (no `?` placeholders) for the same reason the surrounding
// matrix RangeWindow fan-out does: they are part of the query shape,
// CH cannot prune sort keys against parameter-bound bounds, and the
// driver round-trip is one less round trip when the literal is in
// the SQL stream.
//
// When Step <= 0 this is a degenerate "single-anchor" StepGrid (the
// instant query path) — emit a single-row SELECT carrying Start as
// the anchor_ts. This shape is unreachable from the standard PromQL
// lowering (the lowering picks OneRow in that case) but keeps the
// emitter total.
func (e *emitter) emitStepGrid(g *chplan.StepGrid) error {
	if g.Step <= 0 {
		// Degenerate single-anchor StepGrid — emit a one-row SELECT
		// carrying the Start time as anchor_ts so callers reading
		// `anchor_ts` get a usable column reference in either mode.
		sb := NewQuery().Select(As(func(b *Builder) {
			b.DateTime64Lit(g.Start)
		}, RangeWindowAnchorAlias))
		return e.emitSelect(sb)
	}
	stepNS := g.Step.Nanoseconds()
	// End-inclusive anchor count: anchors at Start, Start+Step, …
	// up to and including End. Matches Prom's range-query step grid
	// (the upstream evaluator emits (end-start)/step + 1 samples per
	// series in the canonical case).
	numAnchors := max(chplan.GridAnchors(g.Start, g.End, g.Step), 1)
	start := g.Start
	// Forward step grid: anchorBase_i = <start> + i * step, in the grid's
	// arithmetic ([anchorGrid.ahead]), fanned out via
	// arrayJoin(arrayMap(i -> …, range(0, N))).
	startFrag := func(b *Builder) { b.DateTime64Lit(start) }
	gridBody := newAnchorGrid(stepNS, 0, numAnchors).ahead(startFrag, BareIdent("i"))
	sb := NewQuery().Select(As(
		Call(
			"arrayJoin",
			Call(
				"arrayMap",
				Lambda1("i", gridBody),
				Call("range", InlineLit(int64(0)), InlineLit(numAnchors)),
			),
		),
		RangeWindowAnchorAlias,
	))
	return e.emitSelect(sb)
}

// emitUnionAll renders an N-way UNION ALL of the per-arm subtrees.
// Every arm renders via subqueryFrag so the per-arm SELECT lands inside
// parentheses (matching ClickHouse's `(SELECT …) UNION ALL (SELECT …)`
// shape), with arg-binding positions preserved across the union by the
// recursive subquery emit. The arms are emitted in stable left-to-right
// order so the byte-stream matches the chplan IR snapshot's ordering.
//
// Zero arms is a programmer error (the lowering should never produce a
// UnionAll with no inputs); a single arm renders as just that arm's
// parenthesised subquery — the `UNION ALL` keyword is omitted because
// CH parses a bare `(SELECT …)` as a valid SELECT statement (matches
// chsql.UnionAll's Frag-level behaviour for the same shape).
//
// Used by the PromQL classic-histogram companion-suffix routing
// (internal/promql/lower.go) to fan a `_count` / `_sum` selector
// across the histogram + sum tables when both physical layouts may
// hold matching rows. See chplan.UnionAll for the structural contract.
func (e *emitter) emitUnionAll(u *chplan.UnionAll) error {
	if len(u.Inputs) == 0 {
		return fmt.Errorf("%w: UnionAll has no inputs", ErrUnsupported)
	}
	if u.SeriesKey != nil {
		frame, err := e.unionFrame(u)
		if err != nil {
			return err
		}
		return e.emitKeyedFrame(frame, u.SeriesKey, unkeyedColumns(u.RowType()))
	}
	arms := make([]Frag, len(u.Inputs))
	for i, in := range u.Inputs {
		f, err := e.subqueryFrag(in)
		if err != nil {
			return err
		}
		arms[i] = f
	}
	b := NewBuilder()
	b.env = e
	UnionAll(arms...)(b)
	return e.splice(b)
}

// emitCrossJoin renders an unconditional Cartesian product as
// `SELECT * FROM (<Left>) AS L CROSS JOIN (<Right>) AS R`. Both
// subqueries get bare-uppercase aliases so CH 24.x's
// `joined_subquery_requires_alias = 1` invariant is satisfied without
// requiring callers to know the column-collision shape. Output rows
// expose the union of both sides' columns; callers that need to
// project a subset wrap the CrossJoin in a Project (or rely on the
// surrounding Filter/Project to read the columns by name).
//
// This is the broadcast primitive for the PromQL head: a `StepGrid`
// on the left contributes the single `anchor_ts` column, and the right
// side contributes a per-series shape evaluated once. The range-mode
// `absent(...)` lowering uses it to fan an inner count-check across the
// grid — the Aggregate emits `_cerb_n`, the outer Filter reads both by
// bare name (no collision), so the L/R aliases are inert beyond
// satisfying the parser invariant.
func (e *emitter) emitCrossJoin(j *chplan.CrossJoin) error {
	leftSub, err := e.subqueryFrag(j.Left)
	if err != nil {
		return err
	}
	rightSub, err := e.subqueryFrag(j.Right)
	if err != nil {
		return err
	}
	sb := NewQuery().From(aliasedFrag(leftSub, "L")).
		Join(CrossJoin, aliasedFrag(rightSub, "R"), nil)
	return e.emitSelect(sb)
}

// scanTableFrag returns the Frag that renders the Scan's table reference.
// When Database is empty (the common case) it's just the bare backtick-
// quoted table name; when Database is non-empty (synthetic single-row
// sources like `system.one`) it emits the qualified `<db>`.`<tbl>` shape
// so CH resolves the system database directly.
//
// When UnionTables is non-empty (the OTel-hostmetrics / sqlquery fallback
// the PromQL matcher path uses for unsuffixed names), the table reference
// renders as a `merge(currentDatabase(), '<regex>')` table function call.
// CH's `merge()` reads the union of all tables in the named database
// whose name matches the regex, projecting only the columns common to
// every member — the gauge / sum / histogram tables share the metric-row
// quadruple (MetricName, Attributes, TimeUnix, Value) plus all the
// envelope columns (Resource* / Scope* / ServiceName / StartTimeUnix /
// Flags / Exemplars), so the union covers everything the downstream
// LWR / RangeWindow / projection wrappers reference. The Sum-only
// columns (AggregationTemporality, IsMonotonic) drop out of the merged
// view; no metric-row consumer reads them, so the narrow is safe.
//
// The merge() call gets per-arm PREWHERE granule pruning automatically:
// CH translates a top-level predicate into the underlying tables'
// PREWHERE during the ReadFromMerge planning step (verified via
// `EXPLAIN`). The emitter therefore doesn't have to manually fan
// PREWHERE per arm — the legacy emitFilterScan path drives the single
// PREWHERE on the outer SELECT and CH does the rest.
//
// Every physical table reference is counted on the receiving Builder
// (countPhysicalScans — Builder.physicalScans's doc): one per plain table,
// one per member of a `merge()` union (ClickHouse reads each member table,
// and on a multi-data-shard deployment each member is its own Distributed
// wrapper), and none for a database-qualified synthetic source such as
// `system.one`, which is never a Distributed wrapper.
func scanTableFrag(s *chplan.Scan) Frag {
	if len(s.UnionTables) > 0 {
		return countPhysicalScans(len(s.UnionTables), mergeTableFrag(s.Database, s.UnionTables))
	}
	if s.Database != "" {
		return Qual(s.Database, s.Table)
	}
	return physicalTableFrag(s.Table)
}

// scanSourceFrag renders what a Scan reads FROM: its table, or, for a
// time-shifted scan ([chplan.Scan.TimeShiftMillis]), a subquery over it
// that moves the timestamp column by the shift in Int64 nanoseconds,
//
//	(SELECT * REPLACE (fromUnixTimestamp64Nano(toUnixTimestamp64Nano(ts) + N) AS ts)
//	 FROM (SELECT * FROM <table> WHERE toUnixTimestamp64Nano(ts) <= <max - N>))
//
// with `>= <min - N>` for a negative N. The bound keeps exactly the rows
// whose moved timestamp a DateTime64(9) holds; the Int64 sum never
// overflows for them, and ClickHouse, which may compute the moved column
// before it filters, wraps rather than raises for the others.
//
// A scan bounded to stored timestamps ([chplan.Scan.ReadMillis]) reads
//
//	(SELECT * FROM <table> WHERE toUnixTimestamp64Milli(ts) >= <lo> AND toUnixTimestamp64Milli(ts) <= <hi>)
//
// in place of its table, before any shift moves the timestamp.
func scanSourceFrag(s *chplan.Scan) (Frag, error) {
	table := scanTableFrag(s)
	if !scanReadsSubquery(s) {
		return table, nil
	}
	ts, err := (chplan.Schema{Columns: s.Roles}).UniqueNamedRole(chplan.RoleTimestamp)
	if err != nil {
		return nil, fmt.Errorf("chsql: time-shifted or time-bounded scan of %q: %w", s.Table, err)
	}
	if s.ReadMillis != nil {
		stored := ToUnixMillis(Col(ts.Name))
		table = Subquery(NewQuery().From(table).Where(And(Gte(stored, InlineLit(s.ReadMillis.From)), Lte(stored, InlineLit(s.ReadMillis.To)))))
	}
	if s.TimeShiftMillis == 0 {
		return table, nil
	}
	if s.TimeShiftMillis > maxScanTimeShiftMillis || s.TimeShiftMillis < -maxScanTimeShiftMillis {
		return scanSourceMillisFrag(table, ts.Name, s.TimeShiftMillis), nil
	}
	shiftNanos := s.TimeShiftMillis * int64(time.Millisecond)
	raw := ToUnixNanos(Col(ts.Name))
	keep := Lte(raw, InlineLit(int64(math.MaxInt64)-shiftNanos))
	if shiftNanos < 0 {
		keep = Gte(raw, InlineLit(int64(math.MinInt64)-shiftNanos))
	}
	moved := As(Call("fromUnixTimestamp64Nano", Add(raw, InlineLit(shiftNanos))), ts.Name)
	// The bound filters an inner query: ClickHouse resolves a WHERE name
	// to a SELECT alias first, so beside the REPLACE it would read the
	// moved timestamp.
	kept := Subquery(NewQuery().From(table).Where(keep))
	return Subquery(NewQuery().From(kept).Select(StarReplace([]Frag{moved}))), nil
}

// scanReadsSubquery reports whether s reads a subquery over its table
// rather than the table itself ([scanSourceFrag]).
func scanReadsSubquery(s *chplan.Scan) bool {
	return s.TimeShiftMillis != 0 || s.ReadMillis != nil
}

// scanSourceMillisFrag is [scanSourceFrag] for a shift of shiftMillis
// whose nanoseconds Int64 does not hold. It moves the timestamp's Unix
// milliseconds,
//
//	(SELECT * REPLACE (fromUnixTimestamp64Nano((toUnixTimestamp64Milli(ts) + N) * 1000000) AS ts)
//	 FROM (SELECT * FROM <table> WHERE toUnixTimestamp64Milli(ts) <= <max - N>))
//
// so a sample's sub-millisecond fraction drops out, as it does from every
// timestamp Prometheus reads; `>= <min - N>` for a negative N. The bound
// keeps exactly the rows whose moved milliseconds a DateTime64(9) holds.
func scanSourceMillisFrag(table Frag, ts string, shiftMillis int64) Frag {
	raw := ToUnixMillis(Col(ts))
	keep := Lte(raw, InlineLit(maxScanTimeShiftMillis-shiftMillis))
	if shiftMillis < 0 {
		keep = Gte(raw, InlineLit(-maxScanTimeShiftMillis-shiftMillis))
	}
	moved := As(Call("fromUnixTimestamp64Nano", Mul(Paren(Add(raw, InlineLit(shiftMillis))), InlineLit(int64(time.Millisecond)))), ts)
	kept := Subquery(NewQuery().From(table).Where(keep))
	return Subquery(NewQuery().From(kept).Select(StarReplace([]Frag{moved})))
}

// maxScanTimeShiftMillis is the largest scan time shift, in milliseconds,
// whose nanoseconds fit Int64.
const maxScanTimeShiftMillis = math.MaxInt64 / int64(time.Millisecond)

// mergeTableFrag renders the CH `merge(currentDatabase(), '<regex>')`
// table-function call that backs Scan.UnionTables. The database argument
// uses `currentDatabase()` when the Scan's Database is empty so the
// fanout follows whichever database the connection-time setting selected
// (cerberus's clickhouse-go client opens its session against the
// configured CERBERUS_CH_DATABASE — `otel` by default). When the Scan
// explicitly names a Database, that literal is used directly.
//
// The regex anchors at both ends (`^…$`) so the table-name pattern
// matches only the exact members of UnionTables — a stray
// `otel_metrics_gauge_v2` (or whatever) won't accidentally pull into
// the scan. Pipe-separated alternation enumerates the member names,
// each `regexp.QuoteMeta`-escaped against accidental metacharacters
// (the OTel-CH defaults are all plain `[a-z_0-9]+` so escapeing is a
// no-op in practice but the safety net is cheap).
func mergeTableFrag(db string, tables []string) Frag {
	dbArg := "currentDatabase()"
	if db != "" {
		dbArg = "'" + escapeSingleQuotes(db) + "'"
	}
	escaped := make([]string, len(tables))
	for i, t := range tables {
		escaped[i] = regexQuoteMeta(t)
	}
	regex := "^(" + strings.Join(escaped, "|") + ")$"
	// merge(<db>, '<regex>') — a CH table function. dbArg is either the
	// `currentDatabase()` call or a pre-quoted `'<db>'` literal; the regex
	// is single-quoted with SQL-standard `''` doubling (escapeSingleQuotes),
	// not InlineLit's backslash escaping, so both pre-quoted tokens ride
	// `verbatim` (emitter-controlled synthetic literals) inside the typed
	// Call shape.
	regexLit := "'" + escapeSingleQuotes(regex) + "'"
	return Call("merge", verbatim(dbArg), verbatim(regexLit))
}

// escapeSingleQuotes doubles every single-quote in s so it can be
// embedded inside a single-quoted SQL string literal.
func escapeSingleQuotes(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

// regexQuoteMeta returns s with every RE2 regex metacharacter escaped.
// We don't import `regexp` solely for QuoteMeta — the OTel-CH default
// table names are all plain `[a-z_0-9]+`, and the override surface in
// `internal/schema/otel.go` is config-driven so a user could in principle
// supply a name with a regex metacharacter. The escape list covers the
// RE2 surface CH's `merge()` regex argument understands.
func regexQuoteMeta(s string) string {
	const meta = `\.+*?()|[]{}^$`
	var out strings.Builder
	out.Grow(len(s))
	for _, r := range s {
		if strings.ContainsRune(meta, r) {
			out.WriteByte('\\')
		}
		out.WriteRune(r)
	}
	return out.String()
}

func (e *emitter) emitFilter(f *chplan.Filter) error {
	// Filter(Scan(table)) is the case the codegen specialises: emit
	// `SELECT * FROM <table> [PREWHERE …] WHERE …` directly. This is
	// the only shape where CH's PREWHERE granule-skipping fires —
	// PREWHERE wrapping a subquery is a syntax error. For every other
	// input shape we fall back to the historical wrapped form.
	if scan, ok := f.Input.(*chplan.Scan); ok {
		return e.emitFilterScan(f, scan)
	}

	sub, err := e.subqueryFrag(f.Input)
	if err != nil {
		return err
	}
	pred := func(b *Builder) { _ = b.Expr(f.Predicate) }
	return e.emitSelect(NewQuery().From(sub).Where(pred))
}

// emitFilterScan renders a Filter directly above a Scan as the fused
// `SELECT [cols] FROM <table> [PREWHERE p1 AND …] WHERE q1 AND …`
// shape — the only context where ClickHouse will apply PREWHERE
// granule pruning. The conjuncts of f.Predicate are flattened, sorted
// by sort-key prefix, then partitioned into PREWHERE / WHERE buckets
// based on the table shape's wide-column metadata.
//
// When scan.Columns is non-empty, the SELECT list mirrors it (and the
// wide-column projection check uses it to decide whether PREWHERE
// promotion is worthwhile). An empty Columns slice renders as
// `SELECT *`, which CH treats as touching every column — PREWHERE
// promotion always activates in that case when the table shape has
// wide columns registered and the statement's strategies do not leave the
// split to the server (SchemaStrategies.PrewhereByServer).
func (e *emitter) emitFilterScan(f *chplan.Filter, scan *chplan.Scan) error {
	sb, err := filterScanQuery(f, scan, e.strategies)
	if err != nil {
		return err
	}
	return e.emitSelect(sb)
}

// filterScanQuery assembles the Filter-directly-above-Scan QueryBuilder
// that emitFilterScan renders, returning it unrendered so a caller that
// needs to hang further slots off the same single-table SELECT can do so
// without losing the PREWHERE split.
//
// The `&&` single-pass trace gate (set_op.go's fusedIntersectQuery) is
// that caller: it drives the arms' disjunction through here so the fused
// scan keeps the same granule-skipping PREWHERE promotion each arm's own
// Filter(Scan) would have received, then adds its QUALIFY window gate.
// Sharing the assembly is what keeps the fast path from silently trading
// four cheap PREWHERE-pruned reads for one unpruned one.
//
// strategies are the statement's: the scanned table's shape is the one they
// carry for its deployed sorting key (tableShapeFor), and PrewhereByServer
// replaces the emitter's split with the server's own, for the fused scan
// exactly as for an arm's Filter(Scan).
func filterScanQuery(f *chplan.Filter, scan *chplan.Scan, strategies SchemaStrategies) (*QueryBuilder, error) {
	if err := validateScanShape(scan); err != nil {
		return nil, err
	}
	// For a UnionTables scan every member table shares the metric-row
	// shape (the metrics tables of one deployment share one sorting key —
	// cerberus provisions every one with (MetricName, Attributes,
	// ServiceName, toUnixTimestamp64Nano(TimeUnix)), a stock exporter every
	// one with its own ServiceName-first key — and carry the same wide
	// columns; see internal/chsql/tableshape.go). Resolving against the
	// first member is correct for shape lookup; the PREWHERE/WHERE split CH
	// then translates uniformly to every arm of the merge() fanout.
	//
	// validateScanShape above admits exactly two states — Table set with no
	// UnionTables, or UnionTables set with no Table — so an empty Table is
	// already proof that UnionTables is non-empty; no second guard.
	shapeKey := scan.Table
	if shapeKey == "" {
		shapeKey = scan.UnionTables[0]
	}
	shape := tableShapeFor(shapeKey, strategies)
	conjuncts := flattenAnd(f.Predicate)
	// A long conjunction keeps each distinct conjunct once, as a long chain
	// rendered whole does (logical_chain.go).
	if len(conjuncts) > maxNestedLogicalOperands {
		conjuncts = distinctExprs(conjuncts, newExprKeys())
	}
	conjuncts = orderedConjuncts(conjuncts, shape)

	var prewhereExprs, whereExprs []chplan.Expr
	// A time-shifted or time-bounded scan reads a subquery, which takes
	// no PREWHERE. Under PrewhereByServer the server's own
	// optimize_move_to_prewhere places the split, which an explicit PREWHERE
	// would switch off.
	if !strategies.PrewhereByServer && !scanReadsSubquery(scan) && projectionTouchesWide(scan.Columns, shape) {
		prewhereExprs, whereExprs = partitionPrewhere(conjuncts, shape)
	} else {
		whereExprs = conjuncts
	}

	from, err := scanSourceFrag(scan)
	if err != nil {
		return nil, err
	}
	sb := NewQuery().From(from)
	// Empty Columns → bare `SELECT *` (Select is a no-op on an empty
	// slice); no length guard needed.
	cols := make([]Frag, 0, len(scan.Columns))
	for _, c := range scan.Columns {
		cols = append(cols, Col(c))
	}
	sb.Select(cols...)

	// Re-assemble each bucket as a single AND-chain Frag so the rendered
	// SQL preserves the existing parenthesisation that emitter.Expr
	// emits for a Binary AND. Emitting one Frag per conjunct via
	// QueryBuilder.Where(...) would change the surface shape from
	// `(a AND b) AND c` to `(a) AND (b) AND (c)` for the legacy
	// fixtures — semantically equivalent but a churning byte diff.
	if len(prewhereExprs) > 0 {
		sb.Prewhere(conjunctionFrag(prewhereExprs))
	}
	if len(whereExprs) > 0 {
		sb.Where(conjunctionFrag(whereExprs))
	}
	return sb, nil
}

// conjunctionFrag returns a Frag that renders exprs joined with " AND ".
// Each expr renders via Builder.Expr, which already wraps a Binary in
// parens; so a list of N exprs renders as `e1 AND e2 AND …` (no extra
// outer parens, mirroring the legacy emitter's Binary{OpAnd} output
// shape). A long list in a statement's compact form joins the parts a long
// AND chain does (Builder.chainParts).
func conjunctionFrag(exprs []chplan.Expr) Frag {
	if len(exprs) == 0 {
		panic("chsql: conjunctionFrag requires at least one conjunct")
	}
	return func(b *Builder) {
		And(b.chainParts(chplan.OpAnd, exprs)...)(b)
	}
}

func (e *emitter) emitProject(p *chplan.Project) error {
	// A select list names every column this Project reads, so it can read
	// a fused row chain, whose columns are a superset of its Input's. Only
	// a Project marked [chplan.Project.OneScopeRows] reads its Input fused.
	var sub Frag
	fused := false
	var err error
	if p.OneScopeRows && len(p.Projections) > 0 {
		if sub, fused, err = e.rowChainFrag(p.Input); err != nil {
			return err
		}
	}
	if !fused {
		if sub, err = e.subqueryFrag(p.Input); err != nil {
			return err
		}
	}
	sb := NewQuery().From(sub)
	// An empty Projections slice leaves the SELECT list empty, which
	// renders as the bare `SELECT *` — no length guard needed.
	for _, pr := range p.Projections {
		expr := pr.Expr
		// A projection with no alias passes its column through unchanged
		// under its own name, for a layer above to read with the same
		// attribute strategy; only a projection that names its output
		// renders a JSON-strategy column as the reconstructed map.
		if pr.Alias == "" {
			sb.Select(func(b *Builder) { _ = b.Expr(expr) })
			continue
		}
		sb.SelectAs(func(b *Builder) { _ = b.Expr(projectedExpr(b, expr)) }, pr.Alias)
	}
	if len(p.Projections) == 0 && len(p.Replacements) > 0 {
		reps := make([]Frag, 0, len(p.Replacements))
		for _, pr := range p.Replacements {
			expr := pr.Expr
			reps = append(reps, As(func(b *Builder) { _ = b.Expr(projectedExpr(b, expr)) }, pr.Alias))
		}
		sb.Select(StarReplace(reps))
	}
	return e.emitSelect(sb)
}

func (e *emitter) emitAggregate(a *chplan.Aggregate) error {
	if len(a.GroupBy) == 0 && len(a.AggFuncs) == 0 {
		return fmt.Errorf("%w: Aggregate with no GroupBy keys and no AggFuncs", ErrUnsupported)
	}
	if a.Having != nil && len(a.GroupBy) == 0 && a.DropEmptyOnNoGroup {
		return fmt.Errorf("%w: Aggregate.Having combined with DropEmptyOnNoGroup", ErrUnsupported)
	}

	// RangeLWR fusion fast path (aggregate_range_lwr_fusion.go, issue
	// #2442): a `sum by (...)`/`count by (...)` aggregation directly over
	// a bare-selector range query's RangeLWR fan-out avoids paying for
	// RangeLWR's own rename-only outer SELECT wrapped in ANOTHER opaque
	// subquery layer (sum), or skips RangeLWR's per-series argMax collapse
	// entirely (count) — see that file's header comment for the
	// correctness argument each shape relies on. Declining (the common
	// case for every other Aggregate shape in the tree) falls through to
	// the unconditionally-correct path below unchanged.
	if lwr, kind := matchRangeLWRFusion(a); kind != rangeLWRFusionNone {
		return e.emitAggregateRangeLWRFused(a, lwr, kind)
	}

	sub, err := e.subqueryFrag(a.Input)
	if err != nil {
		return err
	}

	// Aggregate(GroupBy=[], …) corner case: CH's "1-row-per-aggregate-
	// only-query" semantics emit a single row of zeros even over empty
	// input. PromQL/LogQL spec says an aggregation over the empty set
	// produces no result, so callers flag `DropEmptyOnNoGroup` and the
	// emitter wraps the aggregate with a `count() > 0` guard. TraceQL's
	// `| count() = 0` idiom expects the CH-default 1-row-of-zeros and
	// leaves the flag false.
	if len(a.GroupBy) == 0 && a.DropEmptyOnNoGroup {
		return e.emitAggregateNoGroup(a, sub)
	}

	sb := NewQuery().From(sub)
	for i, g := range a.GroupBy {
		expr := g
		alias := ""
		if i < len(a.GroupByAliases) {
			alias = a.GroupByAliases[i]
		}
		sb.SelectAs(func(b *Builder) { _ = b.Expr(expr) }, alias)
	}
	for _, af := range a.AggFuncs {
		sb.Select(aggFuncFrag(af))
	}

	// GROUP BY mirrors the SELECT-list group-by keys — see [groupKeyFrags]
	// for why an aliased key is named by its alias.
	sb.GroupBy(groupKeyFrags(a.GroupBy, a.GroupByAliases)...)
	if a.Having != nil {
		having := a.Having
		sb.Having(func(b *Builder) { _ = b.Expr(having) })
	}
	return e.emitSelect(sb)
}

// emitAggregateNoGroup renders the `Aggregate(GroupBy=[], …)` shape as
// a count()-guarded two-layer SELECT so empty input produces 0 output
// rows (PromQL/LogQL spec) rather than CH's default 1-row-of-zeros for
// aggregate-only queries.
//
// Shape:
//
//	SELECT <alias_1>, <alias_2>, …
//	FROM (
//	    SELECT <agg_1> AS <alias_1>, …, count() AS _cerb_n
//	    FROM (<input>)
//	) WHERE _cerb_n > 0
//
// When an AggFunc has an empty Alias, a synthetic `_cerb_agg_<i>`
// alias is minted on the inner SELECT and referenced from the outer
// (without emitting AS on the outer projection — equivalent to the
// pre-wrap bare aggregate output column shape). All real chplan
// callsites carry non-empty aliases today; the synthetic-alias branch
// is a forward-compat hedge.
func (e *emitter) emitAggregateNoGroup(a *chplan.Aggregate, sub Frag) error {
	const guardAlias = "_cerb_n"
	inner := NewQuery().From(sub)
	outerCols := make([]Frag, 0, len(a.AggFuncs))
	for i, af := range a.AggFuncs {
		alias := af.Alias
		if alias == "" {
			alias = fmt.Sprintf("_cerb_agg_%d", i)
			af.Alias = alias
		}
		inner.Select(aggFuncFrag(af))
		outerCols = append(outerCols, Col(alias))
	}
	inner.Select(As(Call("count"), guardAlias))

	outer := NewQuery().From(inner.Frag())
	for _, c := range outerCols {
		outer.Select(c)
	}
	outer.Where(Gt(Col(guardAlias), InlineLit(int64(0))))
	return e.emitSelect(outer)
}

// intReturningAggregates names the plan aggregates whose natural CH return
// type is integer. The plain Aggregate
// path projects these into the `Value` column, which the prom/loki
// cursor scans as `*float64`; clickhouse-go/v2 refuses to coerce
// UInt64 → *float64 at Scan time and the call surfaces as a 502
// (`converting UInt64 to *float64 is unsupported`). The matrix path
// has long wrapped each reducer in `toFloat64(...)` (see
// chsql/range_window.go::metricsReducerFrag); aggFuncFrag here is the
// equivalent guard for the instant/aggregate path.
//
// `sum`/`min`/`max`/`avg` over the OTel `Value` column (Float64) stay
// Float64 in CH, so they don't need the wrap. If cerberus ever
// projects `sum(Duration)` (an Int64 column) we'd need to expand this
// set — for the metric tables in use today only the count() family
// breaks the scan.
//
// FnUniqExact is deliberately NOT in this set even though it also
// returns UInt64: histogram_quantile_window.go's windowSampleCountAgg
// already uses `AggFunc{Fn: FnUniqExact}` for an internal
// minSamplesFilter column that is never scanned into
// chclient.Sample.Value, so adding it here would change that unrelated
// call site's emitted SQL as a side effect. aggregate_range_lwr_fusion.go's
// count()-fusion — the one uniqExact use that DOES feed the Value
// column — applies its own toFloat64 wrap locally instead (see
// emitAggregateRangeLWRFusedDistinctCount).
var intReturningAggregates = map[chplan.Fn]bool{
	chplan.FnCount: true,
}

// nanSkippingExtremes maps each NaN-skipping extreme to the ClickHouse
// aggregate it restricts to the group's non-NaN values.
var nanSkippingExtremes = map[chplan.Fn]chplan.Fn{
	chplan.FnMaxSkipNaN: chplan.FnMax,
	chplan.FnMinSkipNaN: chplan.FnMin,
}

// nanSkippingExtremeFrag renders base (max or min) over the group's non-NaN
// values of x, answering NaN when every value is NaN:
//
//	ifNull(maxIfOrNull(x, NOT isNaN(x)), nan)
//
// PromQL's max, min, max_over_time and min_over_time let a NaN sample lose to
// every other sample. ClickHouse's own max and min keep a NaN that arrives
// first on servers before 26.4 and skip it from 26.4 on, so which value the
// plain aggregate answers would depend on the server and on the order it
// reads the group's rows in; the restriction decides it the same way on every
// server. A group always holds at least one row, so the NULL the -OrNull form
// answers means every value was NaN.
func nanSkippingExtremeFrag(base chplan.Fn, x Frag) Frag {
	return func(b *Builder) {
		name, err := resolveAggFuncName(chplan.AggFunc{Fn: base, Combinators: []chplan.AggCombinator{chplan.CombIf, chplan.CombOrNull}})
		if err != nil {
			if b.err == nil {
				b.err = err
			}
			return
		}
		call := func(b *Builder) { b.ParamAgg(name, nil, []func(b *Builder){x, Not(Call("isNaN", x))}) }
		Call("ifNull", call, BareIdent("nan"))(b)
	}
}

// aggFuncFrag returns a Frag rendering `<name>[(<params>)](<args>) [AS <alias>]`
// via Builder.ParamAgg + As. The expression-render errors surface from
// the pre-flight loop in emitAggregate before the Frag ever runs; the
// sealed-Fn resolution cannot be checked that early because aggFuncFrag is
// called from several sites beyond
// emitAggregate's own loop (range_lwr.go, range_window.go, ...), so it
// surfaces a resolution error the same way Builder.Expr does for a
// closure with no error return of its own — first-error-wins on
// Builder.err (see Builder.err's doc comment).
//
// Aggregates whose CH return type is integer (see intReturningAggregates)
// are wrapped in `toFloat64(...)` so the resulting column scans cleanly
// into chclient.Sample.Value (`*float64`).
//
// `any(<JSON-strategy attribute column>)` renders as the picked value
// converted to a Map(String,String) — see renamedJSONAttrMap.
func aggFuncFrag(af chplan.AggFunc) Frag {
	return func(b *Builder) {
		if carried, ok := renamedJSONAttrMap(b, af); ok {
			As(func(b *Builder) { _ = b.Expr(carried) }, af.Alias)(b)
			return
		}
		name, err := resolveAggFuncName(af)
		if err != nil {
			if b.err == nil {
				b.err = err
			}
			return
		}
		mkExpr := func(x chplan.Expr) func(b *Builder) {
			return func(b *Builder) { _ = b.Expr(x) }
		}
		if base, ok := nanSkippingExtremes[af.Fn]; ok {
			if len(af.Args) != 1 || len(af.Params) != 0 || len(af.Combinators) != 0 {
				if b.err == nil {
					b.err = fmt.Errorf("%w: aggregate %q takes exactly one argument and no parameter or combinator", ErrUnsupported, af.Fn)
				}
				return
			}
			As(nanSkippingExtremeFrag(base, mkExpr(af.Args[0])), af.Alias)(b)
			return
		}
		params := make([]func(b *Builder), 0, len(af.Params))
		for _, p := range af.Params {
			params = append(params, mkExpr(p))
		}
		args := make([]func(b *Builder), 0, len(af.Args))
		for _, a := range af.Args {
			args = append(args, mkExpr(a))
		}
		var body Frag = func(b *Builder) { b.ParamAgg(name, params, args) }
		if intReturningAggregates[af.Fn] {
			body = Call("toFloat64", body)
		}
		As(body, af.Alias)(b)
	}
}

// emitRangeWindow lives in range_window.go — full windowed-array idiom.

func (e *emitter) emitLimit(l *chplan.Limit) error {
	sub, err := e.subqueryFrag(l.Input)
	if err != nil {
		return err
	}
	sb := NewQuery().From(sub)
	// Limit is a no-op for a non-positive count (QueryBuilder.Limit sets
	// hasLimit = n > 0), so a zero / negative Count renders no LIMIT
	// clause without an explicit guard.
	sb.Limit(l.Count)
	return e.emitSelect(sb)
}

// emitTopK renders `SELECT * FROM (<input>) ORDER BY <sortExpr> [DESC]
// [, <tieKey>] LIMIT K [BY <by_exprs>...]` — ClickHouse's `LIMIT N BY <expr>`
// extension is the natural shape for PromQL's `topk(K, v) by (g)`
// (per-partition top-K) and `topk(K, v)` (whole-result top-K, no
// partitioning).
//
// K <= 0 is a programmer error — topk(0, ...) is meaningless and the
// PromQL lowering should have rejected it upstream; emit an error so
// the plan tree doesn't silently produce an unbounded result.
//
// When t.KExpr != nil (computed-K, e.g. `topk(scalar(metric_count) * 2,
// v)`), the literal-K LIMIT shape is replaced with a `row_number()
// OVER (PARTITION BY <by> [ORDER BY <sortExpr> [DESC]]) <= K` predicate
// because ClickHouse does not accept a subquery directly in a LIMIT
// clause. The K subquery is wrapped as `(SELECT toFloat64(<RoleValue>) FROM
// (<k_subtree>) LIMIT 1)`, resolving the one named value-role column from
// the scalar materialisation's schema.
//
// When t.Unordered (PromQL `limitk(K, v)`), SortExpr is nil and the
// ORDER BY carries t.TieKeys alone. CH's `LIMIT K BY <by>` returns the
// first K rows it encounters per group, so the tie keys decide which K
// those are; with no TieKeys the ORDER BY is omitted and the survivors are
// whichever K rows CH reads first — including on the computed-K path,
// where the rank window then carries a bare PARTITION BY.
//
// t.TieKeys follow SortExpr as ascending keys in both the
// ORDER BY and the computed-K rank window, so rows of equal value reach
// the limit in one fixed order on every evaluation (see [chplan.TopK]).
func (e *emitter) emitTopK(t *chplan.TopK) error {
	if !t.Unordered && t.SortExpr == nil {
		return fmt.Errorf("%w: TopK with nil SortExpr", ErrUnsupported)
	}
	if t.Unordered && t.SortExpr != nil {
		return fmt.Errorf("%w: limitk TopK must not carry a SortExpr", ErrUnsupported)
	}
	if t.KExpr == nil && t.K <= 0 {
		return fmt.Errorf("%w: TopK with non-positive K=%d", ErrUnsupported, t.K)
	}
	if t.KExpr != nil && t.K > 0 {
		return fmt.Errorf("%w: TopK with both literal K=%d and KExpr set", ErrUnsupported, t.K)
	}
	if t.KExpr != nil {
		return e.emitTopKComputed(t)
	}
	if columns, ok := topKKeptColumns(t); ok {
		return e.emitTopKKept(t, columns)
	}
	sub, err := e.subqueryFrag(t.Input)
	if err != nil {
		return err
	}

	// Inner SELECT applies the (optional) ORDER BY + LIMIT BY combo. We
	// keep it as `SELECT *` so the inner subquery's column names flow
	// through to LIMIT BY's resolution unambiguously. If we instead
	// aliased the columns here (e.g. `Attributes AS Attributes`), CH's
	// name resolution for `LIMIT BY Attributes['key']` would prefer the
	// SELECT-list alias over the FROM subquery's column — fine when
	// they're the same type, but fragile when an outer wrapper rewrites
	// the alias's type (e.g. the chDB roundtrip runner wraps Map columns
	// in toJSONString(...) on the outermost SELECT).
	inner := NewQuery().From(sub)
	for _, key := range topKOrderKeys(t) {
		inner.OrderBy(key.Expr, key.Desc)
	}
	inner.Limit(t.K)
	if len(t.By) > 0 {
		byFrags := make([]Frag, 0, len(t.By))
		for _, by := range t.By {
			expr := by
			byFrags = append(byFrags, func(b *Builder) { _ = b.Expr(expr) })
		}
		inner.LimitBy(byFrags...)
	}

	// Outer SELECT projects the canonical column list. When `Columns`
	// is empty we emit a bare `SELECT *` so the row arity matches the
	// inner subquery verbatim.
	outer := NewQuery().From(inner.Frag())
	if len(t.Columns) > 0 {
		cols := make([]Frag, 0, len(t.Columns))
		for _, c := range t.Columns {
			cols = append(cols, Col(c))
		}
		outer.Select(cols...)
	}
	return e.emitSelect(outer)
}

// emitTopKComputed renders the computed-K variant of TopK. CH's LIMIT
// clause requires a constant integer, so the per-partition top-K with
// a subquery-derived K flows through a rank-based filter:
//
//	SELECT <Columns> FROM (
//	  SELECT *, row_number() OVER (PARTITION BY <By> ORDER BY <SortExpr> [DESC]) AS _rn
//	  FROM (<input>)
//	) WHERE toFloat64(_rn) <= (SELECT toFloat64(`<RoleValue>`) FROM (<KExpr>) LIMIT 1)
//
// `By` empty omits PARTITION BY (the rank fires across the whole
// result); `SortExpr` nil (the Unordered / limitk shape) omits the
// window ORDER BY. `_rn` is a CH-safe synthetic alias the emitter pins; the
// canonical PromQL Sample shape (MetricName/Attributes/TimeUnix/Value)
// does not use leading-underscore columns, so the alias does not
// collide with the inner subquery's columns.
//
// Both sides of the comparison are `toFloat64(...)`, deliberately: K is
// never cast to an integer, for the correctness reason spelled out at
// the kSelect below — a UInt64 cast wraps a negative K to ~1.8e19 and
// lets every row through, where PromQL requires any K below 1 to select
// nothing. The trailing `LIMIT 1` guards against the unusual case where
// the scalar subtree returns multiple rows — CH's scalar-subquery
// binding refuses non-unique results, and PromQL's `scalar()` is
// documented to return NaN in that case, which selects no row here.
func (e *emitter) emitTopKComputed(t *chplan.TopK) error {
	sub, err := e.subqueryFrag(t.Input)
	if err != nil {
		return err
	}
	kSub, err := e.subqueryFrag(t.KExpr)
	if err != nil {
		return err
	}
	kValue, err := t.KExpr.RowType().UniqueNamedRole(chplan.RoleValue)
	if err != nil {
		return fmt.Errorf("chsql: computed topk scalar schema: %w", err)
	}
	kValueColumn := kValue.Name

	partitionBy := make([]Frag, 0, len(t.By))
	for _, by := range t.By {
		byExpr := by
		partitionBy = append(partitionBy, func(b *Builder) { _ = b.Expr(byExpr) })
	}

	// `row_number() OVER (PARTITION BY <by> [ORDER BY <sortExpr> [DESC]]
	// [, <tieKey>])`: the same keys, in the same order, as the literal-K
	// ORDER BY, so both K bindings keep the same rows.
	rankFrag := Window(Call("row_number"), partitionBy, topKOrderKeys(t))

	// Inner SELECT projects all input columns + the synthetic rank alias.
	// `*` forwards every column from the input subquery so the outer
	// SELECT's column-list (Columns) still resolves; we don't know the
	// input column list at this layer (it varies per upstream schema).
	ranked := NewQuery().From(sub).Select(
		Star(),
		As(rankFrag, "_rn"),
	)

	// K's value name belongs to its own scalar schema, not the ranked input.
	// The comparison stays in Float64 rather than casting K to an integer:
	// a UInt64 cast wraps a negative K around to ~1.8e19 and lets EVERY
	// row through, where PromQL's rule is that any K below 1 selects
	// nothing. Comparing `toFloat64(_rn) <= K` gives all three PromQL
	// behaviours directly — K < 1 keeps no row (ranks start at 1), a
	// fractional K truncates for free, and a NaN K (already folded to the
	// empty threshold by the lowering) keeps no row. LIMIT 1 enforces
	// single-row scalar-subquery semantics.
	kSelect := NewQuery().
		Select(Call("toFloat64", Col(kValueColumn))).
		From(kSub).
		Limit(1)
	kSubquery := Subquery(kSelect)

	outer := NewQuery().From(ranked.Frag()).Where(Lte(Call("toFloat64", Col("_rn")), kSubquery))
	if len(t.Columns) > 0 {
		cols := make([]Frag, 0, len(t.Columns))
		for _, c := range t.Columns {
			cols = append(cols, Col(c))
		}
		outer.Select(cols...)
	} else {
		outer.Select(StarExcept(Star(), "_rn"))
	}
	return e.emitSelect(outer)
}

// topKOrderKeys is the ordering a TopK's partitions are truncated in: the
// value ranking (SortExpr, absent for limitk), then the ascending TieKeys
// among the rows the ranking leaves tied. Either may be absent; with both
// absent the rows reach the limit in read order.
func topKOrderKeys(t *chplan.TopK) []OrderKey {
	var keys []OrderKey
	if t.SortExpr != nil {
		sortExpr := t.SortExpr
		keys = append(keys, OrderKey{Expr: func(b *Builder) { _ = b.Expr(sortExpr) }, Desc: t.Desc})
	}
	for _, tieKey := range t.TieKeys {
		keys = append(keys, OrderKey{Expr: func(b *Builder) { _ = b.Expr(tieKey) }})
	}
	return keys
}

// emitOrderBy renders `SELECT * FROM (<input>) ORDER BY <k1> [DESC], …`
// via QueryBuilder.OrderBy. Empty Keys is a programmer error — emit an
// error so the plan tree doesn't silently lose its sort intent.
func (e *emitter) emitOrderBy(o *chplan.OrderBy) error {
	if len(o.Keys) == 0 {
		return fmt.Errorf("%w: OrderBy with no keys", ErrUnsupported)
	}
	sub, err := e.subqueryFrag(o.Input)
	if err != nil {
		return err
	}
	sb := NewQuery().From(sub)
	for _, k := range o.Keys {
		expr := k.Expr
		sb.OrderBy(func(b *Builder) { _ = b.Expr(expr) }, k.Desc)
	}
	return e.emitSelect(sb)
}

// proofKeptMaxK reintroduces the pre-#4896 kept-rows form's bound.
const proofKeptMaxK = 1000

// topKKeptRowAlias and topKKeptRowsAlias name the per-partition array of
// kept rows and the row ARRAY JOIN unrolls from it.
const (
	topKKeptRowsAlias = "_topk_rows"
	topKKeptRowAlias  = "_topk_row"
)

// topKKeptColumns reports whether a literal-K TopK takes the kept-rows
// form of [emitter.emitTopKKept], and returns the input columns that form
// rebuilds each row from. The form needs a K no larger than t.KeptMaxK
// (see [chplan.TopK] for why the lowering bounds it), TieKeys (without
// them no order among tied rows is asked for, and the ORDER BY form keeps
// CH's read order), and a closed input row type whose columns all have
// distinct names. An open row type has no column list to
// rebuild a row from: that is a column-less [chplan.Scan] (`SELECT *`) and
// every node that passes its row type through unchanged — Filter, Limit,
// OrderBy, the TraceQL second stage and lookup filters, a CrossJoin with an
// open side. Those keep the ORDER BY … LIMIT K BY form, TieKeys included.
func topKKeptColumns(t *chplan.TopK) ([]string, bool) {
	if len(t.TieKeys) == 0 || t.K > proofKeptMaxK {
		return nil, false
	}
	rows := t.Input.RowType()
	if rows.Open || len(rows.Columns) == 0 {
		return nil, false
	}
	columns := make([]string, 0, len(rows.Columns))
	for _, column := range rows.Columns {
		if column.Name == "" || slices.Contains(columns, column.Name) {
			return nil, false
		}
		columns = append(columns, column.Name)
	}
	return columns, true
}

// emitTopKKept renders a literal-K TopK as a bounded per-partition
// selection rather than a sort of every input row:
//
//	SELECT _topk_row.<i> AS <col>, … FROM (
//	  SELECT groupArraySorted(K)((<rank>, <TieKeys>..., <other columns>...)) AS _topk_rows
//	  FROM (<input>) [GROUP BY <By>]
//	) ARRAY JOIN _topk_rows AS _topk_row
//
// <rank> is SortExpr ascending for bottomk and its negation for topk, and
// is absent for limitk. groupArraySorted keeps the K smallest tuples of
// each partition, comparing them element by element, so the kept rows are
// the ones `ORDER BY <SortExpr> [DESC], <TieKeys> LIMIT K BY <By>` keeps.
// Inside a tuple ClickHouse orders NaN after every number in ascending
// order, and the negation of NaN is NaN, so NaN ranks last for topk and
// for bottomk alike, as the ORDER BY form ranks it
// (internal/promql/clickhouse_nan_ordering_chdb_test.go pins this). Every
// output column rides in the tuple: a TieKeys column reference is reused
// at its key position, and the remaining columns follow it, breaking a tie
// the TieKeys leave in column order.
//
// The point of the form is memory. A sort materialises every key column
// of every input row, including a series' label Map that an ARRAY JOIN
// fan-out upstream had left lazily replicated, one copy per step; the
// bounded aggregate keeps K tuples per partition. Without By the
// aggregate returns one row even over an empty input; its array is empty,
// and ARRAY JOIN drops it.
func (e *emitter) emitTopKKept(t *chplan.TopK, inputColumns []string) error {
	sub, err := e.subqueryFrag(t.Input)
	if err != nil {
		return err
	}
	outputColumns := inputColumns
	if len(t.Columns) > 0 {
		outputColumns = t.Columns
	}

	var elements []Frag
	position := make(map[string]int, len(outputColumns))
	if t.SortExpr != nil {
		sortExpr := t.SortExpr
		rank := func(b *Builder) { _ = b.Expr(sortExpr) }
		if t.Desc {
			rank = Neg(Paren(rank))
		}
		elements = append(elements, rank)
	}
	for _, tieKey := range t.TieKeys {
		if ref, ok := tieKey.(*chplan.ColumnRef); ok && slices.Contains(inputColumns, ref.Name) {
			if _, placed := position[ref.Name]; !placed {
				elements = append(elements, Col(ref.Name))
				position[ref.Name] = len(elements)
			}
			continue
		}
		key := tieKey
		elements = append(elements, func(b *Builder) { _ = b.Expr(key) })
	}
	for _, column := range outputColumns {
		if _, placed := position[column]; !placed {
			elements = append(elements, Col(column))
			position[column] = len(elements)
		}
	}

	kept := NewQuery().From(sub).Select(As(
		Parametric("groupArraySorted", []Frag{InlineLit(t.K)}, Tuple(elements...)),
		topKKeptRowsAlias,
	))
	if len(t.By) > 0 {
		byFrags := make([]Frag, 0, len(t.By))
		for _, by := range t.By {
			expr := by
			byFrags = append(byFrags, func(b *Builder) { _ = b.Expr(expr) })
		}
		kept.GroupBy(byFrags...)
	}

	selects := make([]Frag, 0, len(outputColumns))
	for _, column := range outputColumns {
		selects = append(selects, As(TupleIndex(Col(topKKeptRowAlias), position[column]), column))
	}
	outer := NewQuery().From(kept.Frag()).
		ArrayJoin(As(Col(topKKeptRowsAlias), topKKeptRowAlias)).
		Select(selects...)
	return e.emitSelect(outer)
}
