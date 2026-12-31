package chplan

import (
	"testing"
	"time"
)

// traceWindowTestInner is a metrics inner carrying a recursive spans scan at
// the top level (a structural closure whose partner side is a nested-set
// numbering) and one inside a per-trace subquery (a spanset-aggregate
// operand's cohort holding its own structural relation).
func traceWindowTestInner() *Filter {
	return &Filter{
		Input: &StructuralJoin{
			Left:  &NestedSetAnnotate{Input: perTraceTestScan()},
			Right: perTraceTestScan(),
			Op:    StructuralDescendant,
		},
		Predicate: &InSubquery{
			Left: &ColumnRef{Name: "TraceId"},
			Subquery: &Aggregate{
				Input:   &StructuralJoin{Left: perTraceTestScan(), Right: perTraceTestScan(), Op: StructuralChild},
				GroupBy: []Expr{&ColumnRef{Name: "TraceId"}},
			},
		},
	}
}

// traceWindowTestRangeWindow is a RangeWindow whose Offset, Range and Step all
// differ, so a window that dropped any of them, or read Step for Range, lands
// on a different bound.
func traceWindowTestRangeWindow() *RangeWindow {
	start := time.Date(2026, 5, 12, 10, 0, 0, 0, time.UTC)
	return &RangeWindow{
		Range: 5 * time.Minute, Step: time.Minute, Offset: 2 * time.Minute,
		Start: start, End: start.Add(time.Hour), TimestampColumn: "Timestamp",
	}
}

// leafWindow returns the predicate the Filter n reads its Scan through, or
// nil when n is a bare Scan; it fails on any other node.
func leafWindow(t *testing.T, what string, n Node) Expr {
	t.Helper()
	switch v := n.(type) {
	case *Scan:
		return nil
	case *Filter:
		if _, ok := v.Input.(*Scan); ok {
			return v.Predicate
		}
	}
	t.Fatalf("%s is %T, want a Scan or a Filter over one", what, n)
	return nil
}

