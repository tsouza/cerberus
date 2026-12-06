package chplan

import "fmt"

// This file makes "every Scan of the spans table must be resource-bounded" an
// IR-level invariant, enforced generically at the emit chokepoint rather than
// re-remembered per emitter.
//
// Background. The TraceQL whole-trace drilldown legs (root lookup, nested-set
// numbering, structural closures, metrics compare / exemplars) each read the
// otel_traces span table. Unlike the instant windowed-array leaf — which is
// fail-closed via RangeWindow.InstantScanBounded + the RequireScanTimeBound
// analyzer — these legs had no single invariant forcing their scans to be
// resource-dominated. When the bound lived only in an emit-time helper that
// silently no-ops on a zero window (the maybePush*() family), a spans Scan
// could reach ClickHouse with no partition pruning and groupArray / recursive-
// CTE the whole retention into memory (the Traces Drilldown structure tab
// never loading; the Comparison tab flaking under OOM).
//
// A spans Scan is legitimately bounded in exactly one of three ways:
//
//   - boundWindow (form-a): a request-window Timestamp predicate
//     (`Timestamp >/>=/</<= fromUnixTimestamp64Nano(...)`) that prunes
//     MergeTree partitions. This is what `{ } | count() > N` carries.
//   - boundTraceIDSet (form-b): a finite TraceId membership — a literal
//     InList (root lookup's `TraceId IN (<padded ids>)`) or a
//     BoundedTraceScope conjunct (`TraceId IN (<top-N newest traces>)`).
//   - boundMemoryStreaming: a recursive structural arm whose seed-IN was
//     legitimately dropped to avoid CH error 49 (nested recursive closures).
//     It is bounded by the recursion depth cap + the finite recursive working
//     set, NOT by a partition claim. Only the chsql per-site gate can assert
//     this shape; the IR descent below classifies the partition-bounded forms.
//
// RequireSpansScansBounded performs a generic full-tree descent — it is NOT a
// fixed shape match — finding every *Scan whose Table is the spans table and
// classifying the predicate at its nearest enclosing *Filter. A bare,
// unfiltered spans *Scan classifies as boundNone and is rejected.

// ScanBoundKind classifies how a spans-table Scan's resource consumption is
// dominated. The zero value, boundNone, means "no recognized bound" — an
// unbounded full-table scan.
type ScanBoundKind int

const (
	// boundNone is an unbounded scan: no window predicate, no finite TraceId
	// set, no memory-streaming recursive arm. This is the OOM shape.
	boundNone ScanBoundKind = iota
	// boundWindow is form-a: a request-window Timestamp predicate prunes
	// MergeTree partitions.
	boundWindow
	// boundTraceIDSet is form-b: a finite TraceId membership (literal InList
	// or BoundedTraceScope subquery) restricts the scan to a bounded set of
	// traces.
	boundTraceIDSet
	// boundMemoryStreaming is the recursive structural arm bounded by the
	// recursion depth cap + finite working set (not a partition claim). It is
	// asserted by the chsql per-site gate, not by the IR descent.
	boundMemoryStreaming
	// boundEmpty is a constant-false predicate: `WHERE false` reads zero rows
	// (ClickHouse prunes every part), the tightest possible bound. The
	// carriers OTel-CH does not materialise and cerberus does not derive
	// (span:childCount / traceStartTime / event:timeSinceStart /
	// instrumentation-scoped attributes — traceql's attributeHasNoBacking is
	// the list) lower to a constant-false predicate, which ConstantFold
	// collapses `false AND <window>` to a bare `false` — that scan cannot
	// OOM. The trace-scoped root-identity intrinsics (rootName /
	// rootServiceName / traceDuration) are NOT in that set any more: since
	// issue #1711 they lower to a per-trace aggregate subquery and reach
	// this classifier as a real predicate.
	boundEmpty
)

