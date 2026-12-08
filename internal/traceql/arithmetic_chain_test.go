package traceql_test

import (
	"context"
	"strconv"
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
// lengths where the lowering opens a second region of an integer chain and
// leaves a float chain to the nested lowering (maxNestedArithmeticLevels).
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

// shapedChainQuery is a spanset filter over n operators, the i-th (from 0)
// op(i) by operand(i), nested left.
func shapedChainQuery(n int, op, operand func(i int) string) string {
	var b strings.Builder
	b.WriteString("{ .a")
	for i := range n {
		b.WriteString(" " + op(i) + " " + operand(i))
	}
	b.WriteString(" > 1 }")
	return b.String()
}

// chainShapes are the integer chains whose lowering bound a value at nearly
// every operation and nested each binding in the one before it: `/` and `%`
// alternating, which raises each operation's error at the operation, and
// chains over a new attribute at each operation, whose integer value each
// operation reads in a float context too.
var chainShapes = []struct {
	name        string
	op, operand func(i int) string
}{
	{"/ and %", alternatingOp, func(int) string { return ".a" }},
	{"/ over distinct attributes", func(int) string { return "/" }, distinctOperand},
	{"/ and % over distinct attributes", alternatingOp, distinctOperand},
}

func alternatingOp(i int) string {
	if i%2 == 0 {
		return "/"
	}
	return "%"
}

func distinctOperand(i int) string { return ".x" + strconv.Itoa(i) }

// TestMixedAndDistinctChainLoweringIsLinear pins the plan and SQL of
// chainShapes growing linearly: doubling the chain at most doubles them, with
// linearGrowthCeiling's room. Each operation reads a value twice within a
// region, so an operator's own cost varies with where in its region it
// falls, and the doubling bounds it over the whole chain.
func TestMixedAndDistinctChainLoweringIsLinear(t *testing.T) {
	for _, shape := range chainShapes {
		for n := maxChainOperators / 4; n <= maxChainOperators/2; n++ {
			plan, sql := loweredSize(t, shapedChainQuery(n, shape.op, shape.operand))
			plan2, sql2 := loweredSize(t, shapedChainQuery(2*n, shape.op, shape.operand))
			if float64(plan2) > linearGrowthCeiling*float64(plan) || float64(sql2) > linearGrowthCeiling*float64(sql) {
				t.Fatalf("%s: %d operators lower to %d plan nodes and %d SQL bytes, %d operators to %d and %d",
					shape.name, n, plan, sql, 2*n, plan2, sql2)
			}
		}
	}
}

// maxArithmeticLambdaDepth is the deepest the lambdas of a lowered
// arithmetic expression nest: a region's (an arrayMap binding), and a run of
// `%`'s fold inside it.
const maxArithmeticLambdaDepth = 2

// TestArithmeticLambdasNestBoundedly pins that the lambdas the lowering of a
// long arithmetic expression writes nest no deeper than
// maxArithmeticLambdaDepth, whatever its length: a binding nested in the one
// before it costs ClickHouse's analysis more with each level, and ClickHouse
// refuses past its lambda depth. The chains are chainShapes, left- and
// right-nested chains of one operator, and #4680's negated sum.
func TestArithmeticLambdasNestBoundedly(t *testing.T) {
	queries := []string{negatedSumQuery(negatedSumOperators)}
	for _, shape := range chainShapes {
		queries = append(queries, shapedChainQuery(maxChainOperators, shape.op, shape.operand))
	}
	for _, op := range []string{"/", "%", "^", "+"} {
		queries = append(queries, chainQuery(op, maxChainOperators, false), chainQuery(op, maxChainOperators, true))
	}
	var depth func(e chplan.Expr) int
	depth = func(e chplan.Expr) int {
		deepest := 0
		chplan.InspectExpr(e, func(x chplan.Expr) bool {
			l, ok := x.(*chplan.Lambda)
			if !ok {
				return true
			}
			deepest = max(deepest, 1+depth(l.Body))
			return false
		})
		return deepest
	}
	for _, query := range queries {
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
				if d := depth(e); d > maxArithmeticLambdaDepth {
					t.Errorf("%.80q: lambdas nest %d deep, past %d", query, d, maxArithmeticLambdaDepth)
				}
			})
			return true
		})
	}
}
