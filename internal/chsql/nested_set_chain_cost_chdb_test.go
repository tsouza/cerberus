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

// nestedSetChainBaseOperands is the height of the chain each chain of
// nestedSetChainOperands is measured against: the same operation over the
// first of its filters, a chain short enough to render relationally, one
// numbering per operand, as every height did before the fold read them.
const nestedSetChainBaseOperands = 2

// The most rows, and wall time, the search statement of a chain of
// nestedSetChainOperands distinct nested-set filters may read, as a
// multiple of the search statement of the chain of
// nestedSetChainBaseOperands of them.
//
// The fold reads its operands' spans through one numbering of the trace
// window, read once for each of its relation's readings, and the numbering
// above the chain scopes its walk by one scan of them, so its cost holds
// about level with the chain's height. Measured on ClickHouse 26.8 over
// foldCostSeed, against the chain of two (1,812,740 rows in 1.34 s for `>>`,
// 1,503,260 rows in 1.00 s for `||`), the `>>` chain of ten read 0.54 times
// the rows in 0.94 times the wall, and the `||` chain of twenty 0.60 times
// the rows in 1.8 times the wall; written relationally, a numbering per
// operand, they read 7.8 and 9.5 times the rows in 20 times the wall. chDB
// 26.5 measured 0.53 and 0.60 times the rows in 1.75 and 1.49 times the
// wall, and the relational `>>` chain of ten spilled past its temporary
// disk. The baseline is a chain rather than one filter because a
// statement of one filter is a single scan, which a runner's cores speed
// up as they do not the fold: one filter's wall came to 20 to 46 times
// smaller than the chain of ten's across hosts. Each bound lies between
// the two forms, well clear of both.
const (
	maxNestedSetChainRowsRatio = 2
	maxNestedSetChainWallRatio = 6
)

// TestNestedSetChainCost_ChDB pins #4759's perf obligation for chains of
// nested-set filters: the search statement of each chain of
// nestedSetChainOperands, the tallest a relational rendering answers within
// the statement bound, renders through the fold and reads at most
// maxNestedSetChainRowsRatio times the rows, and takes at most
// maxNestedSetChainWallRatio times the wall, of the search statement of the
// chain of nestedSetChainBaseOperands of the same operation, which renders
// relationally.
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
	chainOf := func(op string, operands int) string {
		parts := make([]string, operands)
		for k := range parts {
			parts[k] = filter(k)
		}
		return counted(t, strings.Join(parts, " "+op+" "))
	}
	for op, operands := range nestedSetChainOperands {
		t.Run(op, func(t *testing.T) {
			base := chainOf(op, nestedSetChainBaseOperands)
			if strings.Contains(base, "_sf_kept") {
				t.Fatalf("a chain of %d nested-set filters rendered through the fold", nestedSetChainBaseOperands)
			}
			chain := chainOf(op, operands)
			if !strings.Contains(chain, "_sf_kept") {
				t.Fatalf("a chain of %d nested-set filters did not render through the fold", operands)
			}
			walls, baseRows, rows := foldCompare(t, sess, base, chain)
			t.Logf("a chain of %d: %d rows, %v; a chain of %d: %d rows, %v; %.2fx (pairs %.2f)",
				operands, rows, walls.After, nestedSetChainBaseOperands, baseRows, walls.Before, walls.Ratio, walls.PairRatios)
			if rows > maxNestedSetChainRowsRatio*baseRows {
				t.Errorf("a chain of %d nested-set filters read %d rows, past %d times the chain of %d's %d", operands, rows, maxNestedSetChainRowsRatio, nestedSetChainBaseOperands, baseRows)
			}
			if walls.Ratio > maxNestedSetChainWallRatio {
				t.Errorf("a chain of %d nested-set filters took %.2fx the chain of %d's wall (%v against %v, pairs %.2f), past %dx",
					operands, walls.Ratio, nestedSetChainBaseOperands, walls.After, walls.Before, walls.PairRatios, maxNestedSetChainWallRatio)
			}
		})
	}
}
