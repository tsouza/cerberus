//go:build chdb

// chDB-backed pins for arithmetic over the operands reference Tempo's
// BinaryOperation.execute (pkg/traceql/ast_execute.go) types at run time, on
// /api/search, with attribute materialization off and on, over
// evaluationSeed:
//
//   - an operation over a nested-set position keeps its operands in source
//     order (#4692);
//   - arithmetic over an attribute with no carrier is StaticFalse at every
//     level above it, and a by() key over it is the boolean false (#4693);
//   - a by() key Tempo computes on its float path is a double even when it
//     is a whole number, and one computed on its integer path an integer
//     (#4694);
//   - a division or modulo by zero in a by() key fails the query with
//     Tempo's error (#4698).
package tempo_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/traceql"
)

// nestedSetSumPairs is the number of `+ span.num - span.num` pairs a sum
// over a nested-set position adds, long enough that an operation over the
// position re-lowered beneath each of the sum's operations grows quadratic.
const nestedSetSumPairs = 100

func TestSearchArithmeticOperands_ChDB(t *testing.T) {
	// nestedSetLeft plus num minus num, num times: the position itself on
	// an integer num, computed in float64 on a float one.
	nestedSetSum := "(nestedSetLeft" + strings.Repeat(" + span.num - span.num", nestedSetSumPairs) + ")"
	// The nested-set lefts of `001`, `002` and `003` are 1, 2 and 4, and of
	// `004`, the root of its own trace, 1.
	const nestedSetKey = "by(10 - nestedSetLeft)"
	const absentKey = "by(instrumentation.x / span.num)"
	cases := []struct {
		issue, query, want string
	}{
		{"4692", `{ 10 - nestedSetLeft = 9 }`, "e01: [] 001\ne02: [] 004"},
		{"4692", `{ 10.0 - nestedSetLeft = 9 }`, "e01: [] 001\ne02: [] 004"},
		{"4692", `{ 10 / nestedSetLeft = 5 }`, "e01: [] 002"},
		{"4692", `{ 10 % nestedSetLeft = 2 }`, "e01: [] 003"},
		// Integer `^` raises the right operand to the left one: 4^2.
		{"4692", `{ 2 ^ nestedSetLeft = 16 }`, "e01: [] 003"},
		{"4692", `{ 10 - -nestedSetLeft = 11 }`, "e01: [] 001\ne02: [] 004"},
		{"4692", `{ -nestedSetLeft - 10 = -12 }`, "e01: [] 002"},
		// 1 / 8 and 4 / 2 / 2 / 2 truncate to 0 on `001` and `003`; on `004`
		// num is a float, and 1.0 / 8 is 0.125.
		{"4696", "{ " + nestedSetSum + " / 2 / 2 / 2 = 0 }", "e01: [] 001 003"},
		{"4696", "{ " + nestedSetSum + " / 2 / 2 / 2 = 0.125 }", "e02: [] 004"},
		{
			"4692", `{ } | ` + nestedSetKey + ` | select(name)`,
			"e01: [" + nestedSetKey + "=i:6] 003 | [" + nestedSetKey + "=i:8] 002 | [" + nestedSetKey + "=i:9] 001\n" +
				"e02: [" + nestedSetKey + "=i:9] 004",
		},
		// nil / num is false, and so is false / 2; false = 0 is a type
		// mismatch, false too.
		{"4693", `{ instrumentation.x / span.num / 2 = 0 }`, ""},
		{"4693", `{ instrumentation.x / span.num / 2 / 2 / 2 = 0 }`, ""},
		{
			"4693", `{ } | ` + absentKey + ` | select(name)`,
			"e01: [" + absentKey + "=b:false] 001 002 003\ne02: [" + absentKey + "=b:false] 004",
		},
		// The comparison of that false with a boolean compares two
		// booleans: span.flag is true on `001` and false on `003`, and
		// num > 6 is false on `001` and `004`. Two false operands are equal.
		{"4693", `{ (instrumentation.x + span.num) = span.flag }`, "e01: [] 003"},
		{"4693", `{ (instrumentation.x + span.num) != span.flag }`, "e01: [] 001"},
		{"4693", `{ (instrumentation.x + span.num) = (span.num > 6) }`, "e01: [] 001\ne02: [] 004"},
		{"4693", `{ (instrumentation.x + span.num) = (instrumentation.y + span.num) }`, "e01: [] 001 002 003\ne02: [] 004"},
		// num is the integer 5 on `001` and the float 2.5 on `004`.
		{"4694", `{ name = "solo" } | by(span.num * 2) | select(name)`, "e02: [by(span.num * 2)=d:5] 004"},
		{"4694", `{ name = "solo" } | by(span.num / 0.5) | select(name)`, "e02: [by(span.num / 0.5)=d:5] 004"},
		{"4694", `{ name = "root" } | by(span.num * 2) | select(name)`, "e01: [by(span.num * 2)=i:10] 001"},
		// A whole double past 1e21, which ClickHouse writes with an exponent.
		{
			"4694", `{ name = "solo" } | by(span.num * 4000000000000000000 * 1000) | select(name)`,
			"e02: [by((span.num * 4000000000000000000) * 1000)=d:1e+22] 004",
		},
		{
			"4694", `{ name = "solo" } | by(span.num * 2 / 1 / 1 / 1) | select(name)`,
			"e02: [by((((span.num * 2) / 1) / 1) / 1)=d:5] 004",
		},
		{
			"4694", `{ name = "root" } | by(span.num * 2 / 1 / 1 / 1) | select(name)`,
			"e01: [by((((span.num * 2) / 1) / 1) / 1)=i:10] 001",
		},
		{"4698", `{ } | by(span.num / 0)`, "500 " + traceql.DivisionByZeroMessage},
		{"4698", `{ } | by(span.num % 0)`, "500 " + traceql.ModuloByZeroMessage},
		{"4698", `{ } | by(span.num / 0) | select(name)`, "500 " + traceql.DivisionByZeroMessage},
	}
	for _, materialized := range []bool{false, true} {
		srv := newMaterializedServer(t, materialized, evaluationSeed)
		for _, tc := range cases {
			t.Run(fmt.Sprintf("materialized=%t/#%s/%s", materialized, tc.issue, tc.query), func(t *testing.T) {
				if got := renderSpansets(t, srv, tc.query); got != tc.want {
					t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
				}
			})
		}
	}
}
