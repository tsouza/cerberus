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

// maxFoldSQLBytesPerDistinctOperand is the most SQL a tall chain's statement
// may grow by for each distinct spanset filter it adds, once its arguments
// are written in. A distinct operand writes its own conjuncts once,
// `(`Duration` > 1234), `, 21 bytes, and its step's packed run, `250890, `, 8
// bytes: 28 to 30 bytes measured for each operator below, against about 300
// when each filter was written with its window in its flag column, in the
// operands' rows and in their trace-id bound (#4721). At this many bytes
// the tallest such chain the default size cap admits, about 5,700 operands,
// renders well within the emitted-statement bound.
const maxFoldSQLBytesPerDistinctOperand = 32

// distinctFoldOperandCounts are the chain heights
// TestSpansetChainFoldSQLGrowsByDistinctOperand measures the statement at,
// each against the first.
var distinctFoldOperandCounts = []int{1000, 2000, 4000}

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

// TestSpansetChainFoldSQLGrowsByDistinctOperand pins #4721: a tall chain of
// distinct spanset filters lowered as /api/search lowers it, over the search
// window and the spans table, renders a statement that grows by at most
// maxFoldSQLBytesPerDistinctOperand for each distinct operand, through the
// fold over shared marks; the tallest such chain the default size cap admits
// renders within the emitted-statement bound; and a tall chain repeating no
// more than MaxWrittenFoldOperands filters keeps the fold over the filters
// written where they are read.
func TestSpansetChainFoldSQLGrowsByDistinctOperand(t *testing.T) {
	t.Parallel()
	start, end := scanWindowEmitBounds()
	s := schema.DefaultOTelTraces()
	emitCtx := chsql.WithSpansTable(context.Background(), s.SpansTable)
	// statement emits q's search statement and returns its length once its
	// arguments are written in, whether the fold rendered it, and whether
	// the fold read shared marks.
	statement := func(t *testing.T, q string) (size int64, folded, shared bool) {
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
		return chsql.InlinedLength(sql, args), strings.Contains(sql, "`_sf_kept`"), strings.Contains(sql, "`_sf_marks`")
	}
	for _, op := range []string{">>", "~", "!>>", "&>>"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			tall := distinctFoldOperandCounts[0]
			// One filter fewer than MaxWrittenFoldOperands: the last operand
			// of a chain of structural relations reads the search window
			// where the others read the trace window, a distinct operand of
			// its own.
			repeating := chsql.MaxWrittenFoldOperands - 1
			if _, folded, shared := statement(t, distinctFoldChain(op, tall, repeating)); folded && shared {
				t.Errorf("a chain repeating %d filters read shared marks; want them written where they are read", repeating)
			}
			base := int64(0)
			for _, n := range distinctFoldOperandCounts {
				size, folded, shared := statement(t, distinctFoldChain(op, n, 0))
				if !folded || !shared {
					t.Errorf("%d distinct operands: rendered by the fold %t, over shared marks %t; want both", n, folded, shared)
				}
				if n == tall {
					base = size
					continue
				}
				perOperand := float64(size-base) / float64(n-tall)
				t.Logf("%d operands: %d bytes, %.1f bytes per operand past %d", n, size, perOperand, tall)
				if perOperand > maxFoldSQLBytesPerDistinctOperand {
					t.Errorf("%d operands: %.1f bytes per distinct operand past %d, past %d", n, perOperand, tall, maxFoldSQLBytesPerDistinctOperand)
				}
			}
			q, operands := distinctFoldChain(op, 1, 0), 1
			for next := " " + op + " { duration > 1 }"; len(q)+len(next) <= schema.DefaultMaxQueryExpressionSizeBytes; next = " " + op + " { duration > " + strconv.Itoa(operands) + " }" {
				q += next
				operands++
			}
			size, _, _ := statement(t, q)
			t.Logf("the size cap's tallest chain: %d operands, %d bytes of query, %d of statement", operands, len(q), size)
			if size > chsql.MaxEmittedSQLBytes {
				t.Errorf("the size cap's tallest chain, %d operands, renders %d bytes, past the %d-byte bound", operands, size, chsql.MaxEmittedSQLBytes)
			}
		})
	}
}
