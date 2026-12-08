package promparse

import (
	"errors"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"
)

func num(v float64) *parser.NumberLiteral { return &parser.NumberLiteral{Val: v} }

func dur(op parser.ItemType, lhs, rhs parser.Expr) *parser.DurationExpr {
	return &parser.DurationExpr{Op: op, LHS: lhs, RHS: rhs}
}

// TestEvalDuration pins every operator of Prometheus's duration evaluation
// (promql/durations.go's evaluateDurationExpr) and the millisecond
// truncation the engine applies to the result.
func TestEvalDuration(t *testing.T) {
	const step, queryRange = 15 * time.Second, time.Hour
	cases := []struct {
		name          string
		expr          parser.Expr
		allowNegative bool
		want          time.Duration
	}{
		{"literal", num(90), false, 90 * time.Second},
		{"step()", dur(parser.STEP, nil, nil), false, step},
		{"range()", dur(parser.RANGE, nil, nil), false, queryRange},
		{"min", dur(parser.MIN_OF, num(60), num(120)), false, time.Minute},
		{"max", dur(parser.MAX_OF, num(60), num(120)), false, 2 * time.Minute},
		{"add", dur(parser.ADD, num(60), num(60)), false, 2 * time.Minute},
		{"unary plus", dur(parser.ADD, nil, num(60)), false, time.Minute},
		{"sub", dur(parser.SUB, num(60), num(30)), false, 30 * time.Second},
		{"unary minus offset", dur(parser.SUB, nil, num(60)), true, -time.Minute},
		{"mul", dur(parser.MUL, num(2), num(30)), false, time.Minute},
		{"div", dur(parser.DIV, num(60), num(4)), false, 15 * time.Second},
		{"mod", dur(parser.MOD, num(60), num(7)), false, 4 * time.Second},
		{"pow", dur(parser.POW, num(2), num(3)), false, 8 * time.Second},
		{"truncates below a millisecond", num(1.0009), false, time.Second},
		{"nested step arithmetic", dur(parser.MUL, dur(parser.STEP, nil, nil), num(4)), false, time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := EvalDuration(tc.expr, step, queryRange, tc.allowNegative)
			if err != nil {
				t.Fatalf("EvalDuration: %v", err)
			}
			if got != tc.want {
				t.Fatalf("EvalDuration = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestEvalDurationRefusals pins every value the engine refuses while it
// builds the query, each as a *DurationError carrying the engine's text.
func TestEvalDurationRefusals(t *testing.T) {
	cases := []struct {
		name          string
		expr          parser.Expr
		allowNegative bool
		want          string
	}{
		{"division by zero", dur(parser.DIV, num(60), num(0)), false, "0:0: division by zero"},
		{"modulo by zero", dur(parser.MOD, num(60), num(0)), false, "0:0: modulo by zero"},
		{"zero range", dur(parser.SUB, num(60), num(60)), false, "0:0: duration must be greater than 0"},
		{"negative step", dur(parser.SUB, nil, num(60)), false, "0:0: duration must be greater than 0"},
		{"infinite", dur(parser.POW, num(10), num(400)), true, "0:0: duration is NaN or infinite"},
		{"out of range", dur(parser.MUL, num(1e10), num(1e10)), false, "0:0: duration is out of range"},
		{"negative out of range", dur(parser.SUB, nil, dur(parser.MUL, num(1e10), num(1e10))), true, "0:0: duration is out of range"},
		{"error in the left operand", dur(parser.ADD, dur(parser.DIV, num(1), num(0)), num(1)), false, "0:0: division by zero"},
		{"error in the right operand", dur(parser.ADD, num(1), dur(parser.MOD, num(1), num(0))), false, "0:0: modulo by zero"},
		{"unexpected operator", dur(parser.LAND, num(1), num(1)), false, `unexpected duration expression operator "and"`},
		{"unexpected node", &parser.StringLiteral{Val: "1m"}, false, "unexpected duration expression type *parser.StringLiteral"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := EvalDuration(tc.expr, 15*time.Second, time.Hour, tc.allowNegative)
			var de *DurationError
			if !errors.As(err, &de) {
				t.Fatalf("EvalDuration error = %v, want a *DurationError", err)
			}
			if de.Error() != tc.want {
				t.Fatalf("EvalDuration error = %q, want %q", de.Error(), tc.want)
			}
			if de.Unwrap() == nil {
				t.Fatal("DurationError.Unwrap() = nil")
			}
		})
	}
	_, err := EvalDuration(dur(parser.LAND, num(1), num(1)), time.Second, time.Hour, false)
	if !errors.Is(err, errUnexpectedDuration) {
		t.Fatalf("EvalDuration error = %v, want it to wrap errUnexpectedDuration", err)
	}
}

// TestDurations pins which duration expressions each node carries, read off
// nodes the parser New returns builds, in the engine's evaluation order.
func TestDurations(t *testing.T) {
	parse := func(t *testing.T, q string) parser.Expr {
		t.Helper()
		e, err := New().ParseExpr(q)
		if err != nil {
			t.Fatalf("ParseExpr(%q): %v", q, err)
		}
		return e
	}

	t.Run("vector selector offset", func(t *testing.T) {
		vs := parse(t, "up offset (1m*2)").(*parser.VectorSelector)
		got := Durations(vs)
		if got[0].Expr != vs.OriginalOffsetExpr || got[0].Expr == nil || !got[0].AllowNegative {
			t.Fatalf("Durations = %+v, want the offset expression, negative allowed", got)
		}
		if got[1].Expr != nil || got[2].Expr != nil {
			t.Fatalf("Durations = %+v, want one operand", got)
		}
	})
	t.Run("matrix selector range", func(t *testing.T) {
		ms := parse(t, "up[1m+1m]").(*parser.MatrixSelector)
		got := Durations(ms)
		if got[0].Expr != ms.RangeExpr || got[0].Expr == nil || got[0].AllowNegative {
			t.Fatalf("Durations = %+v, want the range expression, positive only", got)
		}
	})
	t.Run("subquery offset, step, range", func(t *testing.T) {
		sq := parse(t, "up[1m+1m:step()] offset (1m*2)").(*parser.SubqueryExpr)
		got := Durations(sq)
		want := [maxDurationOperands]DurationOperand{
			{Expr: sq.OriginalOffsetExpr, AllowNegative: true},
			{Expr: sq.StepExpr},
			{Expr: sq.RangeExpr},
		}
		if got != want || sq.OriginalOffsetExpr == nil || sq.StepExpr == nil || sq.RangeExpr == nil {
			t.Fatalf("Durations = %+v, want %+v", got, want)
		}
	})
	t.Run("other nodes carry none", func(t *testing.T) {
		if got := Durations(parse(t, "1 + 1")); got != ([maxDurationOperands]DurationOperand{}) {
			t.Fatalf("Durations = %+v, want none", got)
		}
	})
}