// TestWindowMetricsInnerRecursiveScans drives windowMetricsInner through each
// arm of its guard for an inner that carries a recursive spans scan. With a
// request window, every recursive scan — the structural relation's root walk
// and closure, the nested-set numbering walk, a recursive scan inside a
// per-trace subquery — reads the RangeWindow's input span
// (Start - Offset - Range, End - Offset] widened by the lookback on both
// sides, inclusive bounds, so the lower one moves one nanosecond later. The
// relation's partner side reads that widened span too, and its answer side,
// whose spans the metric counts, the input span itself: reference Tempo
// time-checks only the spans the metric counts. Every other arm returns inner itself, and inner is never
// modified.
func TestWindowMetricsInnerRecursiveScans(t *testing.T) {
	t.Parallel()
	const lookback = perTraceTestLookback
	const tsCol = "Timestamp"

	t.Run("stamps", func(t *testing.T) {
		t.Parallel()
		rw := traceWindowTestRangeWindow()
		inner := traceWindowTestInner()
		before := CloneNode(inner)
		out, changed := windowMetricsInner(rw, inner, tsCol, lookback)
		if !inner.Equal(before) {
			t.Fatal("windowMetricsInner modified inner")
		}
		got, ok := out.(*Filter)
		if !changed || !ok || got == inner {
			t.Fatalf("returned %T (changed %v, same node: %v), want a stamped copy of the Filter", out, changed, out == Node(inner))
		}

		lower := rw.Start.Add(-rw.Offset).Add(-rw.Range)
		upper := rw.End.Add(-rw.Offset)
		wantStart := lower.Add(-lookback).UnixNano() + 1
		wantEnd := upper.Add(lookback).UnixNano()
		trace := &Binary{
			Op:    OpAnd,
			Left:  TimestampBound(OpGe, time.Unix(0, wantStart), tsCol),
			Right: TimestampBound(OpLe, time.Unix(0, wantEnd), tsCol),
		}

		rows := &Binary{
			Op:    OpAnd,
			Left:  TimestampBound(OpGe, lower.Add(time.Nanosecond), tsCol),
			Right: TimestampBound(OpLe, upper, tsCol),
		}

		join, ok := got.Input.(*StructuralJoin)
		if !ok {
			t.Fatalf("top-level input is %T, want *StructuralJoin", got.Input)
		}
		if join.WindowStartNano != wantStart || join.WindowEndNano != wantEnd || join.TimestampColumn != tsCol {
			t.Errorf("top-level StructuralJoin window = [%d, %d] over %q, want [%d, %d] over %q",
				join.WindowStartNano, join.WindowEndNano, join.TimestampColumn, wantStart, wantEnd, tsCol)
		}
		if join.RowsStartNano != 0 || join.RowsEndNano != 0 {
			t.Errorf("positive StructuralJoin rows window = [%d, %d], want unset", join.RowsStartNano, join.RowsEndNano)
		}
		if w := leafWindow(t, "answer side", join.Right); w == nil || !w.Equal(rows) {
			t.Errorf("answer side reads %v, want the input span %v", w, rows)
		}
		numbering, ok := join.Left.(*NestedSetAnnotate)
		if !ok {
			t.Fatalf("join left is %T, want *NestedSetAnnotate", join.Left)
		}
		if numbering.ScanStartNano != wantStart || numbering.ScanEndNano != wantEnd {
			t.Errorf("partner NestedSetAnnotate walk = [%d, %d], want [%d, %d]",
				numbering.ScanStartNano, numbering.ScanEndNano, wantStart, wantEnd)
		}
		if w := leafWindow(t, "partner side", numbering.Input); w == nil || !w.Equal(trace) {
			t.Errorf("partner side reads %v, want the widened span %v", w, trace)
		}

		cohorts := CohortSubqueries(got.Predicate)
		if len(cohorts) != 1 {
			t.Fatalf("%d cohort subqueries, want 1", len(cohorts))
		}
		agg, ok := cohorts[0].Subquery.(*Aggregate)
		if !ok {
			t.Fatalf("cohort subquery is %T, want *Aggregate", cohorts[0].Subquery)
		}
		cohortJoin, ok := agg.Input.(*StructuralJoin)
		if !ok {
			t.Fatalf("cohort input is %T, want *StructuralJoin", agg.Input)
		}
		if cohortJoin.WindowStartNano != wantStart || cohortJoin.WindowEndNano != wantEnd {
			t.Errorf("per-trace StructuralJoin window = [%d, %d], want [%d, %d]",
				cohortJoin.WindowStartNano, cohortJoin.WindowEndNano, wantStart, wantEnd)
		}
		for side, n := range map[string]Node{"left": cohortJoin.Left, "right": cohortJoin.Right} {
			if w := leafWindow(t, "per-trace "+side, n); w == nil || !w.Equal(trace) {
				t.Errorf("per-trace StructuralJoin %s side reads %v, want the widened span %v", side, w, trace)
			}
		}
	})

	// A span outside the input span raises too, so an inner that raises reads
	// the widened span on its answer side as well, and walks every trace.
	t.Run("raise_reads_the_widened_span", func(t *testing.T) {
		t.Parallel()
		rw := traceWindowTestRangeWindow()
		raising := spansNamed("b")
		raising.Predicate = conjoinScanPred(raising.Predicate, &FuncCall{Fn: FnThrowIf, Args: []Expr{&LitBool{V: true}, &LitString{V: "no"}}})
		inner := &StructuralJoin{Left: spansNamed("a"), Right: raising, Op: StructuralDescendant, TraceIDColumn: "TraceId"}
		lower := rw.Start.Add(-rw.Offset).Add(-rw.Range).Add(-lookback).UnixNano() + 1
		upper := rw.End.Add(-rw.Offset).Add(lookback).UnixNano()
		want := conjoinScanPred(CloneExpr(raising.Predicate), nanoWindow(lower, upper, tsCol))

		out, _ := windowMetricsInner(rw, inner, tsCol, lookback)
		got, ok := out.(*StructuralJoin)
		if !ok {
			t.Fatalf("returned %T, want *StructuralJoin", out)
		}
		if w := leafWindow(t, "answer side", got.Right); w == nil || !w.Equal(want) {
			t.Errorf("answer side reads %v, want %v", w, want)
		}
		if got.AnswerTraces != nil {
			t.Errorf("walks start in %v, want in every trace", got.AnswerTraces)
		}
	})

	t.Run("zero_range_reads_step", func(t *testing.T) {
		t.Parallel()
		rw := traceWindowTestRangeWindow()
		rw.Range = 0
		join := &StructuralJoin{Left: perTraceTestScan(), Right: perTraceTestScan(), Op: StructuralChild}
		out, _ := windowMetricsInner(rw, join, tsCol, lookback)
		got, ok := out.(*StructuralJoin)
		if !ok || got == join {
			t.Fatalf("returned %T (same node: %v), want a stamped copy", out, out == Node(join))
		}
		wantStart := rw.Start.Add(-rw.Offset).Add(-rw.Step).Add(-lookback).UnixNano() + 1
		if got.WindowStartNano != wantStart {
			t.Errorf("WindowStartNano = %d, want %d", got.WindowStartNano, wantStart)
		}
	})

	// Each case returns inner itself, untouched.
	noWindow := traceWindowTestRangeWindow()
	noWindow.Start = time.Time{}
	noEnd := traceWindowTestRangeWindow()
	noEnd.End = time.Time{}
	identity := []struct {
		name  string
		rw    *RangeWindow
		inner Node
		tsCol string
	}{
		{"no_request_window", noWindow, traceWindowTestInner(), tsCol},
		{"no_request_end", noEnd, traceWindowTestInner(), tsCol},
		{"nil_window", nil, traceWindowTestInner(), tsCol},
		{"nil_inner", traceWindowTestRangeWindow(), nil, tsCol},
		{"no_timestamp_column", traceWindowTestRangeWindow(), traceWindowTestInner(), ""},
	}
	for _, tc := range identity {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var before Node
			if tc.inner != nil {
				before = CloneNode(tc.inner)
			}
			got, changed := windowMetricsInner(tc.rw, tc.inner, tc.tsCol, lookback)
			if got != tc.inner || changed {
				t.Fatalf("returned %T (changed %v), want inner itself", got, changed)
			}
			if tc.inner != nil && !tc.inner.Equal(before) {
				t.Fatal("windowMetricsInner modified inner")
			}
		})
	}

	// An inner with no recursive scan is WindowPerTraceSubqueries' alone.
	t.Run("no_recursive_scan", func(t *testing.T) {
		t.Parallel()
		rw := traceWindowTestRangeWindow()
		inner := &Filter{Input: perTraceTestScan(), Predicate: perTraceTestCohort()}
		got, _ := windowMetricsInner(rw, inner, tsCol, lookback)
		want := WindowPerTraceSubqueries(inner, RangeWindowInputBound(rw, tsCol), PerTraceWindowBound(rw, tsCol, lookback))
		if !got.Equal(want) {
			t.Fatalf("windowMetricsInner = %#v, want WindowPerTraceSubqueries' %#v", got, want)
		}
	})
}

