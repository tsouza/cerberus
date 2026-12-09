// See aggregate.go for the no-reflection / no-pointer-aliasing rule
// covering this file.

package traceql

import (
	"context"
	"slices"
	"sort"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// searchTraceLimitKey types the context value carrying /api/search's
// per-request `limit` (max trace summaries the response keeps) down into
// lowering. A dedicated unexported key type avoids collisions with any
// other context value.
type searchTraceLimitKey struct{}

// WithSearchTraceLimit returns a context carrying the /api/search `limit`
// (max returned trace summaries). lowerRoot reads it to bound the
// nested-set numbering walk to exactly the traces the response will keep
// (see stampNestedSetTraceLimit). n <= 0 leaves the numbering unbounded —
// the behaviour for every caller that doesn't return a bounded trace set
// (the metrics pipelines, the spec/property harnesses, /traces/{id}).
//
// The Tempo /api/search + gRPC Search handlers wrap their request context
// with this before calling Engine.Query / Engine.QueryCursor; the value
// rides through Lang.Parse → traceql.Lower (both already ctx-aware) to the
// stamping pass, so no lowering function signature changes.
func WithSearchTraceLimit(ctx context.Context, n int) context.Context {
	if n <= 0 {
		return ctx
	}
	return context.WithValue(ctx, searchTraceLimitKey{}, n)
}

// searchTraceLimit recovers the value WithSearchTraceLimit stored, or 0
// when unset (unbounded). `n >= 1` (equivalently `n > 0` for the int the
// key ever holds) rejects a non-positive value stored directly under the
// key, so only a real, positive trace limit reads back.
func searchTraceLimit(ctx context.Context) int64 {
	if n, ok := ctx.Value(searchTraceLimitKey{}).(int); ok && n >= 1 {
		return int64(n)
	}
	return 0
}

// SearchTraceLimit exposes the /api/search trace limit (WithSearchTraceLimit)
// to adapters that finalise the plan outside this package — the Tempo Lang's
// ProjectSamples wrap reads it to cap a spanset-aggregation search to the
// newest N traces server-side, the parity counterpart to the SearchTraceLimit
// node plain search already gets. 0 = unbounded.
func SearchTraceLimit(ctx context.Context) int64 { return searchTraceLimit(ctx) }

// SearchWindow exposes the /api/search request window (WithSearchWindow) to
// adapters that build the plan outside this package — the offline explain Lang
// reads it to bound a metrics-range preview's RangeWindow to the same window a
// plain search scan gets. Two zero times = no window threaded.
func SearchWindow(ctx context.Context) (time.Time, time.Time) { return searchWindowFromCtx(ctx) }

// stampNestedSetTraceLimit walks the lowered plan and sets TraceLimit on
// every NestedSetAnnotate whose input plan guarantees each returned trace's
// root span is in the result set — the precondition under which ranking the
// numbering scope by root-span Timestamp equals /api/search's result-min-
// Timestamp ranking, so the bounded scope keeps exactly the traces
// TruncateSummaries keeps (exact parity). For any other shape the annotate
// is left untouched (TraceLimit stays 0, numbering byte-identical to today).
//
// limit <= 0 (no /api/search limit on the context — metrics, tests, the
// property harness) is a no-op: the plan is returned unchanged.
//
// The walk only descends the node families a select()-with-nested-set plan
// can produce above the NestedSetAnnotate: the Project the select lowering
// emits, and any chained second select()'s Project. NestedSetAnnotate never
// appears under a metrics pipeline (select is span-shaped, not metric), so
// the metric node families are deliberately not traversed.
func stampNestedSetTraceLimit(plan chplan.Node, limit int64, start, end time.Time, s schema.Traces) chplan.Node {
	if limit <= 0 || plan == nil {
		return plan
	}
	// Window the top-N root RANKING to [start, end] so the structure tab ranks
	// the newest-N roots IN the window, not the newest-N ever. Without this a
	// historical-window search gates the row source to globally-newest roots
	// outside the window and returns an empty result (#1109 GAP-3). The same
	// nanos go onto BOTH the numbering scope (NestedSetAnnotate.Window*) and the
	// leaf gate (BoundedTraceScope.Window*) so boundedRootScopeFrag emits a
	// byte-identical subquery for each — a mismatch would strand kept rows.
	startNano, endNano := unixNanoOrZero(start), unixNanoOrZero(end)
	// The trace window complements the newest roots in the request window
	// with the newest roots before or after it whose trace overlaps it
	// (chplan.BoundedTraceScope.Overlap), the same on the numbering scope
	// and the gate.
	traceStart, traceEnd := widenWindow(start, end, s.MaxTraceDuration)
	traceStartNano, traceEndNano := unixNanoOrZero(traceStart), unixNanoOrZero(traceEnd)
	switch v := plan.(type) {
	case *chplan.NestedSetAnnotate:
		if inputGuaranteesRootInResult(v.Input, s.ParentSpanIDColumn) {
			v.TraceLimit = limit
			v.WindowStartNano = startNano
			v.WindowEndNano = endNano
			v.ScopeTraceStartNano = traceStartNano
			v.ScopeTraceEndNano = traceEndNano
			v.DurationColumn = s.DurationColumn
			// Bound the row source too, not just the numbering. The numbering
			// walk is bounded by TraceLimit (boundedRootScopeFrag), but the
			// structural-union row source (v.Input) is otherwise computed over
			// every trace in the window — two recursive closures + a union of
			// two wide arms — and only truncated to N afterward, peaking past
			// the per-query memory cap (#1109 prod OOM). Push one shared
			// BoundedTraceScope gate into every leaf so the closures (seeded
			// via the #77 seed re-render of those leaves) scan only the top-N
			// traces — the IDENTICAL set the numbering uses, so no kept row is
			// stranded at the 0/0/0 LEFT-JOIN default. Gating here, inside the
			// same precondition that sets TraceLimit, keeps the two bounds in
			// lock-step (they can never fire on different shapes).
			gate := &chplan.BoundedTraceScope{
				SpansTable:         v.SpansTable,
				TraceIDColumn:      v.TraceIDColumn,
				ParentSpanIDColumn: v.ParentSpanIDColumn,
				TimestampColumn:    v.TimestampColumn,
				TraceLimit:         limit,
				WindowStartNano:    startNano,
				WindowEndNano:      endNano,
				TraceStartNano:     traceStartNano,
				TraceEndNano:       traceEndNano,
				DurationColumn:     s.DurationColumn,
			}
			v.Input = chplan.PushLeafPredicate(v.Input, gate)
		}
		return plan
	default:
		// Descend through ANY node between the pipeline root and the
		// NestedSetAnnotate — Project (`| select(nestedSet*)`), Aggregate
		// (`| group(by(nestedSet*))` / `| min(nestedSetLeft)`), Limit, set-ops —
		// so a structure-tab numbering nested under a later pipeline stage still
		// gets the top-N RANKING bound. The gate stays correctly scoped: it only
		// fires on a NestedSetAnnotate whose input is the Drilldown structure
		// shape (inputGuaranteesRootInResult), so a plain aggregate-over-nestedSet
		// (input Filter(Scan)) is descended into but left unbounded. The metrics
		// pipelines never reach here — Lower gates this whole pass on a
		// non-metrics plan — so the generic recurse can never bound a metric leaf.
		out, _ := chplan.RewriteChildren(plan, func(c chplan.Node) (chplan.Node, bool) {
			return stampNestedSetTraceLimit(c, limit, start, end, s), true
		})
		return out
	}
}

// numberingBoundToResponse reports whether plan holds a nested-set numbering
// stampNestedSetTraceLimit bounded to the traces the search response keeps
// (the Grafana Traces Drilldown structure tab). Its BoundedTraceScope gate
// keeps the newest roots inside the request window, and every trace in its
// result carries its root (inputGuaranteesRootInResult), so the traces it
// returns are the gate's whichever window its span rows read: it reads them
// over the drain window, each chosen trace's matching spans outside the
// request window included.
func numberingBoundToResponse(plan chplan.Node) bool {
	bounded := false
	chplan.Walk(plan, func(n chplan.Node) bool {
		if ns, ok := n.(*chplan.NestedSetAnnotate); ok && ns.TraceLimit > 0 {
			bounded = true
		}
		return !bounded
	})
	return bounded
}

// stampTraceWindow applies a windowed span search's TraceWindow
// (searchTraceWindow) to plan: its span rows read [start, end], and
// everything a trace is evaluated against — every per-trace subquery, the
// partner side of every structural relation, every recursive root walk,
// closure and nested-set numbering walk — reads [start, end] widened by the
// maximum trace duration on each set side (chplan.WindowTraceEvaluation).
// A trace no longer than that duration which overlaps the window is thereby
// evaluated whole, as reference Tempo evaluates every trace it fetches, while
// the spans the search answers with stay inside the window. The
// plain-search shape is windowed by stampSearchTraceLimit (a
// chplan.SearchTraceLimit), and only its recursive scans are stamped here.
//
// evaluated is the question that decides which traces the search
// evaluates (searchOverlap of its request window): a throwIf raise in a read
// wider than the request window fires only for a row of such a trace.
//
// Gated on limit > 0: only the HTTP and gRPC search handlers set a trace
// limit, and each threads its request window with it. A lowering with no
// limit (tag discovery's narrowing filter, the spec/property harnesses,
// /traces/{id}) and a zero window leave plan unchanged.
func stampTraceWindow(plan chplan.Node, limit int64, start, end time.Time, s schema.Traces, evaluated *chplan.TraceOverlap) chplan.Node {
	if limit <= 0 || plan == nil || (start.IsZero() && end.IsZero()) {
		return plan
	}
	w := searchTraceWindow(start, end, s)
	w.Evaluated = evaluated
	return chplan.WindowTraceEvaluation(plan, w)
}

// searchTraceWindow is the chplan.TraceWindow of a search over [start, end]:
// rows [start, end], trace [start - L, end + L] with L s.MaxTraceDuration
// (perTraceWindow's bounds). A zero side stays unset.
func searchTraceWindow(start, end time.Time, s schema.Traces) chplan.TraceWindow {
	traceStart, traceEnd := widenWindow(start, end, s.MaxTraceDuration)
	return chplan.TraceWindow{
		RowsStartNano:   unixNanoOrZero(start),
		RowsEndNano:     unixNanoOrZero(end),
		TraceStartNano:  unixNanoOrZero(traceStart),
		TraceEndNano:    unixNanoOrZero(traceEnd),
		TimestampColumn: s.TimestampColumn,
	}
}

// SearchOverlap is searchOverlap of the request window ctx carries
// (WithSearchWindow): the question that decides which traces a search
// lowered under ctx evaluates. Nil when ctx carries no window.
func SearchOverlap(ctx context.Context, s schema.Traces) *chplan.TraceOverlap {
	start, end := searchWindowFromCtx(ctx)
	return searchOverlap(start, end, s)
}

// searchOverlap is the question a search over the request window [start,
// end] asks of each trace to decide whether it evaluates it, as reference
// Tempo does (chplan.TraceOverlap): does the trace's extent overlap [start,
// end]? The extent is read over the window widened by s.MaxTraceDuration on
// both sides. Nil when the request carries no window: every trace is then
// evaluated.
func searchOverlap(start, end time.Time, s schema.Traces) *chplan.TraceOverlap {
	if start.IsZero() && end.IsZero() {
		return nil
	}
	traceStart, traceEnd := widenWindow(start, end, s.MaxTraceDuration)
	return &chplan.TraceOverlap{
		SpansTable:      s.SpansTable,
		TraceIDColumn:   s.TraceIDColumn,
		TimestampColumn: s.TimestampColumn,
		DurationColumn:  s.DurationColumn,
		WindowStartNano: unixNanoOrZero(start),
		WindowEndNano:   unixNanoOrZero(end),
		TraceStartNano:  unixNanoOrZero(traceStart),
		TraceEndNano:    unixNanoOrZero(traceEnd),
	}
}

// unixNanoOrZero is t's unix nanoseconds, or 0 for the zero time (an unset
// window side).
func unixNanoOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// inputGuaranteesRootInResult reports whether every trace n emits is
// guaranteed to carry its own root span (ParentlessCond) in the result —
// the precondition for bounding the numbering walk by root-span Timestamp.
//
// The recognised shape is the Grafana Traces Drilldown structure-tab input:
// a `||` SetOperation where (1) one arm is a bare root-span filter
// (`{ nestedSetParent < 0 }`, lowered to Filter(ParentlessCond) over a
// Scan, optionally re-projected) — which re-adds every trace's root — and
// (2) BOTH arms emit only spans belonging to root-bearing traces, so every
// trace in the result carries its root.
//
// Requirement (2) is load-bearing for the bound's correctness, not just its
// optimality: the bound (numbering scope + the BoundedTraceScope row-source
// gate) ranks/keeps traces by their ROOT span, so any trace admitted to the
// result WITHOUT a root span (e.g. a `{ kind = server }` arm matching a
// rootless trace under sampling / ingest lag) would be silently dropped by
// the gate — a wrong result, not a boundary reorder. Gating on (2) keeps the
// result set faithful: every admitted trace has a root, and the only residual
// approximation is the start-time RANKING (root-span vs result-min Timestamp;
// see boundedRootScopeFrag), which only shuffles the kept set at the N-th
// boundary under intra-trace clock skew.
//
// A non-bare-root arm is root-bearing-only when it is a POSITIVE
// descendant/child structural join seeded from a root filter
// (`{ root } &>> { x }` / `>>` / `&>` / `>`): every span it emits descends
// from a root, so its trace is root-bearing. Negated / ancestor / parent /
// sibling arms make no such guarantee and leave the select unbounded.
func inputGuaranteesRootInResult(n chplan.Node, parentSpanIDCol string) bool {
	set, ok := n.(*chplan.SetOperation)
	if !ok || set.Op != chplan.SetUnion {
		return false
	}
	leftRoot := isRootSpanFilter(set.Left, parentSpanIDCol)
	rightRoot := isRootSpanFilter(set.Right, parentSpanIDCol)
	if !leftRoot && !rightRoot {
		return false // no arm re-adds the roots
	}
	return armEmitsOnlyRootBearingTraces(set.Left, parentSpanIDCol) &&
		armEmitsOnlyRootBearingTraces(set.Right, parentSpanIDCol)
}

// armEmitsOnlyRootBearingTraces reports whether every span n emits belongs to
// a trace that carries a root span (ParentlessCond) — the per-arm half of
// inputGuaranteesRootInResult. Two shapes qualify: a bare root-span filter
// (it emits roots), and a positive descendant/child structural join whose
// ANCESTOR side (Left) is a root filter (every emitted span descends from a
// root, and union forms also re-emit those roots). Any other shape — a bare
// non-root filter, a negated/ancestor/parent/sibling structural join, a
// nested set-op — is conservatively rejected.
func armEmitsOnlyRootBearingTraces(n chplan.Node, parentSpanIDCol string) bool {
	if isRootSpanFilter(n, parentSpanIDCol) {
		return true
	}
	sj, ok := n.(*chplan.StructuralJoin)
	if !ok || sj.Op.IsNegated() {
		return false
	}
	switch sj.Op.Positive() {
	case chplan.StructuralDescendant, chplan.StructuralChild:
		return isRootSpanFilter(sj.Left, parentSpanIDCol)
	default:
		return false
	}
}

// isRootSpanFilter reports whether n is a root-span filter (ParentlessCond)
// over a Scan, looking through a bare passthrough Project (the
// union-arm-alignment lowering re-projects the plain arm to match the
// structural arm's column list without changing its rows).
func isRootSpanFilter(n chplan.Node, parentSpanIDCol string) bool {
	if p, ok := n.(*chplan.Project); ok {
		n = p.Input
	}
	f, ok := n.(*chplan.Filter)
	if !ok {
		return false
	}
	if _, ok := f.Input.(*chplan.Scan); !ok {
		return false
	}
	return f.Predicate.Equal(parentlessIn(parentSpanIDCol, false))
}

// searchWindowKey types the context value carrying /api/search's request
// time window ([start, end]) down into lowering, where stampSearchTraceLimit
// folds it into the bounded plain-search scan. A dedicated unexported key
// type avoids collisions with any other context value.
type searchWindowKey struct{}

// searchWindow pairs the request's start/end bounds threaded from the
// /api/search handler. Either or both may be the zero time.Time, meaning the
// corresponding bound was omitted (no predicate on that side).
type searchWindow struct {
	start time.Time
	end   time.Time
}

// WithSearchWindow returns a context carrying the /api/search request window
// so stampSearchTraceLimit can fold a `Timestamp >= start AND Timestamp <= end`
// predicate into the bounded scan. When both bounds are zero (no window on the
// request) the context is returned unchanged — the no-op path for every caller
// that doesn't pass a time range.
//
// Sibling to WithSearchTraceLimit: the Tempo /api/search handler wraps its
// request context with both before calling Engine.Query; the values ride
// through Lang.Parse → traceql.Lower to the stamping pass.
func WithSearchWindow(ctx context.Context, start, end time.Time) context.Context {
	if start.IsZero() && end.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, searchWindowKey{}, searchWindow{start: start, end: end})
}

