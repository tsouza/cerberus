//go:build integration

package chserver

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/costtest"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
	traceql_lower "github.com/tsouza/cerberus/internal/traceql"
	traceqlast "github.com/tsouza/cerberus/internal/traceql/ast"
)

// arithmeticChainImage is the minimum supported ClickHouse line.
const arithmeticChainImage = "clickhouse/clickhouse-server:26.3.17.56-alpine"

// arithmeticChainSpans is the spans the sentinel seeds: `a` an integer
// from 1 to 9 on nine in ten and the float 2.5 on the tenth, and `b` to `g`
// integers from 1, so that no division divides by zero.
const arithmeticChainSpans = 100_000

// The analysis and wall bounds of an integer chain. ClickHouse analysed a
// 32-operator chain of alternating `/` and `%` in 85 s when each binding
// nested in the one before it, and refused 60 at its lambda depth; the
// chains here analysed in under two seconds on a two-CPU server. An integer
// chain computes each operation in Int64 as well as in Float64, and measured
// up to about 3.2x its float twin there (4.6x in chDB); the wall bound
// carries headroom for runner noise. The wall ratio is the median over
// arithmeticChainWallPairs interleaved pairs of the chain and its twin
// (costtest.ComparePaired), the first arithmeticChainWallWarmup of them
// discarded.
const (
	maxArithmeticChainAnalysis  = 10 * time.Second
	arithmeticChainWallRatioMax = 5.0
	arithmeticChainWallPairs    = 4
	arithmeticChainWallWarmup   = 1
)

// arithmeticChainOperators are the chain lengths the sentinel runs, and
// arithmeticChainTwinOperators the lengths up to which a float twin nests
// shallowly enough for ClickHouse to parse it.
var (
	arithmeticChainOperators     = []int{4, 16, 30, 120}
	arithmeticChainTwinOperators = 30
)

// arithmeticChainAttrs are the attributes a distinct-attribute chain cycles
// through.
var arithmeticChainAttrs = []string{".b", ".c", ".d", ".e", ".f", ".g"}

// arithmeticChain is `{ .a op0 x0 op1 x1 … > 1 }` with n operators.
func arithmeticChain(n int, op, operand func(i int) string) string {
	var b strings.Builder
	b.WriteString("{ .a")
	for i := range n {
		b.WriteString(" " + op(i) + " " + operand(i))
	}
	b.WriteString(" > 1 }")
	return b.String()
}

func alternatingDivision(i int) string {
	if i%2 == 0 {
		return "/"
	}
	return "%"
}

func distinctAttribute(i int) string { return arithmeticChainAttrs[i%len(arithmeticChainAttrs)] }

