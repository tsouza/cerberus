package chsql_test

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
	tql "github.com/tsouza/cerberus/internal/traceql"
	"github.com/tsouza/cerberus/internal/traceql/ast"
)

// The most SQL a tall chain's statement may hold for each distinct
// `{ duration > k }` filter it reads, once its arguments are written in.
//
// Past the emitted-statement bound, the marks leave the operands'
// disjunction out and write a run of operands of one comparison template as
// one array expression over their literals (#4775), so a distinct operand
// writes its literal, `1234, `, 6 bytes, and its step's packed run,
// `250890, `, 8 bytes: the tallest such chain the default size cap admits
// measured 14.3 to 15.3 bytes for each, against 28 to 30 when each mark
// wrote its own comparison, `(`Duration` > 1234), `, and about 300 when
// each filter was written with its window in its flag column, in the
// operands' rows and in their trace-id bound (#4721).
// maxFoldSQLBytesPerDistinctOperand leaves it well within the
// emitted-statement bound, and below a comparison written per operand.
//
// A statement within the bound writes each operand's filter once more in
// the disjunction ClickHouse prunes the operands' rows by, for each reading
// of those rows: once for a relation that answers with its right side's
// rows, twice for a union relation, which answers with the rows of both. It
// measured 49 to 51 bytes for each distinct operand, and 72 for `&>>`.
const (
	maxFoldSQLBytesPerDistinctOperand       = 20
	maxPrunedFoldSQLBytesPerDistinctOperand = 80
)

// distinctFoldOperandCounts are the chain heights
// TestSpansetChainFoldSQLGrowsByDistinctOperand measures the statement's
// growth between.
var distinctFoldOperandCounts = [2]int{1000, 2000}

// distinctFoldChain is the chain of op whose operands are the distinct
// filters `{ duration > 0 }` to `{ duration > operands-1 }`; repeating
// filters, when not 0, repeats them every repeating operands instead.
func distinctFoldChain(op string, operands, repeating int) string {
	var b strings.Builder
	b.WriteString("{ duration > 0 }")
	for i := 1; i < operands; i++ {
		k := i
		if repeating > 0 {
			k %= repeating
		}
		b.WriteString(" " + op + " { duration > " + strconv.Itoa(k) + " }")
	}
	return b.String()
}

// TestSpansetChainFoldSQLGrowsByDistinctOperand pins #4721 and #4775: a
// tall chain of distinct spanset filters lowered as /api/search lowers it,
// over the search window and the spans table, renders through the fold over
// shared marks a statement that grows by at most
// maxPrunedFoldSQLBytesPerDistinctOperand for each distinct operand within
// the emitted-statement bound; the tallest such chain the default size cap
// admits renders within the bound in at most
// maxFoldSQLBytesPerDistinctOperand for each, its marks one array
// expression over the operands' literals; and a tall chain repeating no
// more than MaxWrittenFoldOperands filters keeps the fold over the filters
// written where they are read.
func TestSpansetChainFoldSQLGrowsByDistinctOperand(t *testing.T) {
	t.Parallel()
	start, end := scanWindowEmitBounds()
	s := schema.DefaultOTelTraces()
	emitCtx := chsql.WithSpansTable(context.Background(), s.SpansTable)
	// statement emits q's search statement and returns its length once its
	// arguments are written in, and whether the fold read shared marks.
	statement := func(t *testing.T, q string) (int64, bool) {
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
			t.Fatalf("%d bytes of query: %.300v", len(q), err)
		}
		if !strings.Contains(sql, "`_sf_kept`") {
			t.Fatalf("%d bytes of query: not rendered by the fold", len(q))
		}
		return chsql.InlinedLength(sql, args), strings.Contains(sql, "`_sf_marks`")
	}
	for _, op := range []string{">>", "~", "!>>", "&>>"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			// One filter fewer than MaxWrittenFoldOperands: the last operand
			// of a chain of structural relations reads the search window
			// where the others read the trace window, a distinct operand of
			// its own.
			repeating := chsql.MaxWrittenFoldOperands - 1
			if _, shared := statement(t, distinctFoldChain(op, distinctFoldOperandCounts[0], repeating)); shared {
				t.Errorf("a chain repeating %d filters read shared marks; want them written where they are read", repeating)
			}
			var sizes [2]int64
			for i, n := range distinctFoldOperandCounts {
				size, shared := statement(t, distinctFoldChain(op, n, 0))
				if !shared {
					t.Errorf("%d distinct operands: the fold did not read shared marks", n)
				}
				sizes[i] = size
			}
			perOperand := float64(sizes[1]-sizes[0]) / float64(distinctFoldOperandCounts[1]-distinctFoldOperandCounts[0])
			t.Logf("%d to %d operands: %d to %d bytes, %.1f bytes per operand", distinctFoldOperandCounts[0], distinctFoldOperandCounts[1], sizes[0], sizes[1], perOperand)
			if perOperand > maxPrunedFoldSQLBytesPerDistinctOperand {
				t.Errorf("%.1f bytes per distinct operand, past %d", perOperand, maxPrunedFoldSQLBytesPerDistinctOperand)
			}
			q, operands := distinctFoldChain(op, 1, 0), 1
			for next := " " + op + " { duration > 1 }"; len(q)+len(next) <= schema.DefaultMaxQueryExpressionSizeBytes; next = " " + op + " { duration > " + strconv.Itoa(operands) + " }" {
				q += next
				operands++
			}
			size, _ := statement(t, q)
			t.Logf("the size cap's tallest chain: %d operands, %d bytes of query, %d of statement", operands, len(q), size)
			if size > chsql.MaxEmittedSQLBytes {
				t.Errorf("the size cap's tallest chain, %d operands, renders %d bytes, past the %d-byte bound", operands, size, chsql.MaxEmittedSQLBytes)
			}
			if perOperand := float64(size) / float64(operands); perOperand > maxFoldSQLBytesPerDistinctOperand {
				t.Errorf("the size cap's tallest chain, %d operands, renders %.1f bytes for each, past %d", operands, perOperand, maxFoldSQLBytesPerDistinctOperand)
			}
		})
	}
}