// searchWindowFromCtx recovers the bounds WithSearchWindow stored, or two
// zero times when unset (no window).
func searchWindowFromCtx(ctx context.Context) (time.Time, time.Time) {
	if w, ok := ctx.Value(searchWindowKey{}).(searchWindow); ok {
		return w.start, w.end
	}
	return time.Time{}, time.Time{}
}

// stampSearchTraceLimit wraps a plain-search row source in a
// chplan.SearchTraceLimit, pushing the request's `limit` into SQL so
// /api/search drains only the N newest traces instead of every matching row
// (the summaries-drain OOM). The request time window is folded into the
// scan predicate at the same time, so a windowed inner top-N ranking scans
// only the window, and the outer drain only that window widened by the
// maximum trace duration (drainWindow) — never the whole table.
//
// Both search entry points — the HTTP /api/search handler and the gRPC
// streaming /search RPC — now clamp a windowless request (both start/end
// zero — e.g. a hand-rolled `q={}` with no time range) to a recent-lookback
// window before threading it here (see internal/api/tempo/handler.go
// handleSearch and internal/api/tempo/grpc/search.go Search, both using
// DefaultSearchLookback), so on every search path andWindow always folds a
// `Timestamp` bound and the inner `GROUP BY TraceId` is always windowed — the
// whole-table aggregation is unreachable from the search path. The lowering
// still tolerates a zero window for non-search callers (the metrics pipelines,
// the spec/property harnesses, /traces/{id}): they pass no limit, so
// stampSearchTraceLimit is a no-op for them and the absent window never reaches
// andWindow.
//
// limit <= 0 (no /api/search limit on the context — metrics, tests, the
// property harness, /traces/{id}) is a no-op: the plan is returned unchanged.
//
// Only the plain-search shape is matched — a bare Scan (`{}`) or a
// Filter(Scan) (`{ <matchers> }`), alone or as the Input of a
// TraceLookupFilter (`{ rootName = name }`, whose output rows are its Input's
// span rows, so ranking them by trace is the same top-N), each also under the
// Project decorateSpans reads the search envelope's values off it with
// (bounded below the Project). Metrics pipelines (Aggregate), structural
// joins, set operations, and the already-bounded nested-set / structure-tab
// plans (handled by stampNestedSetTraceLimit) are returned unchanged: those
// either don't drain per-trace summaries or carry their own bound.
func stampSearchTraceLimit(plan chplan.Node, limit int64, start, end time.Time, s schema.Traces) chplan.Node {
	if limit <= 0 || plan == nil {
		return plan
	}
	if p, ok := plan.(*chplan.Project); ok && isPlainSearchShape(p.Input) {
		// The span rows decorateSpans decorates for the search envelope are
		// the same rows; bound them below the decoration, whose reads the
		// drained source carries.
		var reads []chplan.Expr
		for _, pr := range p.Projections {
			reads = append(reads, pr.Expr)
		}
		bounded := *p
		bounded.Input = searchTraceLimitOver(p.Input, reads, limit, start, end, s)
		return &bounded
	}
	if !isPlainSearchShape(plan) {
		return plan
	}
	return searchTraceLimitOver(plan, nil, limit, start, end, s)
}

