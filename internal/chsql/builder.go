package chsql

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// Builder accumulates a parameterised ClickHouse SQL fragment plus the
// positional `?` argument slice that the chclient driver binds.
//
// Builder is the public, named version of the private emitter struct in
// emit.go. It exposes the same `strings.Builder` + `[]any` args
// primitives the emitter uses, plus a handful of CH-specific helpers
// (MapAt, MapKeys, MapFilterExcept, Now64, SubtractNanos,
// DateTime64Lit, Lambda, ParamAgg) and a QueryBuilder with first-class
// PREWHERE, JOIN, and WITH RECURSIVE slots so emitters and endpoint-specific
// callers can compose SQL fragments without re-parsing rendered strings.
//
// The zero value is ready to use.
type Builder struct {
	sb   strings.Builder
	args []any

	// strategies is the SchemaStrategies the statement renders under: its
	// Attrs decide how an attribute-map column that appears as a bare
	// chplan.ColumnRef renders a per-key access (exprMapAccess, the
	// FnMapContainsKey render hook), its MetricsTimestamp how a metrics
	// timestamp read renders (metrics_timestamp.go). It is a property of the
	// whole statement, so every Builder a render spawns for a nested
	// statement inherits it (Subquery, Spliced, QueryBuilder.Frag,
	// subqueryMembership). The zero value renders for the default schema.
	strategies SchemaStrategies

	// env is the emitter this Builder is rendering inside, or nil for a
	// free-standing Builder (an ad-hoc query, a test). It exists for ONE
	// purpose: chplan.ScalarSubquery and chplan.InSubquery embed a whole
	// plan subtree that has to be rendered through an emitter of its own,
	// and that sub-emitter must inherit the outer emission's ctx-seeded
	// bounds and strategies plus its CTE-name counter. Before this field
	// those two sites built a bare `&emitter{}`, so a rate() over a DELTA
	// counter inside scalar(...) read the metric's whole retention, a
	// JSON-typed attribute column rendered Map syntax, and a nested
	// structural closure re-emitted `_struct_closure_1` inside a statement
	// that already used it — ClickHouse error 49 (cerberus issue #3186).
	//
	// It rides the same path strategies already does: stamped onto a
	// QueryBuilder by emitSelect and handed to each Builder that renders
	// it. nil is the ordinary free-standing case and keeps the previous
	// behaviour exactly.
	env *emitter

	// chainKeys hashes the operands of the long logical chains this Builder
	// renders (logical_chain.go), each node once however many nested chains
	// hold it; nil until the first long chain.
	chainKeys *exprKeys

	// err is the first error Expr encountered while rendering into this
	// Builder, first-error-wins. It exists because Frag has no error
	// return (`func(b *Builder)`), so an expression embedded via a
	// closure — `func(b *Builder) { _ = b.Expr(expr) }`, the shape every
	// QueryBuilder clause slot (Select/Where/Having/OrderBy/...) takes —
	// cannot propagate a chplan rendering error through its own return
	// value. Before this field existed, every such call site paid for a
	// throwaway `(&Builder{}).Expr(expr)` pre-flight render just to catch
	// that error synchronously, ahead of the real render — see #1449.
	// Expr now records the error here as a side effect, so the real
	// render IS the check: Build (both Builder.Build and
	// QueryBuilder.Build) surfaces err, and Subquery/Spliced propagate a
	// nested QueryBuilder's err into the outer Builder they splice into.
	err error

	// physicalScans counts how many physical (schema) table references this
	// Builder has rendered — every FROM/JOIN of a real table, counted at
	// RENDER time by countPhysicalScans, plus the counts carried by every
	// pre-rendered subquery spliced in (PreRenderedSQL.PhysicalScans, a
	// nested QueryBuilder's own render). On a multi-data-shard deployment
	// every such reference is a `Distributed` wrapper that fans out
	// DataShardCount per-shard statements, so this number x DataShardCount
	// is the ClickHouse-side statement width one dispatch of the rendered
	// SQL produces — the weight chclient's DataShardFanoutGate charges
	// (cerberus issue #3128). It is a textual count, and therefore a bound
	// on CONCURRENT statements rather than an exact total: a recursive CTE
	// arm is counted once but re-executed by ClickHouse on every iteration,
	// sequentially. Counted where the text is written, not derived from the
	// plan: an emitter renders one Scan node several times (SearchTraceLimit's
	// two arms, rate()'s three window scans), and only the render knows how
	// many.
	physicalScans int

	// levelTableReads / levelNativeTSAggregate describe the ONE SELECT
	// level being rendered: the physical tables its own FROM/JOIN names
	// (countPhysicalScans), and the first native timeSeries* aggregate its
	// own clauses call (Call/Parametric). QueryBuilder.writeInto saves and
	// resets both on entry and restores them on exit, so a nested
	// subquery's reads and aggregates never leak into its parent's level.
	// writeInto uses them to refuse a native aggregate that reads a table
	// directly — see errNativeTSAggregateOverTable.
	levelTableReads        int
	levelNativeTSAggregate string
}

// errNativeTSAggregateOverTable is the render error for a SELECT level that
// calls a native timeSeries* aggregate while reading a physical table
// (a plain table or a merge() union) in its own FROM/JOIN.
//
// The native aggregates' partial-state format is versioned per ClickHouse
// minor release (2 through 26.6, 3 in 26.7, 4 from 26.8.1.2041), and two
// servers on different formats refuse each other's state with
// INCORRECT_DATA. ClickHouse ships partial states between servers exactly
// when an aggregate sits at the same level as a Distributed table: every
// shard aggregates and the initiator merges. With the aggregate over a
// subquery instead, a shard receives only the subquery's own SELECT and
// returns rows, so a Distributed deployment can run servers on different
// minors during a rolling upgrade. Refusing the other shape here makes
// that hold for every emission path by construction, not only for the
// shapes a test happens to exercise.
var errNativeTSAggregateOverTable = errors.New("chsql: a native timeSeries* aggregate reads a physical table directly; " +
	"it must read a subquery so a Distributed table never ships its partial state")

// nativeTSAggregates are the ClickHouse timeSeries* functions that are
// aggregates (system.functions.is_aggregate = 1). A name matches when it is
// one of these or one of them followed by a combinator suffix (-State,
// -Merge, -If, ...). The rest of the timeSeries* namespace — timeSeriesRange,
// timeSeriesFromGrid, the tag helpers — are ordinary functions with no
// partial state.
var nativeTSAggregates = []string{
	"timeSeriesBottomKMasks",
	"timeSeriesChangesToGrid",
	"timeSeriesDeltaToGrid",
	"timeSeriesDerivToGrid",
	"timeSeriesGroupArray",
	"timeSeriesIncreaseToGrid",
	"timeSeriesInstantDeltaToGrid",
	"timeSeriesInstantRateToGrid",
	"timeSeriesLastToGrid",
	"timeSeriesLastTwoSamples",
	"timeSeriesLimitKMasks",
	"timeSeriesPredictLinearToGrid",
	"timeSeriesRateToGrid",
	"timeSeriesResampleToGridWithStaleness",
	"timeSeriesResetsToGrid",
	"timeSeriesTopKMasks",
}

// isNativeTSAggregate reports whether name calls a nativeTSAggregates member,
// with or without a combinator suffix.
func isNativeTSAggregate(name string) bool {
	for _, agg := range nativeTSAggregates {
		if strings.HasPrefix(name, agg) {
			return true
		}
	}
	return false
}

// noteNativeTSAggregate records name on the current SELECT level when it is
// a native timeSeries* aggregate.
func (b *Builder) noteNativeTSAggregate(name string) {
	if b.levelNativeTSAggregate == "" && isNativeTSAggregate(name) {
		b.levelNativeTSAggregate = name
	}
}

// PhysicalScans reports how many physical table references have been
// rendered into this Builder so far — see the field's own doc.
func (b *Builder) PhysicalScans() int { return b.physicalScans }

// countPhysicalScans wraps inner so that rendering it also records n
// physical table scans on the receiving Builder. Every emitter site that
// renders a real schema table's name into a FROM/JOIN goes through this
// (scanTableFrag, physicalTableFrag); a synthetic source (`system.one`) or
// a native-protocol external temporary table does not — neither is a
// Distributed wrapper, so neither fans out.
func countPhysicalScans(n int, inner Frag) Frag {
	return func(b *Builder) {
		b.physicalScans += n
		b.levelTableReads += n
		inner(b)
	}
}

// physicalTableFrag renders a bare physical table identifier as a counted
// scan — the one-table form of countPhysicalScans for the emitter sites
// that reference a schema table by name outside a chplan.Scan
// (nestedSetAnnotate's spans scope, exemplars, compare's root lookup).
func physicalTableFrag(table string) Frag { return countPhysicalScans(1, Col(table)) }

// PhysicalTable names a physical (schema) table in FROM position and counts
// it as ONE physical scan, so a statement built outside this package still
// reports a truthful Builder.PhysicalScans / QueryBuilder.BuildCounted.
//
// It exists for the API-layer emitters that build their own statements
// rather than going through chplan + Emit (the Prom metadata / catalog
// endpoints' UNION-ALL arms): those dispatch to ClickHouse directly and must
// stamp chclient.WithDataShardFanoutMultiplier themselves, and a bare
// [Col] in FROM position renders identically but counts nothing — which
// silently charges the data-shard fan-out gate ONE fan-out for a statement
// that really scans every configured metric table (cerberus issue #3128).
// Naming the table through this constructor is what makes the count correct
// by construction instead of by a caller remembering to add it up.
func PhysicalTable(table string) Frag { return physicalTableFrag(table) }

// physicalScanCounter is implemented by every Subqueryable so the scan
// count of a spliced sub-statement reaches the Builder it is spliced into
// (Subquery / Spliced), whether the sub-statement is pre-rendered text or a
// nested QueryBuilder rendered on the spot.
type physicalScanCounter interface {
	physicalScans() int
}

// NewBuilder returns an empty Builder. Equivalent to &Builder{}.
func NewBuilder() *Builder { return &Builder{} }

// String returns the accumulated SQL.
func (b *Builder) String() string { return b.sb.String() }

// Args returns the positional argument slice, in the order `?`
// placeholders were emitted. The slice is owned by the Builder; callers
// should not mutate it.
func (b *Builder) Args() []any { return b.args }

// Build is the conventional terminator: returns the rendered SQL, its
// positional argument slice, and the first Expr render error (if any) —
// see Builder.err.
func (b *Builder) Build() (string, []any, error) { return b.sb.String(), b.args, b.err }

// writeSQL appends raw SQL text. Unexported — external packages must
// use the typed surface (QueryBuilder slots + Frag constructors like
// Eq / And / Paren / Cast).
//
// IN-PACKAGE ESCAPE HATCH, NOT A SHORTCUT. No domain emitter calls it:
// every operator-token-style glue site in `internal/chsql` composes typed
// Frags instead, so the only callers are this package's own tests
// (builder_test.go, frag_goldens_test.go). Those tests splice literal
// glue — a `, ` separator, an ` = ` operator, an ` AS L` alias — into
// hand-built token streams that exercise Builder / QueryBuilder plumbing
// (positional-arg binding order, clause placement) directly. Several of
// those streams do have exact typed equivalents: `writeSQL("max(") …
// writeSQL(")")` is Call("max", …), `Ident(x); writeSQL(" AS L")` is
// As(…), `writeSQL("c._depth < "); Arg(5)` is Lt(…). In non-test code
// those equivalents are mandatory — writeSQL must NEVER be reached to
// build a query/expression SHAPE that a Frag constructor already covers:
// any CH function is Call("fn", args…), arithmetic is Mul/Add/Sub/Div,
// and so on. If a shape genuinely has no constructor, add the
// constructor — reaching for writeSQL puts raw SQL back in an emitter
// and the typed surface stops being closed by construction.
//
// (There is intentionally no writeByte method on Builder: io.ByteWriter
// expects WriteByte(byte) error, and offering a non-error variant
// confuses both govet and callers. Single-byte writes go through
// writeSQL with a one-character string.)
func (b *Builder) writeSQL(s string) { b.sb.WriteString(s) }

// identEscaper escapes a name between backticks. ClickHouse reads backslash
// escapes there, so a backslash is doubled like a backtick.
var identEscaper = strings.NewReplacer("\\", "\\\\", "`", "``")

// Ident appends a ClickHouse identifier with backtick quoting, doubling
// any embedded backticks. Mirrors writeIdent in emit_node.go and
// quoteIdent in range_window.go.
func (b *Builder) Ident(name string) {
	b.sb.WriteByte('`')
	_, _ = identEscaper.WriteString(&b.sb, name)
	b.sb.WriteByte('`')
}

// QualIdent appends "<qualifier>.<name>" with both parts backtick-quoted.
// Used by VectorJoin output where columns are qualified as L.<col> /
// R.<col>.
func (b *Builder) QualIdent(qualifier, name string) {
	b.Ident(qualifier)
	b.sb.WriteByte('.')
	b.Ident(name)
}

// Arg appends a `?` placeholder and records v in the args slice.
// Every dynamic value (literals, regex patterns, map keys) flows
// through Arg so the driver parameterises them rather than splicing
// them into the SQL.
func (b *Builder) Arg(v any) {
	b.sb.WriteByte('?')
	b.args = append(b.args, v)
}

// writeInlineNonFinite emits ±Inf / NaN inline as a CH-portable
// arithmetic literal and returns true; finite floats return false and
// nothing is written. PromQL's `quantile()` helper returns ±Inf for phi
// outside [0, 1] (see prometheus/promql/quantile.go) and the lowerer
// post-Projects the Value column with such a literal.
//
// A bound `?` cannot carry the value on every substrate cerberus emits
// for. chdb-go interpolates args through huandu/go-sqlbuilder, whose
// float path is `strconv.AppendFloat(…, 'g', …)`: it renders Go's
// `math.Inf(±1)` / `math.NaN()` as the mixed-case strings `+Inf` /
// `-Inf` / `NaN`, and CH parses only the lowercase forms (`inf` /
// `-inf` / `nan`), surfacing on the wire as `Unknown identifier 'Inf'`
// → 502. clickhouse-go/v2 binds all three correctly as of v2.48.0,
// which quotes them lowercase inside a `cast(…, 'Float64')` — but one
// emitted SQL text serves both binders, so the emitter holds to the
// form that is safe under either. The division forms `1.0/0` /
// `-1.0/0` / `0.0/0` fold to the same IEEE special values on the CH
// side and never reach the lexer's case-sensitive identifier path.
func writeInlineNonFinite(b *Builder, v float64) bool {
	switch {
	case math.IsNaN(v):
		b.sb.WriteString("(0.0/0)")
		return true
	case math.IsInf(v, +1):
		b.sb.WriteString("(1.0/0)")
		return true
	case math.IsInf(v, -1):
		b.sb.WriteString("(-1.0/0)")
		return true
	}
	return false
}

// MapAt appends "<col>[?]" and binds key as a positional argument —
// CH's Map column access. col is a single bare column name; for a
// qualified or otherwise composite container, use the typed Frag form
// Subscript(container, key) instead — e.g.
// Subscript(Qual("L", "Attributes"), Lit(key)) for `L`.`Attributes`[?].
//
// cerberus issue #3063 point 2: this is the ad-hoc-query-builder
// equivalent of chplan.MapAccess (exprMapAccess) — internal/api/loki's
// /loki/api/v1/label/<name>/values (label_values.go's mapAtFrag) and
// internal/api/prom's metadata endpoints build their per-key lookup
// through THIS method directly rather than through a chplan tree, so
// wiring exprMapAccess's JSON branch alone left them reading a
// JSON-strategy column with plain bracket-subscript syntax — the exact
// "bypasses chplan entirely" class of gap #3063 names. When col resolves
// to AttrStrategyJSON, this renders the read jsonAttrText documents, the
// text a Map holds of the value whatever type it is stored in (dot-nesting
// and the missing-vs-empty normalisation are exprMapAccess's) — with
// key inlined as a backtick-quoted identifier (b.Ident, not b.Arg)
// because ClickHouse's JSON dynamic-subcolumn path is a compile-time
// syntax token, not a bound parameter; safe here because key is always a
// caller-supplied Go string already fixed at SQL-build time (a URL path
// segment / metric label name), never row data. PromQL's metadata.go
// calls into this too, but preflight never resolves AttrStrategyJSON for
// a metrics attribute column (chplan.AttrStrategy's own doc), so this
// branch is a no-op there.
func (b *Builder) MapAt(col, key string) {
	if b.strategies.Attrs.Lookup(col) == AttrStrategyJSON {
		jsonAttrText(jsonAttrPath(&chplan.ColumnRef{Name: col}, key))(b)
		return
	}
	b.Ident(col)
	b.sb.WriteByte('[')
	b.Arg(key)
	b.sb.WriteByte(']')
}

// MapAtString is MapAt, less a value a JSON column stores as anything but a
// string, which reads as the empty string: the read exprFieldAccess renders,
// for a statement that has to agree with one built of chplan.FieldAccess.
func (b *Builder) MapAtString(col, key string) {
	if b.strategies.Attrs.Lookup(col) == AttrStrategyJSON {
		jsonAttrString(jsonAttrPath(&chplan.ColumnRef{Name: col}, key))(b)
		return
	}
	b.MapAt(col, key)
}

// MapContains appends "mapContains(<col>, ?)" with key bound as a
// positional argument — CH's Map key-existence check.
//
// cerberus issue #3065 point 2: this is the ad-hoc-query-builder
// equivalent of chplan.FnMapContainsKey (exprMapContainsKey) — MapAt's
// own doc explains why internal/api/loki's ad-hoc query builders need
// their own JSON branch rather than relying on the chplan-level fix
// alone; internal/api/tempo's /api/search/tag/{name}/values
// (search_tag_values.go's mapContainsFrag) has the identical shape: it
// builds its per-key existence pre-filter through THIS method directly
// rather than through a chplan tree. When col resolves to
// AttrStrategyJSON, this renders the same
//
//	has(JSONAllPaths(<col>), ?)
//
// shape exprMapContainsKey's doc explains in full — unlike MapAt's JSON
// branch, key flows through b.Arg (a bound `?` placeholder) exactly like
// the Map branch, since has() takes a runtime argument rather than a
// compile-time dynamic-subcolumn path token.
func (b *Builder) MapContains(col, key string) {
	if b.strategies.Attrs.Lookup(col) == AttrStrategyJSON {
		b.sb.WriteString("has(JSONAllPaths(")
		b.Ident(col)
		b.sb.WriteString("), ")
		b.Arg(key)
		b.sb.WriteByte(')')
		return
	}
	b.sb.WriteString("mapContains(")
	b.Ident(col)
	b.sb.WriteString(", ")
	b.Arg(key)
	b.sb.WriteByte(')')
}

// MapKeys appends "mapKeys(<col>)" — CH's built-in for extracting the
// key set of a Map column. Used by the metadata SQL stack to derive the
// list of attribute names known for a metric.
func (b *Builder) MapKeys(col string) {
	b.sb.WriteString("mapKeys(")
	b.Ident(col)
	b.sb.WriteByte(')')
}

// MapFilterExcept appends
//
//	mapFilter((k, v) -> NOT (k IN (?, ?, ...)), <col>)
//
// binding each key as a positional `?` argument. The shape mirrors
// emit_expr.go's emitMapWithoutKeys (used by PromQL's ignoring(…)
// modifier) and vector_join.go's mapFilter for the same purpose.
//
// Empty keys is a programmer error and panics: the resulting CH SQL
// would always pass the filter, which is never the caller's intent
// (an empty `ignoring()` round-trips through the parser as no
// ignoring clause at all).
func (b *Builder) MapFilterExcept(col string, keys ...string) {
	if len(keys) == 0 {
		panic("chsql: MapFilterExcept requires at least one key")
	}
	b.sb.WriteString("mapFilter((k, v) -> NOT (k IN (")
	for i, k := range keys {
		if i > 0 {
			b.sb.WriteString(", ")
		}
		b.Arg(k)
	}
	b.sb.WriteString(")), ")
	b.Ident(col)
	b.sb.WriteByte(')')
}

// nanoScale is the DateTime64 sub-second scale every cerberus timestamp
// fragment uses: 9 fractional digits = nanosecond precision, matching
// the OTel-CH schema's `DateTime64(9)` columns and chplan.NanoScale on
// the IR side.
const nanoScale = 9

// Now64 appends "now64(9)" — ClickHouse's current-time-at-nanosecond
// precision builtin. The range-window stack falls back to this when
// the lowering hasn't populated an explicit End time (typically only
// in the M0–M1 transition fixtures).
func (b *Builder) Now64() { b.sb.WriteString("now64(9)") }

// SubtractNanos appends "(<lhs> - toIntervalNanosecond(<ns>))". lhs
// writes the left-hand expression at the right SQL position so callers
// can compose with any expression-emitting helper (DateTime64Lit,
// Now64, or another SubtractNanos).
//
// ns is rendered as a literal integer, not parameterised. Duration
// constants are part of the query *shape* — CH sort-key pruning needs
// them visible to the planner, and parameterising them would force
// CH to recompute the bound per request.
func (b *Builder) SubtractNanos(lhs func(b *Builder), ns int64) {
	b.sb.WriteByte('(')
	lhs(b)
	b.sb.WriteString(" - toIntervalNanosecond(")
	b.sb.WriteString(strconv.FormatInt(ns, 10))
	b.sb.WriteString("))")
}

// DateTime64Lit appends the inline form of [chplan.TimeLiteral]:
//
//	parseDateTime64BestEffort('YYYY-MM-DD HH:MM:SS.NNNNNNNNNZ', 9)
//
// The time is rendered in UTC with the explicit `Z` designator
// ([chplan.FormatTimeLiteral]), so the literal names the same instant
// whatever the ClickHouse server's timezone; the 9-digit fractional
// second covers nanosecond precision exactly.
//
// An instant before [chplan.TimeLiteralMin], which ClickHouse would parse
// as that day, is written as its Unix nanoseconds, exactly as
// [chplan.TimeLiteral] writes it:
//
//	fromUnixTimestamp64Nano(toInt64(<n>))
//
// An instant after [chplan.StorageMaxTime], which ClickHouse refuses to
// parse into a DateTime64(9), is written as that ceiling, exactly as
// [chplan.TimeLiteral] writes it.
func (b *Builder) DateTime64Lit(t time.Time) {
	if t.After(chplan.StorageMaxTime) {
		t = chplan.StorageMaxTime
	}
	if t.Before(chplan.TimeLiteralMin) {
		b.sb.WriteString(string(chplan.FnFromUnixNanos))
		b.sb.WriteString("(")
		b.sb.WriteString(string(chplan.FnToInt64))
		b.sb.WriteString("(")
		b.sb.WriteString(strconv.FormatInt(chplan.TimeLiteralNanos(t), 10))
		b.sb.WriteString("))")
		return
	}
	b.sb.WriteString(string(chplan.FnParseDateTime64BestEffort))
	b.sb.WriteString("('")
	b.sb.WriteString(chplan.FormatTimeLiteral(t))
	b.sb.WriteString("', ")
	b.sb.WriteString(strconv.Itoa(nanoScale))
	b.sb.WriteString(")")
}

// TimeBound returns a Frag rendering the closed time bound tb over the
// DateTime64(9) expression x, with every constant inline:
//
//	<x> <op> parseDateTime64BestEffort('<T>Z', 9)
//	toUnixTimestamp64Nano(<x>) <op> <N>
//
// It is the inline counterpart of [chplan.TimeBound.Expr].
func TimeBound(x Frag, tb chplan.TimeBound) Frag {
	if tb.Nanos {
		return binOp(string(tb.Op), ToUnixNanos(x), InlineLit(tb.N))
	}
	return binOp(string(tb.Op), x, func(b *Builder) { b.DateTime64Lit(tb.T) })
}

