package chplan

import (
	"slices"
	"time"
)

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
//
// Evaluated, set on a windowed search, is the question that decides which
// traces the statement evaluates: those whose extent overlaps the search
// window (TraceOverlap). A throwIf raise in a read wider than that window
// fires only for a row of such a trace (raiseForEvaluated). Nil, on a metrics
// statement, keeps a raise in a per-trace read to the rows inside Rows
// (raiseInRows).
//
// RowsKept says the statement around the plan keeps only the rows inside
// Rows, as a metrics RangeWindow does, so the plan may answer with others
// too. A node that evaluates a trace over the very rows it reads — a spanset
// `&&`, a per-trace aggregate — then reads them over Trace, where a windowed
// search reads its answer rows over Rows whatever node holds them.
type TraceWindow struct {
	RowsStartNano, RowsEndNano   int64
	TraceStartNano, TraceEndNano int64
	TimestampColumn              string
	Evaluated                    *TraceOverlap
	RowsKept                     bool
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
// window. A structural relation or a nested-set numbering read there, a
// recursive relation the statement answers from and a numbering of a
// relation's rows start their walks only in the traces the statement can
// answer with (StructuralJoin.AnswerTraces, answerTraces).
//
// A throwIf raise in a Filter of a read wider than the statement window fires
// only for a row of a trace the statement evaluates: with w.Evaluated set, a
// trace that overlaps the search window (raiseForEvaluated), in a per-trace
// read, a partner side, or answer rows read over a wider window than the
// search window; without it, a row in a per-trace read that also lies in the
// Rows window (raiseInRows). A SearchTraceLimit already carries its windows,
// folded onto its plain-search leaves by the search lowering, so only its
// recursive spans scans are stamped, and the raises of its drain and
// complement, read over the trace window, are scoped.
func WindowTraceEvaluation(n Node, w TraceWindow) Node {
	t := &traceWindower{
		rows:   nanoWindow(w.RowsStartNano, w.RowsEndNano, w.TimestampColumn),
		trace:  nanoWindow(w.TraceStartNano, w.TraceEndNano, w.TimestampColumn),
		window: &w,
	}
	if t.rows == nil && t.trace == nil {
		return n
	}
	// A raise fires for a row of any trace the statement evaluates, whether it
	// answers with that trace or not, so the walks of a plan that raises start
	// in every trace.
	t.confine = t.rows != nil && !t.rows.Equal(t.trace) && !carriesRaise(n)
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
	// readScansOnlyWide: readScansOnly over a SearchTraceLimit's drain or
	// complement, whose leaves read the trace window: their raises are
	// scoped too.
	readScansOnlyWide
)

// traceWindower is the walk WindowTraceEvaluation and PushLeafPredicate
// share. window is nil for PushLeafPredicate, which stamps no recursive
// spans scan. confine sets StructuralJoin.AnswerTraces.
type traceWindower struct {
	rows, trace Expr
	window      *TraceWindow
	confine     bool
}

func (t *traceWindower) walk(n Node, read traceRead) Node {
	if read == readAnswer && t.window != nil && t.window.RowsKept && evaluatesReadRows(n) {
		out := t.walk(n, readTrace)
		t.confineWalks(out, out)
		return out
	}
	leaf := t.rows
	if read == readTrace {
		leaf = t.trace
	}
	switch v := n.(type) {
	case nil:
		return nil
	case *Scan:
		if scansOnly(read) || leaf == nil {
			return v
		}
		return &Filter{Input: v, Predicate: leaf}
	case *Filter:
		// A spanset-aggregate operand or a trace-scoped intrinsic carries
		// its per-trace subquery in an InSubquery predicate, a Node that
		// RewriteChildren cannot see (in_subquery.go); left alone it scans
		// full retention behind an inert membership test.
		t.cohorts(v.Predicate, read)
		if _, ok := v.Input.(*Scan); ok {
			if !scansOnly(read) {
				v.Predicate = conjoinScanPred(v.Predicate, leaf)
			}
		} else {
			v.Input = t.walk(v.Input, read)
		}
		t.scopeRaises([]Expr{v.Predicate}, v.Input, read)
		t.confineCohorts(v.Predicate, v, read)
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
		t.confineCohorts(v.Predicate, &out, read)
		return &out
	case *SearchTraceLimit:
		if t.window == nil {
			return v
		}
		out := *v
		out.Input = t.walk(v.Input, t.drainRead(v))
		if v.Rank != nil {
			out.Rank = t.walk(v.Rank, readScansOnly)
		}
		if v.Complement != nil {
			out.Complement = t.walk(v.Complement, readScansOnlyWide)
		}
		return &out
	case *StructuralJoin:
		return t.walkRelation(v, read)
	case *NestedSetAnnotate:
		return t.walkNumbering(v, read)
	case *Aggregate:
		return t.walkAggregate(v, read)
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

// walkRelation windows a structural relation: its partner side per trace, its
// answer operand as read.
func (t *traceWindower) walkRelation(v *StructuralJoin, read traceRead) Node {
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
	if read == readAnswer {
		t.confineRelation(v)
	}
	return v
}

// walkNumbering windows a nested-set numbering and its recursive scans.
func (t *traceWindower) walkNumbering(v *NestedSetAnnotate, read traceRead) Node {
	if t.window != nil {
		v.ScanStartNano = t.window.TraceStartNano
		v.ScanEndNano = t.window.TraceEndNano
	}
	v.Input = t.walk(v.Input, read)
	// Without a relation beneath it a numbering's own scope is the traces
	// of the rows it numbers.
	if t.confine && read == readAnswer && v.TraceLimit == 0 && holds(v.Input, isRelation) {
		v.AnswerTraces = t.answerTraces(v.Input)
	}
	return v
}

// walkAggregate windows an aggregate and scopes the raises of its arguments.
func (t *traceWindower) walkAggregate(v *Aggregate, read traceRead) Node {
	out, _ := RewriteChildren(v, func(c Node) (Node, bool) {
		return t.walk(c, read), true
	})
	agg := out.(*Aggregate)
	if t.window != nil && t.window.Evaluated != nil {
		// A spanset aggregate's argument raises too (`avg(1 / span.n)`).
		exprs := make([]Expr, 0, len(agg.AggFuncs)+1)
		for _, af := range agg.AggFuncs {
			exprs = append(exprs, af.Args...)
		}
		if agg.Having != nil {
			exprs = append(exprs, agg.Having)
		}
		t.scopeRaises(exprs, agg.Input, read)
	}
	return agg
}

// evaluatesReadRows reports whether n evaluates a trace over the rows it
// reads as its input, so that leaving a row out of them can change what it
// answers with for another: any node but those that decide each row on its
// own, or against a relation they read separately. A `||` decides each row on
// its own, so it is one only when an operand is.
func evaluatesReadRows(n Node) bool {
	switch v := n.(type) {
	case nil, *Scan, *Filter, *Project, *TraceLookupFilter, *StructuralJoin, *NestedSetAnnotate:
		return false
	case *SetOperation:
		if v.Op != SetUnion {
			return true
		}
		// Operands read over one window render as one read of the spans
		// (the relational `||` and the spanset chain fold alike), so a `||`
		// that relates no spans keeps them on one window.
		return !holds(v, isRelation) || evaluatesReadRows(v.Left) || evaluatesReadRows(v.Right)
	default:
		return true
	}
}

// holds reports whether is is true of a node of n's row-flow tree.
func holds(n Node, is func(Node) bool) bool {
	found := false
	Walk(n, func(x Node) bool {
		found = found || is(x)
		return !found
	})
	return found
}

// isRelation reports whether n is a structural relation.
func isRelation(n Node) bool {
	_, relation := n.(*StructuralJoin)
	return relation
}

// readsTraces reports whether n reads the span trees of whole traces: a
// structural relation or a nested-set numbering.
func readsTraces(n Node) bool {
	_, numbering := n.(*NestedSetAnnotate)
	return numbering || isRelation(n)
}

// walksTraces reports whether n walks traces span by span from where a walk
// starts: a `>>` or `<<` relation, negated and union forms included, or a
// nested-set numbering. A direct relation climbs from the spans it pairs.
func walksTraces(n Node) bool {
	switch v := n.(type) {
	case *StructuralJoin:
		return v.Op.Positive() == StructuralDescendant || v.Op.Positive() == StructuralAncestor
	case *NestedSetAnnotate:
		return true
	}
	return false
}

// maxAnswerTraceOperands is the most operands answerTraces reads the
// predicates of. Every walk of a statement writes them out, so past this many
// it reads the traces with any span in the statement window instead, which
// holds theirs.
const maxAnswerTraceOperands = 4

// confineRelation confines the walks of the answer-side relation v, and of
// every relation and numbering v's partner side holds, to v's answer traces. A direct
// relation climbs from the spans it pairs, so one over plain operands has no
// walk to confine.
func (t *traceWindower) confineRelation(v *StructuralJoin) {
	if !t.confine {
		return
	}
	partnerWalks := holds(v.Left, readsTraces) || v.Op.IsUnion() && holds(v.Right, readsTraces)
	recursive := walksTraces(v)
	if !partnerWalks && !recursive {
		return
	}
	traces := t.answerTraces(v)
	if traces == nil {
		return
	}
	stampAnswerTraces(v.Left, traces)
	if v.Op.IsUnion() {
		stampAnswerTraces(v.Right, traces)
	}
	if recursive {
		v.AnswerTraces = traces
		// The prefilter keeps the walk to the answer side's traces too.
		v.CandidatePrefilter = false
	}
}

// confineWalks confines the walks of every relation and numbering in n to the
// answer traces of answer.
func (t *traceWindower) confineWalks(n, answer Node) {
	if !t.confine || !holds(n, readsTraces) {
		return
	}
	if traces := t.answerTraces(answer); traces != nil {
		stampAnswerTraces(n, traces)
	}
}

// confineCohorts confines the walks of every relation and numbering the
// trace-cohort subqueries of predicate hold, a predicate of the answer-side node n, to n's
// answer traces.
func (t *traceWindower) confineCohorts(predicate Expr, n Node, read traceRead) {
	if read != readAnswer {
		return
	}
	for _, in := range CohortSubqueries(predicate) {
		t.confineWalks(in.Subquery, n)
	}
}

// stampAnswerTraces sets AnswerTraces on every relation and numbering in n's
// row-flow tree.
func stampAnswerTraces(n Node, traces Expr) {
	Walk(n, func(x Node) bool {
		switch v := x.(type) {
		case *StructuralJoin:
			v.AnswerTraces = traces
			v.CandidatePrefilter = false
		case *NestedSetAnnotate:
			v.AnswerTraces = traces
		}
		return true
	})
}

// answerTraces is the membership test `TraceId IN (...)` of a superset of
// the traces n, whose operands are windowed already, answers with a row
// inside the Rows window for. Each such row is a span of one of the operands
// n answers from (answerOperands), so its trace is one of those with a span
// inside the window that such an operand matches:
//
//	TraceId IN (SELECT TraceId FROM <spans> WHERE <operand> AND <Rows>) [OR ...]
//
// Leaving every other trace out of n's walks changes no answer: each node of
// n evaluates a trace over that trace's spans alone. Nil when n's rows are
// not known to be operand spans.
func (t *traceWindower) answerTraces(n Node) Expr {
	var operands []*Filter
	traceID, ok := t.answerOperands(n, &operands)
	if !ok || traceID == "" || len(operands) == 0 {
		return nil
	}
	if len(operands) > maxAnswerTraceOperands {
		operands = []*Filter{{Input: operands[0].Input}}
	}
	var in Expr
	for _, operand := range operands {
		traces := &InSubquery{Left: &ColumnRef{Name: traceID}, Subquery: &Project{
			Input:       &Filter{Input: CloneNode(operand.Input), Predicate: conjoinScanPred(t.operandPredicate(operand.Predicate), t.rows)},
			Projections: []Projection{{Expr: &ColumnRef{Name: traceID}}},
		}}
		if in == nil {
			in = traces
			continue
		}
		in = &Binary{Op: OpOr, Left: in, Right: traces}
	}
	return in
}

// answerOperands appends the spanset filters over a Scan whose spans n
// answers with to operands, and returns the trace id column of the relations
// in between. ok is false when a node n answers through may hand on a row
// that is no span of its input.
func (t *traceWindower) answerOperands(n Node, operands *[]*Filter) (traceID string, ok bool) {
	switch v := n.(type) {
	case *Filter:
		if _, leaf := v.Input.(*Scan); leaf {
			if !slices.ContainsFunc(*operands, func(o *Filter) bool { return o.Equal(v) }) {
				*operands = append(*operands, v)
			}
			return "", true
		}
		return t.answerOperands(v.Input, operands)
	case *Project:
		if !v.passesColumn(t.window.TimestampColumn) && !t.rows.Equal(t.trace) {
			return "", false
		}
		return t.answerOperands(v.Input, operands)
	case *Aggregate:
		// A folded row lies at no span's instant, so whether it is inside the
		// Rows window does not follow from its spans, unless every span the
		// statement reads of a trace is.
		if !t.rows.Equal(t.trace) {
			return "", false
		}
		return t.answerOperands(v.Input, operands)
	case *TraceLookupFilter:
		return t.answerOperands(v.Input, operands)
	case *NestedSetAnnotate:
		return t.answerOperands(v.Input, operands)
	case *StructuralJoin:
		if !v.Op.IsUnion() {
			_, ok := t.answerOperands(v.Right, operands)
			return v.TraceIDColumn, ok
		}
		_, left := t.answerOperands(v.Left, operands)
		_, right := t.answerOperands(v.Right, operands)
		return v.TraceIDColumn, left && right
	case *SetOperation:
		_, left := t.answerOperands(v.Left, operands)
		_, right := t.answerOperands(v.Right, operands)
		return v.TraceIDColumn, left && right
	default:
		return "", false
	}
}

// operandPredicate is the conjuncts of a windowed operand's predicate pred
// that match its spans one by one. It leaves out the operand's window, for
// which answerTraces writes the Rows window, and the conjuncts that carry a
// per-trace subquery: without them it matches more spans, in one read rather
// than several.
func (t *traceWindower) operandPredicate(pred Expr) Expr {
	if pred == nil || pred.Equal(t.rows) || pred.Equal(t.trace) {
		return nil
	}
	if and, ok := pred.(*Binary); ok && and.Op == OpAnd {
		return conjoinScanPred(t.operandPredicate(and.Left), t.operandPredicate(and.Right))
	}
	if len(CohortSubqueries(pred)) > 0 {
		return nil
	}
	return CloneExpr(pred)
}

// carriesRaise reports whether an expression of n, or of a subquery behind
// one, calls throwIf.
func carriesRaise(n Node) bool {
	raises := false
	WalkDeep(n, func(x Node) bool {
		nodeExprs(x, func(e Expr) {
			InspectExpr(e, func(sub Expr) bool {
				_, call := throwIfCall(sub)
				raises = raises || call
				return !raises
			})
		})
		return !raises
	})
	return raises
}

// drainRead is the read a SearchTraceLimit's Input takes: one read over a
// wider window than the search window — a drain beside its Rank, or the
// input of a drain lowering — has its raises scoped; one read inside it not.
func (t *traceWindower) drainRead(v *SearchTraceLimit) traceRead {
	ev := t.window.Evaluated
	if v.Rank != nil || (ev != nil && !t.window.rowsInside(ev)) {
		return readScansOnlyWide
	}
	return readScansOnly
}

// scansOnly reports whether read stamps a SearchTraceLimit's subtree, whose
// leaves already carry their windows.
func scansOnly(read traceRead) bool {
	return read == readScansOnly || read == readScansOnlyWide
}

// scopeRaises scopes the throwIf raises of exprs — a Filter's predicate, an
// Aggregate's arguments — evaluated over the rows of input, read as read, to the traces
// the statement evaluates. With a search's Evaluated question, every read
// wider than the search window is scoped (raiseForEvaluated): a per-trace
// read, a partner side, and answer rows read over a wider window. Answer rows
// read inside the search window belong to traces that overlap it, so their
// raises stand. Without one, a per-trace read raises for its rows inside the
// Rows window (raiseInRows).
func (t *traceWindower) scopeRaises(exprs []Expr, input Node, read traceRead) {
	if t.window == nil {
		return
	}
	ev := t.window.Evaluated
	if ev == nil {
		if read == readTrace {
			for _, e := range exprs {
				raiseInRows(e, t.rows)
			}
		}
		return
	}
	switch read {
	case readScansOnly:
		return
	case readAnswer:
		if t.window.rowsInside(ev) {
			return
		}
	}
	for _, e := range exprs {
		raiseForEvaluated(e, input, *ev)
	}
}

// rowsInside reports whether w's Rows window lies inside ev's window: answer
// rows read there belong to traces that overlap it.
func (w *TraceWindow) rowsInside(ev *TraceOverlap) bool {
	inside := func(rowsBound, windowBound int64, after bool) bool {
		if windowBound == 0 {
			return true
		}
		if rowsBound == 0 {
			return false
		}
		if after {
			return rowsBound >= windowBound
		}
		return rowsBound <= windowBound
	}
	return inside(w.RowsStartNano, ev.WindowStartNano, true) && inside(w.RowsEndNano, ev.WindowEndNano, false)
}

// raiseForEvaluated rewrites, in place, the condition cond of every throwIf
// predicate, evaluated over the rows of input, carries to
//
//	cond AND (<Timestamp inside the search window> OR TraceId IN <ev.Of(raisers)>)
//
// where raisers are input's rows over the trace window, outside the search
// window, for which cond holds. A row of a trace the search evaluates then
// raises as reference Tempo raises, evaluating every span of each trace that
// overlaps the window (engine.go's second pass over each trace
// createTraceIterator fetches), and a row of a trace that does not overlap
// it, which a read over the trace window also reads, does not. A row inside
// the search window belongs to an overlapping trace, so it needs no lookup,
// and the overlap test reads the extents of the raisers' traces alone: none,
// when no row outside the window raises, though the raisers' own read scans
// input over the trace window each time. The raisers read cond with its own
// raises disarmed, so reading them raises nothing.
//
// A throwIf inside a lambda — a long arithmetic expression computed in
// regions, each a lambda over the values it reads — tests the lambda's
// parameters, which neither a raisers read nor a membership test can read
// outside it: it raises for a row inside the search window alone.
func raiseForEvaluated(predicate Expr, input Node, ev TraceOverlap) {
	inWindow := ev.InWindow()
	if inWindow == nil {
		return
	}
	readWindow := nanoWindow(ev.TraceStartNano, ev.TraceEndNano, ev.TimestampColumn)
	inLambda := map[*FuncCall]bool{}
	InspectExpr(predicate, func(e Expr) bool {
		if l, ok := e.(*Lambda); ok {
			InspectExpr(l.Body, func(x Expr) bool {
				if call, ok := throwIfCall(x); ok {
					inLambda[call] = true
				}
				return true
			})
		}
		return true
	})
	InspectExpr(predicate, func(e Expr) bool {
		call, ok := throwIfCall(e)
		if !ok {
			return true
		}
		cond := call.Args[0]
		if inLambda[call] {
			call.Args[0] = &Binary{Op: OpAnd, Left: cond, Right: CloneExpr(inWindow)}
			return false
		}
		raises := CloneExpr(cond)
		disarmRaises(raises)
		raisers := &Filter{
			Input: CloneNode(input),
			Predicate: conjoinScanPred(
				conjoinScanPred(raises, &FuncCall{Fn: FnNot, Args: []Expr{CloneExpr(inWindow)}}),
				CloneExpr(readWindow),
			),
		}
		call.Args[0] = &Binary{Op: OpAnd, Left: cond, Right: &Binary{
			Op:    OpOr,
			Left:  CloneExpr(inWindow),
			Right: ev.Of(raisers, ev.TraceIDColumn),
		}}
		return false
	})
}

// throwIfCall returns e as a throwIf call with a condition.
func throwIfCall(e Expr) (*FuncCall, bool) {
	call, ok := e.(*FuncCall)
	return call, ok && call.Fn == FnThrowIf && len(call.Args) > 0
}

// disarmRaises sets the condition of every throwIf e carries to false, in
// place: each still answers the 0 it answers when it does not raise.
func disarmRaises(e Expr) {
	InspectExpr(e, func(x Expr) bool {
		if call, ok := throwIfCall(x); ok {
			call.Args[0] = &LitBool{V: false}
			return false
		}
		return true
	})
}

// raiseInRows conjoins rows into the condition of every throwIf predicate
// carries, in place: a row read over the trace window raises only when it
// also lies in the statement window. A metrics statement scopes the raises
// of a per-trace read so: the rows it counts are those in its window.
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
	if scansOnly(read) {
		return readScansOnlyWide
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