// String renders a ScanBoundKind for diagnostics.
func (k ScanBoundKind) String() string {
	switch k {
	case boundWindow:
		return "window"
	case boundTraceIDSet:
		return "trace-id-set"
	case boundMemoryStreaming:
		return "memory-streaming"
	case boundEmpty:
		return "empty"
	default:
		return "none"
	}
}

// ScanBoundCols names the spans-schema columns the inspector recognizes inside
// a spans-scan predicate: the TraceId column a trace-id-set witness constrains
// and the Timestamp column a request-window witness constrains. A column name
// left empty proves nothing on that axis — no conjunct is read as a bound on a
// column the schema does not name.
type ScanBoundCols struct {
	TraceID   string
	Timestamp string
}

// scanBoundCols reads the TraceId and Timestamp columns off the roles the
// lowering that owns the spans schema declared on s (RoleTraceID,
// RoleTimestamp). A role s does not declare, or declares ambiguously, leaves
// its column empty.
func scanBoundCols(s *Scan) ScanBoundCols {
	roles := Schema{Columns: s.Roles}
	var cols ScanBoundCols
	if c, err := roles.UniqueNamedRole(RoleTraceID); err == nil {
		cols.TraceID = c.Name
	}
	if c, err := roles.UniqueNamedRole(RoleTimestamp); err == nil {
		cols.Timestamp = c.Name
	}
	return cols
}

// scanBoundTimeFuncs is the set of CH time-literal constructors a windowed
// Timestamp bound compares against. tsBound / the search-window stamping and
// the inner-scan bound emitters all render request-window bounds as a
// comparison of the Timestamp column against one of these calls, so their
// presence on one side of a comparison is the reliable "this is a request
// window, not an attribute predicate" tell.
var scanBoundTimeFuncs = map[Fn]struct{}{
	FnFromUnixNanos:   {},
	FnFromUnixMillis:  {},
	FnFromUnixMicros:  {},
	FnFromUnixSeconds: {},
}

// SpansScanResourceBound inspects pred — the conjunction at a spans Scan's
// nearest enclosing Filter — and returns the strongest partition bound it
// proves. A nil predicate (a bare unfiltered Scan) is boundNone. It recognizes
// form-b (TraceId set) before form-a (window); boundMemoryStreaming is never
// returned here (it has no IR predicate witness — see the file comment).
func SpansScanResourceBound(pred Expr, cols ScanBoundCols) ScanBoundKind {
	if pred == nil {
		return boundNone
	}
	conjuncts := flattenConjuncts(pred)
	for _, c := range conjuncts {
		// A constant-false conjunct makes the whole AND false: the scan reads
		// zero rows (CH prunes every part). This is the lowering of the
		// unmaterialised trace-scoped / per-event intrinsics (StaticNil), not a
		// gate exemption — `WHERE false` genuinely cannot OOM.
		if lb, ok := c.(*LitBool); ok && !lb.V {
			return boundEmpty
		}
	}
	for _, c := range conjuncts {
		if isTraceIDSetConjunct(c, cols) {
			return boundTraceIDSet
		}
	}
	for _, c := range conjuncts {
		if isTimestampWindowConjunct(c, cols) {
			return boundWindow
		}
	}
	return boundNone
}

// flattenConjuncts splits an AND-tree into its leaf conjuncts. A non-AND
// expression is a single-element conjunction.
func flattenConjuncts(e Expr) []Expr {
	b, ok := e.(*Binary)
	if !ok || b.Op != OpAnd {
		return []Expr{e}
	}
	return append(flattenConjuncts(b.Left), flattenConjuncts(b.Right)...)
}