// Lambda appends "(<p1>, <p2>, ...) -> " and runs body() to write the
// lambda body. CH lambdas are bare (no `function` keyword); used by
// mapFilter, arrayMap, arrayFilter, etc. Args bound inside body land
// at the position body emits them, so positional `?` ordering follows
// the SQL stream.
func (b *Builder) Lambda(params []string, body func(b *Builder)) {
	b.lambda(func(b *Builder) {
		b.sb.WriteByte('(')
		for i, p := range params {
			if i > 0 {
				b.sb.WriteString(", ")
			}
			b.sb.WriteString(p)
		}
		b.sb.WriteString(") -> ")
		body(b)
	})
}

// lambda writes the lambda write renders: whole in the full form, and by the
// name the statement declares it under in the compact form when its text is
// long enough to earn one ([literalTables.lambdaAlias]).
func (b *Builder) lambda(write func(b *Builder)) {
	t := b.literalTables()
	if t == nil {
		write(b)
		return
	}
	own := &Builder{strategies: b.strategies, env: b.env, chainKeys: b.chainKeys}
	write(own)
	if own.err != nil && b.err == nil {
		b.err = own.err
	}
	r := PreRenderedSQL{SQL: own.sb.String(), Args: own.args, PhysicalScans: own.physicalScans}
	if name, ok := t.lambdaAlias(r); ok {
		BareIdent(name)(b)
		return
	}
	Spliced(r)(b)
}

// ParamAgg appends "<name>(<param1>, ...)(<arg1>, ...)" — the CH
// parameterised-aggregate shape used by quantile / quantiles /
// topK / etc. If params is empty, the leading parens are omitted,
// matching the non-parameterised shape "<name>(<arg1>, ...)".
//
// params and args are each rendered via callback so callers can use
// any expression-emitting helper (Arg, Ident, ParamAgg-of-ParamAgg,
// …). Bound args land in the order the callbacks emit them.
func (b *Builder) ParamAgg(name string, params, args []func(b *Builder)) {
	b.sb.WriteString(name)
	if len(params) > 0 {
		b.sb.WriteByte('(')
		for i, p := range params {
			if i > 0 {
				b.sb.WriteString(", ")
			}
			p(b)
		}
		b.sb.WriteByte(')')
	}
	b.sb.WriteByte('(')
	for i, a := range args {
		if i > 0 {
			b.sb.WriteString(", ")
		}
		a(b)
	}
	b.sb.WriteByte(')')
}

// Expr renders a chplan.Expr through the Builder using the public
// Builder helpers (Ident / Arg / etc.). It is used by the ported
// emitFilter / emitProject to emit predicates and projection expressions
// without reaching into the private emitter.
//
// Besides returning the error to a caller that checks it directly, Expr
// records the first one on b.err (first-error-wins) so a caller that
// embeds it in a Frag closure — which cannot itself return an error —
// still surfaces it once the enclosing Build runs. See Builder.err.
func (b *Builder) Expr(x chplan.Expr) (err error) {
	defer func() {
		if err != nil && b.err == nil {
			b.err = err
		}
	}()
	switch v := x.(type) {
	case *chplan.ColumnRef:
		b.exprColumnRef(v)
		return nil
	case *chplan.LitString:
		b.Arg(v.V)
		return nil
	case *chplan.InlineString:
		// Inline single-quoted literal (no `?` binding). Same escaping
		// as InlineLit's string case — backslash-escape embedded `'`
		// and `\`. Used where a `?`-bound string would leave a type
		// indeterminate at CH analysis (e.g. a map-literal key feeding
		// concat); see chplan.InlineString.
		InlineLit(v.V)(b)
		return nil
	case *chplan.LitInt:
		b.Arg(v.V)
		return nil
	case *chplan.LitFloat:
		// A bound -0 crosses both clickhouse-go and chdb-go as an ordinary
		// numeric zero on some paths, losing the IEEE-754 sign that atan2 and
		// division observe. Keep this one semantically distinct value in SQL
		// syntax; the positive zero inside negate is still typed as Float64.
		if v.V == 0 && math.Signbit(v.V) {
			Neg(Call("toFloat64", InlineLit(0)))(b)
			return nil
		}
		// LitFloat values ride the positional `?` slot via b.Arg, and
		// the placeholder is wrapped in `toFloat64(?)` here, centrally,
		// so every LitFloat emission is wire-safe by construction. That
		// replaced the per-callsite wraps each emission site used to
		// carry (#634, #644, #646); `toFloat64(toFloat64(x))` is a
		// CH-side no-op, so any that survive elsewhere stay harmless.
		//
		// The wrap exists because a client-side binder that renders an
		// integer-valued `float64` as the bare literal `1` (no decimal)
		// lets CH narrow the parameter to `UInt8`; `UInt8 OP UInt8`
		// then promotes to `UInt16`, and `chclient.Sample.Value`
		// (declared `float64`) fails the Scan conversion with
		// `converting UInt8 to *float64 is unsupported. try using
		// *uint8` — the 502 Grafana shows on `vector(1)+vector(1)`
		// health probes, `absent(<empty>)`, `group(...)`, the LogQL
		// `1+1` reduce path, and friends. Wrapping pins the wire shape
		// to Float64 from the start, so no downstream cast or narrow
		// can chip it down.
		//
		// clickhouse-go/v2 fixed its half of that in v2.48.0
		// (https://github.com/ClickHouse/clickhouse-go/issues/1862):
		// its bind.go renders a bound float as `cast(1, 'Float64')`.
		// The wrap stays regardless, because chsql emits ONE SQL text
		// for both of cerberus's substrates and the other binder is
		// unfixed — chdb-go interpolates through huandu/go-sqlbuilder,
		// whose float path is `strconv.AppendFloat(…, 'g', …)` and
		// still yields the bare `1`. Dropping the wrap would type the
		// same query Float64 on production CH and UInt8 on chDB, which
		// is the substrate divergence the spec lane exists to rule out.
		//
		// Non-finite values (±Inf / NaN) cannot ride the `?` slot at
		// all under the same constraint — writeInlineNonFinite emits
		// them as a CH-portable division form and explains why there.
		if writeInlineNonFinite(b, v.V) {
			return nil
		}
		b.sb.WriteString("toFloat64(")
		b.Arg(v.V)
		b.sb.WriteByte(')')
		return nil
	case *chplan.LitBool:
		b.Arg(v.V)
		return nil
	case *chplan.LitNull:
		InlineLit(nil)(b)
		return nil
	case *chplan.Binary:
		return b.exprBinary(v)
	case *chplan.InList:
		return b.exprInList(v)
	case *chplan.FuncCall:
		return b.exprFunc(v)
	case *chplan.MapAccess:
		return b.exprMapAccess(v)
	case *chplan.MapWithoutKeys, *chplan.MapWithoutEmptyValues, *chplan.LabelReplace, *chplan.LabelJoin:
		return b.exprParsedMap(v)
	case *chplan.LineContent:
		return b.exprLineContent(v)
	case *chplan.FieldAccess:
		return b.exprFieldAccess(v)
	case *chplan.NestedArrayExists:
		return b.exprNestedArrayExists(v)
	case *chplan.Lambda:
		return b.exprLambda(v)
	case *chplan.BareIdent:
		b.sb.WriteString(v.Name)
		return nil
	case *chplan.Subscript:
		return b.exprSubscript(v)
	case *chplan.ScalarSubquery:
		return b.exprScalarSubquery(v)
	case *chplan.InSubquery:
		return b.exprInSubquery(v)
	case *chplan.BoundedTraceScope:
		return b.exprBoundedTraceScope(v)
	case *chplan.WindowExpr:
		return b.exprWindow(v)
	default:
		return fmt.Errorf("%w: expr %T", ErrUnsupported, x)
	}
}

func (b *Builder) exprColumnRef(v *chplan.ColumnRef) {
	if v.Qualifier != "" {
		b.QualIdent(v.Qualifier, v.Name)
		return
	}
	b.Ident(v.Name)
}

// exprBoundedTraceScope renders `<TraceId> IN (<top-N newest root traces>)` by
// reusing boundedRootScopeFrag — the SAME self-contained top-N subquery the
// NestedSetAnnotate numbering anchor uses (nested_set_annotate.go), so a
// leaf-scan gate and the numbering scope see a byte-identical trace set. The
// subquery self-parenthesises (QueryBuilder.Frag) and InSubquery adds none, so
// the result is the CH-idiomatic `<TraceId> IN (SELECT …)` with one paren pair.
// When the emit chokepoint has bound the top-N set once
// (chplan.BindBoundedTraceScope stamps BindingAlias), the gate renders
// instead as `has(<alias>, <TraceId>)` against that binding — the same
// trace set, derived once for the whole statement rather than re-scanned at
// every gate. `IN <alias>` is not an option: ClickHouse only accepts a
// constant or a table expression on the right of IN, and a scalar array is
// neither; `has` against the bound array still drives the TraceId
// bloom-filter skip index, so granule pruning is unchanged.
func (b *Builder) exprBoundedTraceScope(s *chplan.BoundedTraceScope) error {
	if s.BindingAlias != "" {
		Call("has", BareIdent(s.BindingAlias), Col(s.TraceIDColumn))(b)
		return nil
	}
	InSubquery(
		Col(s.TraceIDColumn),
		boundedRootScopeFrag(s),
	)(b)
	return nil
}

// exprScalarSubquery renders chplan.ScalarSubquery as `(<SELECT ...>)`
// — ClickHouse's scalar-subquery position. The embedded plan is emitted
// through a fresh in-package emitter and its SQL + args spliced into
// this Builder's stream, so positional `?` ordering follows the SQL
// text exactly like every other Expr.
//
// The one-row / one-column contract lives on the chplan.ScalarSubquery
// doc; the Builder only enforces the non-nil invariant.
func (b *Builder) exprScalarSubquery(s *chplan.ScalarSubquery) error {
	if s.Input == nil {
		return fmt.Errorf("%w: chplan.ScalarSubquery has nil Input", ErrUnsupported)
	}
	e := b.subEmitter()
	if err := e.emitNode(s.Input); err != nil {
		return err
	}
	r := PreRenderedSQL{SQL: e.b.String(), Args: e.args, PhysicalScans: e.physicalScans}
	e.shared.keepRaisingScalar(r)
	b.scalar(r)
	return nil
}

// ScalarSubquery renders body in ClickHouse's scalar-subquery position,
// `(<SELECT ...>)`: a single-row, single-column statement read as a value.
// Unlike [Subquery], which also renders a relation, the value is the
// statement's to share: a scalar subquery the statement renders more than
// once is bound once on the outermost statement and read by name
// ([sharedSubplans.scalarRef]).
func ScalarSubquery(body *QueryBuilder) Frag {
	return func(b *Builder) {
		sql, args, err := body.renderIn(b.strategies, b.env)
		if err != nil && b.err == nil {
			b.err = err
		}
		b.scalar(PreRenderedSQL{SQL: sql, Args: args, PhysicalScans: body.physicalScans()})
	}
}

// scalar writes the scalar subquery r: the name it is bound to on the
// outermost statement when the statement's emission hoists it, `(<r>)`
// otherwise.
func (b *Builder) scalar(r PreRenderedSQL) {
	if b.env != nil && b.env.shared != nil {
		if name, ok := b.env.shared.scalarRef(b.env, r); ok {
			BareIdent(name)(b)
			return
		}
	}
	Subquery(r)(b)
}

// exprInSubquery renders chplan.InSubquery as `<Left> IN (<SELECT ...>)`.
// The embedded plan subtree is rendered through a fresh in-package emitter
// exactly like exprScalarSubquery above, so its args splice into this
// Builder's stream at the position the IN predicate is written; the operator
// itself reuses the top-level InSubquery Frag constructor so the shape
// matches every other `<col> IN (<SELECT ...>)` predicate cerberus emits
// (chplan.BoundedTraceScope, the nested-set anchor/step scope, …).
func (b *Builder) exprInSubquery(v *chplan.InSubquery) error {
	if v.Left == nil {
		return fmt.Errorf("%w: chplan.InSubquery has nil Left", ErrUnsupported)
	}
	if v.Subquery == nil {
		return fmt.Errorf("%w: chplan.InSubquery has nil Subquery", ErrUnsupported)
	}
	e := b.subEmitter()
	if err := e.emitSubquery(v.Subquery); err != nil {
		return err
	}
	// The sub-emitter's scan count rides the Frag exactly like
	// PreRenderedSQL.PhysicalScans does for subqueryFrag: InSubquery decides
	// GLOBAL from it, and it then lands on b through the splice.
	sub := PreRenderedSQL{SQL: e.b.String(), Args: e.args, PhysicalScans: e.physicalScans}

	var leftErr error
	InSubquery(
		func(lb *Builder) {
			if err := lb.Expr(v.Left); err != nil {
				leftErr = err
			}
		},
		Spliced(sub),
	)(b)
	return leftErr
}

// exprLambda renders chplan.Lambda. Single-parameter shapes render as
// `p -> body` (no parens); multi-parameter shapes render as
// `(p1, p2, …) -> body` (with parens) to match CH's conventional
// lambda forms across the array-function family.
func (b *Builder) exprLambda(l *chplan.Lambda) error {
	if len(l.Params) == 0 {
		return fmt.Errorf("%w: chplan.Lambda requires at least one parameter", ErrUnsupported)
	}
	if l.Body == nil {
		return fmt.Errorf("%w: chplan.Lambda has nil Body", ErrUnsupported)
	}
	var err error
	body := func(b *Builder) { err = b.Expr(l.Body) }
	if len(l.Params) == 1 {
		Lambda1(l.Params[0], body)(b)
	} else {
		b.Lambda(l.Params, body)
	}
	return err
}

// exprSubscript renders `<container>[<key>]`. No surrounding whitespace.
// Used by the exp-histogram aggregate-merge path to index into
// groupArray-collected per-row arrays.
func (b *Builder) exprSubscript(s *chplan.Subscript) error {
	if s.Container == nil {
		return fmt.Errorf("%w: chplan.Subscript has nil Container", ErrUnsupported)
	}
	if err := b.Expr(s.Container); err != nil {
		return err
	}
	b.sb.WriteByte('[')
	if s.Key == nil {
		return fmt.Errorf("%w: chplan.Subscript has nil Key", ErrUnsupported)
	}
	if err := b.Expr(s.Key); err != nil {
		return err
	}
	b.sb.WriteByte(']')
	return nil
}

// exprNestedArrayExists renders
//
//	arrayExists(x -> x[?] <op> ?, `<Column>`.`<SubField>`)
//
// against the public Builder helpers. The refinements over the naive
// form:
//
//   - Key == "" means the Nested subfield itself is the comparison
//     subject (e.g. `event:name` → Events.Name, an Array(String)):
//     the lambda compares the bare element — `x <op> ?` — instead of
//     a map lookup.
//   - OpMatch / OpNotMatch render as `match(<elem>, ?)` / `NOT
//     match(<elem>, ?)`: ClickHouse has no `=~` operator, so the raw
//     infix spelling the generic branch writes is a server-side
//     syntax error (the bug TraceQL `{ event.foo =~ "..." }` hit
//     before the showcase pinned it). The pattern is anchored via
//     [anchoredRegexPattern] — see its doc comment — and a pattern
//     that matches a finite set of literals renders as membership in
//     that set instead (see [Builder.regexMatcher]).
//   - Presence != PresenceCompare renders the existence probes for
//     TraceQL nil comparisons: `arrayExists(x -> mapContains(x, ?),
//     …)` (HasKey), `arrayExists(x -> not(mapContains(x, ?)), …)`
//     (LacksKey), and `notEmpty(…)` for the empty-Key HasKey form
//     (nested intrinsics — any element at all).
//   - Numeric reads the element as a number, `toFloat64OrNull(x[?])
//     <op> ?`: the OTel-CH Attributes maps are String-valued, and
//     ClickHouse compares a String with a number only after a conversion.
func (b *Builder) exprNestedArrayExists(n *chplan.NestedArrayExists) error {
	switch n.Presence {
	case chplan.PresenceHasKey, chplan.PresenceLacksKey:
		if n.Key == "" {
			// Any-element probe (event:name != nil and friends): the
			// sub-field is a required column of every Nested element,
			// so presence of any element answers the probe.
			if n.Presence == chplan.PresenceLacksKey {
				b.sb.WriteString("empty(")
			} else {
				b.sb.WriteString("notEmpty(")
			}
			b.QualIdent(n.Column, n.SubField)
			b.sb.WriteByte(')')
			return nil
		}
		b.sb.WriteString("arrayExists(x -> ")
		if n.Presence == chplan.PresenceLacksKey {
			b.sb.WriteString("not(mapContains(x, ")
			b.Arg(n.Key)
			b.sb.WriteString("))")
		} else {
			b.sb.WriteString("mapContains(x, ")
			b.Arg(n.Key)
			b.sb.WriteByte(')')
		}
		b.sb.WriteString(", ")
		b.QualIdent(n.Column, n.SubField)
		b.sb.WriteByte(')')
		return nil
	}
	b.sb.WriteString("arrayExists(x -> ")
	elem := nestedElementValue(n, BareIdent("x"))
	switch n.Op {
	case chplan.OpMatch, chplan.OpNotMatch:
		b.regexMatcher(n.Op, elem, subjectPlain, n.Value)
		if b.err != nil {
			return b.err
		}
	default:
		elem(b)
		b.sb.WriteByte(' ')
		b.sb.WriteString(string(n.Op))
		b.sb.WriteByte(' ')
		if err := b.Expr(n.Value); err != nil {
			return err
		}
	}
	b.sb.WriteString(", ")
	b.QualIdent(n.Column, n.SubField)
	b.sb.WriteByte(')')
	return nil
}

// nestedElementValue renders the value a value comparison of n reads off
// elem, an element of n's nested sub-field: the element's entry for n.Key
// (the element itself for none), as a number when n.Numeric.
func nestedElementValue(n *chplan.NestedArrayExists, elem Frag) Frag {
	if n.Key != "" {
		elem = Subscript(elem, Lit(n.Key))
	}
	if n.Numeric {
		elem = Call(string(chplan.FnToFloat64OrNull), elem)
	}
	return elem
}

// anchoredRegexPattern wraps a chplan.OpMatch / chplan.OpNotMatch
// pattern expression so ClickHouse's match() — a SUBSTRING search —
// reproduces Prometheus/Loki/Tempo's regex matcher semantics, which
// are ALWAYS fully anchored: `job=~"ap"` must match ONLY `job="ap"`,
// never `job="api"`. Every current chplan.OpMatch/OpNotMatch producer
// (PromQL label + `__name__` matchers, LogQL stream-selector and
// label-filter-stage matchers, TraceQL `=~`/`!~` attribute and nested
// event/link comparisons) borrows this exact anchored-FastRegexMatcher
// semantics from upstream — PromQL and LogQL both compile matchers
// through prometheus/model/labels, and Tempo's own regex evaluator
// (grafana/tempo/pkg/regexp) is built on labels.NewFastRegexMatcher
// too — so anchoring centrally here, the one step ahead of both of
// [Builder.regexMatcher]'s emission forms (match() over the anchored
// pattern, and the literal-set IN rewrite), covers every head without
// touching any of the three lowering packages. See issue #1741.
//
// The non-capturing group is required: `^1|2.5$` alternates between
// `^1` and `2.5$`, not the intended "the whole string is 1 or 2.5" —
// `^(?:1|2.5)$` is the only correct wrap for alternation patterns.
//
// A user-supplied pattern that already carries its own `^`/`$`
// (`job=~"^api$"`) nests safely: `^(?:^api$)$` still matches only
// "api" in RE2 — `^`/`$` are zero-width assertions, so the nested pair
// composes rather than conflicting. Verified against chDB directly
// (see the PR that introduced this function for the empirical
// before/after `match()` calls).
//
// v's shape is almost always *chplan.LitString — every STATIC matcher
// lowerer binds the pattern as a plain string literal — in which case the
// anchors are folded into the Go string before it becomes the bound
// `?` parameter, so the emitted SQL is byte-identical in shape to the
// unanchored form, just a longer parameter value. Any other Expr shape is
// wrapped with CH's concat() instead, composed via the typed FuncCall Frag
// rather than string concatenation — this is a REAL, reachable shape, not
// defensive: TraceQL's dynamic-attribute regex match (`{ .x =~ .y }`) has
// no compile-time pattern to validate (internal/traceql/ast's
// validateRegexPattern explicitly skips a non-Static RHS) and lowers its
// RHS the same way any other operand reaches this function, so v can be a
// bare ColumnRef/MapAccess resolved per span at query time. Pinned by
// builder_test.go's "binary_match_dynamic_pattern" case.
func anchoredRegexPattern(v chplan.Expr) chplan.Expr {
	const anchorPrefix = "^(?:"
	const anchorSuffix = ")$"
	if lit, ok := v.(*chplan.LitString); ok {
		return &chplan.LitString{V: anchorPrefix + lit.V + anchorSuffix}
	}
	return &chplan.FuncCall{
		Fn: chplan.FnConcat,
		Args: []chplan.Expr{
			&chplan.LitString{V: anchorPrefix},
			v,
			&chplan.LitString{V: anchorSuffix},
		},
	}
}

// regexMatcher renders a label matcher — [anchoredRegexMatch] over the
// pattern [anchoredRegexPattern] anchors. A pattern that fails to render
// latches its error on b.
//
// A pattern whose anchored form matches exactly a finite set of literals
// ([anchoredRegexLiteralSet]) renders as set membership instead —
// `<subject> IN (…)`, or `=` for a one-element set, negated for
// OpNotMatch — which ClickHouse can answer from the primary key or a
// skip index where match() is evaluated row by row.
func (b *Builder) regexMatcher(op chplan.BinaryOp, subject Frag, reading subjectReading, pattern chplan.Expr) {
	anchored := anchoredRegexPattern(pattern)
	if lit, ok := anchored.(*chplan.LitString); ok {
		if set, ok := anchoredRegexLiteralSet(lit.V); ok {
			literalSetMembership(op == chplan.OpNotMatch, subject, set)(b)
			return
		}
	}
	anchoredRegexMatch(op, subject, reading, anchored)(b)
}

// anchoredRegexMatch renders `match(<subject>, <anchored>)`, negated for
// OpNotMatch, through [goRegexMatch], so a subject that is not valid
// UTF-8 is matched as the reference engines' Go regexp matches it. A
// pattern known only at query time is always guarded. reading is
// [readingOf] the subject.
func anchoredRegexMatch(op chplan.BinaryOp, subject Frag, reading subjectReading, anchored chplan.Expr) Frag {
	readsInvalid := true
	if lit, ok := anchored.(*chplan.LitString); ok {
		readsInvalid = regexReadsInvalidUTF8(lit.V)
	}
	m := goRegexMatch(subject, func(fb *Builder) { _ = fb.Expr(anchored) }, readsInvalid, reading)
	if op == chplan.OpNotMatch {
		m = Not(m)
	}
	return m
}

