package chsql

import (
	"math"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tsouza/cerberus/internal/chplan"
)

// parenthesisDepth is the deepest the parentheses of sql nest.
func parenthesisDepth(sql string) int {
	depth, deepest := 0, 0
	for _, r := range sql {
		switch r {
		case '(':
			depth++
			deepest = max(deepest, depth)
		case ')':
			depth--
		}
	}
	return deepest
}

// logicalChainOf is the left-deep chain of op over n comparisons of column x
// with a literal, the i-th with literal(i).
func logicalChainOf(op chplan.BinaryOp, n int, literal func(int) int64) chplan.Expr {
	comparison := func(i int) chplan.Expr {
		return &chplan.Binary{Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: "x"}, Right: &chplan.LitInt{V: literal(i)}}
	}
	chain := comparison(0)
	for i := 1; i < n; i++ {
		chain = &chplan.Binary{Op: op, Left: chain, Right: comparison(i)}
	}
	return chain
}

// logicalChainHeights are the chain lengths TestLogicalChainNesting renders:
// every length up to twice the nested limit, and lengths past a TraceQL
// filter's, up to the tallest the default size cap admits.
func logicalChainHeights() []int {
	var heights []int
	for n := 1; n <= 2*maxNestedLogicalOperands; n++ {
		heights = append(heights, n)
	}
	return append(heights, 1_000, 10_000, 100_000)
}

// TestLogicalChainNesting pins how deep the SQL of a chain of one logical
// operator nests as a function of its length n: n parenthesis levels up to
// maxNestedLogicalOperands operands, one per operator and one for each
// comparison, and two past it however long the chain, the call's and a
// comparison's. A chain repeating one comparison renders as the comparison
// alone past the limit; the distinct comparisons of a longer chain are each
// written once.
func TestLogicalChainNesting(t *testing.T) {
	t.Parallel()
	const callDepth = 2
	for op, fn := range logicalFunctions {
		for _, n := range logicalChainHeights() {
			sql, args := renderExpr(t, logicalChainOf(op, n, func(i int) int64 { return int64(i) }))
			want := n
			if n > maxNestedLogicalOperands {
				want = callDepth
				if !strings.HasPrefix(sql, fn+"(") {
					t.Errorf("%s × %d: %.80s…, want one %s(…) call", op, n, sql, fn)
				}
			}
			if got := parenthesisDepth(sql); got != want {
				t.Errorf("%s × %d: nests %d levels, want %d", op, n, got, want)
			}
			if len(args) != n {
				t.Errorf("%s × %d distinct comparisons: %d bound literals, want each once", op, n, len(args))
			}

			repeated, args := renderExpr(t, logicalChainOf(op, n, func(int) int64 { return 0 }))
			if n > maxNestedLogicalOperands && (repeated != "(`x` = ?)" || len(args) != 1) {
				t.Errorf("%s × %d of one comparison: %.80s… with %d literals, want the comparison alone", op, n, repeated, len(args))
			}
		}
	}
}

// TestLogicalChainKeepsOperandOrder pins that a long chain writes its
// distinct operands in the order the chain reads them, each where it first
// appears, whichever side of each operator they sit on.
func TestLogicalChainKeepsOperandOrder(t *testing.T) {
	t.Parallel()
	comparison := func(v int64) chplan.Expr {
		return &chplan.Binary{Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: "x"}, Right: &chplan.LitInt{V: v}}
	}
	// A right-deep chain whose operands, read left to right, cycle through
	// the literals 1, 2, 0.
	const cycle = 3
	chain := comparison(0)
	for i := 2 * maxNestedLogicalOperands; i > 0; i-- {
		chain = &chplan.Binary{Op: chplan.OpOr, Left: comparison(int64(i % cycle)), Right: chain}
	}
	sql, args := renderExpr(t, chain)
	if want := "or((`x` = ?), (`x` = ?), (`x` = ?))"; sql != want {
		t.Errorf("got %s, want %s", sql, want)
	}
	if firsts := []any{int64(1), int64(2), int64(0)}; !slices.Equal(args, firsts) {
		t.Errorf("literals %v, want %v", args, firsts)
	}
}

