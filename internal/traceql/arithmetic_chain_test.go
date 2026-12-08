package traceql_test

import (
	"context"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/traceql"
	tempo "github.com/tsouza/cerberus/internal/traceql/ast"
)

// loweredSize lowers query as /api/search does and returns its plan's
// expression-node count and its emitted statement's length.
func loweredSize(t *testing.T, query string) (planNodes, sqlBytes int) {
	t.Helper()
	expr, err := tempo.Parse(query)
	if err != nil {
		t.Fatalf("Parse(%.80q): %v", query, err)
	}
	plan, _, err := traceql.LowerSearch(context.Background(), expr, schema.DefaultOTelTraces())
	if err != nil {
		t.Fatalf("LowerSearch(%.80q): %v", query, err)
	}
	chplan.WalkDeep(plan, func(n chplan.Node) bool {
		chplan.InspectNodeExprs(n, func(e chplan.Expr) {
			chplan.InspectExpr(e, func(chplan.Expr) bool {
				planNodes++
				return true
			})
		})
		return true
	})
	sql, _, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit(%.80q): %v", query, err)
	}
	return planNodes, len(sql)
}

// chainQuery is a spanset filter over n operators op between n+1 reads of
// .a, nested left (`.a / .a / .a`) or right (`.a / (.a / .a)`).
func chainQuery(op string, n int, right bool) string {
	if right {
		return "{ " + strings.Repeat(".a "+op+" (", n) + ".a" + strings.Repeat(")", n) + " > 1 }"
	}
	return "{ .a" + strings.Repeat(" "+op+" .a", n) + " > 1 }"
}

// maxChainOperators is the longest chain the linearity pin lowers, past the
// lengths where the lowering binds a repeated attribute read and nests a
// first binding (maxInlineAttributeReads, maxNestedArithmeticLevels).
const maxChainOperators = 160

// TestIntegerArithmeticChainLoweringIsLinear pins #4678: the lowered plan
// and the emitted SQL of a chain of integer `/`, `%` or `^` grow linearly
// with the chain, left- and right-nested. Past the operators lowered with
// their operands repeated at each operation, each operator adds at most what
// the whole one-operator query costs, a bound independent of the chain's
// length. Lowering every operand twice at each operation grew the plan of a
// right-nested `/` chain twofold per operator.
func TestIntegerArithmeticChainLoweringIsLinear(t *testing.T) {
	for _, op := range []string{"/", "%", "^"} {
		for _, right := range []bool{false, true} {
			onePlan, oneSQL := loweredSize(t, chainQuery(op, 1, right))
			prevPlan, prevSQL := loweredSize(t, chainQuery(op, traceql.MaxInlineArithmeticOperators+1, right))
			for n := traceql.MaxInlineArithmeticOperators + 2; n <= maxChainOperators; n++ {
				plan, sql := loweredSize(t, chainQuery(op, n, right))
				if plan-prevPlan > onePlan || sql-prevSQL > oneSQL {
					t.Fatalf("%s, right=%t: operator %d adds %d plan nodes and %d SQL bytes, past the one-operator query's %d and %d",
						op, right, n, plan-prevPlan, sql-prevSQL, onePlan, oneSQL)
				}
				prevPlan, prevSQL = plan, sql
			}
		}
	}
}

// negatedSumQuery is #4680's shape: n unary minuses over a sum of n+1 reads
// of .a.
func negatedSumQuery(n int) string {
	return "{ " + strings.Repeat("-", n) + "(.a" + strings.Repeat(" + .a", n) + ") = 1 }"
}

// The sizes negatedSumQuery is pinned at: a long run and twice it. The
// parser, as Tempo's, reads a sum this long with some of its operands
// missing, about four in five kept at either size, so the work still
// doubles.
const (
	negatedSumOperators       = 2000
	negatedSumDoubleOperators = 2 * negatedSumOperators
)

// linearGrowthCeiling is the most a linear cost may grow when the query
// doubles: twice, with room for the allocator's rounding. A cost quadratic
// in the query grows fourfold.
const linearGrowthCeiling = 2.5

// TestNegatedSumLoweringIsLinear pins #4680: parsing and lowering a run of
// unary minuses over a long sum costs allocations linear in the query, and
// its plan and SQL grow linearly too. Each operator converting the whole
// chain beneath it again, and each AST node rendering or retyping its whole
// subtree, made it quadratic.
func TestNegatedSumLoweringIsLinear(t *testing.T) {
	cost := func(n int) float64 {
		query := negatedSumQuery(n)
		return testing.AllocsPerRun(1, func() {
			expr, err := tempo.Parse(query)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if _, _, err := traceql.LowerSearch(context.Background(), expr, schema.DefaultOTelTraces()); err != nil {
				t.Fatalf("LowerSearch: %v", err)
			}
		})
	}
	single, double := cost(negatedSumOperators), cost(negatedSumDoubleOperators)
	if double > linearGrowthCeiling*single {
		t.Errorf("parse and lower allocate %.0f times at n=%d and %.0f at n=%d: %.2fx for twice the query, past %.1fx",
			single, negatedSumOperators, double, negatedSumDoubleOperators, double/single, linearGrowthCeiling)
	}
	plan, sql := loweredSize(t, negatedSumQuery(negatedSumOperators))
	plan2, sql2 := loweredSize(t, negatedSumQuery(negatedSumDoubleOperators))
	if float64(plan2) > linearGrowthCeiling*float64(plan) || float64(sql2) > linearGrowthCeiling*float64(sql) {
		t.Errorf("plan %d -> %d nodes, SQL %d -> %d bytes for twice the query", plan, plan2, sql, sql2)
	}
}
