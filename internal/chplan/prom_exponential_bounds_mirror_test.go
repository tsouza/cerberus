package chplan_test

import (
	"maps"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

// The SQL mirrors of ExponentialBucketBound and math.Log2 are expression
// trees. prom_exponential_bounds_chdb_test.go runs them on ClickHouse;
// the tests below evaluate the same trees with ClickHouse's semantics for
// the handful of functions they use, so the untagged suite holds each
// mirror to its Go reference value at the indices, schemas and inputs
// where a branch or a constant of the mirror decides the answer.

// mirrorEval evaluates mirror trees. Integers are int64 or uint64, as
// ClickHouse types them; every other number is a float64. pows counts the
// pow() calls the evaluated branches made.
type mirrorEval struct {
	t    *testing.T
	pows int
}

// eval returns e's value with the identifiers of env bound.
func (m *mirrorEval) eval(e chplan.Expr, env map[string]any) any {
	m.t.Helper()
	switch v := e.(type) {
	case *chplan.LitInt:
		return v.V
	case *chplan.LitFloat:
		return v.V
	case *chplan.LitString:
		return v.V
	case *chplan.BareIdent:
		return m.bound(v.Name, env)
	case *chplan.ColumnRef:
		return m.bound(v.Name, env)
	case *chplan.Binary:
		return m.binary(v, env)
	case *chplan.FuncCall:
		return m.call(v, env)
	}
	m.t.Fatalf("mirror evaluation: unsupported expression %T", e)
	return nil
}

// bound is the value env binds name to.
func (m *mirrorEval) bound(name string, env map[string]any) any {
	m.t.Helper()
	v, ok := env[name]
	if !ok {
		m.t.Fatalf("mirror evaluation: %s is not bound", name)
	}
	return v
}

// binary evaluates an operator: integer arithmetic over two integers, float
// arithmetic otherwise, and `/` always in floats, as ClickHouse divides.
func (m *mirrorEval) binary(b *chplan.Binary, env map[string]any) any {
	m.t.Helper()
	l, r := m.eval(b.Left, env), m.eval(b.Right, env)
	switch b.Op {
	case chplan.OpAnd:
		return m.boolean(l) && m.boolean(r)
	case chplan.OpOr:
		return m.boolean(l) || m.boolean(r)
	case chplan.OpEq, chplan.OpLt, chplan.OpLe, chplan.OpGt, chplan.OpGe:
		return compareMirror(b.Op, m.float(l), m.float(r))
	case chplan.OpDiv:
		return m.float(l) / m.float(r)
	}
	if li, ok := l.(int64); ok {
		if ri, ok := r.(int64); ok {
			return m.intArith(b.Op, li, ri)
		}
	}
	if lu, ok := l.(uint64); ok {
		if ri, ok := r.(int64); ok {
			return uint64(m.intArith(b.Op, int64(lu), ri))
		}
	}
	lf, rf := m.float(l), m.float(r)
	switch b.Op {
	case chplan.OpAdd:
		return lf + rf
	case chplan.OpSub:
		return lf - rf
	case chplan.OpMul:
		return lf * rf
	}
	m.t.Fatalf("mirror evaluation: unsupported operator %s", b.Op)
	return nil
}

// intArith is op over two integers.
func (m *mirrorEval) intArith(op chplan.BinaryOp, l, r int64) int64 {
	m.t.Helper()
	switch op {
	case chplan.OpAdd:
		return l + r
	case chplan.OpSub:
		return l - r
	case chplan.OpMul:
		return l * r
	}
	m.t.Fatalf("mirror evaluation: unsupported integer operator %s", op)
	return 0
}

// compareMirror is the comparison op over two numbers.
func compareMirror(op chplan.BinaryOp, l, r float64) bool {
	switch op {
	case chplan.OpEq:
		return l == r
	case chplan.OpLt:
		return l < r
	case chplan.OpLe:
		return l <= r
	case chplan.OpGt:
		return l > r
	}
	return l >= r
}

// call evaluates a function. if() and multiIf() evaluate only the branch
// they select, which is the value ClickHouse returns.
func (m *mirrorEval) call(c *chplan.FuncCall, env map[string]any) any {
	m.t.Helper()
	arg := func(i int) any { return m.eval(c.Args[i], env) }
	switch c.Fn {
	case chplan.FnIf:
		if m.boolean(arg(0)) {
			return arg(1)
		}
		return arg(2)
	case chplan.FnMultiIf:
		for i := 0; i+1 < len(c.Args); i += 2 {
			if m.boolean(arg(i)) {
				return arg(i + 1)
			}
		}
		return arg(len(c.Args) - 1)
	case chplan.FnToInt64:
		return m.integer(arg(0))
	case chplan.FnToUInt64:
		return uint64(m.integer(arg(0)))
	case chplan.FnToFloat64:
		return m.float(arg(0))
	case chplan.FnGreatest:
		return max(m.integer(arg(0)), m.integer(arg(1)))
	case chplan.FnLeast:
		return min(m.integer(arg(0)), m.integer(arg(1)))
	case chplan.FnBitShiftLeft:
		if u, ok := arg(0).(uint64); ok {
			return u << m.integer(arg(1))
		}
		return m.integer(arg(0)) << m.integer(arg(1))
	case chplan.FnBitShiftRight:
		if u, ok := arg(0).(uint64); ok {
			return u >> m.integer(arg(1))
		}
		return m.integer(arg(0)) >> m.integer(arg(1))
	case chplan.FnBitAnd:
		if u, ok := arg(0).(uint64); ok {
			return u & uint64(m.integer(arg(1)))
		}
		return m.integer(arg(0)) & m.integer(arg(1))
	case chplan.FnReinterpretAsFloat64:
		return math.Float64frombits(arg(0).(uint64))
	case chplan.FnReinterpretAsUInt64:
		return math.Float64bits(m.float(arg(0)))
	case chplan.FnPow:
		m.pows++
		return math.Pow(m.float(arg(0)), m.float(arg(1)))
	case chplan.FnLog2:
		return math.Log2(m.float(arg(0)))
	case chplan.FnIsInfinite:
		return math.IsInf(m.float(arg(0)), 0)
	case chplan.FnIsNaN:
		return math.IsNaN(m.float(arg(0)))
	case chplan.FnArray:
		out := make([]any, len(c.Args))
		for i := range c.Args {
			out[i] = arg(i)
		}
		return out
	case chplan.FnArrayElement:
		return arg(0).([]any)[m.integer(arg(1))-1]
	case chplan.FnArrayMap:
		return m.arrayMap(c, env)
	case chplan.FnCast:
		return m.cast(arg(0), arg(1))
	}
	m.t.Fatalf("mirror evaluation: unsupported function %s", c.Fn)
	return nil
}

// mirrorUInt64ArrayType is the one CAST target the mirrors use: the
// fraction table's bit patterns, parsed from their array text.
const mirrorUInt64ArrayType = "Array(UInt64)"

// cast parses the array text v as ClickHouse casts it to typ.
func (m *mirrorEval) cast(v, typ any) any {
	m.t.Helper()
	text, ok := v.(string)
	if !ok || typ != mirrorUInt64ArrayType {
		m.t.Fatalf("mirror evaluation: CAST(%T AS %v) is not a string cast to %s", v, typ, mirrorUInt64ArrayType)
	}
	items := strings.Split(strings.TrimSuffix(strings.TrimPrefix(text, "["), "]"), ",")
	out := make([]any, len(items))
	for i, item := range items {
		n, err := strconv.ParseUint(item, 10, 64)
		if err != nil {
			m.t.Fatalf("mirror evaluation: CAST element %q: %v", item, err)
		}
		out[i] = n
	}
	return out
}

// arrayMap applies the lambda of c to the elements of its array arguments,
// position by position.
func (m *mirrorEval) arrayMap(c *chplan.FuncCall, env map[string]any) any {
	m.t.Helper()
	lambda, ok := c.Args[0].(*chplan.Lambda)
	if !ok {
		m.t.Fatalf("mirror evaluation: arrayMap over %T, want a lambda", c.Args[0])
	}
	arrays := make([][]any, len(c.Args)-1)
	for i := range arrays {
		arrays[i] = m.eval(c.Args[i+1], env).([]any)
	}
	out := make([]any, len(arrays[0]))
	for i := range out {
		inner := make(map[string]any, len(env)+len(lambda.Params))
		maps.Copy(inner, env)
		for p, name := range lambda.Params {
			inner[name] = arrays[p][i]
		}
		out[i] = m.eval(lambda.Body, inner)
	}
	return out
}

// float is v as a Float64.
func (m *mirrorEval) float(v any) float64 {
	m.t.Helper()
	switch n := v.(type) {
	case float64:
		return n
	case int64:
		return float64(n)
	case uint64:
		return float64(n)
	}
	m.t.Fatalf("mirror evaluation: %T is not a number", v)
	return 0
}

// integer is v as an Int64.
func (m *mirrorEval) integer(v any) int64 {
	m.t.Helper()
	switch n := v.(type) {
	case int64:
		return n
	case uint64:
		return int64(n)
	case float64:
		return int64(n)
	}
	m.t.Fatalf("mirror evaluation: %T is not a number", v)
	return 0
}

// boolean is v as a condition.
func (m *mirrorEval) boolean(v any) bool {
	m.t.Helper()
	b, ok := v.(bool)
	if !ok {
		m.t.Fatalf("mirror evaluation: %T is not a condition", v)
	}
	return b
}

// mirrorIdent is the bare identifier name, which mirrorEval binds.
func mirrorIdent(name string) chplan.Expr { return &chplan.BareIdent{Name: name} }

// Identifiers the mirror tests bind their inputs to.
const (
	mirrorIndexIdent = "_mt_i"
	mirrorScaleIdent = "_mt_s"
	mirrorTableIdent = "_mt_table"
	mirrorExpIdent   = "_mt_e"
	mirrorArgIdent   = "_mt_x"
)

// sameFloat reports whether a and b are the same float64, bit for bit, or
// both NaN.
func sameFloat(a, b float64) bool {
	return math.Float64bits(a) == math.Float64bits(b) || (math.IsNaN(a) && math.IsNaN(b))
}

// TestExactPow2Expr_ReadsTheExponentField pins exactPow2Expr to 2^e at
// every exponent from below the subnormals to past the overflow, built from
// the exponent field, with no pow(), for every normal power of two: from
// the exponent of the smallest normal float64 to that of the largest
// finite one.
func TestExactPow2Expr_ReadsTheExponentField(t *testing.T) {
	t.Parallel()
	smallestNormal := math.Float64frombits(1 << 52)
	minNormal, maxNormal := math.Ilogb(smallestNormal), math.Ilogb(math.MaxFloat64)
	expr := chplan.ExactPow2Expr(func() chplan.Expr { return mirrorIdent(mirrorExpIdent) })
	const pastEachEnd = 60
	for e := minNormal - pastEachEnd; e <= maxNormal+pastEachEnd; e++ {
		m := &mirrorEval{t: t}
		got := m.eval(expr, map[string]any{mirrorExpIdent: int64(e)}).(float64)
		if want := math.Ldexp(1, e); !sameFloat(got, want) {
			t.Errorf("exactPow2Expr(%d) = %v, want %v", e, got, want)
		}
		if normal, viaPow := e >= minNormal && e <= maxNormal, m.pows > 0; normal == viaPow {
			t.Errorf("exactPow2Expr(%d) evaluates pow() %d times; a normal power of two reads the exponent field, any other the pow() fallback", e, m.pows)
		}
	}
}

// boundAnchorExponents are the powers of two around which the bound mirror
// changes branch or rounding: the bound that rounds to 0, the smallest
// subnormal, the smallest normal, one, the largest finite exponent, and the
// overflow, where the reference answers math.MaxFloat64 and then +Inf.
var boundAnchorExponents = []int{-1075, -1074, -1023, -1022, -1021, -1, 0, 1, 1022, 1023, 1024, 1025}

// finerSchemas are schemas past referenceMaxSchema, which read
// base^index: the first one and OTel's finest.
var finerSchemas = []int32{referenceMaxSchema + 1, 20}

// TestExponentialBoundExpr_MatchesExponentialBucketBound evaluates the
// bound mirror against ExponentialBucketBound, bit for bit, at every
// index within a full fraction row of each anchor exponent, for every
// schema from OTel's coarsest through the finest the reference defines,
// and at the anchor indices of the finer schemas.
func TestExponentialBoundExpr_MatchesExponentialBucketBound(t *testing.T) {
	t.Parallel()
	table := chplan.ExponentialBoundsTableExpr()
	expr := chplan.ExponentialBoundExpr(
		func() chplan.Expr { return mirrorIdent(mirrorIndexIdent) },
		func() chplan.Expr { return mirrorIdent(mirrorScaleIdent) },
		mirrorIdent(mirrorTableIdent),
	)
	tableValue := (&mirrorEval{t: t}).eval(table, nil)
	check := func(schema int32, idx int64) {
		got := (&mirrorEval{t: t}).eval(expr, map[string]any{
			mirrorIndexIdent: idx, mirrorScaleIdent: int64(schema), mirrorTableIdent: tableValue,
		}).(float64)
		if want := chplan.ExponentialBucketBound(int32(idx), schema); !sameFloat(got, want) {
			t.Errorf("schema %d index %d: mirror %v, ExponentialBucketBound %v", schema, idx, got, want)
		}
	}
	for schema := int32(otelMinScale); schema <= referenceMaxSchema; schema++ {
		row := int64(1) << max(schema, 0)
		for _, e := range boundAnchorExponents {
			// A bound at exponent e is index e << schema at a fine schema,
			// e >> -schema at a coarse one.
			anchor := int64(e) << max(schema, 0) >> max(-schema, 0)
			for idx := anchor - row - 1; idx <= anchor+row+1; idx++ {
				check(schema, idx)
			}
		}
	}
	for _, schema := range finerSchemas {
		for _, e := range boundAnchorExponents {
			check(schema, int64(e)<<schema)
		}
	}
}

// log2Probes are the inputs the log2 mirror is held to math.Log2 at: the
// special values, the subnormals from the smallest to the largest, the
// smallest normal, both sides of the fraction's √½ split, powers of two,
// the largest finite value, and a fixed spread of random finite values.
func log2Probes() []float64 {
	smallestNormal := math.Float64frombits(1 << 52)
	probes := []float64{
		0, math.Inf(1), math.NaN(),
		math.SmallestNonzeroFloat64, 3 * math.SmallestNonzeroFloat64, math.Ldexp(1, -1050),
		math.Nextafter(smallestNormal, 0), smallestNormal, math.Nextafter(smallestNormal, 1),
		chplan.GoLogHalfSqrt2, math.Nextafter(chplan.GoLogHalfSqrt2, 0), math.Nextafter(chplan.GoLogHalfSqrt2, 1),
		0.5, 1, 2, 3, 10, 1e-300, 1e300, math.MaxFloat64,
	}
	// randomProbes values from a fixed seed, so a failure reproduces.
	const randomProbes, randomProbeSeed = 4096, 1
	rng := rand.New(rand.NewPCG(randomProbeSeed, randomProbeSeed))
	for range randomProbes {
		// A random bit pattern below +Inf's: every finite non-negative
		// float64, subnormals included, equally likely by pattern.
		probes = append(probes, math.Float64frombits(rng.Uint64N(math.Float64bits(math.Inf(1)))))
	}
	return probes
}

// TestGoLog2Expr_MatchesMathLog2 evaluates the log2 mirror against
// math.Log2, bit for bit.
func TestGoLog2Expr_MatchesMathLog2(t *testing.T) {
	t.Parallel()
	expr := chplan.GoLog2Expr(mirrorIdent(mirrorArgIdent))
	for _, x := range log2Probes() {
		got := (&mirrorEval{t: t}).eval(expr, map[string]any{mirrorArgIdent: x}).(float64)
		if want := math.Log2(x); !sameFloat(got, want) {
			t.Errorf("GoLog2Expr(%v) = %v, math.Log2 %v", x, got, want)
		}
	}
}