func (b *Builder) exprBinary(bx *chplan.Binary) error {
	if operands, long := longLogicalChain(bx); long {
		return b.exprLogicalChain(bx.Op, operands)
	}
	switch bx.Op {
	case chplan.OpMatch, chplan.OpNotMatch:
		b.regexMatcher(bx.Op, func(fb *Builder) { _ = fb.Expr(bx.Left) }, readingOf(bx.Left), bx.Right)
		return b.err
	case chplan.OpPow:
		b.sb.WriteString("pow(")
		if err := b.Expr(bx.Left); err != nil {
			return err
		}
		b.sb.WriteString(", ")
		if err := b.Expr(bx.Right); err != nil {
			return err
		}
		b.sb.WriteByte(')')
		return nil
	case chplan.OpAtan2:
		// PromQL `l atan2 r` is Go's math.Atan2(l, r); ClickHouse's
		// atan2(y, x) takes the same argument order, so left/right map
		// positionally. Function-call rendering mirrors OpPow — CH has
		// no infix atan2.
		b.sb.WriteString("atan2(")
		if err := b.Expr(bx.Left); err != nil {
			return err
		}
		b.sb.WriteString(", ")
		if err := b.Expr(bx.Right); err != nil {
			return err
		}
		b.sb.WriteByte(')')
		return nil
	case chplan.OpMod:
		return b.emitGoModulo(bx.Left, bx.Right)
	case chplan.OpEq, chplan.OpNe:
		return b.exprEquality(bx)
	}
	b.sb.WriteByte('(')
	if err := b.Expr(bx.Left); err != nil {
		return err
	}
	b.sb.WriteByte(' ')
	b.sb.WriteString(string(bx.Op))
	b.sb.WriteByte(' ')
	if err := b.Expr(bx.Right); err != nil {
		return err
	}
	b.sb.WriteByte(')')
	return nil
}

// exprInList renders chplan.InList as `(<left> IN (<e0>, <e1>, ...))`
// — a single flat tuple membership test. The flatness is the point:
// the equivalent nested OR-chain of equality Binary nodes deepens
// ClickHouse's parser AST by one level per element and trips
// `max_parser_depth` (default 1000, error code 306) around 1000
// elements — the /api/search root-span lookup hit exactly that on
// >1000-trace result sets. The IN tuple's elements are siblings in
// the AST, so parse depth stays constant no matter how long List is.
//
// Literal elements ride the usual positional `?` bound-arg path via
// b.Expr. The outer parens keep the rendered fragment self-delimiting
// when composed into a larger predicate (same posture as exprBinary's
// default arm).
func (b *Builder) exprInList(v *chplan.InList) error {
	if v.Left == nil {
		return fmt.Errorf("%w: chplan.InList requires a left operand", ErrUnsupported)
	}
	if len(v.List) == 0 {
		// CH rejects `x IN ()` with "Function 'in' is supported only if
		// the second argument is non-empty"; surface the misuse here
		// rather than shipping unparseable SQL.
		return fmt.Errorf("%w: chplan.InList requires a non-empty list", ErrUnsupported)
	}
	b.sb.WriteByte('(')
	if err := b.Expr(v.Left); err != nil {
		return err
	}
	if alias, ok := b.listedInList(v); ok {
		if v.Negated {
			b.sb.WriteString(" NOT IN ")
		} else {
			b.sb.WriteString(" IN ")
		}
		b.sb.WriteString(alias)
		b.sb.WriteByte(')')
		return nil
	}
	if v.Negated {
		b.sb.WriteString(" NOT IN (")
	} else {
		b.sb.WriteString(" IN (")
	}
	for i, e := range v.List {
		if i > 0 {
			b.sb.WriteString(", ")
		}
		if err := b.Expr(e); err != nil {
			return err
		}
	}
	b.sb.WriteString("))")
	return nil
}

// The widths emitGoModulo computes a remainder in. A finite float64 is an
// integer significand below 2^float64SignificandBits times a power of two;
// moduloNarrowShift is the most a significand shifts left within a UInt128,
// and moduloWideShift the most it shifts within a UInt256.
const (
	float64FractionBits    = 52
	float64SignificandBits = float64FractionBits + 1
	moduloNarrowShift      = 128 - float64SignificandBits
	moduloWideShift        = 256 - float64SignificandBits
)

// goModuloSQL is the expression emitGoModulo writes between the operands:
// Go's math.Mod over the lambda parameters __mx (the dividend) and __my (the
// divisor). Over |x| = mx·2^ex and |y| = my·2^ey, the integer significands
// and exponents of their bits (a subnormal's exponent is the least normal
// one), math.Mod(x, y) is sign(x)·((mx·2^(ex-ey)) mod my)·2^ey: Go's
// subtractions are each exact, so its remainder is the exact one. The
// significand shifts by ex-ey in a UInt128 where that is at most
// moduloNarrowShift, and in further steps of at most moduloWideShift in a
// UInt256, an arrayFold over as many steps as the shift needs, none for most
// pairs. 2^ey is |y|/my, a power of two the division computes exactly.
var goModuloSQL = func() string {
	fraction, narrow, wide := strconv.Itoa(float64FractionBits), strconv.Itoa(moduloNarrowShift), strconv.Itoa(moduloWideShift)
	bits := func(v string) string { return "reinterpretAsUInt64(abs(" + v + "))" }
	exponent := func(v string) string { return "greatest(bitShiftRight(" + bits(v) + ", " + fraction + "), 1)" }
	significand := func(v string) string {
		return "(" + bits(v) + " - bitShiftLeft(" + exponent(v) + " - 1, " + fraction + "))"
	}
	shift := "(" + exponent("__mx") + " - " + exponent("__my") + ")"
	my := significand("__my")
	// A divisor of 0 takes the NaN branch; the remainder divides by at least
	// 1 so that it raises nothing where ClickHouse evaluates every branch.
	divisor := "greatest(" + my + ", 1)"
	narrowed := "toUInt64(bitShiftLeft(toUInt128(" + significand("__mx") + "), toUInt8(least(" + shift + ", " + narrow + "))) % " + divisor + ")"
	remainder := "arrayFold((__macc, __mi) -> toUInt64(bitShiftLeft(toUInt256(__macc), toUInt8(least(" +
		shift + " - " + narrow + " - " + wide + " * __mi, " + wide + "))) % " + divisor + "), " +
		"range(intDiv(greatest(" + shift + ", " + narrow + ") - " + narrow + " + " + wide + " - 1, " + wide + ")), " +
		narrowed + ")"
	return "multiIf(NOT isFinite(__mx) OR isNaN(__my) OR __my = 0, nan, " +
		"abs(__mx) < abs(__my), __mx, " +
		"if(__mx < 0, CAST(-1 AS Float64), CAST(1 AS Float64)) * toFloat64(" + remainder + ") * (abs(__my) / toFloat64(" + my + ")))"
}()

// emitGoModulo emits a ClickHouse expression that computes
// `math.Mod(left, right)` bit-exact to Go's `math.Mod`, the `%` of
// Prometheus, Loki and Tempo over floats: the exact remainder, with the
// dividend's sign, NaN where the dividend is infinite or either operand NaN
// or the divisor 0, and the dividend itself where the divisor is infinite.
// ClickHouse's own `%` over floats is `x - y*trunc(x/y)`, which rounds:
// `66 % (-22/3)` is exactly 0 there and 7.33… in Go.
//
// The operands are bound once each, as the parameters of a lambda over
// one-element arrays, so each is written once and positional `?`
// placeholders stay aligned. goModuloSQL computes the remainder over them in
// integers.
//
// An operand may be Nullable: the TraceQL numeric-attribute coercion emits
// toFloat64OrNull(...), NULL on a span without the attribute, and
// CAST(NULL AS Float64) aborts the query (CH error 349). ifNull(<operand>,
// nan) reads NULL as NaN, whose remainder is NaN, which no comparison
// matches.
func (b *Builder) emitGoModulo(left, right chplan.Expr) error {
	b.sb.WriteString("arrayMap((__mx, __my) -> " + goModuloSQL + ", [CAST(ifNull(")
	if err := b.Expr(left); err != nil {
		return err
	}
	b.sb.WriteString(", nan) AS Float64)], [CAST(ifNull(")
	if err := b.Expr(right); err != nil {
		return err
	}
	b.sb.WriteString(", nan) AS Float64)])[1]")
	return nil
}

// exprMapKeysContain renders chplan.FnMapKeysContain: over a bare,
// unqualified Map-strategy column, `has(<col>.keys, <key>)`, which reads
// the column's keys subcolumn; any other call renders as
// [Builder.exprMapContainsKey] renders FnMapContainsKey, the JSON-strategy
// existence check included.
func (b *Builder) exprMapKeysContain(args []chplan.Expr) error {
	if len(args) != 2 {
		return b.exprMapContainsKey(args)
	}
	col, ok := args[0].(*chplan.ColumnRef)
	if !ok || col.Qualifier != "" {
		return b.exprMapContainsKey(args)
	}
	if _, isJSON := jsonAttrColumn(b, col); isJSON {
		return b.exprMapContainsKey(args)
	}
	b.sb.WriteString("has(")
	b.QualIdent(col.Name, "keys")
	b.sb.WriteString(", ")
	if err := b.Expr(args[1]); err != nil {
		return err
	}
	b.sb.WriteByte(')')
	return nil
}

// exprFunc renders a FuncCall by resolving its sealed Fn through
// fnResolutions (internal/chsql/fnresolution.go).
//
// chplan.FnMapContainsKey is special-cased ahead of that lookup (see
// exprMapContainsKey) rather than via fnResolution's Render hook: a Render
// function stored in the fnResolutions map that itself calls b.Expr
// transitively reaches resolveFn again (through the generic exprFunc /
// resolveAggFuncName paths), which reads that very map — Go's
// initialization-dependency analysis treats that as a package-init cycle
// even though it is runtime-safe, so the branch has to live here instead.
func (b *Builder) exprFunc(f *chplan.FuncCall) error {
	if f.Fn == chplan.FnMapContainsKey {
		return b.exprMapContainsKey(f.Args)
	}
	if f.Fn == chplan.FnMapKeysContain {
		return b.exprMapKeysContain(f.Args)
	}
	if f.Fn == chplan.FnMapSort {
		return b.exprCanonicalMap(f)
	}
	if f.Fn == chplan.FnPromPredictLinearGrid {
		frag, err := promPredictLinearGridFrag(f.Args)
		if err != nil {
			return err
		}
		frag(b)
		return b.err
	}
	if parsedMapTypeFns[f.Fn] {
		return b.exprParsedMap(f)
	}
	return b.exprFuncCall(f)
}

// exprFuncCall renders a FuncCall whose Fn exprFunc does not special-case,
// through fnResolutions.
func (b *Builder) exprFuncCall(f *chplan.FuncCall) error {
	if unrolled, ok := b.jsonKeyUnrolled(f); ok {
		return b.Expr(unrolled)
	}
	if jsonFullMapFns[f.Fn] {
		f = b.substituteJSONFullMapArgs(f)
	}
	if err := checkAllMatchesPattern(f); err != nil {
		return err
	}
	f = withGoDefaultFlagsPattern(f)
	name, render, err := resolveFn(f.Fn)
	if err != nil {
		return err
	}
	if isUnixTimestamp64Fn(f.Fn) {
		return b.exprUnixTimestamp64(f)
	}
	if render != nil {
		return render(b, f.Args)
	}
	if spec, ok := regexFns[f.Fn]; ok {
		if frag, ok := goRegexCall(name, spec, f); ok {
			frag(b)
			return b.err
		}
	}
	b.sb.WriteString(name)
	b.sb.WriteByte('(')
	for i, a := range f.Args {
		if i > 0 {
			b.sb.WriteString(", ")
		}
		if err := b.Expr(a); err != nil {
			return err
		}
	}
	b.sb.WriteByte(')')
	return nil
}

// exprWindow renders chplan.WindowExpr as `<fn>(<Args>) OVER (PARTITION BY
// <PartitionBy>)` via the Window Frag builder — the same window-clause
// idiom chplan.TopK's computed-K path and the vector-set-op / range-window
// emitters already use, generalised to an arbitrary Expr position. An
// empty PartitionBy renders `OVER ()`, ClickHouse's whole-result-set
// partition.
//
// Fn is resolved through the same fnResolutions table exprFunc uses; a Fn
// resolving to a fnRender hook is rejected, mirroring resolveAggFuncName's
// identical restriction for chplan.AggFunc — no current Fn sets one (see
// fnresolution.go's fnRender doc), so this is a forward guard, not a live
// case.
func (b *Builder) exprWindow(w *chplan.WindowExpr) error {
	name, render, err := resolveFn(w.Fn)
	if err != nil {
		return err
	}
	if render != nil {
		return fmt.Errorf("%w: chplan.WindowExpr Fn %q resolves to a chsql render hook, "+
			"not a plain aggregate name — window position cannot use it", ErrUnsupported, w.Fn)
	}

	var firstErr error
	captureErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	args := w.Args
	fnFrag := func(fb *Builder) {
		fb.sb.WriteString(name)
		fb.sb.WriteByte('(')
		for i, a := range args {
			if i > 0 {
				fb.sb.WriteString(", ")
			}
			captureErr(fb.Expr(a))
		}
		fb.sb.WriteByte(')')
	}

	partitionBy := make([]Frag, 0, len(w.PartitionBy))
	for _, p := range w.PartitionBy {
		expr := p
		partitionBy = append(partitionBy, func(fb *Builder) { captureErr(fb.Expr(expr)) })
	}

	Window(fnFrag, partitionBy, nil)(b)
	return firstErr
}

// exprMapAccess renders a chplan.MapAccess. The default (AttrStrategyMap,
// or a Map operand that isn't a bare column — a composed intermediate map
// like mapUpdate/mapConcat's result really IS a ClickHouse Map regardless
// of the strategy of the column it was seeded from) shape is unchanged:
// `<Map>[<Key>]`.
//
// cerberus issue #2777: when m.Map is a bare *chplan.ColumnRef whose
// AttrStrategy (b.strategies.Attrs) is AttrStrategyJSON, AND m.Key is a
// compile-time literal (*chplan.LitString) — ClickHouse's JSON
// dynamic-subcolumn path syntax is a syntax-level path expression, not a
// function argument, so a non-literal key cannot use it and falls back to
// the Map shape (which will fail at query time against a real JSON column,
// exactly as it did before this issue's work; no plan in this codebase
// currently builds a non-literal MapAccess against a bare attribute-map
// column, see attribute_lookup.go) — the rendering instead reads the
// dynamic subcolumn as the text a Map holds of its value ([jsonAttrText]),
// or, as an operand of an equality no other value satisfies, its strings
// alone ([Builder.exprEqualityOperand]).
//
// Two decisions this bakes in, both empirically verified against real
// ClickHouse (26.5, JSON GA since 25.3) rather than assumed:
//
//  1. Dotted OTel keys (http.status_code) nest by ClickHouse's JSON
//     default — inserting {"http.status_code":"200"} creates a two-level
//     path, and a single backtick-quoted identifier carrying the literal
//     dotted string as ONE token reads it back correctly: ClickHouse's
//     JSON path grammar splits on the dot for nesting regardless of
//     backtick quoting, so b.Ident(key) — the same backtick-doubling
//     identifier writer QualIdent uses, safe against a key containing
//     backticks/spaces/anything else — is both the safe AND the correct
//     choice; no manual segment-splitting is needed. This targets
//     ClickHouse's DEFAULT dot-nesting behaviour only; a table whose
//     ingestion path also or ever set json_type_escape_dots_in_keys=1
//     (percent-encoded flat keys, CH 25.8+) is an explicit, documented
//     non-goal of this slice — tracked as cerberus issue #3063's
//     mixed-history hazard.
//  2. Missing-vs-empty semantics deliberately DIFFER between a raw JSON
//     path read and a Map subscript, and the coalesce wrap exists to
//     NORMALISE that difference away at this one rendering boundary: a
//     JSON path read on a missing key returns SQL NULL (verified: a
//     present-but-empty-string value reads back as the empty string, a
//     genuinely absent path reads back NULL — JSON's Dynamic-subcolumn
//     read distinguishes the two), whereas a ClickHouse Map subscript on
//     a missing key returns the value type's default — the empty string,
//     never NULL. Every existing chplan-level lowering
//     (OTelDottedFallbackChain's terminal bare-MapAccess arm, PromQL/LogQL
//     label resolution, ...) was written against the Map contract and
//     relies on bare MapAccess silently defaulting to the empty string for
//     an absent key, using a SEPARATE mapContains/FnMapContainsKey check
//     wherever it needs to distinguish present-empty from absent.
//     Coalescing to the empty string here reproduces that exact contract
//     for a JSON-typed column so every one of those call sites keeps
//     working unmodified against either physical storage; genuine
//     presence/absence still goes through FnMapContainsKey, whose JSON
//     rendering (below) preserves the real distinction via
//     has(JSONAllPaths(...), ...). Pinned by a chDB differential test
//     (attr_strategy_json_chdb_test.go).
func (b *Builder) exprMapAccess(m *chplan.MapAccess) error {
	if col, key, ok := jsonAttrKeyAccess(b, m); ok {
		jsonAttrText(jsonAttrPath(col, key))(b)
		return b.err
	}
	if err := b.Expr(m.Map); err != nil {
		return err
	}
	b.sb.WriteByte('[')
	if err := b.Expr(m.Key); err != nil {
		return err
	}
	b.sb.WriteByte(']')
	return nil
}

// jsonAttrPath renders `<col>.<path>`, the dynamic subcolumn of a JSON
// column at one path. The path is a syntax token, rendered via Builder.Ident:
// every caller holds it as a compile-time Go string (a literal map key via
// jsonAttrKeyAccess, a FieldAccess.Path, a label name).
func jsonAttrPath(col *chplan.ColumnRef, path string) Frag {
	return func(b *Builder) {
		b.exprColumnRef(col)
		b.sb.WriteByte('.')
		b.Ident(path)
	}
}

// jsonAttrString reads the value at a JSON path as a string, and one that is
// missing or stored as anything but a string as the empty string:
//
//	coalesce(<path>.:String, '')
func jsonAttrString(path Frag) Frag {
	return func(b *Builder) {
		b.sb.WriteString("coalesce(")
		path(b)
		b.sb.WriteString(".:String, '')")
	}
}

// jsonAttrText reads the value at a JSON path as the text a Map(String,
// String) holds of it: a string as it is, a number, a boolean or an array as
// its JSON text, and a missing one as the empty string:
//
//	if(isNull(S), ifNull(JSONExtractString(toJSONString(<path>)), ''), assumeNotNull(S))
//
// where S, `dynamicElement(CAST(<path>, 'Dynamic'), 'String')`, is the value
// if it is a string. S reads the subcolumn toJSONString does, where
// `<path>.:String` is a second one to read; the CAST is for a path the column
// declares a type for, which is no Dynamic. JSONExtractString takes the
// quotes off a value whose type JSON writes as a string, such as a date.
func jsonAttrText(path Frag) Frag {
	str := Call("dynamicElement", Cast(path, "Dynamic"), InlineLit("String"))
	return If(
		Call("isNull", str),
		Call("ifNull", Call("JSONExtractString", Call("toJSONString", path)), InlineLit("")),
		Call("assumeNotNull", str),
	)
}

// jsonStringAlone reports whether a JSON value that reads as the text v
// ([jsonAttrText]) is a string: v is neither empty, as a missing value reads,
// nor the text of a number, a boolean, an array or an object, nor of a date,
// which starts with a digit.
func jsonStringAlone(v string) bool {
	return v != "" && v != "true" && v != "false" && !strings.ContainsRune("-0123456789[{", rune(v[0]))
}

// exprEquality renders `(<left> <op> <right>)` for op = or !=. Against a text
// only a JSON string reads as ([jsonStringAlone]), the other operand reads
// the strings of a JSON path alone: any other value differs from the text
// read either way, and the strings are a smaller subcolumn.
func (b *Builder) exprEquality(bx *chplan.Binary) error {
	operand := func(x, other chplan.Expr) error {
		if lit, ok := other.(*chplan.LitString); ok && jsonStringAlone(lit.V) {
			return b.exprEqualityOperand(x)
		}
		return b.Expr(x)
	}
	b.sb.WriteByte('(')
	if err := operand(bx.Left, bx.Right); err != nil {
		return err
	}
	b.sb.WriteByte(' ')
	b.sb.WriteString(string(bx.Op))
	b.sb.WriteByte(' ')
	if err := operand(bx.Right, bx.Left); err != nil {
		return err
	}
	b.sb.WriteByte(')')
	return nil
}

// exprEqualityOperand renders x as Expr does, but for the JSON paths x may
// answer the value of, which it reads as [jsonAttrString]. A path x tests, or
// passes to any other function, decides what x answers and reads in full.
func (b *Builder) exprEqualityOperand(x chplan.Expr) error {
	switch v := x.(type) {
	case *chplan.MapAccess:
		if col, key, ok := jsonAttrKeyAccess(b, v); ok {
			jsonAttrString(jsonAttrPath(col, key))(b)
			return nil
		}
	case *chplan.FuncCall:
		if !answersAnArm(v) {
			break
		}
		name, _, err := resolveFn(v.Fn)
		if err != nil {
			return err
		}
		args := make([]Frag, len(v.Args))
		for i, a := range v.Args {
			args[i] = exprFrag(a)
			if isArm(v, i) {
				args[i] = func(b *Builder) {
					if err := b.exprEqualityOperand(a); err != nil && b.err == nil {
						b.err = err
					}
				}
			}
		}
		Call(name, args...)(b)
		return b.err
	}
	return b.Expr(x)
}

// answersAnArm reports whether f answers one of its arguments, its arms
// ([isArm]), unchanged.
func answersAnArm(f *chplan.FuncCall) bool {
	switch f.Fn {
	case chplan.FnIf, chplan.FnMultiIf, chplan.FnCoalesce:
		return true
	}
	return false
}

// isArm reports whether argument i of f, which [answersAnArm], is one f may
// answer without testing it: the branches of if and multiIf, and the last
// argument of coalesce, which tests every other for NULL.
func isArm(f *chplan.FuncCall, i int) bool {
	last := i == len(f.Args)-1
	return last || f.Fn != chplan.FnCoalesce && i%2 == 1
}

// jsonAttrColumn reports whether e is a bare *chplan.ColumnRef whose
// AttrStrategy (per b.strategies.Attrs) is AttrStrategyJSON — the shared
// precondition exprMapAccess and exprMapContainsKey both branch on.
func jsonAttrColumn(b *Builder, e chplan.Expr) (*chplan.ColumnRef, bool) {
	col, ok := e.(*chplan.ColumnRef)
	if !ok {
		return nil, false
	}
	if b.strategies.Attrs.Lookup(col.Name) != AttrStrategyJSON {
		return nil, false
	}
	return col, true
}

// jsonAttrKeyAccess reports whether m is a JSON-strategy attribute-map
// access with a compile-time-known key: m.Map is a bare JSON-strategy
// ColumnRef (jsonAttrColumn) and m.Key is a *chplan.LitString. Both
// conditions are required — see exprMapAccess's doc for why a non-literal
// key can't use the JSON dynamic-subcolumn path syntax.
func jsonAttrKeyAccess(b *Builder, m *chplan.MapAccess) (*chplan.ColumnRef, string, bool) {
	col, ok := jsonAttrColumn(b, m.Map)
	if !ok {
		return nil, "", false
	}
	key, ok := m.Key.(*chplan.LitString)
	if !ok {
		return nil, "", false
	}
	return col, key.V, true
}

