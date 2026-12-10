//go:build chdb

package chsql_test

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/chdb-io/chdb-go/chdb"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
	tql "github.com/tsouza/cerberus/internal/traceql"
	"github.com/tsouza/cerberus/internal/traceql/ast"
	"github.com/tsouza/cerberus/test/perf/profile"
)

// nestedSetChainOperands are the heights of the chains of distinct
// nested-set filters TestNestedSetChainCost_ChDB reads: the tallest `>>`
// chain whose relational statement keeps within the emitted-statement bound,
// and a taller `||` chain that does too.
var nestedSetChainOperands = map[string]int{">>": 10, "||": 20}

// The most rows, and wall time, the search statement of a chain of
// nestedSetChainOperands distinct nested-set filters may read, as a
// multiple of the search statement of one such filter over the same spans.
//
// The fold reads its operands' spans through one numbering of the trace
// window, read once for each of its relation's readings, and the numbering
// above the chain scopes its walk by one scan of them. Measured on
// ClickHouse 26.8 over foldCostSeed, the `>>` chain of ten read 979,307 rows
// (8.1 times the single filter's 120,620) in 4.7 s (10 times its 0.45 s);
// written relationally, a numbering per operand, it read 14,166,340 rows
// (117 times) in 44.3 s (98 times). chDB 26.5 on a loaded host measured
// 7.9 and 20.5 times. Each bound lies between the two forms, well clear of
// both.
const (
	maxNestedSetChainRowsRatio = 30
	maxNestedSetChainWallRatio = 45
)

// TestNestedSetChainCost_ChDB pins #4759's perf obligation for chains of
// nested-set filters: the search statement of each chain of
// nestedSetChainOperands, the tallest a relational rendering answers within
// the statement bound, reads at most maxNestedSetChainRowsRatio times the
// rows, and takes at most maxNestedSetChainWallRatio times the wall, of
// the search statement of one nested-set filter.
func TestNestedSetChainCost_ChDB(t *testing.T) {
	sess, err := chdb.NewSession("")
	if err != nil {
		t.Fatalf("open chdb session: %v", err)
	}
	t.Cleanup(func() { _, _ = foldQuery(sess, "DROP TABLE IF EXISTS otel_traces") })
	for _, stmt := range []string{"DROP TABLE IF EXISTS otel_traces", foldCostDDL, foldCostSeed()} {
		if _, err := foldQuery(sess, stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	start, end := scanWindowEmitBounds()
	s := schema.DefaultOTelTraces()
	emitCtx := chsql.WithSpansTable(context.Background(), s.SpansTable)
	// counted renders q's search statement as a count of its rows, its
	// arguments written in: the session binds none.
	counted := func(t *testing.T, q string) string {
		t.Helper()
		expr, err := ast.Parse(q)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		ctx := tql.WithSearchWindow(tql.WithSearchTraceLimit(context.Background(), scanWindowEmitLimit), start, end)
		plan, err := tql.Lower(ctx, expr, s)
		if err != nil {
			t.Fatalf("lower: %v", err)
		}
		sql, args, err := chsql.Emit(emitCtx, plan)
		if err != nil {
			t.Fatalf("emit: %.300v", err)
		}
		return "SELECT count() FROM (" + profile.InlineArgs(sql, args) + ")"
	}
	filter := func(k int) string { return "{ nestedSetLeft > " + strconv.Itoa(k) + " }" }
	singleWall, singleRows := foldBestRun(t, sess, counted(t, filter(0)))
	for op, operands := range nestedSetChainOperands {
		t.Run(op, func(t *testing.T) {
			parts := make([]string, operands)
			for k := range parts {
				parts[k] = filter(k)
			}
			chain := counted(t, strings.Join(parts, " "+op+" "))
			if !strings.Contains(chain, "_sf_kept") {
				t.Fatalf("a chain of %d nested-set filters did not render through the fold", operands)
			}
			wall, rows := foldBestRun(t, sess, chain)
			t.Logf("a chain of %d: %d rows, %.3fs; one filter: %d rows, %.3fs", operands, rows, wall, singleRows, singleWall)
			if rows > maxNestedSetChainRowsRatio*singleRows {
				t.Errorf("a chain of %d nested-set filters read %d rows, past %d times one filter's %d", operands, rows, maxNestedSetChainRowsRatio, singleRows)
			}
			if wall > maxNestedSetChainWallRatio*singleWall {
				t.Errorf("a chain of %d nested-set filters took %.3fs, past %d times one filter's %.3fs", operands, wall, maxNestedSetChainWallRatio, singleWall)
			}
		})
	}
}
