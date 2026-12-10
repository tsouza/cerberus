package chsql_test

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
	tql "github.com/tsouza/cerberus/internal/traceql"
	"github.com/tsouza/cerberus/internal/traceql/ast"
)

// distinctOperandClass is a query of distinct operands #4753 or #4759
// measured: its head, the separator before each further operand and its
// tail, each operand format with N its number.
type distinctOperandClass struct {
	name, head, sep, format, tail string
}

// distinctOperandClasses are #4753's filters of distinct span-name
// comparisons, joined by `&&` and by `||`, and #4759's `>>` chains of
// distinct unscoped-attribute, resource-attribute, name, nested-set and
// event filters, and of `duration` filters, which already fit.
var distinctOperandClasses = []distinctOperandClass{
	{"&& filter", "{ ", " && ", `name > "aN"`, " }"},
	{"|| filter", "{ ", " || ", `name < "aN"`, " }"},
	{"unscoped chain", "", " >> ", "{ .a = N }", ""},
	{"resource chain", "", " >> ", "{ resource.a = N }", ""},
	{"name chain", "", " >> ", `{ name = "N" }`, ""},
	{"nested-set chain", "", " >> ", "{ nestedSetLeft > N }", ""},
	{"event chain", "", " >> ", "{ event.a = N }", ""},
	{"duration chain", "", " >> ", "{ duration > N }", ""},
}

// query is c's query of operands distinct operands, or, for 0, of as many
// as the default size cap admits; and how many it holds.
func (c distinctOperandClass) query(operands int) (string, int) {
	var b strings.Builder
	b.WriteString(c.head + strings.ReplaceAll(c.format, "N", "0"))
	n := 1
	for ; operands == 0 || n < operands; n++ {
		next := c.sep + strings.ReplaceAll(c.format, "N", strconv.Itoa(n))
		if b.Len()+len(next)+len(c.tail) > schema.DefaultMaxQueryExpressionSizeBytes {
			break
		}
		b.WriteString(next)
	}
	return b.String() + c.tail, n
}

// The most SQL the compact form (literal_tables.go) whose folds leave out
// their operands' disjunction writes for each distinct operand of a query of
// distinctOperandClasses, once its arguments are written in. A distinct
// operand writes its literal and a comma in each list of literals the
// statement declares, which is one for a filter, whose comparisons the
// matched-name column and both reads of the spans write over the same list,
// and at most two for a chain, whose fold's marks read one list and the
// matched-value columns another; and a chain's run of the fold, about 8
// bytes. Measured over 1,000 to 2,000 distinct operands:
// 9 bytes for each `name > "a1234"` comparison, and 13 to 23 for each chain
// operand, whatever its value's own SQL (an unscoped attribute's is about
// 100 bytes).
const (
	maxCompactSQLBytesPerDistinctComparison = 12
	maxCompactSQLBytesPerDistinctOperand    = 24
)

// compactGrowthOperands are the heights TestDistinctOperandSQLSize measures
// the compact form's growth between.
var compactGrowthOperands = [2]int{1_000, 2_000}

// TestDistinctOperandSQLSize pins #4753 and #4759: a query of
// distinctOperandClasses as tall as the default size cap admits, lowered as
// /api/search lowers it over the search window and the spans table,
// renders a statement within the emitted-statement bound once its
// arguments are written in; and its compact form whose folds leave out
// their operands' disjunction grows by at most
// maxCompactSQLBytesPerDistinctComparison for each distinct comparison of a
// filter, and maxCompactSQLBytesPerDistinctOperand for each distinct
// operand of a chain.
func TestDistinctOperandSQLSize(t *testing.T) {
	t.Parallel()
	start, end := scanWindowEmitBounds()
	s := schema.DefaultOTelTraces()
	emitCtx := chsql.WithSpansTable(context.Background(), s.SpansTable)
	plan := func(t *testing.T, q string) chplan.Node {
		t.Helper()
		expr, err := ast.Parse(q)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		ctx := tql.WithSearchWindow(tql.WithSearchTraceLimit(context.Background(), scanWindowEmitLimit), start, end)
		p, err := tql.Lower(ctx, expr, s)
		if err != nil {
			t.Fatalf("lower: %v", err)
		}
		return p
	}
	for _, c := range distinctOperandClasses {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			q, operands := c.query(0)
			sql, args, err := chsql.Emit(emitCtx, plan(t, q))
			if err != nil {
				t.Fatalf("%d distinct operands, %d bytes of query: %.300v", operands, len(q), err)
			}
			size := chsql.InlinedLength(sql, args)
			t.Logf("the size cap's tallest: %d operands, %d bytes of query, %d of statement", operands, len(q), size)
			if size > chsql.MaxEmittedSQLBytes {
				t.Errorf("%d distinct operands render %d bytes, past the %d-byte bound", operands, size, chsql.MaxEmittedSQLBytes)
			}
			var sizes [2]int64
			for i, n := range compactGrowthOperands {
				q, _ := c.query(n)
				sql, args, err := chsql.EmitCompact(emitCtx, plan(t, q))
				if err != nil {
					t.Fatalf("%d distinct operands: %.300v", n, err)
				}
				sizes[i] = chsql.InlinedLength(sql, args)
			}
			perOperand := float64(sizes[1]-sizes[0]) / float64(compactGrowthOperands[1]-compactGrowthOperands[0])
			ceiling := maxCompactSQLBytesPerDistinctOperand
			if c.head != "" {
				ceiling = maxCompactSQLBytesPerDistinctComparison
			}
			t.Logf("compact form: %d to %d bytes, %.1f bytes per operand", sizes[0], sizes[1], perOperand)
			if perOperand > float64(ceiling) {
				t.Errorf("the compact form grows by %.1f bytes per distinct operand, past %d", perOperand, ceiling)
			}
		})
	}
}