// searchTraceLimitOver is the SearchTraceLimit stampSearchTraceLimit bounds
// the plain-search row source plan with, the drained source also carrying
// every column the expressions alsoRead read.
func searchTraceLimitOver(plan chplan.Node, alsoRead []chplan.Expr, limit int64, start, end time.Time, s schema.Traces) chplan.Node {
	// The drain and the complement are built from clones before the rank
	// source is folded into plan in place: boundSearchRowSource windows the
	// per-trace subqueries it reaches where they stand.
	drainStart, drainEnd, widened := drainWindow(start, end, s)
	if !widened {
		return &chplan.SearchTraceLimit{Input: boundSearchRowSource(plan, alsoRead, start, end, start, end, s), TraceLimit: limit}
	}
	source := dropTraceScopedConjuncts(chplan.CloneNode(plan), s.TraceIDColumn)
	drain := boundSearchRowSource(source, alsoRead, drainStart, drainEnd, start, end, s)
	complement := boundSearchRowSource(chplan.CloneNode(plan), nil, drainStart, drainEnd, start, end, s)
	rank := boundSearchRowSource(plan, nil, start, end, start, end, s)
	return &chplan.SearchTraceLimit{
		Input: drain, Rank: rank, Complement: complement, TraceLimit: limit,
		Overlap: *searchOverlap(start, end, s),
	}
}