// traceWindowTest is the TraceWindow the WindowTraceEvaluation tests apply.
var traceWindowTest = TraceWindow{
	RowsStartNano: 1000, RowsEndNano: 2000,
	TraceStartNano: 500, TraceEndNano: 2500,
	TimestampColumn: "Timestamp",
}

// TestWindowTraceEvaluationRelations pins, for each kind of structural
// relation, which side reads the rows window and which the trace window: the
// answer side of a positive or negated relation reads the rows, its partner
// (Left) the trace window; both sides of a union relation are partners, and
// the union keeps its output inside the rows window. Every relation's
// recursive scans read the trace window.
func TestWindowTraceEvaluationRelations(t *testing.T) {
	t.Parallel()
	w := traceWindowTest
	rows := nanoWindow(w.RowsStartNano, w.RowsEndNano, w.TimestampColumn)
	trace := nanoWindow(w.TraceStartNano, w.TraceEndNano, w.TimestampColumn)
	for _, op := range []StructuralOp{
		StructuralChild, StructuralDescendant, StructuralSibling,
		StructuralNotChild, StructuralNotDescendant, StructuralNotSibling,
		StructuralUnionChild, StructuralUnionDescendant, StructuralUnionSibling,
	} {
		t.Run(string(op), func(t *testing.T) {
			t.Parallel()
			join := &StructuralJoin{Left: perTraceTestScan(), Right: perTraceTestScan(), Op: op}
			got, ok := WindowTraceEvaluation(join, w).(*StructuralJoin)
			if !ok {
				t.Fatalf("WindowTraceEvaluation returned %T", got)
			}
			if got.WindowStartNano != w.TraceStartNano || got.WindowEndNano != w.TraceEndNano || got.TimestampColumn != w.TimestampColumn {
				t.Errorf("recursive scans read [%d, %d] over %q, want the trace window", got.WindowStartNano, got.WindowEndNano, got.TimestampColumn)
			}
			wantRight, wantRowsStart, wantRowsEnd := rows, int64(0), int64(0)
			if op.IsUnion() {
				wantRight, wantRowsStart, wantRowsEnd = trace, w.RowsStartNano, w.RowsEndNano
			}
			if got.RowsStartNano != wantRowsStart || got.RowsEndNano != wantRowsEnd {
				t.Errorf("rows window = [%d, %d], want [%d, %d]", got.RowsStartNano, got.RowsEndNano, wantRowsStart, wantRowsEnd)
			}
			if l := leafWindow(t, "left", got.Left); l == nil || !l.Equal(trace) {
				t.Errorf("left side reads %v, want the trace window", l)
			}
			if r := leafWindow(t, "right", got.Right); r == nil || !r.Equal(wantRight) {
				t.Errorf("right side reads %v, want %v", r, wantRight)
			}
		})
	}
}

