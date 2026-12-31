package chplan

import "testing"

// TestChosenTraces_ConfineToOverlapping pins which complements the choice
// confines to the traces that overlap its window: one that walks traces,
// under a stage folding its rows and beside a direct relation too, but not a
// direct relation, which climbs from its pairs, nor plain spans, nor one that
// raises, since a span of any overlapping trace may raise.
func TestChosenTraces_ConfineToOverlapping(t *testing.T) {
	t.Parallel()
	operand := func(name string, more ...Expr) Node {
		var pred Expr = &Binary{Op: OpEq, Left: &ColumnRef{Name: "SpanName"}, Right: &LitString{V: name}}
		for _, e := range more {
			pred = conjoinScanPred(pred, e)
		}
		return &Filter{Input: &Scan{Table: "otel_traces"}, Predicate: pred}
	}
	join := func(more ...Expr) *StructuralJoin {
		return &StructuralJoin{
			Left: operand("a"), Right: operand("b", more...), Op: StructuralDescendant,
			TraceIDColumn: "TraceId", SpanIDColumn: "SpanId", ParentSpanIDColumn: "ParentSpanId",
		}
	}
	raise := &FuncCall{Fn: FnThrowIf, Args: []Expr{&LitBool{V: false}}}
	direct := func(op StructuralOp) *StructuralJoin {
		j := join()
		j.Op = op
		return j
	}
	chain := join()
	chain.Left = join()
	mixed := join()
	mixed.Left = direct(StructuralChild)
	for _, tc := range []struct {
		name       string
		complement Node
		walks      int
	}{
		{"relation", join(), 1},
		{"chain", chain, 2},
		{"folded relation", &Aggregate{Input: join(), GroupBy: []Expr{&ColumnRef{Name: "TraceId"}}}, 1},
		{"direct relation under a walk", mixed, 2},
		{"numbered direct relation", &NestedSetAnnotate{Input: direct(StructuralChild), TraceIDColumn: "TraceId"}, 1},
		{"child relation", direct(StructuralChild), 0},
		{"parent relation", direct(StructuralParent), 0},
		{"sibling relation", direct(StructuralSibling), 0},
		{"plain spans", operand("a"), 0},
		{"raising relation", join(raise), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			choice := &ChosenTraces{
				Complement: tc.complement, TraceLimit: 20,
				TraceIDColumn: "Id", TimestampColumn: "Timestamp",
				Overlap: TraceOverlap{
					SpansTable: "otel_traces", TraceIDColumn: "TraceId", TimestampColumn: "Timestamp", DurationColumn: "Duration",
					WindowStartNano: 20, WindowEndNano: 30, TraceStartNano: 10, TraceEndNano: 40,
				},
			}
			choice.ConfineToOverlapping()
			confined := 0
			Walk(choice.Complement, func(n Node) bool {
				if j, ok := n.(*StructuralJoin); ok && j.AnswerTraces != nil {
					confined++
				}
				return true
			})
			if confined != tc.walks {
				t.Errorf("%d relations confined, want %d", confined, tc.walks)
			}
			if tc.walks == 0 {
				if choice.Overlapping != nil {
					t.Errorf("Overlapping = %+v, want none", choice.Overlapping)
				}
				return
			}
			in, ok := choice.Overlapping.(*InSubquery)
			if !ok || !in.Left.Equal(&ColumnRef{Name: "Id"}) {
				t.Fatalf("Overlapping = %+v, want a membership test on the choice's trace id column", choice.Overlapping)
			}
			if choice.Ranked().Overlapping != nil || !choice.Rest(nil).Overlapping.Equal(in) {
				t.Error("Ranked keeps Overlapping, or Rest drops it")
			}
		})
	}
}