// stampEnvelopeAggregateTraceLimit bounds a search that ends in a stage that
// keeps every span, `| coalesce()` or `| by(<key>)`, over a plain-search row
// source (`{ <matchers> } | coalesce()`, `{ <matchers> } | by(kind)`), to the
// newest `limit` traces before the stage's aggregate reads their spans.
//
// The coalesce aggregate (lowerCoalesce) keeps one row per span identity and
// the by() aggregate (groupAggregate) one row per trace and group key. Both
// filter nothing, so every trace with a span in the window reaches the search
// envelope. The envelope folds those rows to one per trace and keeps the
// `limit` traces with the latest start (spansetRowsPerTrace,
// boundNewestTraces in internal/api/tempo): the latest earliest-span
// Timestamp, ties broken by TraceId ascending. SearchTraceLimit ranks the
// row source's traces by the same key and keeps the same traces, so the
// aggregate reads only their spans and each kept trace's envelope covers the
// same rows as before. The drained source reads the request window alone, so
// the aggregate's extent and span count do too; the spans of the kept
// traces' spansets are read apart, over the widened window (the spanSets
// LowerSearch returns, lowered under WithSearchDrain by the search
// handler). It is also the ranked one,
// except under a by() whose key reads a trace-scoped value: the spans then
// carry their trace's value through a TraceLookupFilter with no predicate,
// which keeps every span, so the traces are ranked over the spans without the
// lookups (Rank), and only the drain computes them. The drained source's Scan
// carries every column the aggregate reads, a by() key's among them.
//
// A by() keeps every span, so a coalesce() or another by() right after a by()
// over a plain-search source reads that source and is bounded the same way.
// Any other plan is returned unchanged: a stage before another stage (whose
// scalar filter can drop a trace the bound would have kept), a stage over the
// spans a scalar filter passes, a spanset operation or a structural source,
// and a by() whose key numbers the spans first (a nested-set key), whose
// source is no plain search.
func stampEnvelopeAggregateTraceLimit(plan chplan.Node, limit int64, start, end time.Time, s schema.Traces) chplan.Node {
	if limit <= 0 {
		return plan
	}
	agg, ok := plan.(*chplan.Aggregate)
	if !ok || (!isCoalesceAggregate(agg, s) && !isGroupAggregate(agg, s)) || !isPlainSearchShape(agg.Input) {
		return plan
	}
	var reads []chplan.Expr
	chplan.InspectNodeExprs(agg, func(e chplan.Expr) { reads = append(reads, e) })
	limited := &chplan.SearchTraceLimit{TraceLimit: limit}
	rankSource := agg.Input
	if lookup, ok := agg.Input.(*chplan.TraceLookupFilter); ok && lookup.Predicate == nil {
		// A lookup with no predicate only hands each span its trace's values
		// (a by() key on a trace-scoped intrinsic) and keeps every span, so
		// the traces rank the same over its Input, without the lookups.
		rankSource = lookup.Input
		limited.Rank = boundSearchRowSource(chplan.CloneNode(rankSource), nil, start, end, start, end, s)
	}
	rowsStart, rowsEnd := start, end
	drainStart, drainEnd, widened := drainWindow(start, end, s)
	if widened {
		// The stage regroups every matching span of each chosen trace, so
		// it reads them over the widened window, the traces chosen as the
		// plain shape chooses them: ranked inside the request window,
		// complemented by the overlapping traces whose matching spans all
		// lie outside it.
		limited.Rank = boundSearchRowSource(chplan.CloneNode(rankSource), nil, start, end, start, end, s)
		limited.Complement = boundSearchRowSource(chplan.CloneNode(rankSource), nil, drainStart, drainEnd, start, end, s)
		limited.Overlap = *searchOverlap(start, end, s)
		rowsStart, rowsEnd = drainStart, drainEnd
	}
	limited.Input = boundSearchRowSource(agg.Input, reads, rowsStart, rowsEnd, start, end, s)
	bounded := *agg
	bounded.Input = limited
	return &bounded
}