// TestTraceQLArithmeticChainAnalysisAndWall pins what ClickHouse spends on
// the lowering of long integer chains of `/` and `%` mixed, and of `/` over
// a new attribute at each operation: each is analysed within
// maxArithmeticChainAnalysis, and, where its float twin (the chain over
// float operands, which lowers as v1.25.0 lowered the integer chain) parses,
// runs within arithmeticChainWallRatioMax of the twin's wall.
func TestTraceQLArithmeticChainAnalysisAndWall(t *testing.T) {
	ctx := context.Background()
	s := startServer(ctx, t, arithmeticChainImage)
	if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Traces}); err != nil {
		t.Fatalf("apply the traces schema: %v", err)
	}
	s.exec(ctx, t, `INSERT INTO otel_traces (Timestamp, TraceId, SpanId, SpanAttributes, ResourceAttributes) `+
		`SELECT toDateTime64('2026-05-01 00:00:00', 9) + toIntervalMicrosecond(number), `+
		`leftPad(lower(hex(intDiv(number, 8))), 32, '0'), leftPad(lower(hex(number)), 16, '0'), `+
		`map('a', if(number % 10 = 0, '2.5', toString(number % 9 + 1)), `+
		`'b', toString(number % 7 + 1), 'c', toString(number % 5 + 1), 'd', toString(number % 3 + 1), `+
		`'e', toString(number % 11 + 1), 'f', toString(number % 13 + 1), 'g', toString(number % 17 + 1)), `+
		`map('service.name', 'svc') FROM numbers(?)`, arithmeticChainSpans)
	shapes := []struct {
		name           string
		integer, float func(n int) string
	}{
		{
			"/ and %",
			func(n int) string { return arithmeticChain(n, alternatingDivision, func(int) string { return ".a" }) },
			func(n int) string {
				return arithmeticChain(n, alternatingDivision, func(int) string { return "(.a * 1.0)" })
			},
		},
		{
			"/ over distinct attributes",
			func(n int) string { return arithmeticChain(n, func(int) string { return "/" }, distinctAttribute) },
			func(n int) string {
				return arithmeticChain(n, func(int) string { return "/" }, func(i int) string { return "(" + distinctAttribute(i) + " * 1.0)" })
			},
		},
		{
			"/ and % over distinct attributes",
			func(n int) string { return arithmeticChain(n, alternatingDivision, distinctAttribute) },
			func(n int) string {
				return arithmeticChain(n, alternatingDivision, func(i int) string { return "(" + distinctAttribute(i) + " * 1.0)" })
			},
		},
	}
	for _, shape := range shapes {
		for _, n := range arithmeticChainOperators {
			t.Run(shape.name+"/"+strconv.Itoa(n), func(t *testing.T) {
				analysis, run := arithmeticChainCost(ctx, t, s, shape.integer(n))
				if analysis > maxArithmeticChainAnalysis {
					t.Errorf("ClickHouse analysed the chain in %v, past %v", analysis, maxArithmeticChainAnalysis)
				}
				if n > arithmeticChainTwinOperators {
					t.Logf("analysis %v, wall %v", analysis, run())
					return
				}
				_, twin := arithmeticChainCost(ctx, t, s, shape.float(n))
				walls := costtest.ComparePaired(arithmeticChainWallPairs, arithmeticChainWallWarmup, twin, run)
				t.Logf("analysis %v, wall %v, float twin %v (%.2fx, pairs %.2f)", analysis, walls.After, walls.Before, walls.Ratio, walls.PairRatios)
				if walls.Ratio > arithmeticChainWallRatioMax {
					t.Errorf("the chain took %.2fx its float twin's wall (pairs %.2f), past %.1fx", walls.Ratio, walls.PairRatios, arithmeticChainWallRatioMax)
				}
			})
		}
	}
}

// arithmeticChainCost lowers query as /api/search does and returns the time
// ClickHouse takes to analyse its statement (EXPLAIN, which plans it and runs
// none of it) and a costtest.ComparePaired workload that runs it once and
// returns its wall time.
func arithmeticChainCost(ctx context.Context, t *testing.T, s *server, query string) (analysis time.Duration, run func() time.Duration) {
	t.Helper()
	expr, err := traceqlast.Parse(query)
	if err != nil {
		t.Fatalf("parse %.80q: %v", query, err)
	}
	plan, _, err := traceql_lower.LowerSearch(ctx, expr, schema.DefaultOTelTraces())
	if err != nil {
		t.Fatalf("lower %.80q: %v", query, err)
	}
	plan = optimizer.Default().Run(ctx, plan)
	sqlText, args, err := chsql.Emit(ctx, plan)
	if err != nil {
		t.Fatalf("emit %.80q: %v", query, err)
	}
	stmt := "SELECT count() FROM (" + strings.TrimRight(sqlText, "; \n") + ")"
	start := time.Now()
	rows, err := s.admin.Conn().Query(ctx, "EXPLAIN "+stmt, args...)
	if err != nil {
		t.Fatalf("explain %.80q: %v", query, err)
	}
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("explain %.80q: %v", query, err)
	}
	_ = rows.Close()
	analysis = time.Since(start)
	stmt += " SETTINGS use_query_condition_cache = 0"
	return analysis, func() time.Duration {
		t.Helper()
		start := time.Now()
		var count uint64
		if err := s.admin.Conn().QueryRow(ctx, stmt, args...).Scan(&count); err != nil {
			t.Fatalf("run %.80q: %v", query, err)
		}
		return time.Since(start)
	}
}