// TraceIDSetCardinality reports the finite trace-set size c proves for cols,
// or (0, false) when c is not a recognized trace-id-set conjunct. It is the
// single classification both TraceId-set witnesses share:
//   - a BoundedTraceScope (self-identifying top-N subquery): cardinality is
//     its own TraceLimit (the top-N the subquery keeps);
//   - a non-negated InList over the bare TraceId column (root lookup, or the
//     resolve-in-Go-and-splice-literals rewrite of a BoundedTraceScope):
//     cardinality is the literal list length;
//   - a `TraceId = <literal>` equality (the /traces/{id} singleton set):
//     cardinality is 1.
//
// Each form must constrain cols.TraceID: an equality or IN over any other
// column (ParentSpanId, SpanName) proves no trace set, and an
// empty cols.TraceID proves none at all.
//
// This is the ONE classifier both the emit-chokepoint invariant
// (SpansScanResourceBound, which only needs presence — any cardinality
// proves form-b) and the optimizer's NestedSetAnnotate analyzer
// (RequireScanResourceBound, which additionally compares the returned
// cardinality against NestedSetAnnotate.TraceLimit for a lock-step match)
// read off of, so a literal InList counts as a witness identically in both
// places (#1702).
func TraceIDSetCardinality(c Expr, cols ScanBoundCols) (int64, bool) {
	switch v := c.(type) {
	case *BoundedTraceScope:
		if cols.TraceID == "" || v.TraceIDColumn != cols.TraceID {
			return 0, false
		}
		return v.TraceLimit, true
	case *InList:
		if v.Negated || !isTraceIDCol(v.Left, cols) {
			return 0, false
		}
		return int64(len(v.List)), true
	case *Binary:
		if v.Op != OpEq {
			return 0, false
		}
		if (isTraceIDCol(v.Left, cols) && isConstExpr(v.Right)) ||
			(isTraceIDCol(v.Right, cols) && isConstExpr(v.Left)) {
			return 1, true
		}
	}
	return 0, false
}

// isTraceIDSetConjunct reports whether c proves a finite TraceId membership
// of ANY cardinality — the emit chokepoint only needs "some finite set", not
// a specific size.
func isTraceIDSetConjunct(c Expr, cols ScanBoundCols) bool {
	_, ok := TraceIDSetCardinality(c, cols)
	return ok
}

// isTraceIDCol reports whether e is the bare (unqualified) cols.TraceID
// column.
func isTraceIDCol(e Expr, cols ScanBoundCols) bool {
	return isBareCol(e, cols.TraceID)
}

// isBareCol reports whether e is the bare (unqualified) column name; an empty
// name matches nothing.
func isBareCol(e Expr, name string) bool {
	ref, ok := e.(*ColumnRef)
	return ok && name != "" && ref.Qualifier == "" && ref.Name == name
}

// isConstExpr reports whether e is a constant literal — the right-hand side of
// a `TraceId = <id>` singleton bound.
func isConstExpr(e Expr) bool {
	switch e.(type) {
	case *LitString, *InlineString, *LitInt, *LitFloat, *LitBool:
		return true
	}
	return false
}

// isTimestampWindowConjunct reports whether c is a request-window Timestamp
// comparison: a Lt/Le/Gt/Ge Binary with the Timestamp column on one side and a
// CH time-literal constructor (scanBoundTimeFuncs) on the other.
func isTimestampWindowConjunct(c Expr, cols ScanBoundCols) bool {
	b, ok := c.(*Binary)
	if !ok {
		return false
	}
	switch b.Op {
	case OpLt, OpLe, OpGt, OpGe:
	default:
		return false
	}
	return (isTimestampCol(b.Left, cols) && isTimeLiteralCall(b.Right)) ||
		(isTimestampCol(b.Right, cols) && isTimeLiteralCall(b.Left))
}

// isTimestampCol reports whether e is the bare (unqualified) cols.Timestamp
// column.
func isTimestampCol(e Expr, cols ScanBoundCols) bool {
	return isBareCol(e, cols.Timestamp)
}

// isTimeLiteralCall reports whether e is a CH time-literal constructor call
// (the right-hand side of a request-window bound).
func isTimeLiteralCall(e Expr) bool {
	f, ok := e.(*FuncCall)
	if !ok {
		return false
	}
	_, known := scanBoundTimeFuncs[f.Fn]
	return known
}