// isCoalesceAggregate reports whether a is the aggregate lowerCoalesce
// builds: grouped by the span identity alone, under the span-identity
// aliases. A by() aggregate groups by TraceId and its key under the GroupKey
// alias, and a spanset aggregate by TraceId alone.
func isCoalesceAggregate(a *chplan.Aggregate, s schema.Traces) bool {
	if len(a.GroupBy) != 2 || len(a.GroupByAliases) != 2 {
		return false
	}
	for i, want := range []string{s.TraceIDColumn, s.SpanIDColumn} {
		ref, ok := a.GroupBy[i].(*chplan.ColumnRef)
		if !ok || ref.Qualifier != "" || ref.Name != want || a.GroupByAliases[i] != want {
			return false
		}
	}
	return true
}

// isGroupAggregate reports whether a is the aggregate groupAggregate builds
// for a by() stage: grouped by TraceId and the group key under the TraceId
// and GroupKey aliases, with a representative span identity as its first
// aggregate. A spanset aggregate after a by() (groupPerSpanset) is grouped
// the same way but computes the spanset's value first.
func isGroupAggregate(a *chplan.Aggregate, s schema.Traces) bool {
	if len(a.GroupBy) != 2 || len(a.GroupByAliases) != 2 || len(a.AggFuncs) == 0 {
		return false
	}
	ref, ok := a.GroupBy[0].(*chplan.ColumnRef)
	if !ok || ref.Qualifier != "" || ref.Name != s.TraceIDColumn ||
		a.GroupByAliases[0] != aggTraceIDAlias || a.GroupByAliases[1] != groupKeyAlias {
		return false
	}
	first := a.AggFuncs[0]
	if first.Fn != chplan.FnAny || first.Alias != s.SpanIDColumn || len(first.Args) != 1 {
		return false
	}
	span, ok := first.Args[0].(*chplan.ColumnRef)
	return ok && span.Qualifier == "" && span.Name == s.SpanIDColumn
}