// hashedExprs are a value of every node kind exprKeys reads whole, each
// field set, so that a field the hash leaves out shows up as two values
// that differ in it and hash alike.
func hashedExprs() []chplan.Expr {
	x := &chplan.ColumnRef{Name: "x"}
	one := &chplan.LitInt{V: 1}
	return []chplan.Expr{
		&chplan.ColumnRef{Name: "x", Qualifier: "q"},
		&chplan.LitString{V: "s"},
		&chplan.InlineString{V: "s"},
		one,
		&chplan.LitFloat{V: 1.5},
		&chplan.LitBool{V: true},
		&chplan.LitNull{},
		&chplan.BareIdent{Name: "b"},
		&chplan.Binary{Op: chplan.OpEq, Left: x, Right: one},
		&chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{x}},
		&chplan.InList{Left: x, List: []chplan.Expr{one}, Negated: true},
		&chplan.MapAccess{Map: x, Key: one},
		&chplan.Subscript{Container: x, Key: one},
		&chplan.FieldAccess{Source: x, Path: "p", MaterializedColumn: "m", MaterializedColumnNumeric: true},
		&chplan.NestedArrayExists{Column: "c", SubField: "f", Key: "k", Op: chplan.OpEq, Value: one, Presence: 1, Numeric: true},
	}
}

// variantOf returns a copy of e that differs from it in its field i alone.
func variantOf(t *testing.T, e chplan.Expr, i int) chplan.Expr {
	t.Helper()
	v := reflect.New(reflect.TypeOf(e).Elem())
	v.Elem().Set(reflect.ValueOf(e).Elem())
	f := v.Elem().Field(i)
	switch {
	case f.Type() == reflect.TypeFor[chplan.Expr]():
		f.Set(reflect.ValueOf(chplan.Expr(&chplan.LitInt{V: 2})))
	case f.Type() == reflect.TypeFor[[]chplan.Expr]():
		f.Set(reflect.ValueOf([]chplan.Expr{&chplan.LitInt{V: 2}}))
	case f.Kind() == reflect.String:
		f.SetString(f.String() + "2")
	case f.Kind() == reflect.Bool:
		f.SetBool(!f.Bool())
	case f.CanInt():
		f.SetInt(f.Int() + 1)
	case f.CanFloat():
		f.SetFloat(f.Float() + 1)
	default:
		t.Fatalf("%T field %s: no variant for %v", e, v.Elem().Type().Field(i).Name, f.Type())
	}
	return v.Interface().(chplan.Expr)
}

// TestExprKeysReadEveryField pins that the hash distinctExprs buckets
// operands by reads every field of each node kind it reads whole: two
// values that differ in any one field hash apart, so only true duplicates
// are compared.
func TestExprKeysReadEveryField(t *testing.T) {
	t.Parallel()
	keys := newExprKeys()
	for _, e := range hashedExprs() {
		base := keys.of(e)
		if !base.exact {
			t.Errorf("%T is not read whole", e)
			continue
		}
		for i := range reflect.TypeOf(e).Elem().NumField() {
			if variant := keys.of(variantOf(t, e, i)); variant.hash == base.hash {
				t.Errorf("%T differing in %s hashes alike", e, reflect.TypeOf(e).Elem().Field(i).Name)
			}
		}
	}
	if keys.of(&chplan.LitFloat{V: math.Copysign(0, -1)}).exact {
		t.Error("a negative zero, which Equal takes for zero, is read whole")
	}
}

// chainCostHeight is the size, in operands or levels, at which
// TestLogicalChainCostIsLinear compares a shape's cost with its cost at a
// chainCostGrowth-th of it; chainCostRun is the operands of each level of
// the nested shape, a long chain each.
const chainCostHeight, chainCostGrowth, chainCostRun = 32_000, 8, maxNestedLogicalOperands + 1

// chainCostGrowthExponentCeiling bounds how fast the cost may grow with the
// shape: cost ∝ size^exponent, so a linear cost has exponent 1 and grows
// eightfold for chainCostGrowth, and a quadratic one has exponent 2 and
// grows sixty-fourfold. 1.5 sits halfway between them on a log scale,
// 22.6-fold. The measurement counts the rendering's own CPU time and
// nothing else (threadCPU), so a linear cost needs no room past eightfold
// for other work the process does meanwhile.
const chainCostGrowthExponentCeiling = 1.5

