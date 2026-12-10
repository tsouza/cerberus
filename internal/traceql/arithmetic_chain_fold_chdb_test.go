//go:build chdb

package traceql_test

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/chsqltest"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/traceql"
	tempo "github.com/tsouza/cerberus/internal/traceql/ast"
)

// arithmeticChainSeed is four spans whose `a` is 1, -1, 2 and 0.5, and
// whose `c` is 2, 1.5, -1 and 2.
const arithmeticChainSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, Timestamp, SpanAttributes) VALUES
	('t1', 'one', '', toDateTime64('2024-01-01 00:00:00', 9), map('a', '1', 'c', '2')),
	('t1', 'minus_one', 'one', toDateTime64('2024-01-01 00:00:00', 9), map('a', '-1', 'c', '1.5')),
	('t1', 'two', 'one', toDateTime64('2024-01-01 00:00:00', 9), map('a', '2', 'c', '-1')),
	('t1', 'half', 'one', toDateTime64('2024-01-01 00:00:00', 9), map('a', '0.5', 'c', '2'))`

// TestLongArithmeticChainAnswersTempo_ChDB pins #4701: an arithmetic chain
// of more operations than ClickHouse's parser takes nested is answered, with
// reference Tempo's spans: each span whose `a`, carried through the chain's
// operations left to right in float64, satisfies the comparison.
func TestLongArithmeticChainAnswersTempo_ChDB(t *testing.T) {
	db := seedArithmeticChain(t)
	// The chains reach past the longest chain lowered in regions
	// (MaxRegionedArithmeticOperations), and the tallest of them past the
	// length at which the regions' nested operations exceed ClickHouse's
	// max_parser_backtracks.
	const tallest = 32000
	for _, tc := range []arithmeticChainCase{
		// a + 0 + … > 0: a > 0.
		{"sum of zeros", "{ .a" + strings.Repeat(" + 0", tallest) + " > 0 }", []string{"half", "one", "two"}},
		// a - 0.25 ×n: a - n/4, below 0 for every a here.
		{"differences", "{ .a" + strings.Repeat(" - 0.25", traceql.MaxRegionedArithmeticOperations+1) + " < 0 }", []string{"half", "minus_one", "one", "two"}},
		// a × 2 ×n overflows to ±Inf: +Inf for a positive a.
		{"products", "{ .a" + strings.Repeat(" * 2", tallest) + " > 0 }", []string{"half", "one", "two"}},
		// Mixed operators in one fold: a + 1 - 1 … is a, exactly.
		{"mixed", "{ .a" + strings.Repeat(" + 1 - 1", tallest/2) + " = 0.5 }", []string{"half"}},
		// Integer literals alone compute in integers: 1 + 1 ×n is n+1.
		{"integer literals", "{ 1" + strings.Repeat(" + 1", tallest) + " = " + strconv.Itoa(tallest+1) + " && .a = 2 }", []string{"two"}},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.check(t, db) })
	}
}

// TestLongIntegerChainAnswersTempo_ChDB pins #4716: an integer `/`, `%` or
// `^` chain of more operations than lowerIntegerTree writes within the
// statement bound is answered with reference Tempo's spans. Over two
// integers BinaryOperation.execute computes Go's int64 arithmetic: `/`
// truncates, `%` takes the dividend's sign, `x ^ y` is int(math.Pow(y, x)),
// `*` wraps, and `/` or `%` by zero fails the query; over a float it
// computes in float64. So `half`, whose `a` is 0.5, follows the float
// operations, and the integer spans the integer ones.
func TestLongIntegerChainAnswersTempo_ChDB(t *testing.T) {
	db := seedArithmeticChain(t)
	// The longest integer chain the default size cap admits, `{ .a / 1 / 1
	// … > 0 }`, holds about 32,760 operations.
	const tallest = 32000
	ones := func(op string, n int) string { return strings.Repeat(" "+op+" 1", n) }
	// moduloPeriod is longPeriod operations `% 1000`, `% 1001`, …; powerPairs
	// is the number of `^ 2 % 5` pairs of the alternating chain, 2500 = 1 mod 3.
	const longPeriod, powerPairs = 100, 2500
	var period strings.Builder
	for i := range longPeriod {
		period.WriteString(" % " + strconv.Itoa(1000+i))
	}
	moduloPeriod := period.String()
	// distinctLiterals is ` * k / k` for k from 1000 on, as many as the
	// default size cap admits.
	var literals strings.Builder
	for k := 1000; literals.Len()+len(" * 10000 / 10000") < schema.DefaultMaxQueryExpressionSizeBytes-len("{ .a = 0.5 }"); k++ {
		literals.WriteString(" * " + strconv.Itoa(k) + " / " + strconv.Itoa(k))
	}
	distinctLiterals := literals.String()
	for _, tc := range []arithmeticChainCase{
		// a / 1 ×n is a: a > 0.
		{"divisions", "{ .a" + ones("/", tallest) + " > 0 }", []string{"half", "one", "two"}},
		// a / 2 truncates to 0 for a = ±1, where 0.5 / 2 does not.
		{"truncating division", "{ .a / 2" + ones("/", tallest) + " = 0 }", []string{"minus_one", "one"}},
		// a % 2 % 7 ×n is a % 2: 1, -1 and 0 for the integers, 0.5 for half.
		{"remainders", "{ .a % 2" + strings.Repeat(" % 7", tallest) + " = -1 }", []string{"minus_one"}},
		{"float remainder", "{ .a % 2" + strings.Repeat(" % 7", tallest) + " = 0.5 }", []string{"half"}},
		// a ^ 1 ^ 1 … is a ^ (1 ^ …) = a ^ 1: int(math.Pow(1, a)) = 1 for an
		// integer a, math.Pow(a, 1) = a for half.
		{"powers", "{ .a" + ones("^", tallest) + " = 1 }", []string{"minus_one", "one", "two"}},
		{"float power", "{ .a" + ones("^", tallest) + " = 0.5 }", []string{"half"}},
		// a × 2^64 wraps to 0 in int64; 0.5 × 2^64 does not.
		{"wrapping products", "{ .a" + strings.Repeat(" * 2", 64) + ones("/", tallest) + " = 0 }", []string{"minus_one", "one", "two"}},
		// A unary minus over the chain is one step of it.
		{"negation", "{ -(.a / 2" + ones("/", tallest) + ") / 1 = 0 }", []string{"minus_one", "one"}},
		// Alternating operations: a / 2 * 2 is 0 for a = ±1, 2 for 2, and
		// 0.5 for half, where 1.0 / 2 * 2 would be 1.
		{"alternating", "{ .a" + strings.Repeat(" / 2 * 2", tallest/2) + " = 0 }", []string{"minus_one", "one"}},
		// A period longer than an unrolled fold takes: a % 1000 % 1001 … is
		// a for every a here.
		{"long period", "{ .a" + strings.Repeat(moduloPeriod, tallest/longPeriod) + " >= 0 }", []string{"half", "one", "two"}},
		// x ^ 2 is int(math.Pow(2, x)) over an integer x, math.Pow(x, 2)
		// over a float: 1 cycles through 2, 4, 1 under `^ 2 % 5`, and -1
		// through 0 (2^-1 truncates), 1, 2, 4; 0.5 squares down to 0.
		{"alternating powers", "{ " + strings.Repeat("((", powerPairs) + ".a" + strings.Repeat(" ^ 2) % 5)", powerPairs) + " = 2 }", []string{"one"}},
		{"alternating powers, four", "{ " + strings.Repeat("((", powerPairs) + ".a" + strings.Repeat(" ^ 2) % 5)", powerPairs) + " = 4 }", []string{"minus_one", "two"}},
		{"alternating powers, float", "{ " + strings.Repeat("((", powerPairs) + ".a" + strings.Repeat(" ^ 2) % 5)", powerPairs) + " = 0 }", []string{"half"}},
		// 70 ^ 2 is int(math.Pow(2, 70)), past the int64 range: math.MinInt64
		// on amd64. Adding -1 wraps to math.MaxInt64; any other a keeps it
		// negative.
		{"power past int64", "{ (70 ^ 2 + .a" + strings.Repeat(" + 0", tallest) + ") / 1 > 0 }", []string{"minus_one"}},
		// A `^` chain the nested lowering nests past ClickHouse's
		// max_ast_depth: a ^ 1 ^ … is 1 for an integer a.
		{"power chain", "{ .a" + ones("^", 3500) + " = 1 }", []string{"minus_one", "one", "two"}},
		// 1000 / (1000 / (… / a)), an even number of divisions, is a for a
		// dividing 1000, and 0.5 for half.
		{"flipped divisions", "{ " + strings.Repeat("1000 / (", tallest) + ".a" + strings.Repeat(")", tallest) + " = 2 }", []string{"two"}},
		{"flipped float divisions", "{ " + strings.Repeat("1000 / (", tallest) + ".a" + strings.Repeat(")", tallest) + " = 0.5 }", []string{"half"}},
		// a × 2^63 is math.MinInt64 for a = ±1, whose quotient by -1 Go
		// wraps to math.MinInt64 and whose remainder is 0; 0.5 × 2^63 is a
		// float.
		{"minimal integer by -1", "{ (.a" + strings.Repeat(" * 2", 63) + strings.Repeat(" + 0", tallest) + ") / -1 < 0 }", []string{"half", "minus_one", "one"}},
		{"minimal integer modulo -1", "{ (.a" + strings.Repeat(" * 2", 63) + strings.Repeat(" + 0", tallest) + ") % -1 = 0 }", []string{"half", "minus_one", "one", "two"}},
		// A chain of distinct literals as long as the size cap admits:
		// a * k / k is a.
		{"distinct literals", "{ .a" + distinctLiterals + " = 2 }", []string{"two"}},
		{"distinct literals, float", "{ .a" + distinctLiterals + " = 0.5 }", []string{"half"}},
		// Over two attributes each operation is an integer one where both
		// its operands are integers: a / c is 1 / 2 = 0 for one, -1 / 1.5
		// for minus_one, 2 / -1 = -2 for two, and 0.5 / 2 for half.
		{"two attributes", "{ .a / .c" + ones("/", tallest) + " = 0 }", []string{"one"}},
		{"two attributes, negative", "{ .a / .c" + ones("/", tallest) + " < 0 }", []string{"minus_one", "two"}},
		// c / 4 is an integer, 0, wherever c is, before a float a divides
		// it: 0 / 0.5 is 0 for half, where 2.0 / 4 / 0.5 would be 1.
		{"integer before a float", "{ .c / 4" + ones("/", tallest) + " / .a = 0 }", []string{"half", "one", "two"}},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.check(t, db) })
	}
	// An integer divided by zero fails the query with Tempo's error.
	for _, tc := range []struct{ name, query, message string }{
		{"division by zero", "{ .a / 0" + ones("/", tallest) + " > 0 }", traceql.DivisionByZeroMessage},
		{"modulo by zero", "{ .a % 0" + ones("%", tallest) + " > 0 }", traceql.ModuloByZeroMessage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := arithmeticChainSpans(t, db, tc.query)
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Errorf("got %.300v; want the query failed with %q", err, tc.message)
			}
		})
	}
}