// TestWindowTraceEvaluationNesting pins that a partner side is read whole: a
// relation nested inside a partner side reads the trace window on both of
// its sides and keeps no rows window of its own, while a relation on the
// answer side splits its sides again.
func TestWindowTraceEvaluationNesting(t *testing.T) {
	t.Parallel()
	w := traceWindowTest
	rows := nanoWindow(w.RowsStartNano, w.RowsEndNano, w.TimestampColumn)
	trace := nanoWindow(w.TraceStartNano, w.TraceEndNano, w.TimestampColumn)
	partnerUnion := &StructuralJoin{Left: perTraceTestScan(), Right: perTraceTestScan(), Op: StructuralUnionDescendant}
	answerJoin := &StructuralJoin{Left: perTraceTestScan(), Right: perTraceTestScan(), Op: StructuralChild}
	root := &StructuralJoin{Left: partnerUnion, Right: answerJoin, Op: StructuralDescendant}
	WindowTraceEvaluation(root, w)
	if partnerUnion.RowsStartNano != 0 || partnerUnion.RowsEndNano != 0 {
		t.Errorf("a union inside a partner side keeps rows [%d, %d], want none", partnerUnion.RowsStartNano, partnerUnion.RowsEndNano)
	}
	for name, n := range map[string]Node{
		"partner union left": partnerUnion.Left, "partner union right": partnerUnion.Right, "answer join left": answerJoin.Left,
	} {
		if got := leafWindow(t, name, n); got == nil || !got.Equal(trace) {
			t.Errorf("%s reads %v, want the trace window", name, got)
		}
	}
	if got := leafWindow(t, "answer join right", answerJoin.Right); got == nil || !got.Equal(rows) {
		t.Errorf("answer join right reads %v, want the rows window", got)
	}
}