// dropTraceScopedConjuncts removes from a plain-search row source
// (isPlainSearchShape) every top-level conjunct of its span predicate that
// depends on the trace alone: a `TraceId IN (subquery)` membership, such as a
// `rootName` or `traceDuration` comparison with a literal lowers to, or an
// AND / OR of such memberships. The drain reads only the traces its ranking
// chose, and the ranking keeps such a conjunct, so every span of a chosen
// trace satisfies it; evaluating it again in the drain would repeat its
// per-trace subquery for no row it could reject. A TraceLookupFilter's own
// predicate, which compares trace values with span values, stays.
func dropTraceScopedConjuncts(plan chplan.Node, traceIDColumn string) chplan.Node {
	if lookup, ok := plan.(*chplan.TraceLookupFilter); ok {
		lookup.Input = dropTraceScopedConjuncts(lookup.Input, traceIDColumn)
		return lookup
	}
	filter, ok := plan.(*chplan.Filter)
	if !ok {
		return plan
	}
	var kept []chplan.Expr
	for _, c := range andConjuncts(filter.Predicate) {
		if !isTraceScoped(c, traceIDColumn) {
			kept = append(kept, c)
		}
	}
	if len(kept) == 0 {
		return filter.Input
	}
	filter.Predicate = conjoinAll(kept)
	return filter
}

// isTraceScoped reports whether e is a `traceIDColumn IN (subquery)`
// membership, or an AND / OR of such memberships: a predicate whose value is
// the same for every span of a trace.
func isTraceScoped(e chplan.Expr, traceIDColumn string) bool {
	switch v := e.(type) {
	case *chplan.InSubquery:
		ref, ok := v.Left.(*chplan.ColumnRef)
		return ok && ref.Qualifier == "" && ref.Name == traceIDColumn
	case *chplan.Binary:
		if v.Op != chplan.OpAnd && v.Op != chplan.OpOr {
			return false
		}
		return isTraceScoped(v.Left, traceIDColumn) && isTraceScoped(v.Right, traceIDColumn)
	}
	return false
}

// isPlainSearchShape reports whether plan is the plain-search row source
// stampSearchTraceLimit bounds: a Scan or a Filter(Scan), alone or as the
// Input of a TraceLookupFilter.
func isPlainSearchShape(plan chplan.Node) bool {
	if lookup, ok := plan.(*chplan.TraceLookupFilter); ok {
		plan = lookup.Input
	}
	_, _, ok := plainSearchSource(plan)
	return ok
}

// boundSearchRowSource folds the search windows into a plain-search row
// source (isPlainSearchShape), whose Scan also carries the columns the
// expressions alsoRead (those of the node reading the source) reference: its
// span rows read [rowsStart, rowsEnd], and
// every per-trace subquery it carries — a TraceLookupFilter's lookups, a
// membership subquery in either predicate — reads the per-trace window of the
// request window [start, end] (perTraceWindow).
func boundSearchRowSource(plan chplan.Node, alsoRead []chplan.Expr, rowsStart, rowsEnd, start, end time.Time, s schema.Traces) chplan.Node {
	perTrace := perTraceWindow(start, end, s)
	lookup, ok := plan.(*chplan.TraceLookupFilter)
	if !ok {
		input, _ := boundPlainSearchSource(plan, alsoRead, rowsStart, rowsEnd, perTrace, s)
		return input
	}
	input, _ := boundPlainSearchSource(lookup.Input, append(slices.Clip(alsoRead), lookup.Predicate), rowsStart, rowsEnd, perTrace, s)
	// The per-trace lookups and any membership subquery in the joined
	// predicate scan the spans table too; stampTraceWindow does not window
	// the leaves of the SearchTraceLimit built over this source, so they take
	// the per-trace window now, as the plain shape's cohort does.
	bounded := *lookup
	bounded.Input = input
	if perTrace != nil {
		bounded.Lookups = make([]chplan.Node, len(lookup.Lookups))
		for i, l := range lookup.Lookups {
			bounded.Lookups[i] = chplan.PushLeafPredicate(l, perTrace)
		}
		chplan.PushLeafPredicateIntoCohort(bounded.Predicate, perTrace)
	}
	return &bounded
}

// boundPlainSearchSource returns the plain-search row source plan — a Scan or
// a Filter(Scan), see plainSearchSource — with the window [start, end] folded
// into its predicate, the per-trace window perTrace folded into every
// membership subquery its predicate carries, and its Scan closed over the
// columns the search response, the trace ranking, its own predicate and
// the expressions alsoRead (the predicate of a TraceLookupFilter above it, and
// those of an aggregate reading it) reference off a span row. ok is false for any other shape.
func boundPlainSearchSource(
	plan chplan.Node, alsoRead []chplan.Expr, start, end time.Time, perTrace chplan.Expr, s schema.Traces,
) (chplan.Node, bool) {
	scan, pred, ok := plainSearchSource(plan)
	if !ok {
		return nil, false
	}

	// A trace-scoped intrinsic (traceDuration / rootName / rootServiceName)
	// carries its per-trace aggregate in an InSubquery inside this
	// predicate — a Node behind an Expr slot, invisible to every
	// RewriteChildren-based walk. stampTraceWindow's cohort descent does not
	// window it either: that pass stamps only the recursive scans inside a
	// SearchTraceLimit, which is exactly what stampSearchTraceLimit is about
	// to build. Left unstamped,
	// the aggregate GROUPs BY TraceId over full retention behind a
	// membership test that looks bounded — the traces-drilldown
	// unbounded-scan class.
	//
	// Stamp it before the outer fold, using the same leaf push the
	// spanset-aggregate cohort already goes through. The cohort reads its
	// traces' spans in the per-trace window; the span rows below read
	// [start, end].
	if perTrace != nil {
		chplan.PushLeafPredicateIntoCohort(pred, perTrace)
	}

	// Fold the window into the predicate so the row source scans only
	// [start, end]: the request window for the ranking, the drain window for
	// the drain.
	pred = andWindow(pred, start, end, s.TimestampColumn)
	closedScan := *scan
	closedScan.Columns = searchTraceLimitInputColumns(scan.Columns, append([]chplan.Expr{pred}, alsoRead...), s)
	scan = &closedScan

	if pred == nil {
		return scan, true
	}
	return &chplan.Filter{Input: scan, Predicate: pred}, true
}