// exprMapContainsKey renders chplan.FnMapContainsKey. exprFunc dispatches
// here ahead of the generic fnResolutions lookup (see exprFunc's doc for
// why this can't be a fnRender hook stored in that table). The default
// shape — args[0] not a JSON-strategy bare column, or an unexpected arity
// — is unchanged: `mapContains(<args>)`, byte-identical to the plain-Name
// resolution this replaces.
//
// cerberus issue #2777: when args[0] is a bare JSON-strategy ColumnRef,
// existence renders as
//
//	has(JSONAllPaths(<col>), <key>)
//
// — ClickHouse's JSON type reports the FULL dotted OTel key as one leaf
// path string in JSONAllPaths (verified: {"http.status_code":"200"}
// reports the path "http.status_code", not the two intermediate/nested
// segments), so args[1] renders exactly as it would for mapContains — no
// per-segment decomposition needed, and (unlike exprMapAccess's JSON
// branch) args[1] need not be a literal, since has(...) takes a plain
// runtime argument rather than a path-syntax token. This is the real
// present-vs-absent existence check exprMapAccess's coalesce-to-empty-string wrap
// deliberately gives up in exchange for reproducing the Map contract —
// see that function's doc. Pinned by a chDB differential test
// (attr_strategy_json_chdb_test.go).
func (b *Builder) exprMapContainsKey(args []chplan.Expr) error {
	if len(args) == 2 {
		if col, ok := jsonAttrColumn(b, args[0]); ok {
			b.sb.WriteString("has(JSONAllPaths(")
			if err := b.Expr(col); err != nil {
				return err
			}
			b.sb.WriteString("), ")
			if err := b.Expr(args[1]); err != nil {
				return err
			}
			b.sb.WriteByte(')')
			return nil
		}
	}
	b.sb.WriteString("mapContains(")
	for i, a := range args {
		if i > 0 {
			b.sb.WriteString(", ")
		}
		if err := b.Expr(a); err != nil {
			return err
		}
	}
	b.sb.WriteByte(')')
	return nil
}

func (b *Builder) exprMapWithoutKeys(m *chplan.MapWithoutKeys) error {
	// Zero keys is the identity: emit the map directly. The degenerate
	// `mapFilter((k, v) -> NOT (k IN ()), m)` is invalid ClickHouse —
	// CH rejects an empty IN list with "Function 'in' is supported only
	// if second argument is constant or table expression". LogQL
	// `max without () (...)` / PromQL `sum without() (...)` reach this
	// shape with an empty exclusion set, which by upstream semantics
	// groups by the full label set.
	if len(m.Keys) == 0 {
		return b.Expr(m.Map)
	}
	b.sb.WriteString("mapFilter((k, v) -> NOT (k IN (")
	for i, k := range m.Keys {
		if i > 0 {
			b.sb.WriteString(", ")
		}
		b.Arg(k)
	}
	b.sb.WriteString(")), ")
	if err := b.Expr(wholeMapOperand(b, m.Map)); err != nil {
		return err
	}
	b.sb.WriteByte(')')
	return nil
}

// exprMapWithoutEmptyValues renders
//
//	mapFilter((k, v) -> v != '', <map>)
//
// — the CH expression that strips Map entries whose value is the
// empty string. The empty-string literal is emitted inline (no `?`
// placeholder) because it is part of the query shape, not user data.
//
// PromQL `by(...)` aggregation lowering wraps the per-group-key
// `map('label1', gkey_0, ...)` literal with this so series whose
// grouped-by label was absent in the OTel-CH Attributes Map don't
// surface as `{label1=""}` on the wire — Prom canonicalises an
// empty-valued label to "no label", and so do we.
func (b *Builder) exprMapWithoutEmptyValues(m *chplan.MapWithoutEmptyValues) error {
	b.sb.WriteString("mapFilter((k, v) -> v != '', ")
	if err := b.Expr(m.Map); err != nil {
		return err
	}
	b.sb.WriteByte(')')
	return nil
}

// exprLabelReplace renders PromQL `label_replace(v, dst, replacement, src, regex)`
// over a CH Map(String, String). The PromQL semantics are:
//
//   - if `regex` matches the FULL value of `src` (Prom anchors with `^…$`),
//     bind `dst` to the regex-substituted `replacement`;
//   - otherwise leave `dst` unchanged.
//
// Lowers to:
//
//	mapFilter((k, v) -> v != '',
//	    if(match(<map>[?src], ?anchoredRegex),
//	       mapUpdate(<map>, map(?dst,
//	          if(empty(<map>[?src]),
//	             ?emptyReplacement,
//	             replaceRegexpOne(<map>[?src], ?anchoredRegex, ?replacement)))),
//	       <map>))
//
// `anchoredRegex` is `(?s)^(?:<regex>)$` — see [anchorLabelReplaceRegex]
// — so the match is full-string, matching Prometheus's `label_replace`
// anchoring rule (`promql/functions.go`:
// `"^(?s:" + regexStr + ")$"`). The outer mapFilter drops the dst label
// when the substituted replacement is the empty string — Prom's "labels
// set to empty values are dropped" rule.
//
// The inner `if(empty(src), emptyReplacement, replaceRegexpOne(…))`
// short-circuit patches CH ≤ 24.8's divergent behaviour where
// `replaceRegexpOne(”, '^(.*)$', 'value-\1')` returns the empty
// string (the input is silently passed through) instead of the
// spec-correct `"value-"`. The build-time pre-computed
// `emptyReplacement` substitutes every capture group with "" — the
// value Go's `ExpandString` (Prom's reference impl) produces against
// an empty match. CH ≥ 25.8 honours `replaceRegexpOne` on empty
// inputs natively; the conditional collapses harmlessly in that
// regime (both branches produce the same string). The compose +
// compatibility harnesses now run CH 25.8 (reference Prom executes on
// that same harness CH), so emit-side and reference-side moved in
// lock-step — the short-circuit stays because it is forward-safe and
// keeps emission byte-identical across the version move.
//
// When an invalid UTF-8 byte can take part in the regex's match, the
// match test and the substituted value read an invalid source value as
// Go's regexp does: see [goRegexMatch] and [labelReplaceValue].
func (b *Builder) exprLabelReplace(l *chplan.LabelReplace) error {
	pats := labelReplacePatternsOf(l)
	src := labelReplaceSource(l)
	readsInvalid := pats.readInvalidUTF8()
	m := func(fb *Builder) { _ = fb.Expr(l.Map) }
	Call(
		"mapFilter",
		Lambda2("k", "v", Neq(BareIdent("v"), InlineLit(""))),
		If(
			goRegexMatch(src, Lit(pats.anchored), readsInvalid, readingOf(l.Map)),
			Call("mapUpdate", m, Call("map", Lit(l.Dst), If(
				Call("empty", src),
				Lit(l.EmptyReplacement),
				labelReplaceValue(l, src, pats, readsInvalid),
			))),
			m,
		),
	)(b)
	return b.err
}

// labelReplacePatterns are the patterns a label_replace reads its source
// value with: anchored drives the match test and the `replaceRegexpOne`
// template, extract the `extractGroups` capture reads, and wholeMatch the
// read of `$0` when the regex's anchors may split.
type labelReplacePatterns struct {
	anchored, extract, wholeMatch string
}

func labelReplacePatternsOf(l *chplan.LabelReplace) labelReplacePatterns {
	anchored := anchorLabelReplaceRegex(l.Regex)
	return labelReplacePatterns{
		anchored:   anchored,
		extract:    labelReplaceExtractRegex(l, anchored),
		wholeMatch: wholeMatchExtractRegex(l.Regex),
	}
}

// readInvalidUTF8 reports whether an invalid UTF-8 byte can change what
// any of the patterns matches; see [regexReadsInvalidUTF8].
func (p labelReplacePatterns) readInvalidUTF8() bool {
	return regexReadsInvalidUTF8(p.anchored) || regexReadsInvalidUTF8(p.extract) || regexReadsInvalidUTF8(p.wholeMatch)
}

// substituted returns the block the source is spelled through and the
// patterns that read [substituteRunes] of it as these read its U+FFFD
// form, from [substituteFor]; ok is false when there are none.
func (p labelReplacePatterns) substituted() (k substituteBlock, sub labelReplacePatterns, ok bool) {
	k, rewritten, ok := substituteFor([]string{p.anchored, p.extract, p.wholeMatch}, false)
	if !ok {
		return substituteBlock{}, labelReplacePatterns{}, false
	}
	return k, labelReplacePatterns{anchored: rewritten[0], extract: rewritten[1], wholeMatch: rewritten[2]}, true
}

// labelReplaceValue renders the substituted value — the branch taken when
// the regex matched and the source value is non-empty.
//
// When an invalid UTF-8 byte can take part in the match, a source value
// isValidUTF8 rejects is substituted on its U+FFFD form, and the bytes Go
// would copy from it are written back with [restoreInvalidBytes]. A regex
// whose patterns [substituteFor] cannot serve keeps the U+FFFD form's
// result.
func labelReplaceValue(l *chplan.LabelReplace, src Frag, pats labelReplacePatterns, readsInvalid bool) Frag {
	plain := labelReplaceSubstitution(l, src, pats)
	if !readsInvalid {
		return plain
	}
	fffd := labelReplaceSubstitution(l, replacementRunes(src), pats)
	invalid := fffd
	if k, sub, ok := pats.substituted(); ok {
		invalid = restoreInvalidBytes(labelReplaceSubstitution(l, substituteRunes(src, k), sub), fffd)
	}
	return If(isValidUTF8(src), plain, invalid)
}

// labelReplaceSubstitution renders the substituted value of src under
// pats.
//
// Two forms, per chplan.LabelReplace: the `replaceRegexpOne` template,
// and the `concat` over `extractGroups` that carries templates
// referencing a capture group above CH's `\9` ceiling.
func labelReplaceSubstitution(l *chplan.LabelReplace, src Frag, pats labelReplacePatterns) Frag {
	if len(l.Segments) == 0 {
		return Call("replaceRegexpOne", src, Lit(pats.anchored), Lit(l.Replacement))
	}
	// `concat` needs at least one argument, and a decomposition is never
	// empty when it exists — a template that produced no segments has an
	// empty replacement and takes the template path above.
	segs := make([]Frag, 0, len(l.Segments))
	for _, seg := range l.Segments {
		segs = append(segs, labelReplaceSegment(l, seg, src, pats))
	}
	return Call("concat", segs...)
}

// labelReplaceSegment renders one decomposed replacement segment.
//
// A literal run binds as a parameter. A capture reference indexes
// `extractGroups`, which returns every group as an `Array(String)` and so
// has no substitution ceiling; out-of-range and no-match indexing both
// yield the empty string, which is what Go's ExpandString substitutes for
// a group that bound to nothing. The whole-match group is read off the
// source value directly when l.Regex's anchors cannot split (the common
// case) — the anchoring then guarantees a match spans the entire source
// string, and `extractGroups` numbers from the first real group anyway, so
// there is no subscript for the whole match to read even if wanted. When
// [labelReplaceAnchorsMaySplit] reports true, no such guarantee holds — a
// match can cover only a prefix or a suffix — so the whole-match group is
// read back from a dedicated capturing wrapper instead; see
// [wholeMatchExtractRegex].
//
// A segment carrying Fallbacks references a NAME that several capture
// groups share. Go's ExpandString expands it to the first of those groups
// that took part in the match, and the lowering only produces this shape
// once it has proved that no match can pair a first participant capturing
// the EMPTY string with a later listed group capturing text — so over the
// groups it listed, "took part" and "captured something non-empty" pick
// the same one, and the choice becomes an ordinary array search:
//
//	arrayFirst(x -> x != '', [<subscript>, <subscript>, …])
//
// `arrayFirst` returns the element type's default — the empty string —
// when no element qualifies, which is what ExpandString substitutes when
// none of the like-named groups took part. See
// chplan.LabelReplaceSegment.Fallbacks.
func labelReplaceSegment(l *chplan.LabelReplace, seg chplan.LabelReplaceSegment, src Frag, pats labelReplacePatterns) Frag {
	switch seg.Group {
	case chplan.NoCaptureGroup:
		return Lit(seg.Literal)
	case chplan.WholeMatchGroup:
		if labelReplaceAnchorsMaySplit(l.Regex) {
			return captureGroupAt(src, pats.wholeMatch, 1)
		}
		return src
	}
	extract := pats.extract
	if len(seg.Fallbacks) == 0 {
		return captureGroupAt(src, extract, seg.Group)
	}
	candidates := make([]Frag, 0, 1+len(seg.Fallbacks))
	candidates = append(candidates, captureGroupAt(src, extract, seg.Group))
	for _, idx := range seg.Fallbacks {
		candidates = append(candidates, captureGroupAt(src, extract, idx))
	}
	if len(seg.NegativeProbes) != 0 {
		args := make([]Frag, 0, 2*len(candidates)+1)
		for i, candidate := range candidates {
			witness := candidate
			if len(seg.Probes) != 0 {
				witness = captureGroupAt(src, extract, seg.Probes[i])
			}
			condition := Neq(witness, Lit(""))
			if len(seg.NegativeProbes[i]) > 0 {
				// A nullable carrier's own capture may be empty even when it
				// participated. Here the mandatory alternation selected its
				// branch exactly when none of its non-empty siblings did.
				condition = Eq(captureGroupAt(src, extract, seg.NegativeProbes[i][0]), Lit(""))
				for _, idx := range seg.NegativeProbes[i][1:] {
					condition = And(condition, Eq(captureGroupAt(src, extract, idx), Lit("")))
				}
			}
			args = append(args, condition, candidate)
		}
		args = append(args, Lit(""))
		return Call("multiIf", args...)
	}
	if len(seg.Probes) == 0 {
		return Call(
			"arrayFirst",
			Lambda1(labelReplaceCandidateParam, Neq(BareIdent(labelReplaceCandidateParam), Lit(""))),
			Array(candidates...),
		)
	}
	// A probed carrier is one whose own capture cannot say whether it took
	// part in the match, so the test and the answer read different groups.
	// `arrayFirst` over TWO arrays is exactly that shape: the predicate
	// runs over the participation array, and the element returned is the
	// one at the same position of the value array.
	witnesses := make([]Frag, 0, len(seg.Probes))
	for _, idx := range seg.Probes {
		witnesses = append(witnesses, captureGroupAt(src, extract, idx))
	}
	return Call(
		"arrayFirst",
		Lambda2(labelReplaceCandidateParam, labelReplaceWitnessParam,
			Neq(BareIdent(labelReplaceWitnessParam), Lit(""))),
		Array(candidates...),
		Array(witnesses...),
	)
}

// labelReplaceExtractRegex is the pattern the `extractGroups` calls read.
// It is the plan's probed rewrite when it has one — whose synthetic
// groups the segment indices are numbered against — and the plain
// anchored regex otherwise.
func labelReplaceExtractRegex(l *chplan.LabelReplace, anchored string) string {
	if l.ProbedRegex == "" {
		return anchored
	}
	return anchorLabelReplaceRegex(l.ProbedRegex)
}

// labelReplaceAnchorsMaySplit reports whether [anchorLabelReplaceRegex]'s
// `^(?s:…)$` wrapper can bind the anchors around only PART of regex
// instead of the whole pattern — the precondition for trusting that a
// match spans the entire source value (see that function's doc comment
// for the two ways a bare `^…$` gets this wrong, and
// [qlcommon.regexAnchorsMaySplit] for the balanced-parens argument — the
// two must never drift, so this is a byte-for-byte duplicate of that
// check, not an approximation of it). `internal/chsql` may not import
// `internal/qlcommon` (`.go-arch-lint.yml`), so the check is duplicated
// rather than shared, the same way [anchorLabelReplaceRegex] already
// duplicates [qlcommon.anchorRegex]'s spelling.
//
// When this reports false, the anchored pattern is guaranteed to match the
// ENTIRE source value whenever it matches at all, so the whole-match group
// ($0) is exactly the source value and [labelReplaceSource] is both cheaper
// and correct. When it reports true, no such guarantee holds — see
// [chplan.LabelReplace] and the `label_replace` emitter's doc comment — so
// $0 must be read back from [wholeMatchExtractRegex] instead.
func labelReplaceAnchorsMaySplit(regex string) bool {
	if _, err := regexp.Compile(regex); err == nil {
		// Balanced on its own: the wrapper can only nest around it.
		return false
	}
	// Unbalanced on its own AND unbalanced once wrapped never reaches
	// ClickHouse at all — CH's own parse stage rejects it regardless of
	// which form is chosen here, so this is not this function's concern
	// (see qlcommon.regexAnchorsMaySplit).
	_, err := regexp.Compile(anchorLabelReplaceRegex(regex))
	return err == nil
}

// wholeMatchExtractRegex anchors regex the same way
// [anchorLabelReplaceRegex] does, but wraps the whole pattern in an extra
// CAPTURING group so its matched span — Go's `$0` — can be read back via
// `extractGroups`, which exposes captured groups only and never the whole
// match. Used only for a $0 reference against a regex whose anchors may
// split (see [labelReplaceAnchorsMaySplit]); every other $0 reference
// reads [labelReplaceSource] directly instead.
//
// The added group is the pattern's first (its opening parenthesis is the
// leftmost), so it is always capture-group 1 regardless of how many
// groups l.Regex itself declares — nothing else reads this pattern's
// numbering, so no other index needs to account for the shift.
func wholeMatchExtractRegex(regex string) string {
	return "^((?s:" + regex + "))$"
}

// labelReplaceCandidateParam is the lambda parameter naming one
// like-named capture group's capture inside the `arrayFirst` search
// labelReplaceSegment emits. It is emitter-chosen and never collides with
// a column: CH resolves a lambda parameter ahead of any outer name.
const labelReplaceCandidateParam = "x"

// labelReplaceWitnessParam is the second lambda parameter of the
// two-array `arrayFirst` search, naming the capture whose non-emptiness
// reports that the candidate beside it took part in the match. Like
// labelReplaceCandidateParam it is emitter-chosen, and CH resolves a
// lambda parameter ahead of any outer name.
const labelReplaceWitnessParam = "p"

// captureGroupAt returns a Frag for one capture group's value:
// `extractGroups(<src>, <anchored>)[<group>]`.
func captureGroupAt(src Frag, anchored string, group int) Frag {
	return Subscript(
		Call("extractGroups", src, Lit(anchored)),
		Lit(int64(group)),
	)
}

// labelReplaceSource renders the source label's value: `<map>[<src>]`. CH
// map subscript of a missing key returns the empty string, which is how
// PromQL reads an absent source label. A Map that cannot render latches its
// error on the Builder, which Build and exprLabelReplace report.
func labelReplaceSource(l *chplan.LabelReplace) Frag {
	return Subscript(func(fb *Builder) { _ = fb.Expr(l.Map) }, Lit(l.Src))
}

// exprLabelJoin renders PromQL `label_join(v, dst, separator, src1, src2, ...)`
// over a CH Map(String, String):
//
//	mapFilter((k, v) -> v != '',
//	    mapUpdate(<map>, map(?dst, arrayStringConcat([<map>[?src1], <map>[?src2], ...], ?separator))))
//
// Missing source labels read as the empty string from CH's Map default;
// the empty-value mapFilter wrapper then drops `dst` if the joined
// result is entirely empty (e.g. join of all-absent labels with an
// empty separator). The match to Prom semantics is: Prom canonicalises
// empty-valued labels to "absent", same as our drop.
func (b *Builder) exprLabelJoin(l *chplan.LabelJoin) error {
	b.sb.WriteString("mapFilter((k, v) -> v != '', mapUpdate(")
	if err := b.Expr(l.Map); err != nil {
		return err
	}
	b.sb.WriteString(", map(")
	b.Arg(l.Dst)
	b.sb.WriteString(", arrayStringConcat([")
	for i, src := range l.Srcs {
		if i > 0 {
			b.sb.WriteString(", ")
		}
		if err := b.Expr(l.Map); err != nil {
			return err
		}
		b.sb.WriteByte('[')
		b.Arg(src)
		b.sb.WriteByte(']')
	}
	b.sb.WriteString("], ")
	b.Arg(l.Separator)
	b.sb.WriteString("))))")
	return nil
}

// textIndexLikeMinTokenLength is the minimum literal-word length (in
// runes) exprLineContent will emit as a `lower(<Source>) LIKE '%tok%'`
// prefilter conjunct (chopt text_index_line_filter, cerberus issue #2773).
// Mirrors ClickHouse's own text_index_like_min_pattern_length default —
// confirmed via `SELECT value FROM system.settings WHERE name =
// 'text_index_like_min_pattern_length'` against a live 26.4+ server, which
// reports 4. A word shorter than this is still logically implied by the
// row predicate if emitted (the superset guarantee doesn't depend on
// length), but the server's own LIKE-via-text-index dictionary scan can't
// use it for pruning, so dropping it keeps the WHERE clause from growing
// with conjuncts that add per-row evaluation cost with no offsetting
// benefit.
const textIndexLikeMinTokenLength = 4

// asciiLower lowercases only ASCII 'A'-'Z' bytes, leaving every other byte
// — including any UTF-8 continuation byte of a non-ASCII rune — untouched.
// This matches ClickHouse's `lower()` function EXACTLY: `lower()` is
// ASCII-only (confirmed live: `lower('CAFÉ')` → `cafÉ`, the trailing 'É'
// unchanged); `lowerUTF8()` is the separate, Unicode-aware function CH
// offers, and idx_lower_body's DDL expression uses plain `lower(Body)`, not
// lowerUTF8. Go's Unicode-aware strings.ToLower would silently diverge from
// what `lower(Body)` actually contains for any non-ASCII letter, breaking
// the LIKE prefilter's strict-superset guarantee: a needle lowered
// differently than the column it is matched against can mismatch a row the
// exact row predicate DOES match, and the surrounding AND would then wrongly
// drop it.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// escapeLikeLiteral escapes s for embedding inside a ClickHouse LIKE
// pattern's literal portion: backslash (CH's LIKE escape character) and the
// two LIKE metacharacters, `%` and `_`. All three replacements run in ONE
// strings.Replacer pass over the ORIGINAL bytes of s, so a backslash
// introduced by escaping a `%` or `_` is never itself re-escaped — the
// double-escaping bug a naive sequential ReplaceAll chain would have.
// Needed for real log content: an unescaped `_` in a word like "user_id" is
// read by LIKE as the any-single-char wildcard rather than a literal
// underscore, and an unescaped `%` in "92% done" is read as the any-
// sequence wildcard — both would silently widen a conjunct's match set
// beyond the true substring it is meant to test for.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func escapeLikeLiteral(s string) string {
	return likeEscaper.Replace(s)
}

// textIndexLikeTokens splits literal into the whitespace-delimited words
// exprLineContent's ANDed LIKE prefilter checks (cerberus issue #2773) —
// "for multi-word |= literals, emit ANDed per-token LIKE conjuncts" in the
// issue's own words, where a multi-word literal's "tokens" are its words.
// A word shorter than textIndexLikeMinTokenLength is dropped (see that
// constant's doc). A literal with no qualifying word returns nil, telling
// the caller to skip the prefilter and fall back to the exact predicate
// alone.
//
// U+FFFD also delimits words: a regex line filter's U+FFFD matches any
// invalid UTF-8 byte of the line as well as U+FFFD itself (see
// [goRegexMatch]), so a word holding one is not a substring every match
// contains.
func textIndexLikeTokens(literal string) []string {
	fields := strings.FieldsFunc(literal, func(r rune) bool { return unicode.IsSpace(r) || r == utf8.RuneError })
	tokens := make([]string, 0, len(fields))
	for _, f := range fields {
		if utf8.RuneCountInString(f) >= textIndexLikeMinTokenLength {
			tokens = append(tokens, f)
		}
	}
	return tokens
}

