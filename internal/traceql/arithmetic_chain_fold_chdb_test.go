//go:build chdb

package traceql_test

import (
	"context"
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

// arithmeticChainSeed is four spans whose `a` is 1, -1, 2 and 0.5.
const arithmeticChainSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, Timestamp, SpanAttributes) VALUES
	('t1', 'one', '', toDateTime64('2024-01-01 00:00:00', 9), map('a', '1')),
	('t1', 'minus_one', 'one', toDateTime64('2024-01-01 00:00:00', 9), map('a', '-1')),
	('t1', 'two', 'one', toDateTime64('2024-01-01 00:00:00', 9), map('a', '2')),
	('t1', 'half', 'one', toDateTime64('2024-01-01 00:00:00', 9), map('a', '0.5'))`

// TestLongArithmeticChainAnswersTempo_ChDB pins #4701: an arithmetic chain
// of more operations than ClickHouse's parser takes nested is answered, with
// reference Tempo's spans: each span whose `a`, carried through the chain's
// operations left to right in float64, satisfies the comparison.
func TestLongArithmeticChainAnswersTempo_ChDB(t *testing.T) {
	db := chsqltest.OpenIsolatedChDB(t)
	if _, err := db.Exec(spanOperandSeed[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(arithmeticChainSeed); err != nil {
		t.Fatal(err)
	}
	// The chains reach past the longest chain lowered in regions
	// (MaxRegionedArithmeticOperations), and the tallest of them past the
	// length at which the regions' nested operations exceed ClickHouse's
	// max_parser_backtracks.
	const tallest = 32000
	for _, tc := range []struct {
		name  string
		query string
		want  []string
	}{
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
		t.Run(tc.name, func(t *testing.T) {
			expr, err := tempo.Parse(tc.query)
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
				t.Fatalf("query: %.300v", err)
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
				t.Fatal(err)
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("got %v; want %v", got, tc.want)
			}
		})
	}
}