// searchTraceLimitInputColumns closes the plain-search Scan over the columns
// consumed by the search response projection, the trace-ranking drain, and
// the query predicate, including the materialized attribute column a
// FieldAccess lowered over the open span row reads in its map cell's place.
// A per-trace lookup column a TraceLookupFilter joins in (traceScopedLookups,
// a spanset aggregate's values) is not a span column and stays out. SearchTraceLimit is only constructed for the bounded
// search path, whose caller always applies the canonical sample projection.
func searchTraceLimitInputColumns(existing []string, reads []chplan.Expr, s schema.Traces) []string {
	columns := make(map[string]struct{}, len(existing))
	add := func(name string) {
		if name != "" {
			columns[name] = struct{}{}
		}
	}
	for _, name := range existing {
		add(name)
	}
	add(s.TraceIDColumn)
	add(s.SpanIDColumn)
	add(s.ParentSpanIDColumn)
	add(s.SpanNameColumn)
	add(s.ResourceAttributesColumn)
	add(s.TimestampColumn)
	add(s.DurationColumn)
	for _, e := range reads {
		chplan.InspectExpr(e, func(expr chplan.Expr) bool {
			switch v := expr.(type) {
			case *chplan.ColumnRef:
				if !isTraceScopedLookupColumn(v.Name) && !isSpansetAttrColumn(v.Name) {
					add(v.Name)
				}
			case *chplan.FieldAccess:
				add(v.MaterializedColumn)
			}
			return true
		})
	}

	result := make([]string, 0, len(columns))
	for name := range columns {
		result = append(result, name)
	}
	sort.Strings(result)
	return result
}

// plainSearchSource matches the plain-search row source the trace-limit
// pushdown applies to: a bare *chplan.Scan (predicate nil) or a
// *chplan.Filter whose Input is a *chplan.Scan (predicate = the filter's).
// Any other shape returns ok=false so stampSearchTraceLimit leaves the plan
// untouched.
func plainSearchSource(plan chplan.Node) (scan *chplan.Scan, predicate chplan.Expr, ok bool) {
	switch v := plan.(type) {
	case *chplan.Scan:
		return v, nil, true
	case *chplan.Filter:
		if sc, isScan := v.Input.(*chplan.Scan); isScan {
			return sc, v.Predicate, true
		}
	}
	return nil, nil, false
}

// andWindow conjoins the existing predicate with the request's time-window
// bounds. A zero start/end contributes no bound; when neither bound is set
// and pred is nil, the result is nil (the caller emits a bare Scan).
func andWindow(pred chplan.Expr, start, end time.Time, tsCol string) chplan.Expr {
	if !start.IsZero() {
		pred = conjoin(pred, chplan.TimestampBound(chplan.OpGe, start, tsCol))
	}
	if !end.IsZero() {
		pred = conjoin(pred, chplan.TimestampBound(chplan.OpLe, end, tsCol))
	}
	return pred
}

// perTraceWindow is the request window a per-trace subquery reads its traces'
// spans in: [start - L, end + L], where L is s.MaxTraceDuration, the
// configured maximum trace duration. A trace no longer than L that overlaps
// [start, end] lies wholly inside it, so its root span and full extent
// resolve even when they lie outside the request window. A zero start/end
// contributes no bound, as in andWindow.
func perTraceWindow(start, end time.Time, s schema.Traces) chplan.Expr {
	start, end = widenWindow(start, end, s.MaxTraceDuration)
	return andWindow(nil, start, end, s.TimestampColumn)
}

// widenWindow moves each set (non-zero) side of [start, end] outward by d; an
// unset side stays unset.
func widenWindow(start, end time.Time, d time.Duration) (time.Time, time.Time) {
	if !start.IsZero() {
		start = start.Add(-d)
	}
	if !end.IsZero() {
		end = end.Add(d)
	}
	return start, end
}

// drainWindow is the window a search reads its chosen traces' matching spans
// over: the request window widened by the maximum trace duration on each set
// side, the per-trace window's bounds. A trace no longer than that which
// overlaps the request window lies wholly inside it, so every matching span
// of a chosen trace is read, inside the request window or outside it — the
// whole-trace answer reference Tempo gives a trace that overlaps the window.
// widened is false when the maximum trace duration is zero or the request
// carries no window: the chosen traces are then read over the request window
// itself.
func drainWindow(start, end time.Time, s schema.Traces) (drainStart, drainEnd time.Time, widened bool) {
	if s.MaxTraceDuration <= 0 || (start.IsZero() && end.IsZero()) {
		return start, end, false
	}
	drainStart, drainEnd = widenWindow(start, end, s.MaxTraceDuration)
	return drainStart, drainEnd, true
}

// BoundPerTraceCohorts ANDs the per-trace window — the request window
// widened by the maximum trace duration on both sides (perTraceWindow) — into
// every per-trace cohort subquery pred carries, in place. It serves a caller
// that lifts a lowered span predicate out of its plan and so runs outside the
// search stamps: tag discovery's `q` narrowing filter. A zero start and end
// leave pred unchanged.
func BoundPerTraceCohorts(pred chplan.Expr, start, end time.Time, s schema.Traces) {
	if window := perTraceWindow(start, end, s); window != nil {
		chplan.PushLeafPredicateIntoCohort(pred, window)
	}
}