// textIndexRegexLiteral reports whether pattern is safely extractable as a
// plain substring literal for the ANDed LIKE prefilter (cerberus issue
// #2773): pattern is parsed with regexp/syntax under RE2 semantics — the
// same engine ClickHouse's match() runs, per internal/logql/lower.go's own
// regexpMergeLabels precedent — and simplified. Only when the result is a
// SINGLE OpLiteral (no anchors, alternation, character classes,
// quantifiers, or any other RE2 construct survives Simplify) is "matches
// this regex" provably equivalent to "contains this substring" for CH's
// unanchored match() search — the equivalence the LIKE prefilter's
// strict-superset argument depends on. Any other pattern shape returns
// ok=false and the caller falls back to match()-only, the boundary the
// issue itself calls for: partial literal-prefix/substring extraction from
// an arbitrary RE2 AST (alternation branches, anchors, repetition) is
// deliberately NOT attempted — this package does not compile RE2 semantics
// into index predicates, only recognizes the special case where a "regex"
// carries none.
func textIndexRegexLiteral(pattern string) (literal string, foldCase, ok bool) {
	re, ok := parseSimplifiedRegex(pattern)
	if !ok || re.Op != syntax.OpLiteral {
		return "", false, false
	}
	return string(re.Rune), re.Flags&syntax.FoldCase != 0, true
}

// asciiFoldSafe reports whether every rune of s is ASCII AND its entire
// RE2 case-folding orbit stays ASCII — the exact condition under which the
// ASCII-only `lower(<Source>) LIKE '%<asciiLower(tok)>%'` conjunct is a
// sound superset of a case-INSENSITIVE match of tok.
//
// Two independent ways a fold-case literal breaks that guarantee, both of
// which this predicate rejects:
//
//   - A non-ASCII rune in the literal. regexp/syntax stores a fold-case
//     OpLiteral as the MINIMUM rune of each fold orbit, so `(?i)café`
//     arrives here as "CAFÉ"; asciiLower leaves the 'É' alone and the
//     needle becomes 'cafÉ', which `lower(Body)` — itself ASCII-only, see
//     asciiLower's doc — never contains for a Body holding 'café'. The
//     conjunct would then drop a row match() DOES match.
//   - An ASCII rune whose orbit reaches OUT of ASCII: 'k'/'K' fold with
//     U+212A KELVIN SIGN and 's'/'S' with U+017F LATIN SMALL LETTER LONG
//     S. A Body carrying either of those characters matches the RE2
//     pattern, but `lower()` leaves the non-ASCII rune untouched, so the
//     ASCII needle misses it.
//
// Only the fold-case path needs this test. A case-SENSITIVE literal is
// already sound for any rune: the row predicate demands the literal's own
// bytes, and ASCII-lowering both sides of a byte-exact containment test
// preserves it (see asciiLower).
func asciiFoldSafe(s string) bool {
	for _, r := range s {
		if r >= utf8.RuneSelf {
			return false
		}
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f >= utf8.RuneSelf {
				return false
			}
		}
	}
	return true
}

// textIndexPrefilterArgs returns the fully-escaped `%tok%` LIKE needles
// exprLineContent should AND together ahead of l's row predicate, or nil
// when no prefilter applies:
//
//   - l.TextIndexPrefilter is false (chopt text_index_line_filter is
//     disabled, or the lowerer never set it) — the whole rewrite is
//     inert, matching the plain predicate byte-for-byte.
//   - l.Negated is true — a superset prefilter has no sound dual for a
//     "must not contain" predicate; see LineContent.TextIndexPrefilter's
//     doc comment.
//   - l.IsRegex is true and the Pattern is not a plain literal in
//     disguise (textIndexRegexLiteral).
//   - the extracted literal has no word long enough to be worth
//     prefiltering (textIndexLikeTokens).
func textIndexPrefilterArgs(l *chplan.LineContent) []string {
	if !l.TextIndexPrefilter || l.Negated {
		return nil
	}
	literal := l.Pattern
	foldCase := false
	if l.IsRegex {
		lit, fold, ok := textIndexRegexLiteral(l.Pattern)
		if !ok {
			return nil
		}
		literal, foldCase = lit, fold
	}
	words := textIndexLikeTokens(literal)
	args := make([]string, 0, len(words))
	for _, w := range words {
		// A fold-case word whose folding escapes ASCII has no sound
		// ASCII-lower needle (asciiFoldSafe). Dropping just that word
		// keeps the remaining conjuncts: each one is independently a
		// superset test, so a SMALLER conjunct set is always still
		// sound — it only prunes fewer granules.
		if foldCase && !asciiFoldSafe(w) {
			continue
		}
		args = append(args, "%"+escapeLikeLiteral(asciiLower(w))+"%")
	}
	if len(args) == 0 {
		return nil
	}
	return args
}

func (b *Builder) exprLineContent(l *chplan.LineContent) error {
	renderMatch := func() error {
		pattern := lineFilterRegex(l.Pattern)
		m := goRegexMatch(func(fb *Builder) { _ = fb.Expr(l.Source) }, Lit(pattern), regexReadsInvalidUTF8(pattern), readingOf(l.Source))
		if l.Negated {
			m = Not(m)
		}
		m(b)
		return b.err
	}
	renderRow := func() error {
		if l.IsRegex {
			// A regex every match of which starts with a literal is guarded
			// by a substring search for that literal — see
			// [lineFilterLiteralPrefix]. position() short-circuits the row
			// before match() evaluates it; a negated filter keeps the rows
			// the literal is absent from, by De Morgan.
			prefix := lineFilterLiteralPrefix(l.Pattern)
			if prefix == "" {
				return renderMatch()
			}
			join := " > 0 AND "
			if l.Negated {
				join = " = 0 OR "
			}
			b.sb.WriteString("(position(")
			if err := b.Expr(l.Source); err != nil {
				return err
			}
			b.sb.WriteString(", ")
			b.Arg(prefix)
			b.sb.WriteByte(')')
			b.sb.WriteString(join)
			if err := renderMatch(); err != nil {
				return err
			}
			b.sb.WriteByte(')')
			return nil
		}
		op := " > 0"
		if l.Negated {
			op = " = 0"
		}
		b.sb.WriteString("(position(")
		if err := b.Expr(l.Source); err != nil {
			return err
		}
		b.sb.WriteString(", ")
		b.Arg(l.Pattern)
		b.sb.WriteByte(')')
		b.sb.WriteString(op)
		b.sb.WriteByte(')')
		return nil
	}

	prefilterArgs := textIndexPrefilterArgs(l)
	if len(prefilterArgs) == 0 {
		return renderRow()
	}

	// Strict-superset prefilter (cerberus issue #2773): each conjunct below
	// can only ELIMINATE granules/rows the row predicate rendered by
	// renderRow() would also have rejected — see
	// LineContent.TextIndexPrefilter's doc comment — so ANDing them ahead of
	// the unchanged row predicate never changes the result set, only how
	// much of Body ClickHouse has to decompress and scan to compute it.
	b.sb.WriteByte('(')
	for _, arg := range prefilterArgs {
		b.sb.WriteString("lower(")
		if err := b.Expr(l.Source); err != nil {
			return err
		}
		b.sb.WriteString(") LIKE ")
		b.Arg(arg)
		b.sb.WriteString(" AND ")
	}
	if err := renderRow(); err != nil {
		return err
	}
	b.sb.WriteByte(')')
	return nil
}

// exprFieldAccess renders a chplan.FieldAccess. A materialized attribute
// column reads byte-identical to the Map subscript below (see
// chplan.FieldAccess.MaterializedColumn's doc and
// AddColumnBuilder.Default's real-ClickHouse evidence) but avoids
// decompressing the wide Attributes Map, so the emitter prefers it
// whenever the lowering layer populated it — checked first,
// unconditionally, since a materialized reference never touches the
// carrier map at all regardless of the carrier's AttrStrategy.
//
// cerberus issue #3062: FieldAccess is "conceptually a generalised
// MapAccess" (see its own doc) but is a DISTINCT chplan.Expr type, so it
// does not automatically inherit exprMapAccess's JSON branch — TraceQL's
// lowerAttribute (internal/traceql/lower.go) builds FieldAccess, never a
// bare MapAccess, for every span/resource/scope attribute read, which is
// precisely why wiring chsql.AttrStrategies end-to-end was NOT sufficient
// on its own to make a JSON-typed traces attribute column work: this
// method is the second half of that fix. f.Path is always a compile-time
// Go string (not a chplan.Expr), so — unlike exprMapAccess's key, which
// must additionally be checked for *chplan.LitString — the JSON branch
// here needs only jsonAttrColumn's bare-JSON-strategy-column check on
// f.Source. Renders the identical
//
//	coalesce(<col>.<path, backtick-quoted>.:String, '')
//
// shape ([jsonAttrString]) exprMapAccess's JSON branch does for an equality
// with a text, a missing key normalised for the same reason: every
// TraceQL comparison lowering (coerceFieldAccess's toFloat64OrNull wrap,
// equality, regex) is written against the Map contract of "absent key
// reads as the empty string", so normalising the JSON path's NULL-on-
// missing behaviour away here keeps every one of those lowerings working
// unmodified against either physical storage — pinned by a chDB
// differential (internal/api/tempo/attr_strategy_json_chdb_test.go)
// exercising both
// the FieldAccess read itself and a numeric comparison built on top of
// it.
func (b *Builder) exprFieldAccess(f *chplan.FieldAccess) error {
	if f.MaterializedColumn != "" {
		b.Ident(f.MaterializedColumn)
		return nil
	}
	if col, ok := jsonAttrColumn(b, f.Source); ok {
		jsonAttrString(jsonAttrPath(col, f.Path))(b)
		return nil
	}
	if err := b.Expr(f.Source); err != nil {
		return err
	}
	b.sb.WriteByte('[')
	b.Arg(f.Path)
	b.sb.WriteByte(']')
	return nil
}

// Frag is the unit of composition: anything that knows how to write
// itself into a Builder. QueryBuilder's slots hold Frag values
// rather than rendered strings so positional `?` arguments stay
// tied to the position they're written at — a fragment passed to
// Where renders into the WHERE clause with its args at the WHERE
// position in the args slice.
type Frag func(b *Builder)

// Col returns a Frag that emits a backtick-quoted column identifier.
// Equivalent to b.Ident(name) but usable as a QueryBuilder slot.
func Col(name string) Frag {
	return func(b *Builder) { b.Ident(name) }
}

// Qual returns a Frag that emits "<qualifier>.<name>" with both
// parts backtick-quoted.
func Qual(qualifier, name string) Frag {
	return func(b *Builder) { b.QualIdent(qualifier, name) }
}

// Lit returns a Frag that emits a `?` placeholder and binds v.
func Lit(v any) Frag {
	return func(b *Builder) { b.Arg(v) }
}

// verbatim is the in-package escape for synthetic emitter-chosen
// tokens that don't fit a typed Frag constructor — local CTE / alias
// names pinned by golden fixtures (`_struct_closure`, `_seed`, the
// `_depth` alias), qualified-bare references like `c._depth` /
// `t.<col>` the recursive CTE walks, and the bare `anchor_ts` / `ts`
// references the range-window emitter uses inside arrayFilter / WHERE
// clauses. None of these take user input; the surrounding emitter
// shape pins their lexical form.
//
// Package-private: external packages can't call it; in-package
// callers reach for it sparingly and only for emitter-controlled
// synthetic tokens. The public typed Frag surface (Call, BareIdent,
// InlineLit, Subscript, Array, If, Lambda1, Subquery, …) covers the
// general case.
func verbatim(sql string) Frag {
	return func(b *Builder) { b.sb.WriteString(sql) }
}

// ddlToken emits a fixed ClickHouse DDL keyword / punctuation token
// verbatim. It is the closed-surface primitive backing the typed DDL
// statement builders in ddl.go (CreateDatabase and the ON CLUSTER /
// ENGINE / TTL clause constructors) — the DDL counterpart of the clause
// keywords QueryBuilder.writeInto writes for SELECT. The argument is
// ALWAYS a compile-time-constant DDL token (e.g. "CREATE DATABASE ",
// " ENGINE = ", "IF NOT EXISTS "), never user, plan, or config data —
// names flow through Ident / BareIdent and values through InlineLit /
// Call. Keeping it here (not in ddl.go) is what lets the DDL builders
// compose statements without any raw sb.Write of their own, so the
// "tokens are written only in builder.go" discipline holds.
func ddlToken(s string) Frag {
	return func(b *Builder) { b.sb.WriteString(s) }
}

// BareIdent returns a Frag that emits name literally — no backtick
// quoting. The narrow trust contract: name MUST be emitter/operator-fixed
// text, never user or query data — never a value that could carry
// attacker- or tenant-controlled bytes through to raw SQL. The typical
// shape is a CH-safe bare identifier (the CH grammar requires
// `[a-zA-Z_][a-zA-Z0-9_]*`) — lambda parameter names
// (`mapFilter((k, v) -> k IN (?), col)` — `k` is not a column) and other
// emitter-controlled bare tokens. One documented exception: a
// data-skipping index TYPE clause (AddIndexBuilder.frag, indexType) may
// legitimately be a parametrized CH type keyword like `set(100)` rather
// than a bare identifier — still safe under this contract (indexType is
// always a fixed, code-authored string, never data), just outside the
// identifier grammar the common case follows.
//
// Prefer Col / Qual for genuine column references — they apply the
// backtick quoting CH expects. BareIdent is for parameter / synthetic
// alias references the emitter pins.
func BareIdent(name string) Frag {
	return func(b *Builder) { b.sb.WriteString(name) }
}

// InlineLit returns a Frag emitting v as an inline literal (no `?`
// placeholder, no positional binding). Supports nil (the NULL
// literal), int64, int, bool, float64, and string (single-quoted with
// CH-style escaping for embedded `'` and `\`). Used for values that are
// part of the query *shape* rather than data:
//
//   - array literals `[0, 1, 2]` — the elements are CH-syntax constants;
//   - default sentinel arguments like `toFloat64(0)` where the 0 is the
//     CH expression's shape, not user input;
//   - constants inside lambda predicates the optimizer needs visible
//     (CH's planner can't push a `?`-bound bound through some expression
//     shapes).
//
// Prefer Lit (which uses `?` binding) when the value is user / plan
// data. InlineLit panics for unsupported types so a mis-typed callsite
// surfaces at test time rather than producing wrong SQL.
func InlineLit(v any) Frag {
	return func(b *Builder) {
		switch x := v.(type) {
		case nil:
			b.sb.WriteString("NULL")
		case int64:
			b.sb.WriteString(strconv.FormatInt(x, 10))
		case int:
			b.sb.WriteString(strconv.FormatInt(int64(x), 10))
		case bool:
			// Bare CH boolean literal (true / false) — the form a
			// ClickHouse SETTINGS / DDL value takes when it isn't a
			// quoted string. ClickHouse accepts the bare keywords for
			// boolean settings.
			b.sb.WriteString(strconv.FormatBool(x))
		case float64:
			// Mirror the LitFloat path in Builder.Expr: emit ±Inf
			// / NaN as a CH-portable division form so the SQL the
			// driver assembles never carries the mixed-case
			// identifier strings real CH 24.x rejects.
			if writeInlineNonFinite(b, x) {
				break
			}
			b.sb.WriteString(floatLiteralText(x))
		case string:
			b.sb.WriteByte('\'')
			for i := 0; i < len(x); i++ {
				c := x[i]
				if c == '\'' || c == '\\' {
					b.sb.WriteByte('\\')
				}
				b.sb.WriteByte(c)
			}
			b.sb.WriteByte('\'')
		default:
			panic(fmt.Sprintf("chsql: InlineLit unsupported type %T", v))
		}
	}
}

// chMaxNumberLiteralLength is the longest numeric literal ClickHouse's SQL
// parser accepts: ParserNumber's MAX_LENGTH_OF_NUMBER
// (src/Parsers/ExpressionElementParsers.cpp), which refuses a longer token
// with a syntax error. Positional-notation text for a double needs up to
// 2+323+17 characters (a subnormal), so it can run past the limit.
const chMaxNumberLiteralLength = 319

// floatLiteralText renders a finite float64 as ClickHouse numeric-literal
// text that parses back to the same double. Positional notation (no
// exponent, trailing zeros stripped) is the default; a value whose
// positional text exceeds chMaxNumberLiteralLength — a subnormal such as
// 4.9e-324 — is written in the shortest exponent form instead, which
// ClickHouse parses to the identical double.
func floatLiteralText(x float64) string {
	if s := strconv.FormatFloat(x, 'f', -1, 64); len(s) <= chMaxNumberLiteralLength {
		return s
	}
	return strconv.FormatFloat(x, 'e', -1, 64)
}

// Render materialises a standalone Frag into (sql, args) by rendering it
// against a fresh Builder. Use it when a Frag is itself a complete
// top-level statement — e.g. a UnionAll of SELECT arms run directly as a
// query rather than wrapped in an outer SELECT … FROM (…). Wrapping a
// Map-typed projection in a redundant `SELECT * FROM (…)` boundary makes
// some ClickHouse drivers (chdb) refuse to cast the column back to MAP, so
// the bare-Frag render keeps the union as the top-level SELECT.
func Render(f Frag) (string, []any) {
	sql, args, _ := RenderCounted(f)
	return sql, args
}

// RenderCounted is Render plus the rendered statement's physical-table scan
// count (see QueryBuilder.BuildCounted for why a direct dispatcher needs
// it). It is the render every top-level UnionAll dispatch outside the
// engine goes through, so the count is taken from the same Builder that
// produced the text.
func RenderCounted(f Frag) (sql string, args []any, physicalScans int) {
	b := NewBuilder()
	f(b)
	// Render's callers (RenderDDL, the prom /series union) only ever hand
	// it Frags that compose Ident / InlineLit / Call / pre-rendered
	// subqueries and never reach chplan.Expr — so b.err is always nil
	// here. Discarding it keeps Render's signature stable; see Builder.err.
	sql, args, _ = b.Build()
	return sql, args, b.physicalScans
}

// UnionAll joins one or more Frags with " UNION ALL " between them. It
// is the typed alternative to `strings.Join(parts, " UNION ALL ")` —
// keeping the keyword inside the typed surface so the audit grep for
// clause-keyword cosplay stays clean. Each part is rendered in order
// and its `?` args bind at the position they're emitted.
//
// UNION is a SELECT-level binary operator (mirrors the SetUnion path
// in set_op.go), not a clause inside a single SELECT, so it lives as
// a standalone Frag constructor rather than a QueryBuilder slot.
//
// Typical use: pass QueryBuilder.Frag() values as parts so each arm
// renders as a parenthesised (SELECT …) and the whole UnionAll Frag
// is plugged into the outer QueryBuilder.From slot.
//
// Zero parts is a programmer error and panics; one part is rendered
// unchanged (no UNION keyword emitted).
func UnionAll(parts ...Frag) Frag {
	if len(parts) == 0 {
		panic("chsql: UnionAll requires at least one part")
	}
	return func(b *Builder) {
		for i, p := range parts {
			if i > 0 {
				b.sb.WriteString(" UNION ALL ")
			}
			p(b)
		}
	}
}

// UnionDistinct renders `<p1> UNION DISTINCT <p2> UNION DISTINCT …`.
// CH's UNION DISTINCT dedupes on the full row tuple. Same composition
// shape as UnionAll; see its godoc.
//
// It has no caller in the emitters, and a new one needs a reason. A CH
// Map compares POSITIONALLY over its (keys, values) arrays, so a full-row
// dedup over any projection carrying ResourceAttributes / SpanAttributes
// treats one span redelivered under a different OTLP attribute key order
// as two rows. Every span-row union in this package therefore dedupes on
// span IDENTITY instead — `UnionAll` + `LIMIT 1 BY (TraceId, SpanId)`;
// see emitStructuralSpanUnion (structural_join.go) and emitSetOperation
// (set_op.go). Reach for UnionDistinct only where the dedup tuple is
// genuinely the whole row AND provably carries no Map column.
func UnionDistinct(parts ...Frag) Frag {
	if len(parts) == 0 {
		panic("chsql: UnionDistinct requires at least one part")
	}
	return func(b *Builder) {
		for i, p := range parts {
			if i > 0 {
				b.sb.WriteString(" UNION DISTINCT ")
			}
			p(b)
		}
	}
}

// As wraps expr in "<expr> AS <alias>" with the alias backtick-quoted.
// The typed alternative to `b.writeSQL(" AS "); b.Ident(alias)`; using
// As keeps the AS keyword inside the typed surface so the audit grep
// for clause-keyword cosplay stays clean. If alias is empty the inner
// expression is emitted unchanged (no AS clause).
func As(expr Frag, alias string) Frag {
	if alias == "" {
		return expr
	}
	return func(b *Builder) {
		expr(b)
		b.sb.WriteString(" AS ")
		b.Ident(alias)
	}
}

// RawAs wraps expr in "<expr> AS <bareAlias>" with the alias emitted
// VERBATIM (no backticks). It is the un-quoted sibling of As, for the
// windowed-array idiom's internal aliases (`series_array`,
// `window_pairs`, `anchor_ts`, …) that are emitter-chosen, never
// user-supplied, and must stay un-backticked to keep the byte-level
// golden fixtures stable. The alias flows through verbatim, which is
// what keeps the AS keyword + alias inside builder.go's closed token
// surface rather than a raw sb.Write at the call site. Empty bareAlias
// renders the expression bare (no AS clause).
func RawAs(expr Frag, bareAlias string) Frag {
	if bareAlias == "" {
		return expr
	}
	return func(b *Builder) {
		expr(b)
		verbatim(" AS " + bareAlias)(b)
	}
}

// operandObserver, when installed, sees every infix operator this file
// renders — [binOp], [And], [Or] and [Not] — together with the exact text
// each operand rendered to. None of those constructors parenthesises a
// compound operand (see [Paren]'s contract: the caller wraps), so the
// observer is the one place a caller-side precedence mistake — a
// lower-precedence operator sitting at depth 0 inside an operand — is
// visible with its structure intact; the rendered text alone cannot tell
// `x + y * z` built from Mul(Add(x, y), z) apart from the intended one.
//
// nil in production: the render path pays one atomic load per operator
// and nothing else. The precedence guard test installs it over the emit
// suites (builder_precedence_guard_test.go).
var operandObserver atomic.Pointer[func(op string, operands []string)]

// renderOperands renders each part in turn, joining consecutive parts with
// sep, and hands the operator plus every operand's text to the installed
// [operandObserver], if any.
func renderOperands(b *Builder, op, sep string, parts []Frag) {
	observer := operandObserver.Load()
	if observer == nil {
		for i, p := range parts {
			if i > 0 {
				b.sb.WriteString(sep)
			}
			p(b)
		}
		return
	}
	texts := make([]string, 0, len(parts))
	for i, p := range parts {
		if i > 0 {
			b.sb.WriteString(sep)
		}
		start := b.sb.Len()
		p(b)
		texts = append(texts, b.sb.String()[start:])
	}
	(*observer)(op, texts)
}

// binOp returns a Frag that renders "<l> <op> <r>" with single spaces
// around op. Shared shape for the comparison + arithmetic operator
// constructors below — each typed wrapper just supplies its op token.
func binOp(op string, l, r Frag) Frag {
	return func(b *Builder) {
		renderOperands(b, op, " "+op+" ", []Frag{l, r})
	}
}

// Eq returns a Frag rendering "<l> = <r>".
func Eq(l, r Frag) Frag { return binOp("=", l, r) }

// Neq returns a Frag rendering "<l> != <r>".
func Neq(l, r Frag) Frag { return binOp("!=", l, r) }

// Gt returns a Frag rendering "<l> > <r>".
func Gt(l, r Frag) Frag { return binOp(">", l, r) }

// Gte returns a Frag rendering "<l> >= <r>".
func Gte(l, r Frag) Frag { return binOp(">=", l, r) }

