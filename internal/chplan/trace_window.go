package chplan

import "time"

// TimestampBound builds `<tsCol> <op> fromUnixTimestamp64Nano(<t.UnixNano()>)`
// — a nanosecond-precision comparison against a DateTime64(9) timestamp column,
// the precision the OTel-CH traces schema stores. It is the one constructor of
// the window conjuncts a TraceQL plan's leaves carry: the search request
// window, the metrics RangeWindow input bound (RangeWindowInputBound) and
// TraceWindow's windows (nanoBound) all build theirs here.
func TimestampBound(op BinaryOp, t time.Time, tsCol string) Expr {
	return nanoBound(op, t.UnixNano(), tsCol)
}

// TraceWindow is the pair of windows a windowed TraceQL statement reads.
//
// Rows is the statement window W: the span rows the statement answers with
// lie in it. Trace is W+, W widened by the configured maximum trace duration
// on both sides: everything a trace is evaluated against reads it, so a
// trace no longer than that duration which overlaps W is read whole.
//
// Each window is a pair of unix-nanosecond instants, both inclusive, over
// TimestampColumn; 0 leaves that side unbounded.
type TraceWindow struct {
	RowsStartNano, RowsEndNano   int64
	TraceStartNano, TraceEndNano int64
	TimestampColumn              string
}

// WindowTraceEvaluation applies w to the TraceQL span row source n and
// returns the result. The Filters, structural joins and nested-set
// annotations it reaches are modified in place and every other node on the
// way is rebuilt, so the caller passes a tree it solely owns.
//
// The span rows n returns read w's Rows window: every leaf Filter/Scan on the
// answer side takes it. Everything a trace is evaluated against reads w's
// Trace window:
//
//   - every per-trace subquery: each trace-cohort subquery of a Filter or
//     TraceLookupFilter predicate, and each lookup relation of a
//     TraceLookupFilter, except a lookup that aggregates the rows the
//     TraceLookupFilter reads (LookupsReadRows), which reads what those rows
//     read;
//   - the partner side of every structural relation — the side whose spans
//     the relation tests the answer side's spans against, but does not
//     return: Left of a positive or negated relation. A union relation
//     (`&>>`) returns the spans of both sides that take part in it, so both
//     sides are its partners, and the relation keeps the spans of its output
//     that lie in Rows (StructuralJoin.RowsStartNano);
//   - every recursive spans scan: a structural relation's root walk and
//     closure (StructuralJoin.WindowStartNano), and the nested-set numbering
//     walk (NestedSetAnnotate.ScanStartNano).
//
// Inside a per-trace subquery or a partner side every leaf takes the Trace
// window, and a throwIf raise in a Filter there fires only for a row that
// also lies in the Rows window (raiseInRows). A SearchTraceLimit already
// carries its windows, folded onto its plain-search leaves by the search
// lowering, so only its recursive spans scans are stamped.
func WindowTraceEvaluation(n Node, w TraceWindow) Node {
	t := &traceWindower{
		rows:   nanoWindow(w.RowsStartNano, w.RowsEndNano, w.TimestampColumn),
		trace:  nanoWindow(w.TraceStartNano, w.TraceEndNano, w.TimestampColumn),
		window: &w,
	}
	if t.rows == nil && t.trace == nil {
		return n
	}
	return t.walk(n, readAnswer)
}

// PushLeafPredicate ANDs pred into every leaf Filter/Scan of a TraceQL span
// row source and into every per-trace subquery it carries, descending the
// full node spine a TraceQL plan can produce (the union / structural /
// project / limit / nested-set / AGGREGATE spine over Filter(Scan) / Scan
// leaves). A bare Scan is wrapped in a Filter; a Filter(Scan) gets pred
// conjoined. A Node behind an Expr slot is invisible to RewriteChildren, so
// the cohort subqueries are reached explicitly. A SearchTraceLimit is left
// as it is: the search lowering built it with its windows already folded.
//
// It mutates the Filters it reaches and returns the rewritten root, so the
// caller passes a tree it solely owns. pred is shared, not copied, by every
// leaf it reaches, so every leaf emits identical SQL.
//
// The /api/search BoundedTraceScope gate (`TraceId IN topN`) and the search
// phase B's chosen-trace restriction take this form: each bounds a trace's
// per-trace subqueries to the same traces as its span rows.
func PushLeafPredicate(n Node, pred Expr) Node {
	t := &traceWindower{rows: pred, trace: pred}
	return t.walk(n, readAnswer)
}

