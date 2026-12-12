package promql_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/promql/promparse"
	"github.com/tsouza/cerberus/internal/schema"
)

// lowerings are every lowering entry point, each lowering an instant query
// at the same evaluation time.
func lowerings() map[string]func(parser.Expr) (chplan.Node, error) {
	at := time.Date(2026, 5, 11, 0, 45, 7, 0, time.UTC)
	s := schema.DefaultOTelMetrics()
	return map[string]func(parser.Expr) (chplan.Node, error){
		"Lower": func(e parser.Expr) (chplan.Node, error) {
			return promql.Lower(context.Background(), e, s)
		},
		"LowerAt": func(e parser.Expr) (chplan.Node, error) {
			return promql.LowerAt(context.Background(), e, s, at, at)
		},
		"LowerAtRange": func(e parser.Expr) (chplan.Node, error) {
			return promql.LowerAtRange(context.Background(), e, s, at, at, 0)
		},
		"LowerAtRangeOpts": func(e parser.Expr) (chplan.Node, error) {
			return promql.LowerAtRangeOpts(context.Background(), e, s, at, at.Add(time.Hour), time.Minute, promql.LowerOpts{})
		},
	}
}

// emitted returns the SQL and arguments lower emits for q.
func emitted(t *testing.T, lower func(parser.Expr) (chplan.Node, error), q string) string {
	t.Helper()
	expr, err := promparse.New().ParseExpr(q)
	if err != nil {
		t.Fatalf("ParseExpr(%q): %v", q, err)
	}
	plan, err := lower(expr)
	if err != nil {
		t.Fatalf("lower(%q): %v", q, err)
	}
	sql, args, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit(%q): %v", q, err)
	}
	return fmt.Sprintf("%s\n%#v", sql, args)
}

// TestLoweringReadsEveryDurationExpression pins that every lowering entry
// point reads a duration expression's value wherever the grammar stores
// one: the SQL of a query spelling a range, an offset (signed and
// parenthesised too), or a subquery range, step or offset as an expression
// is the SQL of the query spelling the value as a literal, and not the SQL
// of the query without it. Before the expressions were folded, `m offset
// +(5m)` emitted the SQL of `m`.
func TestLoweringReadsEveryDurationExpression(t *testing.T) {
	t.Parallel()
	cases := []struct{ expr, literal, without string }{
		{`m offset +(5m)`, `m offset 5m`, `m`},
		{`m offset -(2m)`, `m offset -2m`, `m`},
		{`m offset -(-5m)`, `m offset 5m`, `m`},
		{`m offset +(300)`, `m offset 5m`, `m`},
		{`sum(m offset +(5m))`, `sum(m offset 5m)`, `sum(m)`},
		{`count_over_time(m[5m] offset +(10m))`, `count_over_time(m[5m] offset 10m)`, `count_over_time(m[5m])`},
		{`max_over_time(m[10m:1m] offset +(5m))`, `max_over_time(m[10m:1m] offset 5m)`, `max_over_time(m[10m:1m])`},
		{`rate(m[1m+1m])`, `rate(m[2m])`, `rate(m[1m])`},
		{`sum_over_time(m[max_of(1m, 2m)])`, `sum_over_time(m[2m])`, `sum_over_time(m[1m])`},
		{`m offset (1m*2)`, `m offset 2m`, `m`},
		{`max_over_time(m[2m*3:1m])`, `max_over_time(m[6m:1m])`, `max_over_time(m[1m:1m])`},
		{`max_over_time(m[6m:30s*4])`, `max_over_time(m[6m:2m])`, `max_over_time(m[6m:])`},
	}
	for name, lower := range lowerings() {
		for _, tc := range cases {
			t.Run(name+"/"+tc.expr, func(t *testing.T) {
				t.Parallel()
				got := emitted(t, lower, tc.expr)
				if want := emitted(t, lower, tc.literal); got != want {
					t.Fatalf("%q emits\n%s\nwant the SQL of %q:\n%s", tc.expr, got, tc.literal, want)
				}
				if got == emitted(t, lower, tc.without) {
					t.Fatalf("%q emits the SQL of %q: its duration expression was not read", tc.expr, tc.without)
				}
			})
		}
	}
}

// TestLoweringRefusesWhatPrepareRefuses pins that every lowering entry point
// admits its tree through promparse.Prepare: a query carrying a modifier no
// consumer reads is refused, and a duration Prometheus refuses is a
// *promparse.DurationError.
func TestLoweringRefusesWhatPrepareRefuses(t *testing.T) {
	t.Parallel()
	for name, lower := range lowerings() {
		for _, q := range []string{`rate(m[5m] anchored)`, `increase(m[5m] smoothed)`, `m smoothed`, `m[5m] anchored`} {
			t.Run(name+"/"+q, func(t *testing.T) {
				t.Parallel()
				expr, err := promparse.New().ParseExpr(q)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := lower(expr); err == nil {
					t.Fatalf("%s(%q) lowered a modifier no consumer reads", name, q)
				}
			})
		}
		t.Run(name+"/duration", func(t *testing.T) {
			t.Parallel()
			expr, err := promparse.New().ParseExpr(`rate(m[2m-2m])`)
			if err != nil {
				t.Fatal(err)
			}
			var de *promparse.DurationError
			if _, err := lower(expr); !errors.As(err, &de) {
				t.Fatalf("%s(rate(m[2m-2m])) = %v, want a *promparse.DurationError", name, err)
			}
		})
	}
}