// chainCostRuns is how many times each cost is measured; the least is kept.
const chainCostRuns = 5

// threadCPU is the CPU time the calling thread has spent, in user and
// system mode. With the goroutine locked to its thread and the collector
// stopped, it counts the rendering's own work and nothing else the process
// runs meanwhile: not the threads libchdb starts in the chdb build, nor the
// collector's workers, which the process's CPU time counts.
func threadCPU(t *testing.T) time.Duration {
	t.Helper()
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &ts); err != nil {
		t.Fatalf("clock_gettime(CLOCK_THREAD_CPUTIME_ID): %v", err)
	}
	return time.Duration(ts.Nano())
}

// TestLogicalChainCostIsLinear pins that rendering a long chain costs CPU
// time linear in its operands: a chain of distinct operands of a kind the
// hash reads whole (event attribute comparisons), one of a kind it does not
// (line filters), which are kept without comparing them, and chains nested
// level within level, whose nodes are hashed once however many chains hold
// them. Not parallel: the measurement locks the goroutine to its thread
// and stops the collector.
func TestLogicalChainCostIsLinear(t *testing.T) {
	shapes := map[string]func(n int) chplan.Expr{
		"event comparisons": func(n int) chplan.Expr {
			return chainOf(chplan.OpAnd, n, func(i int) chplan.Expr {
				return &chplan.NestedArrayExists{Column: "Events", SubField: "Attributes", Key: "k" + strconv.Itoa(i), Op: chplan.OpEq, Value: &chplan.LitString{V: "v"}}
			})
		},
		"line filters": func(n int) chplan.Expr {
			return chainOf(chplan.OpAnd, n, func(i int) chplan.Expr {
				return &chplan.LineContent{Source: &chplan.ColumnRef{Name: "Body"}, Pattern: "p" + strconv.Itoa(i)}
			})
		},
		"nested chains": func(n int) chplan.Expr {
			var inner chplan.Expr = &chplan.LitBool{V: true}
			for level := range n / chainCostRun {
				op := chplan.OpAnd
				if level%2 == 1 {
					op = chplan.OpOr
				}
				inner = chainOf(op, chainCostRun, func(i int) chplan.Expr {
					if i == 0 {
						return inner
					}
					return &chplan.Binary{Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: "x"}, Right: &chplan.LitInt{V: int64(level*chainCostRun + i)}}
				})
			}
			return inner
		},
	}
	// The collector runs between the measurements, not during them, and the
	// rendering starts no goroutine, so its whole cost is spent on the
	// thread the goroutine is locked to.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	ceiling := math.Pow(chainCostGrowth, chainCostGrowthExponentCeiling)
	for name, shape := range shapes {
		cost := func(n int) time.Duration {
			e := shape(n)
			best := time.Duration(math.MaxInt64)
			for range chainCostRuns {
				runtime.GC()
				start := threadCPU(t)
				if err := NewBuilder().Expr(e); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				best = min(best, threadCPU(t)-start)
			}
			return best
		}
		small, large := cost(chainCostHeight/chainCostGrowth), cost(chainCostHeight)
		growth := float64(large) / float64(small)
		t.Logf("%s: %v at %d, %v at %d: %.2fx", name, small, chainCostHeight/chainCostGrowth, large, chainCostHeight, growth)
		if growth > ceiling {
			t.Errorf("%s: rendering took %v at %d and %v at %d: %.1fx for %dx the operands, exponent %.2f, past %.1fx (exponent %.1f)",
				name, small, chainCostHeight/chainCostGrowth, large, chainCostHeight, growth, chainCostGrowth,
				math.Log(growth)/math.Log(chainCostGrowth), ceiling, chainCostGrowthExponentCeiling)
		}
	}
}

// chainOf is the left-deep chain of op over n operands, the i-th operand(i).
func chainOf(op chplan.BinaryOp, n int, operand func(int) chplan.Expr) chplan.Expr {
	chain := operand(0)
	for i := 1; i < n; i++ {
		chain = &chplan.Binary{Op: op, Left: chain, Right: operand(i)}
	}
	return chain
}
