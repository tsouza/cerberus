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

// maxFoldSQLBytesPerDistinctOperand is the most SQL a tall chain's
// statement may hold for each distinct `{ duration > k }` filter it reads,
// once its arguments are written in.
//
// A distinct operand writes its literal in the list of literals its mark's
// run of one template reads, `250890, `, and its step's packed run, 8
// bytes; within the emitted-statement bound, it writes its literal once more
// in the list the disjunction ClickHouse prunes the operands' rows by reads,
// for each reading of those rows. It measured 19 to 27 bytes for each
// distinct operand, against about 300 when each filter was written with its
// window in its flag column, in the operands' rows and in their trace-id
// bound (#4721), and 49 to 72 when each was written whole in its mark and in
// the disjunction (#4886). It leaves the tallest chain the default size cap
// admits well within the emitted-statement bound.
const maxFoldSQLBytesPerDistinctOperand = 32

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

// TestSpansetChainFoldSQLGrowsByDistinctOperand pins #4721: a tall chain of
// distinct spanset filters lowered as /api/search lowers it, over the search
// window and the spans table, renders through the fold over shared marks a
// statement that grows by at most maxFoldSQLBytesPerDistinctOperand for
// each distinct operand within the emitted-statement bound; the tallest such
// chain the default size cap admits renders within the bound in at most
// maxFoldSQLBytesPerDistinctOperand for each; and a tall chain repeating no
// more than MaxWrittenFoldOperands filters keeps the fold over the filters
// written where they are read.
func TestSpansetChainFoldSQLGrowsByDistinctOperand(t *testing.T) {
	t.Parallel()
	// statement emits q's search statement and returns its length once its
	// arguments are written in, and whether the fold read shared marks.
	statement := func(t *testing.T, q string) (int64, bool) {
		t.Helper()
		sql, args := foldSearchStatement(t, q)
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
			if perOperand > maxFoldSQLBytesPerDistinctOperand {
				t.Errorf("%.1f bytes per distinct operand, past %d", perOperand, maxFoldSQLBytesPerDistinctOperand)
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

// foldSearchStatement emits q's search statement as /api/search lowers it,
// over the search window and the spans table, and fails unless the fold
// renders it.
func foldSearchStatement(t *testing.T, q string) (string, []any) {
	t.Helper()
	start, end := scanWindowEmitBounds()
	s := schema.DefaultOTelTraces()
	expr, err := ast.Parse(q)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ctx := tql.WithSearchWindow(tql.WithSearchTraceLimit(context.Background(), scanWindowEmitLimit), start, end)
	plan, err := tql.Lower(ctx, expr, s)
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	sql, args, err := chsql.Emit(chsql.WithSpansTable(context.Background(), s.SpansTable), plan)
	if err != nil {
		t.Fatalf("%d bytes of query: %.300v", len(q), err)
	}
	if !strings.Contains(sql, "`_sf_kept`") {
		t.Fatalf("%d bytes of query: not rendered by the fold", len(q))
	}
	return sql, args
}

// foldRowsRelation starts the declaration of the fold's operands' marked
// rows, the relation ClickHouse reads at each of the statement's readings of
// it.
const foldRowsRelation = "WITH _sf_rows_"

// foldRowsDeclaration returns the body of sql's declaration of the fold's
// marked rows, from foldRowsRelation to the parenthesis that closes it.
func foldRowsDeclaration(t *testing.T, sql string) string {
	t.Helper()
	start := strings.Index(sql, foldRowsRelation)
	if start < 0 {
		t.Fatalf("the fold declared no marked rows (%q)", foldRowsRelation)
	}
	depth := 0
	for i := start; i < len(sql); i++ {
		switch sql[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return sql[start : i+1]
			}
		}
	}
	t.Fatalf("the declaration of the fold's marked rows is not closed")
	return ""
}

// foldTemplateClasses are classes of spanset filters, each a filter of
// one literal (format, its N the literal), and the text the statement
// writes for each reading of the value the class's filters compare. Their
// comparisons are short, so that a fold over thousands of them written
// whole keeps within the emitted-statement bound.
var foldTemplateClasses = []struct {
	format, value string
}{
	{`name = "N"`, "`SpanName`"},
	{"nestedSetLeft > N", "`__cerberus_ns_left`"},
	{"duration > N", "`Duration`"},
}

// TestSpansetChainFoldReadsEachTemplateOnce pins #4886: the fold over a
// union of distinct filters of one template under a descendant relation,
// `({ f(0) } || { f(1) } || …) >> { f(n) }`, reads the value the filters
// compare as many times for 2,000 operands as for 1,000 in the declaration
// of the operands' marked rows (foldRowsDeclaration). The
// comparisons of one template are one predicate over their literals in the
// operands' marks and in the disjunction ClickHouse prunes their rows by.
// Written whole, each comparison is a node ClickHouse analyses at each
// reading of the marked rows: a cap-height chain of `name` filters took
// minutes on chDB where a chain of attribute filters, whose statement is
// past the bound in that form, took seconds.
func TestSpansetChainFoldReadsEachTemplateOnce(t *testing.T) {
	t.Parallel()
	for _, c := range foldTemplateClasses {
		t.Run(c.format, func(t *testing.T) {
			t.Parallel()
			filter := func(k int) string { return "{ " + strings.ReplaceAll(c.format, "N", strconv.Itoa(k)) + " }" }
			var readings [2]int
			for i, n := range distinctFoldOperandCounts {
				var b strings.Builder
				b.WriteString("(" + filter(0))
				for k := 1; k < n; k++ {
					b.WriteString(" || " + filter(k))
				}
				b.WriteString(") >> " + filter(n))
				sql, _ := foldSearchStatement(t, b.String())
				readings[i] = strings.Count(foldRowsDeclaration(t, sql), c.value)
			}
			if readings[1] != readings[0] {
				t.Errorf("%s read %d times for %d operands and %d times for %d; want as many", c.value,
					readings[0], distinctFoldOperandCounts[0], readings[1], distinctFoldOperandCounts[1])
			}
		})
	}
}