// arithmeticChainCase is a query over the arithmetic chain seed and the
// spans reference Tempo answers it with.
type arithmeticChainCase struct {
	name  string
	query string
	want  []string
}

// seedArithmeticChain opens a chDB database holding the arithmetic chain
// seed.
func seedArithmeticChain(t *testing.T) *sql.DB {
	t.Helper()
	db := chsqltest.OpenIsolatedChDB(t)
	if _, err := db.Exec(spanOperandSeed[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(arithmeticChainSeed); err != nil {
		t.Fatal(err)
	}
	return db
}

// check runs the case's query and compares its spans with want.
func (tc arithmeticChainCase) check(t *testing.T, db *sql.DB) {
	t.Helper()
	got, err := arithmeticChainSpans(t, db, tc.query)
	if err != nil {
		t.Fatalf("query: %.300v", err)
	}
	if !slices.Equal(got, tc.want) {
		t.Errorf("got %v; want %v", got, tc.want)
	}
}

// arithmeticChainSpans lowers query and returns the SpanIds it selects,
// sorted, or the error ClickHouse answers it with.
func arithmeticChainSpans(t *testing.T, db *sql.DB, query string) ([]string, error) {
	t.Helper()
	expr, err := tempo.Parse(query)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	plan, err := traceql.Lower(context.Background(), expr, schema.DefaultOTelTraces())
	if err != nil {
		t.Fatalf("Lower: %v", err)
	}
	sqlText, args, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	rows, err := db.Query("SELECT SpanId FROM ("+sqlText+")", args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		got = append(got, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Sort(got)
	return got, nil
}