// traceRead is what a traceWindower's walk is reading at a node.
type traceRead int

const (
	// readAnswer: the span rows the statement answers with. Leaves take
	// the rows window.
	readAnswer traceRead = iota
	// readTrace: a per-trace subquery or a structural partner side. Leaves
	// take the trace window.
	readTrace
	// readScansOnly: a SearchTraceLimit's subtree, whose leaves already
	// carry their windows. Only its recursive spans scans are stamped.
	readScansOnly
)

// traceWindower is the walk WindowTraceEvaluation and PushLeafPredicate
// share. window is nil for PushLeafPredicate, which stamps no recursive
// spans scan.
type traceWindower struct {
	rows, trace Expr
	window      *TraceWindow
}

func (t *traceWindower) walk(n Node, read traceRead) Node {
	leaf := t.rows
	if read == readTrace {
		leaf = t.trace
	}
	switch v := n.(type) {
	case nil:
		return nil
	case *Scan:
		if read == readScansOnly || leaf == nil {
			return v
		}
		return &Filter{Input: v, Predicate: leaf}
	case *Filter:
		// A spanset-aggregate operand or a trace-scoped intrinsic carries
		// its per-trace subquery in an InSubquery predicate, a Node that
		// RewriteChildren cannot see (in_subquery.go); left alone it scans
		// full retention behind an inert membership test.
		t.cohorts(v.Predicate, read)
		if read == readTrace && t.window != nil {
			raiseInRows(v.Predicate, t.rows)
		}
		if _, ok := v.Input.(*Scan); ok {
			if read != readScansOnly {
				v.Predicate = conjoinScanPred(v.Predicate, leaf)
			}
			return v
		}
		v.Input = t.walk(v.Input, read)
		return v
	case *TraceLookupFilter:
		t.cohorts(v.Predicate, read)
		out := *v
		out.Lookups = make([]Node, len(v.Lookups))
		for i, lookup := range v.Lookups {
			lookupRead := t.perTrace(read)
			if v.LookupsReadRows {
				lookupRead = read
			}
			out.Lookups[i] = t.walk(lookup, lookupRead)
		}
		out.Input = t.walk(v.Input, read)
		return &out
	case *SearchTraceLimit:
		if t.window == nil {
			return v
		}
		out, _ := RewriteChildren(v, func(c Node) (Node, bool) {
			return t.walk(c, readScansOnly), true
		})
		return out
	case *StructuralJoin:
		partner := t.perTrace(read)
		if t.window != nil {
			v.TimestampColumn = t.window.TimestampColumn
			v.WindowStartNano = t.window.TraceStartNano
			v.WindowEndNano = t.window.TraceEndNano
			if v.Op.IsUnion() && read == readAnswer {
				v.RowsStartNano = t.window.RowsStartNano
				v.RowsEndNano = t.window.RowsEndNano
			}
		}
		v.Left = t.walk(v.Left, partner)
		if v.Op.IsUnion() {
			v.Right = t.walk(v.Right, partner)
		} else {
			v.Right = t.walk(v.Right, read)
		}
		return v
	case *NestedSetAnnotate:
		if t.window != nil {
			v.ScanStartNano = t.window.TraceStartNano
			v.ScanEndNano = t.window.TraceEndNano
		}
		v.Input = t.walk(v.Input, read)
		return v
	default:
		// Every other node recurses into all its children through the
		// exhaustively tested generic rewrite, so no node type — an
		// Aggregate (a `| count() > N` search), a set operation, a future
		// addition — can drop the window onto an all-time scan.
		out, _ := RewriteChildren(n, func(c Node) (Node, bool) {
			return t.walk(c, read), true
		})
		return out
	}
}