// conjoin ANDs two predicates, dropping a nil left arm so the first bound
// folded into an empty predicate stays bare.
func conjoin(left, right chplan.Expr) chplan.Expr {
	if left == nil {
		return right
	}
	return &chplan.Binary{Op: chplan.OpAnd, Left: left, Right: right}
}

// searchDrainKey types the context value WithSearchDrain sets.
type searchDrainKey struct{}

// WithSearchDrain returns a context under which Lower lowers a windowed search
// as its drain: the read that returns the chosen traces' matching spans. The
// drain reads the request window widened by the maximum trace duration on
// each set side (drainWindow), and its per-trace subqueries read that same
// widened window, no further. A caller restricts the drain to the traces it
// chose over the request window itself, as the structural two-phase search
// does with its phase-A trace ids. Without a request window, or with a zero
// maximum trace duration, the drain lowering is the ordinary lowering.
func WithSearchDrain(ctx context.Context) context.Context {
	return context.WithValue(ctx, searchDrainKey{}, true)
}

// SearchDrains reports whether a windowed search lowered under ctx with
// schema s reads its chosen traces over a window wider than the request
// window: the request carries a window and s a positive maximum trace
// duration. A WithSearchDrain lowering under it then differs from the
// ordinary one.
func SearchDrains(ctx context.Context, s schema.Traces) bool {
	start, end := searchWindowFromCtx(ctx)
	_, _, widened := drainWindow(start, end, s)
	return widened
}

// SearchDrainOutside returns the predicate a span satisfies when its
// Timestamp lies inside the drain window but outside the request window: the
// spans a drain reads that the request window's read does not. A chosen trace
// with no such span has every span its drain would read inside the request
// window, so its drained answer is its request-window answer. It returns nil
// when the search does not drain (SearchDrains is false).
func SearchDrainOutside(ctx context.Context, s schema.Traces) chplan.Expr {
	start, end := searchWindowFromCtx(ctx)
	drainStart, drainEnd, widened := drainWindow(start, end, s)
	if !widened {
		return nil
	}
	var outside chplan.Expr
	if !start.IsZero() {
		outside = chplan.TimestampBound(chplan.OpLt, start, s.TimestampColumn)
	}
	if !end.IsZero() {
		after := chplan.TimestampBound(chplan.OpGt, end, s.TimestampColumn)
		if outside == nil {
			outside = after
		} else {
			outside = &chplan.Binary{Op: chplan.OpOr, Left: outside, Right: after}
		}
	}
	return andWindow(outside, drainStart, drainEnd, s.TimestampColumn)
}

// drainLowering returns the window and schema Lower stamps a plan with. Under
// WithSearchDrain, with a window to widen, that is the drain window and s with
// a zero maximum trace duration, so the per-trace subqueries read the drain
// window itself rather than widening it again. Otherwise the inputs come back
// unchanged.
func drainLowering(ctx context.Context, start, end time.Time, s schema.Traces) (time.Time, time.Time, schema.Traces) {
	if drain, _ := ctx.Value(searchDrainKey{}).(bool); !drain {
		return start, end, s
	}
	drainStart, drainEnd, widened := drainWindow(start, end, s)
	if !widened {
		return start, end, s
	}
	s.MaxTraceDuration = 0
	return drainStart, drainEnd, s
}

// hasSearchTraceLimit reports whether plan holds a chplan.SearchTraceLimit:
// a plain search, or a stage over one, bounded to the response's traces in
// its own plan.
func hasSearchTraceLimit(plan chplan.Node) bool {
	found := false
	chplan.Walk(plan, func(n chplan.Node) bool {
		if _, ok := n.(*chplan.SearchTraceLimit); ok {
			found = true
		}
		return !found
	})
	return found
}

// chooseCollapsedTraces restricts plan, a search whose last stage collapses
// its spans into one row per trace or per group (a spanset aggregate, by(),
// coalesce()) read over the request window widened by the maximum trace
// duration, to the limit traces it answers with (chplan.ChosenTraces): a
// trace whose rows' spans reach into the request window — its earliest span
// start (TraceStartNs) at or before the window's end, its latest span end
// (TraceEndNs) at or after its start — overlaps it, and the newest of those
// are chosen first, by their earliest span (TimeUnix); the overlapping
// traces whose collapsed spans all lie outside the window fill the places
// left. A nil evaluated (no request window) leaves plan unchanged.
func chooseCollapsedTraces(plan chplan.Node, limit int64, evaluated *chplan.TraceOverlap) chplan.Node {
	if evaluated == nil {
		return plan
	}
	var reachesWindow chplan.Expr
	if evaluated.WindowEndNano != 0 {
		reachesWindow = &chplan.Binary{Op: chplan.OpLe, Left: &chplan.ColumnRef{Name: aggTraceStartNsAlias}, Right: &chplan.LitInt{V: evaluated.WindowEndNano}}
	}
	if evaluated.WindowStartNano != 0 {
		reachesWindow = conjoin(reachesWindow, &chplan.Binary{Op: chplan.OpGe, Left: &chplan.ColumnRef{Name: aggTraceEndNsAlias}, Right: &chplan.LitInt{V: evaluated.WindowStartNano}})
	}
	chosen := &chplan.ChosenTraces{
		Rank:            &chplan.Filter{Input: chplan.CloneNode(plan), Predicate: reachesWindow},
		Complement:      chplan.CloneNode(plan),
		TraceLimit:      limit,
		Overlap:         *evaluated,
		TraceIDColumn:   aggTraceIDAlias,
		TimestampColumn: aggTimeUnixAlias,
	}
	return &chplan.Filter{Input: plan, Predicate: chosen.Membership()}
}