// TestWindowTraceEvaluationSearchTraceLimit pins that a SearchTraceLimit,
// whose plain-search leaves the search lowering already windowed, keeps its
// leaves and has only the recursive scans inside its cohorts stamped.
func TestWindowTraceEvaluationSearchTraceLimit(t *testing.T) {
	t.Parallel()
	w := traceWindowTest
	closure := &StructuralJoin{Left: perTraceTestScan(), Right: perTraceTestScan(), Op: StructuralDescendant}
	source := &Filter{
		Input:     perTraceTestScan(),
		Predicate: &InSubquery{Left: &ColumnRef{Name: "TraceId"}, Subquery: &Aggregate{Input: closure, GroupBy: []Expr{&ColumnRef{Name: "TraceId"}}}},
	}
	cohort := source.Predicate
	out, ok := WindowTraceEvaluation(&SearchTraceLimit{Input: source, TraceLimit: 1}, w).(*SearchTraceLimit)
	if !ok {
		t.Fatalf("WindowTraceEvaluation returned %T", out)
	}
	if closure.WindowStartNano != w.TraceStartNano || closure.WindowEndNano != w.TraceEndNano {
		t.Errorf("cohort closure reads [%d, %d], want the trace window", closure.WindowStartNano, closure.WindowEndNano)
	}
	if _, isScan := closure.Left.(*Scan); !isScan {
		t.Errorf("cohort closure left is %T, want its Scan untouched", closure.Left)
	}
	if out.Input != Node(source) || source.Predicate != cohort {
		t.Error("the SearchTraceLimit's plain source took a window")
	}
}

// TestPushLeafPredicateStampsNoScan pins that PushLeafPredicate, which shares
// WindowTraceEvaluation's walk, conjoins its predicate into every leaf of
// both sides of a relation and leaves its recursive scans unwindowed.
func TestPushLeafPredicateStampsNoScan(t *testing.T) {
	t.Parallel()
	pred := &LitBool{V: true}
	join := &StructuralJoin{Left: &NestedSetAnnotate{Input: perTraceTestScan()}, Right: perTraceTestScan(), Op: StructuralUnionDescendant}
	PushLeafPredicate(join, pred)
	if join.WindowStartNano != 0 || join.WindowEndNano != 0 || join.RowsStartNano != 0 || join.TimestampColumn != "" {
		t.Errorf("PushLeafPredicate stamped the relation: %+v", join)
	}
	numbering := join.Left.(*NestedSetAnnotate)
	if numbering.ScanStartNano != 0 || numbering.ScanEndNano != 0 {
		t.Errorf("PushLeafPredicate stamped the numbering walk: [%d, %d]", numbering.ScanStartNano, numbering.ScanEndNano)
	}
	for name, n := range map[string]Node{"left": numbering.Input, "right": join.Right} {
		if got := leafWindow(t, name, n); got != Expr(pred) {
			t.Errorf("%s reads %v, want pred", name, got)
		}
	}
}

// TestWindowTraceEvaluationZeroWindow pins that a TraceWindow with neither
// window set, or no timestamp column, returns n itself.
func TestWindowTraceEvaluationZeroWindow(t *testing.T) {
	t.Parallel()
	for name, w := range map[string]TraceWindow{
		"zero":         {TimestampColumn: "Timestamp"},
		"no_ts_column": {RowsStartNano: 1, RowsEndNano: 2, TraceStartNano: 1, TraceEndNano: 2},
	} {
		join := &StructuralJoin{Left: perTraceTestScan(), Right: perTraceTestScan(), Op: StructuralChild}
		before := CloneNode(join)
		if got := WindowTraceEvaluation(join, w); got != Node(join) || !join.Equal(before) {
			t.Errorf("%s: WindowTraceEvaluation changed n", name)
		}
	}
}

// spansNamed is a spanset filter on the span name over the spans table.
func spansNamed(name string) *Filter {
	return &Filter{Input: perTraceTestScan(), Predicate: &Binary{Op: OpEq, Left: &ColumnRef{Name: "SpanName"}, Right: &LitString{V: name}}}
}

// answerTracesTest is the AnswerTraces of a relation answering from the spans
// each of names names, over traceWindowTest.
func answerTracesTest(names ...string) Expr {
	w := traceWindowTest
	var in Expr
	for _, name := range names {
		operand := spansNamed(name)
		operand.Predicate = conjoinScanPred(operand.Predicate, nanoWindow(w.RowsStartNano, w.RowsEndNano, w.TimestampColumn))
		traces := &InSubquery{Left: &ColumnRef{Name: "TraceId"}, Subquery: &Project{
			Input: operand, Projections: []Projection{{Expr: &ColumnRef{Name: "TraceId"}}},
		}}
		if in == nil {
			in = traces
			continue
		}
		in = &Binary{Op: OpOr, Left: in, Right: traces}
	}
	return in
}