// raiseInRows conjoins rows into the condition of every throwIf predicate
// carries, in place: a row read over the trace window raises only when it
// also lies in the statement window. A partner side read over the trace
// window also reads traces the statement does not evaluate (no span of
// whose answer side lies in the statement window), and a raise must not fail
// the statement for them. The spanset guard loses nothing by it: every trace
// the statement evaluates has an answer-side row in the statement window,
// which carries the same raise. An evaluation error that only a partner span
// outside the statement window raises goes unreported (#4686).
func raiseInRows(predicate, rows Expr) {
	if rows == nil {
		return
	}
	InspectExpr(predicate, func(e Expr) bool {
		if call, ok := e.(*FuncCall); ok && call.Fn == FnThrowIf && len(call.Args) > 0 {
			call.Args[0] = &Binary{Op: OpAnd, Left: call.Args[0], Right: rows}
			return false
		}
		return true
	})
}

// perTrace is the read a per-trace subquery or a partner side under a node
// read as read takes: the trace window, unless the walk stamps recursive
// scans only.
func (t *traceWindower) perTrace(read traceRead) traceRead {
	if read == readScansOnly {
		return readScansOnly
	}
	return readTrace
}

// cohorts walks every trace-cohort subquery predicate carries as a per-trace
// subquery.
func (t *traceWindower) cohorts(predicate Expr, read traceRead) {
	for _, in := range CohortSubqueries(predicate) {
		in.Subquery = t.walk(in.Subquery, t.perTrace(read))
	}
}

// nanoWindow is `tsCol >= start AND tsCol <= end` over unix-nanosecond
// instants, a zero side omitted; nil when both are zero or tsCol is empty.
func nanoWindow(startNano, endNano int64, tsCol string) Expr {
	if tsCol == "" {
		return nil
	}
	var window Expr
	if startNano != 0 {
		window = nanoBound(OpGe, startNano, tsCol)
	}
	if endNano != 0 {
		window = conjoinScanPred(window, nanoBound(OpLe, endNano, tsCol))
	}
	return window
}

// nanoBound is `tsCol <op> fromUnixTimestamp64Nano(nano)`.
func nanoBound(op BinaryOp, nano int64, tsCol string) Expr {
	return &Binary{
		Op:    op,
		Left:  &ColumnRef{Name: tsCol},
		Right: &FuncCall{Fn: FnFromUnixNanos, Args: []Expr{&LitInt{V: nano}}},
	}
}

// PushLeafPredicateIntoCohort ANDs pred into the leaves of every trace-cohort
// subquery predicate carries, so a per-trace subquery — a spanset-aggregate
// operand's cohort, a trace-scoped intrinsic's membership test — is bounded by
// pred: a per-trace window, or the top-N gate the span rows it selects carry.
func PushLeafPredicateIntoCohort(predicate, pred Expr) {
	for _, in := range CohortSubqueries(predicate) {
		in.Subquery = PushLeafPredicate(in.Subquery, pred)
	}
}

// CohortSubqueries collects every InSubquery reachable from e — the per-trace
// membership test a spanset-aggregate operand or a trace-scoped intrinsic
// compared with a literal carries. The stamping walks recurse through the
// collected Subquery nodes because a Node behind an Expr slot is invisible to
// RewriteChildren by construction; InspectExpr is the maintained, exhaustive
// Expr walk, so a cohort nested under any future Expr shape is still found.
func CohortSubqueries(e Expr) []*InSubquery {
	var out []*InSubquery
	InspectExpr(e, func(x Expr) bool {
		if in, ok := x.(*InSubquery); ok && in.Subquery != nil {
			out = append(out, in)
		}
		return true
	})
	return out
}

// evaluatesTraces reports whether n, or a subquery behind one of its
// expressions, evaluates a trace against more than the rows it returns: a
// structural relation, a nested-set numbering or a spanset operation, each of
// which reads other spans of the trace than the ones it returns.
func evaluatesTraces(n Node) bool {
	found := false
	WalkDeep(n, func(x Node) bool {
		switch x.(type) {
		case *NestedSetAnnotate, *StructuralJoin, *SetOperation:
			found = true
		}
		return !found
	})
	return found
}