// ScanResourceBoundViolation is the typed error RequireSpansScansBounded
// returns when an otel_traces spans Scan would reach emit with no recognized
// resource bound (boundNone). It is returned (not panicked) so the chsql.Emit
// chokepoint can surface it as an ordinary emit error; the HTTP layer maps it
// to a 5xx rather than serving a plan that would melt ClickHouse with a
// full-retention scan.
type ScanResourceBoundViolation struct {
	// Table is the spans table whose Scan was unbounded.
	Table string
	// UndeclaredRoles is set when the Scan does not declare a unique TraceId
	// or Timestamp role, so no conjunct on that column could bound it.
	UndeclaredRoles bool
}

func (e *ScanResourceBoundViolation) Error() string {
	if e.UndeclaredRoles {
		return fmt.Sprintf(
			"chplan: spans Scan of %q reaches emit with no resource bound — the Scan does not "+
				"declare a unique TraceId and Timestamp role (chplan.RoleTraceID, chplan.RoleTimestamp), "+
				"so no window or TraceId-set conjunct can bound it; the lowering must declare them on the Scan",
			e.Table,
		)
	}
	return fmt.Sprintf(
		"chplan: spans Scan of %q reaches emit with no resource bound — "+
			"every otel_traces scan must be partition-pruned (a request-window Timestamp "+
			"predicate or a finite TraceId set) or memory-streaming bounded (a recursive "+
			"structural arm). This is the traces-drilldown unbounded-scan bug class; the "+
			"innermost scan would read full retention. Lowering must stamp a window / "+
			"BoundedTraceScope on the leaf, or the emit site must route through fromSpansScan",
		e.Table,
	)
}