// TestWindowTraceEvaluationAnswerTraces pins the traces each relation's walks
// are confined to: those with a span, inside the rows window, of an operand
// the statement answers from. That operand is the right one of a positive or
// negated relation and either of a union's; a relation on a partner side
// takes the traces of the relation it is a partner of; and a direct relation
// over plain operands, which walks from its pairs, takes none. A nested-set
// numbering takes them alike, and none over plain operands, whose own traces
// it numbers. The answer
// traces read the rows window however the operand they come from is read.
func TestWindowTraceEvaluationAnswerTraces(t *testing.T) {
	t.Parallel()
	rel := func(l Node, op StructuralOp, r Node) *StructuralJoin {
		return &StructuralJoin{Left: l, Right: r, Op: op, TraceIDColumn: "TraceId", CandidatePrefilter: op == StructuralDescendant}
	}
	and := func(l, r Node) Node {
		return &SetOperation{Left: l, Right: r, Op: SetIntersect, TraceIDColumn: "TraceId"}
	}
	or := func(l, r Node) Node { return &SetOperation{Left: l, Right: r, Op: SetUnion, TraceIDColumn: "TraceId"} }
	count := func(n Node) Node { return &Aggregate{Input: n, GroupBy: []Expr{&ColumnRef{Name: "TraceId"}}} }
	raising := func(name string) Node {
		f := spansNamed(name)
		f.Predicate = conjoinScanPred(f.Predicate, &FuncCall{Fn: FnThrowIf, Args: []Expr{&LitBool{V: true}, &LitString{V: "no"}}})
		return f
	}
	numbered := func(n Node) Node { return &NestedSetAnnotate{Input: n, TraceIDColumn: "TraceId"} }
	a, b, c := func() Node { return spansNamed("a") }, func() Node { return spansNamed("b") }, func() Node { return spansNamed("c") }
	for _, tc := range []struct {
		name string
		plan Node
		// want is the AnswerTraces of each relation and each numbering, in
		// pre-order.
		want []Expr
	}{
		{"descendant", rel(a(), StructuralDescendant, b()), []Expr{answerTracesTest("b")}},
		{"ancestor", rel(a(), StructuralAncestor, b()), []Expr{answerTracesTest("b")}},
		{"negated", rel(a(), StructuralNotDescendant, b()), []Expr{answerTracesTest("b")}},
		{"union", rel(a(), StructuralUnionAncestor, b()), []Expr{answerTracesTest("a", "b")}},
		{"direct", rel(a(), StructuralChild, b()), []Expr{nil}},
		{"direct_over_walk", rel(rel(a(), StructuralDescendant, b()), StructuralChild, c()), []Expr{nil, answerTracesTest("c")}},
		{"chain", rel(rel(a(), StructuralDescendant, b()), StructuralDescendant, c()), []Expr{answerTracesTest("c"), answerTracesTest("c")}},
		{"answer_nested", rel(a(), StructuralDescendant, rel(b(), StructuralNotAncestor, c())), []Expr{answerTracesTest("c"), answerTracesTest("c")}},
		{"or", or(rel(a(), StructuralDescendant, b()), rel(b(), StructuralAncestor, c())), []Expr{answerTracesTest("b"), answerTracesTest("c")}},
		{"and", and(rel(a(), StructuralDescendant, b()), c()), []Expr{answerTracesTest("b", "c")}},
		{"same_operand_twice", rel(a(), StructuralUnionDescendant, a()), []Expr{answerTracesTest("a")}},
		{"numbered_relation", numbered(rel(a(), StructuralDescendant, b())), []Expr{answerTracesTest("b"), answerTracesTest("b")}},
		{"numbered_partner", rel(numbered(a()), StructuralChild, b()), []Expr{nil, answerTracesTest("b")}},
		{"numbered_operand", numbered(a()), []Expr{nil}},
		// An aggregate's rows are no operand's spans.
		{"aggregate", count(rel(a(), StructuralDescendant, b())), []Expr{nil}},
		{"raise", rel(raising("a"), StructuralDescendant, b()), []Expr{nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := traceWindowTest
			w.RowsKept = true
			var got []Expr
			Walk(WindowTraceEvaluation(tc.plan, w), func(n Node) bool {
				switch v := n.(type) {
				case *StructuralJoin:
					got = append(got, v.AnswerTraces)
					if v.AnswerTraces != nil && v.CandidatePrefilter {
						t.Errorf("a %s relation carries the candidate prefilter beside its answer traces", v.Op)
					}
				case *NestedSetAnnotate:
					got = append(got, v.AnswerTraces)
				}
				return true
			})
			if len(got) != len(tc.want) {
				t.Fatalf("%d walks, want %d", len(got), len(tc.want))
			}
			for i, want := range tc.want {
				if (want == nil) != (got[i] == nil) || want != nil && !want.Equal(got[i]) {
					t.Errorf("walk %d answer traces = %#v, want %#v", i, got[i], want)
				}
			}
		})
	}
}