// Lt returns a Frag rendering "<l> < <r>".
func Lt(l, r Frag) Frag { return binOp("<", l, r) }

// Lte returns a Frag rendering "<l> <= <r>".
func Lte(l, r Frag) Frag { return binOp("<=", l, r) }

// Like returns a Frag rendering "<l> LIKE <r>".
func Like(l, r Frag) Frag { return binOp("LIKE", l, r) }

// NotLike returns a Frag rendering "<l> NOT LIKE <r>".
func NotLike(l, r Frag) Frag { return binOp("NOT LIKE", l, r) }

// And returns a Frag joining parts with " AND ". Panics if parts is empty.
func And(parts ...Frag) Frag {
	if len(parts) == 0 {
		panic("chsql: And requires at least one part")
	}
	return func(b *Builder) {
		renderOperands(b, "AND", " AND ", parts)
	}
}

// Or returns a Frag joining parts with " OR ". Panics if parts is empty.
func Or(parts ...Frag) Frag {
	if len(parts) == 0 {
		panic("chsql: Or requires at least one part")
	}
	return func(b *Builder) {
		renderOperands(b, "OR", " OR ", parts)
	}
}

// Not returns a Frag rendering "NOT <f>". No parens are added — the
// caller wraps with Paren if precedence requires it.
func Not(f Frag) Frag {
	return func(b *Builder) {
		b.sb.WriteString("NOT ")
		renderOperands(b, "NOT", "", []Frag{f})
	}
}

// Add returns a Frag rendering "<l> + <r>".
func Add(l, r Frag) Frag { return binOp("+", l, r) }

// Sub returns a Frag rendering "<l> - <r>".
func Sub(l, r Frag) Frag { return binOp("-", l, r) }

// Mul returns a Frag rendering "<l> * <r>".
func Mul(l, r Frag) Frag { return binOp("*", l, r) }

// Div returns a Frag rendering "<l> / <r>".
func Div(l, r Frag) Frag { return binOp("/", l, r) }

// Mod returns a Frag rendering "<l> % <r>".
func Mod(l, r Frag) Frag { return binOp("%", l, r) }

// Neg returns a Frag rendering "-<f>" (no space between the minus and
// the operand).
func Neg(f Frag) Frag {
	return func(b *Builder) {
		b.sb.WriteByte('-')
		f(b)
	}
}

// Paren returns a Frag rendering "(<f>)" with no inner whitespace.
func Paren(f Frag) Frag {
	return func(b *Builder) {
		b.sb.WriteByte('(')
		f(b)
		b.sb.WriteByte(')')
	}
}

// Tuple returns a Frag rendering "(<p0>, <p1>, ...)". Panics if parts
// is empty (an empty tuple is a CH syntax error).
func Tuple(parts ...Frag) Frag {
	if len(parts) == 0 {
		panic("chsql: Tuple requires at least one part")
	}
	return func(b *Builder) {
		b.sb.WriteByte('(')
		for i, p := range parts {
			if i > 0 {
				b.sb.WriteString(", ")
			}
			p(b)
		}
		b.sb.WriteByte(')')
	}
}

// Cast returns a Frag rendering "CAST(<f> AS <typ>)". typ is a CH type
// name (e.g. "Float64") and is emitted verbatim — same trust contract
// as Raw, the caller is responsible for ensuring it is a safe literal.
func Cast(f Frag, typ string) Frag {
	return func(b *Builder) {
		b.sb.WriteString("CAST(")
		f(b)
		b.sb.WriteString(" AS ")
		b.sb.WriteString(typ)
		b.sb.WriteByte(')')
	}
}

// CanonicalMap renders the canonical, key-ordered form of a label Map —
// the series-identity key every GROUP BY, ORDER BY, PARTITION BY and match
// key over a whole label set binds to — as [chplan.CanonicalMapFunc] over
// m. Under SchemaStrategies.CanonicalMapTypeCast the call is cast back to
// the type ClickHouse parses from m's type name:
//
//	CAST(mapSort(<m>), toTypeName(<m>))
//
// m is rendered once; its text and bound arguments are replayed into
// toTypeName rather than rendered a second time, and toTypeName is folded
// to a constant during analysis, so the replayed copy is never evaluated.
// mapSort keeps its argument's key and value types, so m's type name is
// the name of the sorted Map's own type and the cast converts no value.
// canonical_map.go records why the cast exists and why it reads m's type
// rather than naming the sorted Map with an inline alias.
func CanonicalMap(m Frag) Frag {
	return func(b *Builder) {
		canonicalMap(b.strategies.CanonicalMapTypeCast, m)(b)
	}
}

// canonicalMap renders [chplan.CanonicalMapFunc] over m, cast back to the
// type parsed from m's type name when typeCast holds ([CanonicalMap]).
func canonicalMap(typeCast bool, m Frag) Frag {
	return func(b *Builder) {
		if typeCast {
			b.sb.WriteString("CAST(")
		}
		b.sb.WriteString(chplan.CanonicalMapFunc)
		b.sb.WriteByte('(')
		start, argStart, scanStart := b.sb.Len(), len(b.args), b.physicalScans
		m(b)
		b.sb.WriteByte(')')
		if !typeCast {
			return
		}
		b.writeReplayedTypeName(start, b.sb.Len()-1, argStart, scanStart)
	}
}

// ParsedMapType renders m, a call to a Map function that derives its result
// type from the underlying Array(Tuple(key, value)) (mapConcat, mapApply,
// mapFilter),
// cast back to the type ClickHouse parses from m's own type name under
// SchemaStrategies.CanonicalMapTypeCast:
//
//	CAST(<m>, toTypeName(<m>))
//
// and bare otherwise. m is rendered once and replayed into toTypeName, as in
// [CanonicalMap]; the cast converts no value. canonical_map.go records why.
func ParsedMapType(m Frag) Frag {
	return func(b *Builder) {
		if !b.strategies.CanonicalMapTypeCast {
			m(b)
			return
		}
		b.sb.WriteString("CAST(")
		start, argStart, scanStart := b.sb.Len(), len(b.args), b.physicalScans
		m(b)
		b.writeReplayedTypeName(start, b.sb.Len(), argStart, scanStart)
	}
}

// writeReplayedTypeName closes a type cast opened with "CAST(" by writing
// ", toTypeName(<text>))", where text is the already-rendered SQL in
// [start, end), and replays the arguments that text bound (from argStart)
// and the physical scans it counted (from scanStart), so the placeholders
// and the bound arguments stay aligned.
func (b *Builder) writeReplayedTypeName(start, end, argStart, scanStart int) {
	text, argEnd := b.sb.String()[start:end], len(b.args)
	b.sb.WriteString(", toTypeName(")
	b.sb.WriteString(text)
	b.args = append(b.args, b.args[argStart:argEnd]...)
	b.physicalScans += b.physicalScans - scanStart
	b.sb.WriteString("))")
}

// Array returns a Frag rendering a CH array literal "[<e0>, <e1>, …]".
// An empty elems list renders as "[]" (CH accepts the empty-array
// literal; its element type is inferred from the surrounding context
// or, if standalone, defaults to `Array(Nothing)`).
//
// Element Frags emit their own `?` placeholders if present; bound args
// land in element order.
func Array(elems ...Frag) Frag {
	return func(b *Builder) {
		b.sb.WriteByte('[')
		writeFragList(b, elems)
		b.sb.WriteByte(']')
	}
}

// Subscript returns a Frag rendering "<container>[<key>]" — CH's Map /
// Array subscript shape (`col[?]`, `arr[idx]`). Both operands are
// rendered through their Frag callbacks so any `?` placeholders bind
// in container-then-key order.
//
// Companion to Builder.MapAt (which is the same shape but with a
// hard-coded bare column name + `?`-bound key); Subscript is the typed
// Frag form for the general case where container and key are arbitrary
// expressions.
func Subscript(container, key Frag) Frag {
	return func(b *Builder) {
		container(b)
		b.sb.WriteByte('[')
		key(b)
		b.sb.WriteByte(']')
	}
}

// TupleIndex returns a Frag rendering "<tuple>.<n>" — CH's 1-based
// positional tuple-element access (`t.1`, `t.2`). n is written directly
// into the SQL text rather than bound as a `?` placeholder: CH's tuple
// dot-index syntax requires a compile-time integer literal at that
// position, not a parameter. n must be >= 1 (CH tuple indices are
// 1-based); callers pass a small, self-evident positional constant
// (invariant 13's own carve-out), never a computed or business value.
func TupleIndex(tuple Frag, n int) Frag {
	if n < 1 {
		panic(fmt.Sprintf("chsql: TupleIndex n must be >= 1 (1-based), got %d", n))
	}
	return func(b *Builder) {
		tuple(b)
		b.sb.WriteByte('.')
		b.sb.WriteString(strconv.Itoa(n))
	}
}

// If returns a Frag rendering "if(<cond>, <then>, <else>)" — CH's
// ternary `if` function. The fixed-arity wrapper around Call("if", …)
// makes the structural intent grep-able and rejects ill-arity uses at
// compile time.
func If(cond, thenF, elseF Frag) Frag {
	return Call("if", cond, thenF, elseF)
}

// Lambda1 returns a Frag rendering "<param> -> <body>" — a CH
// single-parameter lambda (no parens around the parameter, matching
// CH's conventional shape for `arrayMap(x -> ..., arr)`). For multi-
// parameter lambdas use Lambda2 (or Builder.Lambda for the general
// N-arity case — it wraps params in parens).
//
// param is emitted via BareIdent's trust contract: must be a CH-safe
// bare identifier (`[a-zA-Z_][a-zA-Z0-9_]*`); the caller is responsible.
func Lambda1(param string, body Frag) Frag {
	return func(b *Builder) {
		b.lambda(func(b *Builder) {
			b.sb.WriteString(param)
			b.sb.WriteString(" -> ")
			body(b)
		})
	}
}

// Lambda2 returns a Frag rendering "(<p1>, <p2>) -> <body>" — a CH
// two-parameter lambda, the shape `arrayMap` / `arrayFilter` /
// `arrayFold` use for paired-array operations like
// `arrayMap((p, c) -> if(c < p, c, c - p), prev, curr)`. Both
// parameter names follow BareIdent's trust contract.
func Lambda2(p1, p2 string, body Frag) Frag {
	return func(b *Builder) { b.Lambda([]string{p1, p2}, body) }
}

// RangeWindowFilter renders
//
//	arrayFilter(p -> tupleElement(p, 1) >  <start>
//	              AND tupleElement(p, 1) <= <end>,
//	            <series>)
//
// — the per-series clamp to the (start, end] window used by every
// range-window emitter. The interval is left-open / right-closed to
// match PromQL range vector selector semantics: a sample at exactly
// t = end - range is *not* part of the window, while a sample at
// exactly t = end is. series is a CH array of (Timestamp, Value)
// tuples (typically the `series_array` alias projected by the
// innermost groupArray + arraySort layer). The lambda parameter `p`
// binds each tuple; `tupleElement(p, 1)` extracts the timestamp.
//
// Composed entirely from typed primitives — no raw SQL writes — so
// the audit grep for clause-keyword cosplay stays clean. The
// start / end / series Frags emit their own `?` placeholders if
// present; bound args land in start → end → series order.
func RangeWindowFilter(start, end, series Frag) Frag {
	tsElem := Call("tupleElement", BareIdent("p"), InlineLit(int64(1)))
	body := And(Gt(tsElem, start), Lte(tsElem, end))
	return Call("arrayFilter", Lambda1("p", body), series)
}

// CounterDelta renders
//
//	arrayMap((p, c) -> if(c < p, c, c - p),
//	         arrayPopBack(arrayMap(x -> tupleElement(x, 2), <seriesArr>)),
//	         arrayPopFront(arrayMap(x -> tupleElement(x, 2), <seriesArr>)))
//
// — the counter-reset-aware pair-wise delta over the values of a CH
// array of (Timestamp, Value) tuples. arrayPopBack drops the last
// element to yield the `prev` sample list; arrayPopFront drops the
// first to yield the `curr` sample list; the lambda pairs them and
// emits `curr - prev` for monotonic moves or `curr` itself when a
// counter reset (curr < prev) is detected.
//
// The result is an Array(Float64); callers typically wrap it in
// `arraySum(...)` to reduce to the scalar delta over the window.
// CounterDelta is intentionally not pre-wrapped so the typed surface
// stays compositional (an emitter that wants the array form — e.g.
// for cumulative-delta debugging — can drop the arraySum).
//
// seriesArr is rendered twice (once into each arrayPopBack /
// arrayPopFront branch). For callers passing a Frag with `?`
// bindings this would double-bind; in practice the emitter always
// passes a bare alias reference (`BareIdent("window_pairs")`) which
// has no args.
func CounterDelta(seriesArr Frag) Frag {
	valsArr := func() Frag {
		return Call(
			"arrayMap",
			Lambda1("x", Call("tupleElement", BareIdent("x"), InlineLit(int64(2)))),
			seriesArr,
		)
	}
	lambdaBody := If(
		Lt(BareIdent("c"), BareIdent("p")),
		BareIdent("c"),
		Sub(BareIdent("c"), BareIdent("p")),
	)
	return Call(
		"arrayMap",
		Lambda2("p", "c", lambdaBody),
		Call("arrayPopBack", valsArr()),
		Call("arrayPopFront", valsArr()),
	)
}

// CounterOrDeltaSum renders the window's total increase over `pairs`
// (an Array(Tuple(ts, value)), typically `window_pairs`, ascending by
// timestamp), branching at RUNTIME on a per-series-window
// AggregationTemporality read (`temporality`) between:
//
//   - DELTA (schema.AggregationTemporalityDelta): each stored sample is
//     already the increase since the PREVIOUS sample only, so the
//     window's total increase is the sum of its raw values EXCLUDING the
//     earliest (first-in-time) sample —
//     `arraySum(arrayMap(x -> tupleElement(x, 2), pairs)) - tupleElement(pairs[1], 2)`.
//     The earliest sample's own value already covers the interval ENDING
//     at (and therefore starting BEFORE) `pairs[1]`'s timestamp — the same
//     coverage the shared extrapolation layer's `duration_to_start`
//     independently reconstructs from the window's edge to `first_ts`.
//     Summing every raw value including that first one would double-count
//     that leading interval: it both feeds the raw sum AND gets
//     re-extrapolated via `first_ts`. Dropping it makes this the exact
//     analogue of the CUMULATIVE branch's `last - first` telescoping sum
//     (a running total built by prefix-summing these same DELTA values
//     satisfies `running(last_ts) - running(first_ts) ==
//     sum(pairs[2:]) `, an identity independent of how uniform the deltas
//     are), which is what makes a DELTA counter and its equivalent
//     CUMULATIVE running-total counter agree exactly, not just
//     approximately, once the shared extrapolation factor is layered on
//     top of either.
//   - anything else (CUMULATIVE, or the legacy zero/UNSPECIFIED
//     reading): Prometheus's counter-reset-aware delta,
//     `arraySum(CounterDelta(pairs))` — the historical, pre-#1628
//     behaviour every rate / increase lowering applied unconditionally.
//
// temporality is nil for callers whose RangeWindow carries no
// TemporalityColumn (Gauge-table input, or the Scan.UnionTables
// cross-table routing, which drops the Sum-only column from its
// projection so the union's column list still matches) — with a nil
// temporality, CounterOrDeltaSum renders the CUMULATIVE branch
// unconditionally, byte-identical to every query emitted before #1628.
//
// This is the ONE branch every counter-reading range function shares:
// rate / increase call it here; the classic-histogram bucket fold
// (internal/promql's counterIncreaseFold) transcribes the identical
// branch into the bucket-array domain, since that path builds a
// chplan.Expr tree rather than a chsql.Frag and so cannot call this
// function directly — see counterIncreaseFold's doc comment for the
// cross-reference. See issue #1628.
func CounterOrDeltaSum(pairs, temporality Frag) Frag {
	cumulative := Call("arraySum", CounterDelta(pairs))
	if temporality == nil {
		return cumulative
	}
	firstVal := tupleElemFrag(Subscript(pairs, InlineLit(int64(1))), 2)
	delta := Sub(Call("arraySum", pairsValuesFrag(pairs)), firstVal)
	return If(Eq(temporality, InlineLit(schema.AggregationTemporalityDelta)), delta, cumulative)
}

// CounterOrDeltaPairDelta renders the increase between ONE adjacent pair
// of counter samples — `prev` at the earlier timestamp, `curr` at the
// later one — branching at RUNTIME on the same per-series
// AggregationTemporality read CounterOrDeltaSum branches on:
//
//   - DELTA (schema.AggregationTemporalityDelta): `curr` is ALREADY the
//     increase over the interval ending at its own timestamp, which for
//     an adjacent pair is exactly `(prev_ts, curr_ts]` — so the pair's
//     increase is the raw `curr` value, nothing subtracted. This is
//     CounterOrDeltaSum's DELTA branch specialised to a two-element
//     window: `sum(values) - values[first]` over `[prev, curr]` is
//     `prev + curr - prev`, i.e. `curr`.
//   - anything else (CUMULATIVE, or the legacy zero/UNSPECIFIED
//     reading): Prometheus's counter-reset-aware pair delta,
//     `if(curr < prev, curr, curr - prev)` — the historical,
//     pre-#1628 behaviour irate applied unconditionally.
//
// temporality is nil for callers whose RangeWindow carries no
// TemporalityColumn, and renders the CUMULATIVE branch alone —
// byte-identical to every query emitted before this branch existed.
//
// This is the two-sample sibling of CounterOrDeltaSum: `irate` reads
// only the window's last two samples, so it needs the pair form rather
// than the whole-window sum. `idelta` deliberately does NOT call it —
// it is a gauge function that never applied the counter-reset rule in
// the first place, so it has no temporality-dependent branch. See
// issue #1963.
//
// prev and curr are each rendered up to twice (once per branch), so
// callers pass bare token Frags (a tupleElement over an aliased array),
// never a Frag carrying `?` bindings.
func CounterOrDeltaPairDelta(prev, curr func() Frag, temporality Frag) Frag {
	cumulative := If(Lt(curr(), prev()), curr(), Sub(curr(), prev()))
	if temporality == nil {
		return cumulative
	}
	return If(Eq(temporality, InlineLit(schema.AggregationTemporalityDelta)), curr(), cumulative)
}

// pairsValuesFrag renders `arrayMap(x -> tupleElement(x, 2), <pairs>)`
// — the values-only projection out of an arbitrary Array(Tuple(ts,
// value)) Frag. Distinct from range_window.go's windowValsFrag, which
// hard-wires the `window_pairs` alias; this variant takes the pairs
// Frag as an argument so CounterOrDeltaSum works for both the
// `window_pairs`-aliased row-shape path and any future caller with a
// differently-named or inline pairs expression.
func pairsValuesFrag(pairs Frag) Frag {
	return Call(
		"arrayMap",
		Lambda1("x", Call("tupleElement", BareIdent("x"), InlineLit(int64(2)))),
		pairs,
	)
}

// IfNonZero renders
//
//	if(length(window_vals) > 0, <num> / <denom>, 0.0)
//
// — the divide-by-zero guard used by the LogQL log-rate window
// reducer (and any future *_over_time / *_rate reducer that maps an
// empty window to 0.0 rather than NaN).
//
// The predicate is hard-wired to `length(window_vals) > 0` because
// every callsite operates against the synthetic `window_vals` alias
// the windowed-array emitter projects in its middle layer; threading
// the predicate as a third Frag would just push that constant up to
// every callsite for no structural gain.
func IfNonZero(num, denom Frag) Frag {
	return If(
		Gt(Call("length", BareIdent("window_vals")), InlineLit(int64(0))),
		Div(num, denom),
		// `0.0` is the existing emitter's literal for the empty-window
		// fallback; InlineLit(0.0) would render as `0` (FormatFloat's
		// canonical form) and drift goldens. verbatim is the in-package
		// escape for emitter-pinned synthetic tokens.
		verbatim("0.0"),
	)
}

// Subqueryable is anything that renders as a parameterised SQL
// statement. *QueryBuilder satisfies it; PreRenderedSQL adapts a
// (sql, args) pair from the legacy emitter so its output can flow
// through Subquery without raw-string composition.
//
// renderIn is deliberately unexported (rather than named Build) so
// *QueryBuilder's public, two-value Build() — consumed across
// internal/api/{prom,loki,tempo}, internal/optcorpus,
// internal/routerrules and internal/preflight — keeps its existing
// signature. Only the two types chsql itself defines implement
// Subqueryable, so the unexported method is satisfiable without
// reaching outside this package.
type Subqueryable interface {
	// renderIn renders the statement embedded in one that renders under
	// enclosing (see SchemaStrategies).
	renderIn(enclosing SchemaStrategies, env *emitter) (string, []any, error)
	physicalScanCounter
}

// Subquery returns a Frag rendering "(<rendered s>)" — wraps a
// Subqueryable's rendered SQL in parentheses and splices its args at
// the position the Frag emits. Use this to plug a SELECT into another
// QueryBuilder's From slot without flattening to a string first; args
// stay tied to the position they're written at.
//
// Both *QueryBuilder and the chsql-public PreRenderedSQL adapter
// satisfy Subqueryable. The latter is the one documented escape for
// SQL produced by the legacy string emitter (chsql.Emit) — a future
// port can collapse that emitter into the QueryBuilder surface.
func Subquery(s Subqueryable) Frag {
	return func(b *Builder) {
		sql, args, err := s.renderIn(b.strategies, b.env)
		if err != nil && b.err == nil {
			b.err = err
		}
		b.sb.WriteByte('(')
		b.sb.WriteString(sql)
		b.sb.WriteByte(')')
		b.args = append(b.args, args...)
		b.physicalScans += s.physicalScans()
	}
}

// Spliced returns a Frag that splices an already-rendered (sql, args)
// pair into the stream verbatim — NO surrounding parens, unlike
// Subquery. Used when the rendered SELECT must sit bare in a context
// that supplies its own parens (e.g. the right-hand side of the list-
// form In, which parenthesises its arguments): wrapping it in Subquery
// would double-paren. The args splice at the position the Frag emits so
// positional `?` ordering follows the SQL text. The narrow contract:
// sql is emitter-rendered SQL (a QueryBuilder.Build() result), never
// user input.
func Spliced(s Subqueryable) Frag {
	return func(b *Builder) {
		sql, args, err := s.renderIn(b.strategies, b.env)
		if err != nil && b.err == nil {
			b.err = err
		}
		b.sb.WriteString(sql)
		b.args = append(b.args, args...)
		b.physicalScans += s.physicalScans()
	}
}

// PreRenderedSQL adapts an already-rendered (sql, args) pair into a
// Subqueryable so it can flow through Subquery without raw-string
// composition. Holds an opaque CH SQL string plus its positional args;
// it carries legacy chsql.Emit output that pre-dates the QueryBuilder
// migration, and the emitter's own recursive render (emitter.renderNode →
// subqueryFrag), whose child statement is text by the time the parent
// composes it.
//
// Don't reach for this to BUILD SQL — compose with QueryBuilder + typed
// Frags instead. Its only legitimate input is emitter-rendered text.
type PreRenderedSQL struct {
	SQL  string
	Args []any
	// PhysicalScans is how many physical table references SQL contains, as
	// counted by the render that produced it (emitter.renderNode). It is
	// added to the receiving Builder each time this text is spliced, so a
	// pre-rendered sub-statement embedded twice counts twice — exactly what
	// ClickHouse will execute. Zero for text that scans no schema table.
	PhysicalScans int
}