// RequireSpansScansBounded performs a generic full-tree descent over root,
// finding every *Scan whose Table equals spansTable and verifying the predicate
// at its nearest enclosing *Filter classifies as a recognized partition bound,
// read against the TraceId and Timestamp columns the Scan's own roles name
// (scanBoundCols). The conjuncts accumulate down a chain of Filters and stop
// at a Project or an Aggregate, whose output a Filter above it reads. A spans
// Scan with no enclosing filter predicate — or a predicate that proves no
// bound — yields a ScanResourceBoundViolation.
//
// Each relation that reads the spans table on its own is checked with a
// fresh context — the outer spine's window, top-N and emitter window do not
// govern what it reads, so it must carry its own bound:
//
//   - a plan embedded in an Expr slot (an InSubquery's or a ScalarSubquery's
//     input), which Children() does not reach;
//   - each lookup relation of a TraceLookupFilter, which is LEFT JOINed
//     beside the filter's input rather than read through it.
//
// The input spine of a metrics node (MetricsAggregate, MetricsCompare,
// MetricsHistogramOverTime) is the one place a spans Scan may reach emit
// with no bound in the IR: the matrix emitters bound it from the enclosing
// RangeWindow at emit time (maybePushInnerScanTimeBounds), enforced
// fail-closed by the per-site chsql requireInnerSpansScanBound gate. Every
// other relation under a metrics node — its Expr subqueries and its
// lookups — is checked here like any other.
//
// spansTable == "" (PromQL / metrics emission, where the caller never sets a
// spans table on the emit context) makes this a pure no-op: the invariant is
// table-scoped to the TraceQL spans table. The descent only sees Node-tree
// scans; the emitter-synthetic recursive scans (structural closures, nested-set
// numbering) are not chplan *Scans and are gated independently by the chsql
// per-site fromSpansScan helper.
func RequireSpansScansBounded(spansTable string, root Node) error {
	if spansTable == "" || root == nil {
		return nil
	}
	var firstErr error
	// emitWindowed: n lies on the input spine of a metrics node, whose spans
	// scan the emitter bounds from the RangeWindow.
	var descend func(n Node, pred Expr, underLimit, emitWindowed bool)
	descend = func(n Node, pred Expr, underLimit, emitWindowed bool) {
		if firstErr != nil || n == nil {
			return
		}
		switch v := n.(type) {
		case *MetricsAggregate, *MetricsCompare, *MetricsHistogramOverTime:
			for _, c := range n.Children() {
				descend(c, pred, underLimit, true)
			}
		case *Filter:
			// Accumulate conjuncts down the spine so an outer-window +
			// inner-attribute leaf (Filter_window(Filter_attr(Scan))) is still
			// recognised as windowed.
			descend(v.Input, conjoinScanPred(pred, v.Predicate), underLimit, emitWindowed)
		case *TraceLookupFilter:
			descend(v.Input, pred, underLimit, emitWindowed)
			for _, l := range v.Lookups {
				descend(l, nil, false, false)
			}
		case *Limit:
			// A `LIMIT N` (Count > 0) bounds the output to a top-N: over an
			// ORDER BY / Filter / Project chain it is a bounded-N priority queue
			// (O(N) memory), the /search/recent shape. The scan still reads
			// partitions but cannot buffer full retention into memory — a
			// memory-streaming bound. It does NOT survive an intervening
			// Aggregate (handled below).
			descend(v.Input, pred, underLimit || v.Count > 0, emitWindowed)
		case *Aggregate:
			// A GROUP BY hash table is materialised in full before an outer
			// LIMIT applies, so a top-N Limit above an Aggregate does NOT bound
			// the inner scan — drop the underLimit context when crossing it.
			// The scan-level window / trace-id bound, if any, lives in the
			// Aggregate's input and re-accumulates below (e.g. boundNewestTraces'
			// `| count() > N` leaf is bounded by its own stampSearchWindow,
			// not the outer top-N Limit).
			//
			// A Filter above the Aggregate reads its output, not the scan's
			// rows, so its predicate bounds nothing beneath: the accumulated
			// conjuncts are dropped too.
			for _, c := range n.Children() {
				descend(c, nil, false, emitWindowed)
			}
		case *Project:
			// A Filter above a Project reads the Project's output names, which
			// need not name the scan's columns (`SpanName AS TraceId`), so its
			// predicate is no witness for the scan beneath.
			descend(v.Input, nil, underLimit, emitWindowed)
		case *Scan:
			if v.Table != spansTable {
				return
			}
			cols := scanBoundCols(v)
			if SpansScanResourceBound(pred, cols) != boundNone || underLimit || emitWindowed {
				return
			}
			firstErr = &ScanResourceBoundViolation{Table: spansTable, UndeclaredRoles: cols.TraceID == "" || cols.Timestamp == ""}
		default:
			// Propagate the accumulated filter predicate + limit context down
			// through non-Filter nodes so a Scan beneath an intervening
			// Project / Aggregate still sees its governing bounds.
			for _, c := range n.Children() {
				descend(c, pred, underLimit, emitWindowed)
			}
		}

		// A plan embedded in an Expr slot — an InSubquery's or a
		// ScalarSubquery's input — is NOT reachable through Children(),
		// so descending the spine alone left every spans scan inside one
		// unexamined and this gate passed vacuously on it. That is where
		// TraceQL puts a spanset aggregate's cohort and its trace-scoped
		// intrinsics, so the blind spot covered the shapes most likely to
		// read the whole table.
		//
		// Each embedded plan is its own root: the outer spine's window and
		// top-N do not govern what the subquery reads, so it is descended
		// with a FRESH context and must carry its own bound.
		nodeExprs(n, func(e Expr) {
			InspectExprNodes(e, func(Expr) bool { return true }, func(sub Node) {
				descend(sub, nil, false, false)
			})
		})
	}
	descend(root, nil, false, false)
	return firstErr
}

// conjoinScanPred ANDs two predicates, dropping a nil arm.
func conjoinScanPred(a, b Expr) Expr {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	default:
		return &Binary{Op: OpAnd, Left: a, Right: b}
	}
}