// TestWindowTraceEvaluationRowsKept pins which operands of a statement whose
// consumer keeps the rows inside the rows window read that window: those that
// decide each row alone. The operands of a `&&`, and the rows an aggregate
// evaluates, are the trace's, so they read the trace window, where a search
// reads them over the rows window.
func TestWindowTraceEvaluationRowsKept(t *testing.T) {
	t.Parallel()
	w := traceWindowTest
	rows := nanoWindow(w.RowsStartNano, w.RowsEndNano, w.TimestampColumn)
	trace := nanoWindow(w.TraceStartNano, w.TraceEndNano, w.TimestampColumn)
	for _, kept := range []bool{true, false} {
		w.RowsKept = kept
		whole := rows
		if kept {
			whole = trace
		}
		and, _ := WindowTraceEvaluation(&SetOperation{Left: perTraceTestScan(), Right: perTraceTestScan(), Op: SetIntersect}, w).(*SetOperation)
		agg, _ := WindowTraceEvaluation(&Aggregate{Input: perTraceTestScan()}, w).(*Aggregate)
		project, _ := WindowTraceEvaluation(&Project{Input: perTraceTestScan()}, w).(*Project)
		for name, read := range map[string]struct {
			leaf Node
			want Expr
		}{
			"&& left": {and.Left, whole}, "&& right": {and.Right, whole}, "aggregate": {agg.Input, whole}, "project": {project.Input, rows},
		} {
			if got := leafWindow(t, name, read.leaf); got == nil || !got.Equal(read.want) {
				t.Errorf("RowsKept %v: %s reads %v, want %v", kept, name, got, read.want)
			}
		}
	}
}

// TestAnswerTracesOfManyOperands pins that a statement answering from more
// than maxAnswerTraceOperands operands takes the traces with any span in the
// rows window, one read whatever their number.
func TestAnswerTracesOfManyOperands(t *testing.T) {
	t.Parallel()
	w := traceWindowTest
	var plan Node = &StructuralJoin{Left: spansNamed("0"), Right: spansNamed("1"), Op: StructuralUnionDescendant, TraceIDColumn: "TraceId"}
	for _, name := range []string{"2", "3", "4"} {
		plan = &StructuralJoin{Left: plan, Right: spansNamed(name), Op: StructuralUnionDescendant, TraceIDColumn: "TraceId"}
	}
	got, ok := WindowTraceEvaluation(plan, w).(*StructuralJoin)
	if !ok {
		t.Fatalf("WindowTraceEvaluation returned %T", got)
	}
	want := &InSubquery{Left: &ColumnRef{Name: "TraceId"}, Subquery: &Project{
		Input:       &Filter{Input: perTraceTestScan(), Predicate: nanoWindow(w.RowsStartNano, w.RowsEndNano, w.TimestampColumn)},
		Projections: []Projection{{Expr: &ColumnRef{Name: "TraceId"}}},
	}}
	if got.AnswerTraces == nil || !want.Equal(got.AnswerTraces) {
		t.Errorf("answer traces = %#v, want one read of the window's traces", got.AnswerTraces)
	}
}