// renderIn satisfies Subqueryable. p.SQL is always already-rendered text
// (from the legacy string emitter): the strategies it rendered under are
// already in it, and it never carries a render error.
func (p PreRenderedSQL) renderIn(SchemaStrategies, *emitter) (string, []any, error) {
	return p.SQL, p.Args, nil
}

func (p PreRenderedSQL) physicalScans() int { return p.PhysicalScans }

// writeFragList emits Frags comma-separated (with ", " between
// subsequent parts) into the builder. Shared helper for the function-
// call shapes below — keeps the loop pattern in one place rather than
// duplicating it across Call, Parametric, etc.
func writeFragList(b *Builder, parts []Frag) {
	for i, p := range parts {
		if i > 0 {
			b.sb.WriteString(", ")
		}
		p(b)
	}
}

// Call returns a Frag rendering "<name>(<a0>, <a1>, ...)" — a CH
// function call. name is emitted verbatim and is treated as a trusted
// literal (same trust contract as Cast's type-name); callers must
// ensure it's a safe CH function identifier. An empty args list
// renders as "<name>()", which is valid for nullary CH functions like
// now() or today().
func Call(name string, args ...Frag) Frag {
	return func(b *Builder) {
		b.noteNativeTSAggregate(name)
		b.sb.WriteString(name)
		b.sb.WriteByte('(')
		writeFragList(b, args)
		b.sb.WriteByte(')')
	}
}

// Codec returns a Frag rendering "CODEC(<stage0>, <stage1>, ...)" — a
// ClickHouse column compression codec clause. Each stage is a codec
// identifier: BareIdent("DoubleDelta") for a no-argument codec
// (Delta / DoubleDelta / GCD / Gorilla / FPC without an explicit level),
// or Call("ZSTD", InlineLit(1)) for a parameterized one — so
// Codec(BareIdent("DoubleDelta"), Call("ZSTD", InlineLit(1))) renders
// "CODEC(DoubleDelta, ZSTD(1))". Used by
// chsql.AlterTableModifyColumnCodec (cerberus issue #2768).
func Codec(stages ...Frag) Frag {
	return Call("CODEC", stages...)
}

// Parametric returns a Frag rendering a CH parametric aggregate
// "<name>(<p0>, <p1>, ...)(<a0>, <a1>, ...)" — e.g. quantile(0.5)(col).
// name is a trusted literal (same trust contract as Call / Cast).
// params MUST be non-empty: a parametric aggregate with zero params is
// indistinguishable from a plain Call and the API rejects it to keep
// the typed surface unambiguous. args may be empty if the CH function
// permits it.
//
// See https://clickhouse.com/docs/en/sql-reference/aggregate-functions/parametric-aggregate-functions
// for the CH-side semantics.
func Parametric(name string, params []Frag, args ...Frag) Frag {
	if len(params) == 0 {
		panic("chsql: Parametric requires at least one param; use Call for non-parametric functions")
	}
	return func(b *Builder) {
		b.noteNativeTSAggregate(name)
		b.sb.WriteString(name)
		b.sb.WriteByte('(')
		writeFragList(b, params)
		b.sb.WriteString(")(")
		writeFragList(b, args)
		b.sb.WriteByte(')')
	}
}

// OrderKey pairs a sort expression with its direction for inline use
// in window specifications and similar contexts where the QueryBuilder's
// OrderBy slot isn't a fit. Desc=true renders "<expr> DESC"; false
// renders the bare expression (ASC is the CH default and is left implicit
// to match the existing emitter's render of ORDER BY clauses).
type OrderKey struct {
	Expr Frag
	Desc bool
}

// Window returns a Frag rendering "<fn> OVER (PARTITION BY <p1>, <p2>, ...
// ORDER BY <o1> [DESC], <o2> [DESC], ...)" — a CH window-function
// expression. `partitionBy` empty omits the PARTITION BY clause (the
// window runs over the whole result). `orderBy` empty omits the ORDER BY
// clause. `fn` is rendered before "OVER (...)" — typically a
// `Call("row_number")` or `Call("rank")`.
//
// Used by chplan.TopK's computed-K path (`topk(scalar(...), v)`) where
// the K value comes from a scalar subquery and CH's LIMIT clause can't
// accept that shape. The emitter wraps the topk as
// `row_number() OVER (PARTITION BY <by> ORDER BY <sort> [DESC]) <= K`
// so the per-partition top-K survives without a constant LIMIT.
//
// Window omits the frame clause, so CH applies its default: RANGE
// UNBOUNDED PRECEDING TO CURRENT ROW when ORDER BY is present (peer rows
// sharing an ORDER BY key see the same running value), or the whole
// partition when it isn't. Callers that need each row numbered
// individually — a strict per-row running frame even across equal ORDER
// BY keys — use WindowFrame with an explicit frame clause such as
// RowsUnboundedPrecedingToCurrentRow.
func Window(fn Frag, partitionBy []Frag, orderBy []OrderKey) Frag {
	return windowFrag(fn, partitionBy, orderBy, nil)
}

// WindowFrame is [Window] with an explicit trailing frame clause: "<fn>
// OVER (PARTITION BY ... ORDER BY ... <frame>)". A nil frame renders
// identically to Window (CH's default frame applies). Use a frame-clause
// constructor such as RowsUnboundedPrecedingToCurrentRow to override CH's
// default RANGE frame with a strict per-row ROWS frame.
func WindowFrame(fn Frag, partitionBy []Frag, orderBy []OrderKey, frame Frag) Frag {
	return windowFrag(fn, partitionBy, orderBy, frame)
}

func windowFrag(fn Frag, partitionBy []Frag, orderBy []OrderKey, frame Frag) Frag {
	return func(b *Builder) {
		fn(b)
		b.sb.WriteString(" OVER (")
		first := true
		if len(partitionBy) > 0 {
			b.sb.WriteString("PARTITION BY ")
			writeFragList(b, partitionBy)
			first = false
		}
		if len(orderBy) > 0 {
			if !first {
				b.sb.WriteByte(' ')
			}
			b.sb.WriteString("ORDER BY ")
			for i, k := range orderBy {
				if i > 0 {
					b.sb.WriteString(", ")
				}
				k.Expr(b)
				if k.Desc {
					b.sb.WriteString(" DESC")
				}
			}
			first = false
		}
		if frame != nil {
			if !first {
				b.sb.WriteByte(' ')
			}
			frame(b)
		}
		b.sb.WriteByte(')')
	}
}

// RowsUnboundedPrecedingToCurrentRow returns a Frag rendering the window
// frame clause "ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW": a
// strict per-row running frame that gives every row its own value even
// when it shares its ORDER BY key with a neighbour, unlike CH's default
// RANGE UNBOUNDED PRECEDING TO CURRENT ROW frame (which peer-groups rows
// with equal ORDER BY keys). Pass to WindowFrame wherever a windowed
// aggregate must number or accumulate strictly per row — e.g. a running
// rank over a key that repeats.
func RowsUnboundedPrecedingToCurrentRow() Frag {
	return func(b *Builder) {
		b.sb.WriteString("ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW")
	}
}

// RowsCurrentRowToUnboundedFollowing returns a Frag rendering the window
// frame clause "ROWS BETWEEN CURRENT ROW AND UNBOUNDED FOLLOWING" — the
// forward-looking sibling of RowsUnboundedPrecedingToCurrentRow.
//
// A lead-style function (leadInFrame) reads an offset AHEAD of the current
// row, and a window function can only see rows the FRAME itself admits: under
// RowsUnboundedPrecedingToCurrentRow the frame's own upper bound IS the
// current row, so any forward offset always falls outside it and the
// function returns its out-of-frame default on every row, never the actual
// next row (verified against chDB — every row read the DateTime64 zero
// default). RowsCurrentRowToUnboundedFollowing is the complementary frame
// that actually admits the rows ahead, exactly as
// RowsUnboundedPrecedingToCurrentRow admits the rows behind for lagInFrame.
func RowsCurrentRowToUnboundedFollowing() Frag {
	return func(b *Builder) {
		b.sb.WriteString("ROWS BETWEEN CURRENT ROW AND UNBOUNDED FOLLOWING")
	}
}

// Star returns a Frag rendering "*" — the unqualified wildcard for
// SELECT *. Use QualStar for the qualified "<table>.*" form.
func Star() Frag {
	return func(b *Builder) { b.sb.WriteByte('*') }
}

// StarReplace returns a Frag rendering ClickHouse's asterisk modifier
// "* REPLACE (<expr> AS <col>, …)" — the wildcard with named columns
// substituted by an expression while every other column, and crucially
// every column's NAME, passes through untouched. That name preservation
// is the point: it lets a rewrite reshape a column in place without any
// downstream reference to it having to change. An empty list renders the
// bare "*", so a caller need not guard the degenerate case.
func StarReplace(replacements []Frag) Frag {
	return func(b *Builder) {
		b.sb.WriteByte('*')
		if len(replacements) == 0 {
			return
		}
		b.sb.WriteString(" REPLACE (")
		for i, r := range replacements {
			if i > 0 {
				b.sb.WriteString(", ")
			}
			r(b)
		}
		b.sb.WriteByte(')')
	}
}

// StarExcept returns a Frag rendering ClickHouse's asterisk modifier
// "<star> EXCEPT (<col>, …)" — the wildcard with the named columns
// dropped from its expansion while every other column, and every other
// column's name, passes through untouched. star is the wildcard the
// modifier applies to: [Star] for the bare "*", [QualStar] for the
// table-qualified form.
//
// It is the projection-side counterpart to a synthetic column. An emitter
// that must carry a marker through a subquery — a UNION-ALL arm tag, a
// windowed gate — projects it on the inside and strips it here, so the
// statement it hands back exposes exactly its input's column set and no
// downstream consumer has to learn about the marker. An empty column list
// renders the bare wildcard, so a caller need not guard that case.
//
// The " EXCEPT (" / ")" glue is emitter-chosen syntax with no operand of
// its own, so it rides verbatim; the column names flow through Col's
// backtick quoting.
func StarExcept(star Frag, cols ...string) Frag {
	return func(b *Builder) {
		star(b)
		if len(cols) == 0 {
			return
		}
		b.sb.WriteString(" EXCEPT (")
		for i, c := range cols {
			if i > 0 {
				b.sb.WriteString(", ")
			}
			Col(c)(b)
		}
		b.sb.WriteByte(')')
	}
}

// QualStar returns a Frag rendering "<table>.*" with the table
// identifier flowing through Ident's backtick quoting (so embedded
// backticks are doubled).
func QualStar(table string) Frag {
	return func(b *Builder) {
		b.Ident(table)
		b.sb.WriteString(".*")
	}
}

// Distinct returns a Frag rendering "DISTINCT <f>". Typically used
// inside the SELECT projection slot to deduplicate the result rows
// on the given expression.
func Distinct(f Frag) Frag {
	return func(b *Builder) {
		b.sb.WriteString("DISTINCT ")
		f(b)
	}
}

// IsNull returns a Frag rendering "<f> IS NULL".
func IsNull(f Frag) Frag {
	return func(b *Builder) {
		f(b)
		b.sb.WriteString(" IS NULL")
	}
}

// IsNotNull returns a Frag rendering "<f> IS NOT NULL".
func IsNotNull(f Frag) Frag {
	return func(b *Builder) {
		f(b)
		b.sb.WriteString(" IS NOT NULL")
	}
}

// Between returns a Frag rendering "<f> BETWEEN <lo> AND <hi>". The
// CH semantics match SQL standard: inclusive on both bounds.
func Between(f, lo, hi Frag) Frag {
	return func(b *Builder) {
		f(b)
		b.sb.WriteString(" BETWEEN ")
		lo(b)
		b.sb.WriteString(" AND ")
		hi(b)
	}
}

// In returns a Frag rendering "<left> IN (<r0>, <r1>, ...)". Panics if
// right is empty (an empty IN list is a CH syntax error).
func In(left Frag, right ...Frag) Frag { return listMembership(left, " IN (", right) }

// NotIn returns a Frag rendering "<left> NOT IN (<r0>, <r1>, ...)". Panics
// if right is empty (an empty IN list is a CH syntax error).
func NotIn(left Frag, right ...Frag) Frag { return listMembership(left, " NOT IN (", right) }

// listMembership is the shared body of In / NotIn; op is the operator
// token with its surrounding spaces and the list's opening paren.
func listMembership(left Frag, op string, right []Frag) Frag {
	if len(right) == 0 {
		panic("chsql: In / NotIn require at least one right-hand part")
	}
	return func(b *Builder) {
		left(b)
		b.sb.WriteString(op)
		for i, r := range right {
			if i > 0 {
				b.sb.WriteString(", ")
			}
			r(b)
		}
		b.sb.WriteByte(')')
	}
}

// ExplainEstimateStatement returns the `EXPLAIN ESTIMATE <statement>` text
// for an already-rendered statement. EXPLAIN ESTIMATE is a statement-level
// modifier ClickHouse recognises only as a leading keyword — not an
// expression the Frag system has vocabulary for — so it is the one
// statement-prefix composition this package offers; it lives here, in the
// only file allowed to write raw SQL tokens (invariant 10), so that
// internal/chclient (which cannot import this package) runs the composed
// statement verbatim instead of concatenating the keyword itself.
func ExplainEstimateStatement(sql string) string { return "EXPLAIN ESTIMATE " + sql }

// InSubquery returns a Frag rendering "<left> IN <sub>" — the set-
// membership predicate where the right-hand side is a single subquery
// Frag that already carries its own surrounding parens (e.g. a
// traceScopeFrag's `(SELECT … )` or a QueryBuilder.Frag()). Unlike the
// list-form In (which wraps a comma list in parens), this emits no
// parens of its own, so a self-parenthesising subquery renders as the
// CH-idiomatic `<left> IN (SELECT …)` with exactly one paren pair.
// Sibling of NotInSubquery for the IN direction.
//
// GLOBAL, decided at render time (cerberus issues #3128 / #3141): when the
// subquery renders at least one physical table reference
// (Builder.physicalScans), the predicate is written `<left> GLOBAL IN <sub>`.
// Semantically identical to IN on every deployment; the difference is WHERE
// ClickHouse evaluates the subquery once the table behind it is a
// `Distributed` wrapper. Every emitter renders its plan subtrees as derived
// tables, so an outer statement's main table is typically `FROM (SELECT …
// FROM otel_traces …)`. ClickHouse sends each shard only the innermost
// SELECT that reads the Distributed table, but it first pushes the outer
// statement's predicates down into that SELECT — so an outer
// `<left> IN (<sub>)` travels to every shard inside it (it arrives as a
// HAVING clause over the shard's local table; measured on a two-shard
// 26.6/26.7 rig via the shards' system.query_log). The outer SELECT levels —
// projections, aggregates — stay on the initiator. On each shard the IN's
// `otel_traces` is still the Distributed wrapper, so a plain IN is
// re-executed there as a distributed query of its own: DataShardCount² (or,
// inside a recursive closure, DataShardCount x iterations) per-shard
// statements for one dispatch. `distributed_product_mode=global` (pinned by
// internal/chclient) rewrites only an IN whose subquery's FROM is the
// Distributed table DIRECTLY, never one reading it through a derived table.
// GLOBAL written explicitly is honoured regardless of nesting: the initiator
// evaluates the subquery once and broadcasts its result as a temporary table.
// Measured against a real two-shard cluster with the real binary: plain IN
// produced 12 children for a 5-reference `>` search and 15 for a
// 6-reference `>>`; GLOBAL brings each back to refs x (N-1). A subquery that
// scans no physical table — a native-protocol external temporary table
// (inExternalTraceIDsFrag), a literal-only SELECT — stays a plain IN: there
// is nothing to fan out and GLOBAL would only add a needless temp table. On
// a single-node deployment GLOBAL IN behaves exactly as IN.
func InSubquery(left, sub Frag) Frag { return subqueryMembership(left, sub, false) }

// NotInSubquery returns a Frag rendering "<left> NOT IN (<sub>)" — the
// anti-set membership predicate where the right-hand side is a single
// subquery rather than an element list. `sub` is rendered inside one
// pair of parens (typically a QueryBuilder.Frag() that already wraps
// itself, yielding the CH-idiomatic `NOT IN (SELECT …)`). The list-form
// `In` constructor parenthesises a comma list; this is its subquery
// sibling for the NOT-IN direction. Used by the range-mode
// absent_over_time anti-join. Renders `GLOBAL NOT IN` under exactly the
// rule InSubquery documents — same mechanism, same evidence.
func NotInSubquery(left, sub Frag) Frag { return subqueryMembership(left, sub, true) }

// subqueryMembership is the shared body of InSubquery / NotInSubquery: it
// renders sub into a scratch Builder first, so the GLOBAL decision can read
// the subquery's own physical-scan count before the keyword is written,
// then splices the scratch text, args, error and scan count into b exactly
// as rendering sub in place would have. negate selects the NOT IN form,
// which additionally parenthesises sub (NotInSubquery's historical shape).
func subqueryMembership(left, sub Frag, negate bool) Frag {
	return func(b *Builder) {
		left(b)
		scratch := &Builder{strategies: b.strategies}
		sub(scratch)
		if scratch.err != nil && b.err == nil {
			b.err = scratch.err
		}
		if scratch.physicalScans > 0 {
			b.sb.WriteString(" GLOBAL")
		}
		if negate {
			b.sb.WriteString(" NOT IN (")
		} else {
			b.sb.WriteString(" IN ")
		}
		b.sb.WriteString(scratch.sb.String())
		if negate {
			b.sb.WriteByte(')')
		}
		b.args = append(b.args, scratch.args...)
		b.physicalScans += scratch.physicalScans
	}
}

// JoinKind identifies a SQL JOIN flavour. The constants render as
// their literal SQL keywords (e.g. "INNER JOIN") and flow through
// QueryBuilder.Join's typed slot so callers never compose the join
// keyword by hand.
type JoinKind string

const (
	// InnerJoin renders as "INNER JOIN" — rows from both sides that
	// satisfy the ON predicate.
	InnerJoin JoinKind = "INNER JOIN"
	// LeftJoin renders as "LEFT JOIN".
	LeftJoin JoinKind = "LEFT JOIN"
	// RightJoin renders as "RIGHT JOIN".
	RightJoin JoinKind = "RIGHT JOIN"
	// CrossJoin renders as "CROSS JOIN"; the ON Frag is ignored.
	CrossJoin JoinKind = "CROSS JOIN"
	// FullJoin renders as "FULL JOIN".
	FullJoin JoinKind = "FULL JOIN"
	// LeftAntiJoin renders as "LEFT ANTI JOIN" — ClickHouse-specific
	// flavour that returns rows from the left side whose ON predicate
	// matches *no* row on the right. Used by structural_join.go for
	// the negated TraceQL operators (`!>`, `!<`, `!~`, `!>>`, `!<<`).
	LeftAntiJoin JoinKind = "LEFT ANTI JOIN"
	// LeftSemiJoin renders as "LEFT SEMI JOIN" — ClickHouse-specific
	// flavour that returns each row from the left side whose ON predicate
	// matches *at least one* row on the right, once however many match.
	// Used by structural_join.go for the positive direct TraceQL
	// operators (`>`, `<`).
	LeftSemiJoin JoinKind = "LEFT SEMI JOIN"
)

// joinClause is one entry in a QueryBuilder's join chain. Rendered
// as ` <kind> <src> ON <on>` (single leading space) — or, for
// CrossJoin, ` CROSS JOIN <src>` with the ON Frag suppressed.
type joinClause struct {
	Kind JoinKind
	Src  Frag
	On   Frag
}

// cteClause is one entry in a QueryBuilder's WITH chain. Two shapes
// are supported:
//
//   - Recursive (Anchor + Recursive both set):
//     `WITH RECURSIVE <name> AS (<anchor> UNION ALL <recursive>)`.
//     Used by structural_join.go's >> / << closure emitter.
//
//   - Non-recursive (Body set, Anchor + Recursive nil):
//     `WITH <name> AS (<body>)` — a NAME for a relation, never a
//     materialisation of one: ClickHouse inlines the body at every
//     reference, so this shape deduplicates the emitted TEXT and
//     nothing else. It is the right tool when the duplication being
//     removed is textual (a subplan spliced into several places would
//     grow a chain's SQL exponentially) and the wrong one when the
//     duplication being removed is WORK — see the Scalar shape below,
//     and set_op.go for a rewrite that removes the extra references
//     instead of naming them. Body renders the (already-parenthesised)
//     subquery Frag.
//
//   - Scalar (Body set, Scalar true):
//     `WITH (<body>) AS <name>` — ClickHouse's scalar-CTE form, where
//     the alias binds a VALUE rather than a relation. This is the only
//     WITH shape ClickHouse evaluates exactly once no matter how many
//     times the alias is referenced: a non-recursive relational CTE is
//     INLINED at each reference, so N references cost N scans. Used by
//     the emit chokepoint to bind a structure-tab query's repeated
//     top-N trace-id set once (chplan.BindBoundedTraceScope). Note the
//     inverted token order — the parenthesised subquery comes FIRST and
//     the alias second, unlike the relational shapes above.
type cteClause struct {
	Name      string
	Anchor    *QueryBuilder
	Recursive *QueryBuilder
	Body      Frag
	Scalar    bool
}

// QueryBuilder accumulates a SELECT statement's parts. Slots are
// appended to in order; rendering walks each slot, emitting the
// canonical clause prefix (SELECT, FROM, WHERE, …) and joining
// per-slot Frags with the right separator.
//
// PREWHERE is a first-class slot, distinct from WHERE. ClickHouse
// evaluates PREWHERE before WHERE on the primary-key columns,
// pruning rows before the full row read; the chsql emitter's Filter(Scan)
// path promotes eligible predicates from WHERE → PREWHERE. Modelling
// PREWHERE separately here makes that partition a slot-level operation
// rather than a string rewrite on rendered SQL.
//
// JOIN clauses live in the joins slot, rendered in order between
// FROM and PREWHERE. Each entry holds a JoinKind, a source Frag (the
// right-hand table / subquery, typically already aliased via the
// caller's Frag), and an ON predicate Frag. The shape is the same
// flavour as a typed Where clause — the JOIN keyword + ON keyword
// stay inside writeInto.
//
// CTEs live in the ctes slot. Currently only WITH RECURSIVE form is
// emitted (vector_join.go has no CTE; structural_join.go's >> / <<
// emitter uses the recursive shape). Each entry renders as
// `WITH RECURSIVE <name> AS (<anchor> UNION ALL <recursive>)` ahead
// of the SELECT keyword.
//
// The zero value is ready to use; NewQuery is provided for clarity.
type QueryBuilder struct {
	// lastPhysicalScans is the physical-table scan count of the most recent
	// subquerySQL render — see physicalScans.
	lastPhysicalScans int

	ctes       []cteClause
	selectList []Frag
	from       Frag
	joins      []joinClause
	arrayJoin  []Frag
	where      []Frag
	prewhere   []Frag
	groupBy    []Frag
	having     []Frag
	qualify    []Frag
	orderBy    []orderKey
	limit      int64
	hasLimit   bool
	limitTies  bool
	limitBy    []Frag

	// strategies is the SchemaStrategies this statement renders under, set
	// by WithSchemaStrategies; chsql.emitSelect stamps the emitter's on
	// every QueryBuilder it renders. nil renders under the strategies of
	// the statement this one is embedded in, or under the zero value when
	// it is rendered on its own (strategiesIn).
	strategies *SchemaStrategies

	// env is the emitter this statement is being rendered inside, threaded
	// onto every Builder that renders it so an embedded ScalarSubquery /
	// InSubquery can derive its sub-emitter from the outer emission rather
	// than from a bare zero value — see Builder.env (cerberus issue #3186).
	// nil for every QueryBuilder built outside an emitter.
	env *emitter
}

