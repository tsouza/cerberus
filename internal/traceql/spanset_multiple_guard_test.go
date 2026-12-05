package traceql

import (
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// spansetMultipleGuards counts the throwIf calls in plan that raise
// SpansetOperationMultipleMessage: one per guarded structural operand.
func spansetMultipleGuards(plan chplan.Node) int {
	n := 0
	chplan.WalkDeep(plan, func(node chplan.Node) bool {
		chplan.InspectNodeExprs(node, func(e chplan.Expr) {
			chplan.InspectExpr(e, func(e chplan.Expr) bool {
				call, ok := e.(*chplan.FuncCall)
				if !ok || call.Fn != chplan.FnThrowIf || len(call.Args) != 2 {
					return true
				}
				if msg, ok := call.Args[1].(*chplan.InlineString); ok && msg.V == SpansetOperationMultipleMessage {
					n++
				}
				return true
			})
		})
		return true
	})
	return n
}

// TestStructuralOperandSpansetGuard pins which operands of a spanset
// operation are guarded against holding more than one spanset for a trace,
// as reference Tempo's joinSpansets guards them: each operand of a
// structural operator whose pipeline still splits its spans with by(), and
// nothing else. && and || combine the spans of every spanset, and a
// by(...) | coalesce() operand returns one spanset per trace.
func TestStructuralOperandSpansetGuard(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()
	cases := []struct {
		query  string
		guards int
	}{
		{`({ } | by(name)) >> ({ })`, 1},
		{`({ } | by(name)) !> ({ })`, 1},
		{`({ } | by(name)) &~ ({ })`, 1},
		{`({ } | by(name) | select(span.a)) < ({ })`, 1},
		{`({ } | by(name) | count() > 1) >> ({ })`, 1},
		{`({ kind = server } | coalesce()) > ({ kind = client } | by(name))`, 1},
		{`({ } | by(name)) > ({ } | by(kind))`, 2},
		{`({ } | by(name) | coalesce()) >> ({ })`, 0},
		{`({ } | count() > 1) >> ({ })`, 0},
		{`({ } | by(name)) && ({ })`, 0},
		{`({ } | by(name)) || ({ })`, 0},
		{`{ } >> { }`, 0},
	}
	for _, tc := range cases {
		if got := spansetMultipleGuards(lowerPlain(t, tc.query, s)); got != tc.guards {
			t.Errorf("%q plants %d spanset guards, want %d", tc.query, got, tc.guards)
		}
	}
}
