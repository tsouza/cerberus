//go:build chdb

// chDB-backed pins for long arithmetic chains on /api/search, with the
// values reference Tempo's BinaryOperation.execute and UnaryOperation.execute
// (pkg/traceql/ast_execute.go) compute span by span: a chain of integer `/`,
// `%` or `^` keeps Tempo's integer arithmetic over integer operands and its
// float arithmetic past the first float one, and fails the query on an
// integer `/` or `%` by zero (#4678); a run of unary minuses over a long sum
// negates the sum (#4680).
package tempo_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/traceql"
)

// arithmeticChainSeed is two traces whose spans carry `a` as reference
// Tempo ingests it: the integers 1, -1 and 2 on `001` (one), `002` (minus)
// and `003` (two) of trace `…c01`, and the float 0.5 on `004` (half) of trace
// `…c02`, beside `005` (none), which carries no `a`.
const arithmeticChainSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('c0000000000000000000000000000c01', '0000000000000001', '', 'one', 'Server', 3000000, toDateTime64('2026-05-01 11:00:00.000000001', 9), 'Unset', map('a', '1'), map('service.name', 'gateway')),
    ('c0000000000000000000000000000c01', '0000000000000002', '0000000000000001', 'minus', 'Client', 1000, toDateTime64('2026-05-01 11:00:00.000000002', 9), 'Unset', map('a', '-1'), map('service.name', 'gateway')),
    ('c0000000000000000000000000000c01', '0000000000000003', '0000000000000001', 'two', 'Client', 1000, toDateTime64('2026-05-01 11:00:00.000000003', 9), 'Unset', map('a', '2'), map('service.name', 'gateway')),
    ('c0000000000000000000000000000c02', '0000000000000004', '', 'half', 'Server', 500000, toDateTime64('2026-05-01 11:00:01.000000000', 9), 'Unset', map('a', '0.5'), map('service.name', 'gateway')),
    ('c0000000000000000000000000000c02', '0000000000000005', '0000000000000004', 'none', 'Client', 500000, toDateTime64('2026-05-01 11:00:01.000000001', 9), 'Unset', map('b', '1'), map('service.name', 'gateway'));`

// arithmeticChainZeroSeed adds `006` (zero), whose `a` is the integer 0, so
// that every integer division of the chains below divides by zero there.
const arithmeticChainZeroSeed = arithmeticChainSeed + `
INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('c0000000000000000000000000000c03', '0000000000000006', '', 'zero', 'Server', 1000, toDateTime64('2026-05-01 11:00:02.000000000', 9), 'Unset', map('a', '0'), map('service.name', 'gateway'));`

// The chain lengths pinned: the 120 operators of #4678's query and of
// #4695's `%` chain; a short chain whose by() label stays readable; #4680's
// run of 4,000 unary minuses over a sum of 4,001 reads; and a run and sum
// of 400, longer than ClickHouse nests unbound.
const (
	longChainOperators   = 120
	labelChainOperators  = 8
	negatedSumOperations = 4000
	negatedSumReadable   = 400
)

// leftChain is `.a op .a op …` with n operators: left-nested, except for
// `^`, which the grammar nests right.
func leftChain(op string, n int) string {
	return ".a" + strings.Repeat(" "+op+" .a", n)
}

// rightChain is `.a op (.a op (… .a))` with n operators.
func rightChain(op string, n int) string {
	return strings.Repeat(".a "+op+" (", n) + ".a" + strings.Repeat(")", n)
}

// parenthesisedChain is `((.a op .a) op .a) …` with n operators, nested left
// whatever op's grammar.
func parenthesisedChain(op string, n int) string {
	return strings.Repeat("(", n-1) + ".a " + op + " .a" + strings.Repeat(") "+op+" .a", n-1)
}

// mixedChain is `.a first .a second .a first …` with n operators,
// left-nested.
func mixedChain(n int, first, second string) string {
	var b strings.Builder
	b.WriteString(".a")
	for i := range n {
		op := first
		if i%2 == 1 {
			op = second
		}
		b.WriteString(" " + op + " .a")
	}
	return b.String()
}

// negatedSum is a run of n unary minuses over the sum of n+1 reads of `a`.
func negatedSum(minuses, n int) string {
	return strings.Repeat("-", minuses) + "(.a" + strings.Repeat(" + .a", n) + ")"
}

func TestSearchArithmeticChain_ChDB(t *testing.T) {
	// The by() label of a left-nested `/` chain of labelChainOperators.
	label := "by(" + parenthesisedChain("/", labelChainOperators) + ")"
	cases := []struct {
		issue, query, want string
	}{
		// Integer `/` truncates: 1 stays 1, -1 alternates and ends -1, 2
		// reaches 0. 0.5 is a float: 0.5 / 0.5 = 1, then each division by
		// 0.5 doubles it.
		{"4678", "{ " + leftChain("/", longChainOperators) + " > 1 }", "c02: [] 004"},
		{"4678", "{ " + leftChain("/", longChainOperators) + " = 1 }", "c01: [] 001"},
		{"4678", "{ " + leftChain("/", longChainOperators) + " = -1 }", "c01: [] 002"},
		{"4678", "{ " + leftChain("/", longChainOperators) + " = 0 }", "c01: [] 003"},
		// Right-nested, each step is `a / <the value so far>`: 2 alternates
		// 1, 2 and ends 2, 0.5 alternates 1, 0.5 and ends 0.5.
		{"4678", "{ " + rightChain("/", longChainOperators) + " = 2 }", "c01: [] 003"},
		{"4678", "{ " + rightChain("/", longChainOperators) + " = -1 }", "c01: [] 002"},
		{"4678", "{ " + rightChain("/", longChainOperators) + " = 0.5 }", "c02: [] 004"},
		// a % a is 0, and so is 0 % a, for the integers and for 0.5.
		{"4678", "{ " + leftChain("%", longChainOperators) + " = 0 }", "c01: [] 001 002 003\nc02: [] 004"},
		// Right-nested, the innermost a % a is 0, and the next integer `%`
		// takes a modulo by it.
		{"4678", "{ " + rightChain("%", longChainOperators) + " = 0 }", "500 " + traceql.ModuloByZeroMessage},
		// Integer `^` raises the right operand to the left one: 1 stays 1,
		// and -1 to the power -1 is -1.
		{"4678", "{ " + leftChain("^", longChainOperators) + " = 1 }", "c01: [] 001"},
		{"4678", "{ " + leftChain("^", longChainOperators) + " = -1 }", "c01: [] 002"},
		{"4678", "{ " + parenthesisedChain("^", longChainOperators) + " = -1 }", "c01: [] 002"},
		// In a by() key, a span without `a` groups as false.
		{
			"4678", `{ name != "half" } | ` + label + " | select(name)",
			"c01: [" + label + "=i:-1] 002 | [" + label + "=i:0] 003 | [" + label + "=i:1] 001\n" +
				"c02: [" + label + "=b:false] 005",
		},
		// #4680's query. The parser, as Tempo's, reads a sum this long with
		// some of its 4,001 operands missing and two of them run together
		// into an attribute no span carries, so no span is fetched for it.
		{"4680", "{ " + negatedSum(negatedSumOperations, negatedSumOperations) + " = 1 }", ""},
		// A run of unary minuses negates the sum once per minus: 401 times
		// 1, and 401 times 0.5.
		{"4680", "{ " + negatedSum(negatedSumReadable, negatedSumReadable) + " = 401 }", "c01: [] 001"},
		{"4680", "{ " + negatedSum(negatedSumReadable, negatedSumReadable) + " = 200.5 }", "c02: [] 004"},
		{"4680", "{ " + negatedSum(negatedSumReadable, negatedSumReadable) + " > 0 }", "c01: [] 001 003\nc02: [] 004"},
		{"4680", "{ " + negatedSum(negatedSumReadable+1, negatedSumReadable) + " > 0 }", "c01: [] 002"},
		// #4695: a chain of float `%`, the float branch of `.a % .a % …`
		// above and a chain of float operands here, is one fold of the
		// modulo emulation. 1.0 % 1 is 0, and so is 0 % a.
		{"4695", "{ (.a * 1.0)" + strings.Repeat(" % .a", longChainOperators) + " = 0 }", "c01: [] 001 002 003\nc02: [] 004"},
		{"4695", "{ (.a * 1.0)" + strings.Repeat(" % .a", longChainOperators) + " / 1 / 1 / 1 = 0 }", "c01: [] 001 002 003\nc02: [] 004"},
	}
	zeroCases := []struct {
		issue, query, want string
	}{
		// On `006`, 0 / 0 and 0 % 0 are integer operations by zero.
		{"4678", `{ name = "zero" && ` + leftChain("/", longChainOperators) + " = 1 }", "500 " + traceql.DivisionByZeroMessage},
		{"4678", `{ name = "zero" && ` + rightChain("/", longChainOperators) + " = 1 }", "500 " + traceql.DivisionByZeroMessage},
		{"4678", `{ name = "zero" && ` + leftChain("%", longChainOperators) + " = 1 }", "500 " + traceql.ModuloByZeroMessage},
		// With both operators, the error is the one Tempo meets first: it
		// evaluates an operation's left operand, then its right one, then
		// the operation itself. Left-nested, the innermost `0 / 0` or
		// `0 % 0` is first; right-nested, the innermost operation is also the
		// deepest operand, evaluated before every operation above it.
		{"4678", `{ name = "zero" && .a / .a % .a / .a % .a > 0 }`, "500 " + traceql.DivisionByZeroMessage},
		{"4678", `{ name = "zero" && .a % .a / .a % .a / .a > 0 }`, "500 " + traceql.ModuloByZeroMessage},
		{"4678", `{ name = "zero" && .a / (.a % (.a / (.a % .a))) > 0 }`, "500 " + traceql.ModuloByZeroMessage},
		{"4678", `{ name = "zero" && .a % (.a / (.a % (.a / .a))) > 0 }`, "500 " + traceql.DivisionByZeroMessage},
		{"4678", `{ name = "zero" && ` + mixedChain(longChainOperators, "/", "%") + " > 0 }", "500 " + traceql.DivisionByZeroMessage},
		{"4678", `{ name = "zero" && ` + mixedChain(longChainOperators, "%", "/") + " > 0 }", "500 " + traceql.ModuloByZeroMessage},
		// No span is evaluated, so nothing fails.
		{"4678", `{ name = "absent" && ` + leftChain("/", longChainOperators) + " / 0 = 1 }", ""},
		// The other spans divide by no zero.
		{"4678", `{ name != "zero" && ` + leftChain("/", longChainOperators) + " = 1 }", "c01: [] 001"},
	}
	for _, materialized := range []bool{false, true} {
		srv := newMaterializedServer(t, materialized, arithmeticChainSeed)
		for _, tc := range cases {
			t.Run(fmt.Sprintf("materialized=%t/#%s/%.60s", materialized, tc.issue, tc.query), func(t *testing.T) {
				if got := renderSpansets(t, srv, tc.query); got != tc.want {
					t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
				}
			})
		}
		zero := newMaterializedServer(t, materialized, arithmeticChainZeroSeed)
		for _, tc := range zeroCases {
			t.Run(fmt.Sprintf("materialized=%t/zero/#%s/%.60s", materialized, tc.issue, tc.query), func(t *testing.T) {
				if got := renderSpansets(t, zero, tc.query); got != tc.want {
					t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
				}
			})
		}
	}
}