// WithSchemaStrategies sets the SchemaStrategies this statement renders
// under, wherever it is rendered — on its own or embedded in another
// statement.
func (s *QueryBuilder) WithSchemaStrategies(strategies SchemaStrategies) *QueryBuilder {
	s.strategies = &strategies
	return s
}

// strategiesIn is the SchemaStrategies this statement renders under when
// embedded in a statement rendering under enclosing: its own when set,
// enclosing's otherwise.
func (s *QueryBuilder) strategiesIn(enclosing SchemaStrategies) SchemaStrategies {
	if s.strategies != nil {
		return *s.strategies
	}
	return enclosing
}

type orderKey struct {
	Expr Frag
	Desc bool
}

// NewQuery returns an empty QueryBuilder.
func NewQuery() *QueryBuilder { return &QueryBuilder{} }

// Select appends one or more expressions to the SELECT list. If the
// list is left empty at Build time the rendered SQL emits `SELECT *`.
func (s *QueryBuilder) Select(exprs ...Frag) *QueryBuilder {
	s.selectList = append(s.selectList, exprs...)
	return s
}

// SelectAs appends "<expr> AS <alias>" to the SELECT list. If alias is
// empty the expression is appended bare (equivalent to Select(expr)).
// Convenience wrapper over As + Select; lets projection callers express
// "this expression renames to this column" without composing the AS
// keyword by hand.
func (s *QueryBuilder) SelectAs(expr Frag, alias string) *QueryBuilder {
	s.selectList = append(s.selectList, As(expr, alias))
	return s
}

// From sets the FROM source. Accepts any Frag — Col(table), Raw for
// subquery escape hatches, or another QueryBuilder via its Frag()
// method (which wraps the nested SELECT in parens).
func (s *QueryBuilder) From(src Frag) *QueryBuilder {
	s.from = src
	return s
}

// Join appends a JOIN clause. kind selects the JOIN flavour (the
// keyword stays inside writeInto), src is the right-hand source —
// typically a subquery Frag already wrapped in parens + an unquoted
// alias suffix (vector_join / structural_join use bare `L` / `R`
// aliases) — and on is the ON predicate Frag. on may be nil for
// CrossJoin (the only kind that omits ON); a nil on with any other
// kind panics at render time.
//
// Multiple Join calls chain in order, rendered after FROM and before
// PREWHERE / WHERE.
func (s *QueryBuilder) Join(kind JoinKind, src, on Frag) *QueryBuilder {
	s.joins = append(s.joins, joinClause{Kind: kind, Src: src, On: on})
	return s
}

// ArrayJoin appends one or more terms to the `ARRAY JOIN` clause, which
// CH renders after FROM (and any JOINs) and before PREWHERE / WHERE.
// Each term is a full Frag — typically `As(arrayExpr, alias)` — and
// multiple terms in a single ARRAY JOIN explode their arrays IN LOCKSTEP
// (the i-th element of every array lands on the same output row), which
// is exactly the parallel-explosion semantics the native
// timeSeriesRateToGrid emitter needs to pair each per-grid-point rate
// value with its parallel timeSeriesRange anchor timestamp. (Contrast
// the `arrayJoin(...)` scalar function, which cross-products independent
// arrays.)
//
// Multiple ArrayJoin calls chain into a single comma-separated clause.
func (s *QueryBuilder) ArrayJoin(terms ...Frag) *QueryBuilder {
	s.arrayJoin = append(s.arrayJoin, terms...)
	return s
}

// WithRecursive registers a `WITH RECURSIVE <name> AS (<anchor>
// UNION ALL <recursive>)` CTE in front of the SELECT. The anchor and
// recursive children are QueryBuilders so their args land in
// emission order: anchor first, recursive second, then the outer
// SELECT.
//
// Multiple WithRecursive calls chain — rendered as a single
// `WITH RECURSIVE <n1> AS (...), <n2> AS (...)` head per CH syntax.
// Only structural_join.go uses one CTE per emit; the multi-CTE shape
// is unused.
//
// Passing a nil anchor or recursive panics at render time.
func (s *QueryBuilder) WithRecursive(name string, anchor, recursive *QueryBuilder) *QueryBuilder {
	s.ctes = append(s.ctes, cteClause{Name: name, Anchor: anchor, Recursive: recursive})
	return s
}

// With registers a non-recursive `WITH <name> AS (<body>)` CTE in
// front of the SELECT. body is the (already-parenthesised) subquery
// Frag — its args land ahead of the outer SELECT's args, in emission
// order, because writeInto renders the CTE chain before the SELECT
// keyword.
//
// The name binds a RELATION, and ClickHouse inlines the body at every
// reference — N references cost N evaluations. So this shape buys
// emitted-TEXT linearity and never fewer reads: reach for it to stop a
// subplan spliced into several places from growing a chain's SQL
// exponentially, and reach for [QueryBuilder.WithScalar] (or a rewrite
// that leaves only one reference, as set_op.go's `&&` does) when the
// goal is to stop re-reading the relation.
//
// When a QueryBuilder mixes recursive and non-recursive CTEs the head
// renders as `WITH RECURSIVE` (CH accepts non-recursive entries under
// the RECURSIVE keyword); a chain of only non-recursive CTEs renders
// the bare `WITH`.
//
// Passing a nil body panics at render time.
func (s *QueryBuilder) With(name string, body Frag) *QueryBuilder {
	s.ctes = append(s.ctes, cteClause{Name: name, Body: body})
	return s
}

// WithScalar registers a `WITH (<body>) AS <name>` scalar CTE in front of
// the SELECT: the alias binds the VALUE the body's single-row, single-column
// SELECT produces, and ClickHouse evaluates that body EXACTLY ONCE however
// many times the alias is referenced — including from nested subqueries,
// since a WITH alias declared on the outermost statement is visible
// throughout it.
//
// That single-evaluation property is the whole reason this shape exists
// alongside [QueryBuilder.With]. A non-recursive relational CTE is inlined by
// ClickHouse at every reference, so `WITH x AS (SELECT …)` referenced N times
// reads N times — it dedupes the emitted TEXT, never the work. The scalar
// form dedupes the work.
//
// The natural payload is an array: `(SELECT groupArray(TraceId) FROM (<top-N
// traces>)) AS ids`, tested per row with `TraceId IN (SELECT arrayJoin(ids))`,
// a set the server builds once from the bound array, beside
// `indexHint(has(ids, TraceId))`, which drives the spans table's TraceId
// bloom-filter skip index without being evaluated per row. `TraceId IN ids`
// is not that set: ClickHouse 24.8 rejects a scalar array as an IN operand
// ("Function 'in' is supported only if second argument is constant or table
// expression"), and `has(ids, TraceId)` tested per row scans the whole array
// for every row.
//
// body is a QueryBuilder (not a Frag) so this method owns the surrounding
// parens, matching WithRecursive's anchor/recursive children; passing a nil
// body panics at render time.
func (s *QueryBuilder) WithScalar(name string, body *QueryBuilder) *QueryBuilder {
	s.ctes = append(s.ctes, cteClause{Name: name, Body: Subquery(body), Scalar: true})
	return s
}

// WithValue registers a `WITH <value> AS <name>` alias in front of the
// SELECT: the name binds the value of value, a constant expression such as
// an array literal, which ClickHouse folds once. Declared on the outermost
// statement, the alias reads the value from any subquery nested inside it,
// so a value the statement reads in several places is written once.
func (s *QueryBuilder) WithValue(name string, value Frag) *QueryBuilder {
	s.ctes = append(s.ctes, cteClause{Name: name, Body: value, Scalar: true})
	return s
}

// Where appends predicates to the WHERE clause. Multiple predicates
// are joined with " AND " when rendered.
func (s *QueryBuilder) Where(conds ...Frag) *QueryBuilder {
	s.where = append(s.where, conds...)
	return s
}

// Prewhere appends predicates to the PREWHERE clause. Multiple
// predicates are joined with " AND " when rendered. PREWHERE is
// emitted before WHERE in the SQL.
func (s *QueryBuilder) Prewhere(conds ...Frag) *QueryBuilder {
	s.prewhere = append(s.prewhere, conds...)
	return s
}

// GroupBy appends grouping expressions.
func (s *QueryBuilder) GroupBy(keys ...Frag) *QueryBuilder {
	s.groupBy = append(s.groupBy, keys...)
	return s
}

// Having appends a post-aggregation predicate (multiple conditions are
// AND-joined). HAVING filters on aggregate results — `max(TimeUnix) >= ?`
// over a `GROUP BY MetricName` — so unlike WHERE it can be served from an
// aggregating projection that pre-computes the aggregate, which a raw
// `WHERE TimeUnix >= ?` on the same column cannot.
func (s *QueryBuilder) Having(conds ...Frag) *QueryBuilder {
	s.having = append(s.having, conds...)
	return s
}

// Qualify appends a post-window predicate (multiple conditions are
// AND-joined). QUALIFY is to window functions what HAVING is to
// aggregates: it filters on the value of a `… OVER (…)` expression,
// which WHERE cannot do because window functions are evaluated after
// WHERE.
//
// Its value over the equivalent `SELECT *, <win> AS g FROM … WHERE g`
// rewrite is that the window column never enters the projection, so the
// result keeps the input's exact column set and the caller needs no
// `* EXCEPT (g)` to strip it back off. That is what lets the `&&`
// single-pass trace gate (set_op.go) keep `SELECT *` over the bare spans
// table — the shape whose column set every downstream consumer, and the
// spec harness's star expansion, already understand.
//
// Renders after HAVING and before ORDER BY, matching ClickHouse's clause
// order.
func (s *QueryBuilder) Qualify(conds ...Frag) *QueryBuilder {
	s.qualify = append(s.qualify, conds...)
	return s
}

// OrderBy appends a sort key. desc selects DESC; default is ASC
// (implicit, ClickHouse default).
func (s *QueryBuilder) OrderBy(expr Frag, desc bool) *QueryBuilder {
	s.orderBy = append(s.orderBy, orderKey{Expr: expr, Desc: desc})
	return s
}

// Limit sets the LIMIT count. n <= 0 emits no LIMIT clause; positive
// n is rendered as a literal integer (CH's LIMIT does not accept
// `?` placeholders in all driver paths and the value is part of the
// query shape, not user data). int64 accommodates chplan.Limit.Count
// without a lossy downcast.
func (s *QueryBuilder) Limit(n int64) *QueryBuilder {
	s.limit = n
	s.hasLimit = n > 0
	return s
}

// LimitWithTies is [QueryBuilder.Limit] plus ClickHouse's `WITH TIES`
// modifier: after the first `n` rows the engine keeps emitting rows for
// as long as they compare EQUAL to row `n` on the ORDER BY key.
//
// The clause exists for the one shape a plain LIMIT cannot serve: a cut
// whose final ranking is not decidable in SQL. `ORDER BY k DESC LIMIT n`
// makes the SET it returns depend on how the engine happened to break
// ties on `k`, and appending a second sort key fixes that only by
// deciding the tie in SQL — which is wrong when the authoritative
// comparison lives in Go. `ORDER BY k DESC LIMIT n WITH TIES` instead
// returns exactly `{rows with k > B} ∪ {rows with k = B}` for `B` the
// n-th largest `k`: a SET that is a pure function of the data, that no
// merge order can perturb, and that provably CONTAINS the correct top-n
// under any tie-break whatsoever. The caller then applies its own
// comparator to those rows and truncates.
//
// Two shapes panic at render time rather than emit SQL the server would
// reject or, worse, SQL that means something else — the same treatment
// [QueryBuilder.WithScalar] gives a nil body, and for the same reason:
// neither is reachable from data, only from a caller that composed the
// statement wrong.
//
//   - no ORDER BY — ClickHouse itself rejects `WITH TIES` without one,
//     because there is no key for "ties" to be defined over;
//   - a LIMIT BY partition — `LIMIT n BY expr` and `LIMIT n WITH TIES`
//     are two different modifiers of one clause and CH's grammar admits
//     only one of them, so rendering both would silently drop one.
//
// Callers that want the plain cut keep calling [QueryBuilder.Limit];
// the modifier is opt-in precisely because WITH TIES makes the returned
// row count data-dependent.
func (s *QueryBuilder) LimitWithTies(n int64) *QueryBuilder {
	s.Limit(n)
	s.limitTies = s.hasLimit
	return s
}

// LimitBy appends a partition expression to the CH-specific
// `LIMIT N BY <expr1>, <expr2>, ...` clause, which restricts the
// LIMIT to the first N rows per distinct combination of the BY
// expressions. Calling LimitBy without first calling Limit is a
// no-op (CH requires the LIMIT count).
//
// Used by chplan.TopK to render `topk(K, v) by (g)` as the canonical
// CH idiom — preserves all input columns and only K rows survive
// per group, matching PromQL's topk/bottomk semantics. Empty BY
// renders no `BY` suffix (bare `LIMIT N`).
func (s *QueryBuilder) LimitBy(exprs ...Frag) *QueryBuilder {
	s.limitBy = append(s.limitBy, exprs...)
	return s
}

// Frag returns a Frag that emits the rendered SELECT wrapped in
// parentheses. Used to plug a QueryBuilder into another's From
// without flattening to a string: args bound inside the nested
// SELECT stay tied to their position in the outer args slice.
//
// writeInto renders directly into the PARENT Frag's Builder (that is the
// whole point — positional args stay one shared slice), so the statement
// renders under strategiesIn(the parent's strategies) for the duration of
// the write, and the parent's are restored afterwards: a QueryBuilder a
// head built with its own strategies (label_values.go's UNION-ALL arms,
// each an independent QueryBuilder spliced together via Frag) keeps them,
// and one that carries none inherits the parent's.
func (s *QueryBuilder) Frag() Frag {
	return func(b *Builder) {
		b.sb.WriteByte('(')
		// env rides the same swap as strategies: a QueryBuilder that
		// carries its own emitter (emitSelect stamped one on it) renders
		// its embedded subqueries inside THAT emission, and the parent's
		// is restored afterwards. A QueryBuilder with neither keeps
		// inheriting the parent Builder's.
		prevStrategies, prevEnv := b.strategies, b.env
		b.strategies = s.strategiesIn(b.strategies)
		if s.env != nil {
			b.env = s.env
		}
		s.writeInto(b)
		b.strategies, b.env = prevStrategies, prevEnv
		b.sb.WriteByte(')')
	}
}

// Build renders the SELECT statement to (sql, args). Equivalent to
// running Frag() into a fresh Builder, minus the surrounding parens.
func (s *QueryBuilder) Build() (string, []any) {
	sql, args, _ := s.subquerySQL()
	return sql, args
}

// BuildCounted is Build plus the statement's physical-table scan count —
// the data-shard fan-out weight a caller that dispatches the statement
// itself (outside the engine) must stamp via
// chclient.WithDataShardFanoutMultiplier, exactly as EmitCounted hands it
// to the engine. Same render as Build, so the two never disagree.
func (s *QueryBuilder) BuildCounted() (sql string, args []any, physicalScans int) {
	sql, args, _ = s.subquerySQL()
	return sql, args, s.physicalScans()
}

// subquerySQL is Build's error-propagating counterpart (see
// Subqueryable). It is what the recursive emitter's emitSelect/splice
// and the Subquery/Spliced Frag helpers call instead of Build, so a
// nested QueryBuilder's Builder.err first-error-wins state (#1449)
// reaches the outer render rather than being silently dropped the way
// the old pre-flight-then-discard-and-render-again pattern needed to
// work around. Unexported: Build stays the public two-value surface
// every non-chsql caller already depends on.
func (s *QueryBuilder) subquerySQL() (string, []any, error) {
	return s.renderIn(SchemaStrategies{}, nil)
}

// renderIn satisfies Subqueryable: it renders the statement into a fresh
// Builder under strategiesIn(enclosing). It reads s and writes only
// s.lastPhysicalScans, so one QueryBuilder embedded in statements rendering
// under different strategies renders each under its own.
func (s *QueryBuilder) renderIn(enclosing SchemaStrategies, env *emitter) (string, []any, error) {
	if s.env != nil {
		env = s.env
	}
	b := &Builder{strategies: s.strategiesIn(enclosing), env: env}
	s.writeInto(b)
	s.lastPhysicalScans = b.physicalScans
	return b.Build()
}

// physicalScans reports the physical table references the most recent
// subquerySQL render of this statement contained — valid right after that
// render, which is exactly when Subquery/Spliced/emitSelect read it. (The
// Frag() path writes straight into the parent Builder, so its scans are
// counted there directly and never pass through here.)
func (s *QueryBuilder) physicalScans() int { return s.lastPhysicalScans }

// writeCTEs renders the `WITH [RECURSIVE] <name> AS (...)` head ahead
// of the SELECT keyword. Split out of writeInto to keep the latter's
// cognitive complexity bounded. The head is `WITH RECURSIVE` when any
// entry is recursive (Anchor + Recursive set); a chain of only
// non-recursive `With` CTEs renders the bare `WITH`. CH accepts
// non-recursive entries under the RECURSIVE keyword, so the mixed case
// stays valid.
func (s *QueryBuilder) writeCTEs(b *Builder) {
	if len(s.ctes) == 0 {
		return
	}
	recursive := false
	for _, c := range s.ctes {
		if c.Anchor != nil || c.Recursive != nil {
			recursive = true
			break
		}
	}
	if recursive {
		b.sb.WriteString("WITH RECURSIVE ")
	} else {
		b.sb.WriteString("WITH ")
	}
	for i, c := range s.ctes {
		if i > 0 {
			b.sb.WriteString(", ")
		}
		// CTE names render bare — CH accepts unquoted identifiers for
		// CTE aliases, and the existing structural_join fixture pins
		// `_struct_closure` (no backticks). The caller is responsible
		// for passing a CH-identifier-safe token.
		//
		// The scalar shape inverts the token order: ClickHouse spells a
		// value-valued CTE `(<subquery>) AS <name>`, not
		// `<name> AS (<subquery>)`.
		if c.Scalar {
			c.writeBody(b)
			b.sb.WriteString(" AS ")
			b.sb.WriteString(c.Name)
			continue
		}
		b.sb.WriteString(c.Name)
		b.sb.WriteString(" AS ")
		c.writeBody(b)
	}
	b.sb.WriteByte(' ')
}

// writeBody renders a single CTE entry's body: the non-recursive
// `(<subquery>)` Body Frag (which carries its own surrounding parens),
// or the recursive `(<anchor> UNION ALL <recursive>)` shape.
func (c cteClause) writeBody(b *Builder) {
	switch {
	case c.Body != nil:
		// Non-recursive CTE: the Body Frag already renders its own
		// surrounding parens (it's an arm subquery Frag), so emit it
		// verbatim — `<name> AS (<subquery>)`.
		c.Body(b)
	case c.Anchor != nil && c.Recursive != nil:
		b.sb.WriteByte('(')
		c.Anchor.writeInto(b)
		b.sb.WriteString(" UNION ALL ")
		c.Recursive.writeInto(b)
		b.sb.WriteByte(')')
	default:
		// No Body means the entry was registered via WithRecursive;
		// both Anchor and Recursive must be set.
		panic("chsql: WithRecursive requires non-nil anchor and recursive")
	}
}

func (s *QueryBuilder) writeInto(b *Builder) {
	outerReads, outerAgg := b.levelTableReads, b.levelNativeTSAggregate
	b.levelTableReads, b.levelNativeTSAggregate = 0, ""
	defer func() {
		if b.levelNativeTSAggregate != "" && b.levelTableReads > 0 && b.err == nil {
			b.err = fmt.Errorf("%w (%s)", errNativeTSAggregateOverTable, b.levelNativeTSAggregate)
		}
		b.levelTableReads, b.levelNativeTSAggregate = outerReads, outerAgg
	}()
	s.writeCTEs(b)
	b.sb.WriteString("SELECT ")
	if len(s.selectList) == 0 {
		b.sb.WriteByte('*')
	} else {
		for i, f := range s.selectList {
			if i > 0 {
				b.sb.WriteString(", ")
			}
			f(b)
		}
	}
	if s.from != nil {
		b.sb.WriteString(" FROM ")
		s.from(b)
	}
	for _, j := range s.joins {
		b.sb.WriteByte(' ')
		b.sb.WriteString(string(j.Kind))
		b.sb.WriteByte(' ')
		j.Src(b)
		if j.Kind != CrossJoin {
			if j.On == nil {
				panic("chsql: Join requires a non-nil ON Frag (except for CrossJoin)")
			}
			b.sb.WriteString(" ON ")
			j.On(b)
		}
	}
	if len(s.arrayJoin) > 0 {
		b.sb.WriteString(" ARRAY JOIN ")
		for i, f := range s.arrayJoin {
			if i > 0 {
				b.sb.WriteString(", ")
			}
			f(b)
		}
	}
	if len(s.prewhere) > 0 {
		b.sb.WriteString(" PREWHERE ")
		for i, f := range s.prewhere {
			if i > 0 {
				b.sb.WriteString(" AND ")
			}
			f(b)
		}
	}
	if len(s.where) > 0 {
		b.sb.WriteString(" WHERE ")
		for i, f := range s.where {
			if i > 0 {
				b.sb.WriteString(" AND ")
			}
			f(b)
		}
	}
	if len(s.groupBy) > 0 {
		b.sb.WriteString(" GROUP BY ")
		for i, f := range s.groupBy {
			if i > 0 {
				b.sb.WriteString(", ")
			}
			f(b)
		}
	}
	if len(s.having) > 0 {
		b.sb.WriteString(" HAVING ")
		And(s.having...)(b)
	}
	if len(s.qualify) > 0 {
		b.sb.WriteString(" QUALIFY ")
		And(s.qualify...)(b)
	}
	if len(s.orderBy) > 0 {
		b.sb.WriteString(" ORDER BY ")
		for i, k := range s.orderBy {
			if i > 0 {
				b.sb.WriteString(", ")
			}
			k.Expr(b)
			if k.Desc {
				b.sb.WriteString(" DESC")
			}
		}
	}
	s.writeLimit(b)
}

// writeLimit renders the LIMIT clause and whichever of its two mutually
// exclusive modifiers the statement carries: ClickHouse's `WITH TIES`
// (see [QueryBuilder.LimitWithTies]) or the `BY <expr>` partition (see
// [QueryBuilder.LimitBy]). A non-positive count renders nothing at all,
// modifiers included — `hasLimit` is the single gate, because CH has no
// spelling for either modifier without a count.
//
// Split out of [QueryBuilder.writeInto] rather than inlined with the
// other clauses: writeInto is one linear walk of the SELECT grammar and
// this is the only clause of it with a branch inside a branch.
func (s *QueryBuilder) writeLimit(b *Builder) {
	if !s.hasLimit {
		return
	}
	b.sb.WriteString(" LIMIT ")
	b.sb.WriteString(strconv.FormatInt(s.limit, 10))
	hasLimitBy := len(s.limitBy) > 0
	switch {
	case s.limitTies:
		switch {
		case len(s.orderBy) == 0:
			panic("chsql: LIMIT ... WITH TIES requires an ORDER BY")
		case hasLimitBy:
			panic("chsql: LIMIT ... WITH TIES cannot be combined with LIMIT ... BY")
		}
		b.sb.WriteString(" WITH TIES")
	case hasLimitBy:
		b.sb.WriteString(" BY ")
		for i, f := range s.limitBy {
			if i > 0 {
				b.sb.WriteString(", ")
			}
			f(b)
		}
	}
}
