//go:build chdb

// chDB-backed pin for the `%` emit. PromQL's, LogQL's and TraceQL's float
// modulo is Go's `math.Mod`, the exact remainder, not ClickHouse's
// `x - y*trunc(x/y)`, which rounds: at a magnitude of 2^30 the rounding
// in `y*trunc(x/y)` cancels against `x` and answers exactly 0 where Go
// keeps a residual, and past 2^53 it answers whatever the rounding leaves.
//
// The test emits `x % y` over two columns through chsql.Builder, runs it
// in chDB over a corpus of float64 pairs, and compares each result's bits
// with Go's `math.Mod`: random bit patterns, which reach every exponent;
// pairs whose quotient sits at each power of two up to the widest finite
// one; multiples of the divisor and their neighbours, where a rounded
// quotient is off by one; subnormals; and the special values on either
// side.
//
// Gated by `//go:build chdb` so the default `check` lane (CGO off,
// no libchdb.so) skips it; the dedicated `chdb` workflow runs it.
package chsql_test

import (
	"database/sql"
	"math"
	"math/rand"
	"strconv"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/chsqltest"
)

// moduloPair is one (x, y) of the corpus.
type moduloPair struct{ x, y float64 }

// moduloSpecials are the values crossed with each other: signed zeros,
// infinities, NaN, the extremes of the normal and subnormal ranges, and
// values at and around the powers of two the emit's integer widths turn on.
var moduloSpecials = []float64{
	0, math.Copysign(0, -1), 1, -1, math.Inf(1), math.Inf(-1), math.NaN(),
	math.MaxFloat64, -math.MaxFloat64, math.SmallestNonzeroFloat64, -math.SmallestNonzeroFloat64,
	0x1p-1022, 0x1p-1022 - 0x1p-1074, -0x1p-1022,
	3, 7, 0.1, 1e300, 1e-300, 2.5, -22.0 / 3.0, 1.2345,
	0x1p53, 0x1p53 + 2, 0x1p63, 0x1p64, 0x1p75, 0x1p76, 0x1p278, 0x1p279,
	math.Nextafter(1, 2), math.Nextafter(1, 0),
}

// moduloAuditPairs are #400's failing pairs: a dividend at
// demo_memory_usage_bytes's scale, and multiples of 22 over -22/3, where
// `x - y*trunc(x/y)` cancels to exactly 0.
var moduloAuditPairs = []moduloPair{
	{2.15e9, 1.2345},
	{2.15e9, -22.0 / 3.0},
	{66, -22.0 / 3.0},
	{726, -22.0 / 3.0},
	{7326, -22.0 / 3.0},
	{73326, -22.0 / 3.0},
	{733326, -22.0 / 3.0},
	{7333326, -22.0 / 3.0},
	{2147483648.0, 1.2345},
	{2147483648.0, -22.0 / 3.0},
	{1073741824.0, 1.2345},
	{1073741824.0, -22.0 / 3.0},
	{math.Pi, math.E},
	{-math.Pi, math.E},
	{math.Pi, -math.E},
	{-math.Pi, -math.E},
}

// The corpus's random draws, from a fixed seed: moduloRandomRounds rounds of
// a few pairs of each kind. A quotient-targeted pair draws its divisor's
// binary exponent from moduloDivisorSpan exponents around 0 and its
// quotient's from moduloQuotientSpan, a little past the widest finite
// exponent difference (2098); a multiple of the divisor is by an integer
// below 2^moduloMaxMultiplierBits.
const (
	moduloRandomRounds       = 40_000
	moduloCorpusSeed         = 0x4700
	moduloDivisorSpan        = 400
	moduloQuotientSpan       = 2200
	moduloMaxMultiplierBits  = 62
	float64FractionMask      = 1<<52 - 1
	float64SignBit           = 1 << 63
	moduloInsertBatchedPairs = 20_000
)

// moduloCorpus is every pair the test runs.
func moduloCorpus() []moduloPair {
	pairs := append([]moduloPair(nil), moduloAuditPairs...)
	for _, x := range moduloSpecials {
		for _, y := range moduloSpecials {
			pairs = append(pairs, moduloPair{x, y})
		}
	}
	r := rand.New(rand.NewSource(moduloCorpusSeed))
	signed := func(v float64) float64 {
		if r.Intn(2) == 0 {
			return -v
		}
		return v
	}
	for range moduloRandomRounds {
		// Any bit patterns: every exponent, NaN and the infinities among them.
		pairs = append(pairs, moduloPair{math.Float64frombits(r.Uint64()), math.Float64frombits(r.Uint64())})
		// A quotient of any binary magnitude, over a divisor of any.
		y := signed(math.Ldexp(r.Float64()+1, r.Intn(moduloDivisorSpan)-moduloDivisorSpan/2))
		x := signed(math.Ldexp(math.Abs(y)*(r.Float64()+1), r.Intn(moduloQuotientSpan)-moduloQuotientSpan/2))
		pairs = append(pairs, moduloPair{x, y})
		// A multiple of the divisor and its neighbours.
		m := float64(r.Int63n(1<<uint(r.Intn(moduloMaxMultiplierBits)+1))) * y
		pairs = append(pairs, moduloPair{m, y}, moduloPair{math.Nextafter(m, math.Inf(1)), y}, moduloPair{math.Nextafter(m, math.Inf(-1)), y})
		// Subnormals over subnormals, and normals over subnormals.
		pairs = append(pairs,
			moduloPair{signed(math.Float64frombits(r.Uint64() & float64FractionMask)), signed(math.Float64frombits(r.Uint64() & float64FractionMask))},
			moduloPair{math.Float64frombits(r.Uint64() &^ float64SignBit), signed(math.Float64frombits(r.Uint64() & float64FractionMask))})
	}
	return pairs
}

// seedModuloPairs loads pairs into table `pairs`: each operand's bits, read
// back as the Float64 columns x and y.
func seedModuloPairs(t *testing.T, db *sql.DB, pairs []moduloPair) {
	t.Helper()
	if _, err := db.Exec(`CREATE TABLE pairs (i UInt32, xb UInt64, yb UInt64,
		x Float64 ALIAS reinterpretAsFloat64(xb), y Float64 ALIAS reinterpretAsFloat64(yb)) ENGINE = Memory`); err != nil {
		t.Fatal(err)
	}
	for start := 0; start < len(pairs); start += moduloInsertBatchedPairs {
		var b strings.Builder
		b.WriteString("INSERT INTO pairs (i, xb, yb) VALUES ")
		for i := start; i < min(start+moduloInsertBatchedPairs, len(pairs)); i++ {
			if i > start {
				b.WriteString(", ")
			}
			b.WriteString("(" + strconv.Itoa(i) + ", " + strconv.FormatUint(math.Float64bits(pairs[i].x), 10) + ", " +
				strconv.FormatUint(math.Float64bits(pairs[i].y), 10) + ")")
		}
		if _, err := db.Exec(b.String()); err != nil {
			t.Fatal(err)
		}
	}
}

// TestEmitGoModulo_BitExactVsGo runs the corpus through the `%` emit and
// compares each result with `math.Mod(x, y)` bit for bit; two NaNs agree
// whatever their payloads.
func TestEmitGoModulo_BitExactVsGo(t *testing.T) {
	db := chsqltest.OpenIsolatedChDB(t)
	pairs := moduloCorpus()
	seedModuloPairs(t, db, pairs)

	bld := chsql.NewBuilder()
	if err := bld.Expr(&chplan.Binary{Op: chplan.OpMod, Left: &chplan.ColumnRef{Name: "x"}, Right: &chplan.ColumnRef{Name: "y"}}); err != nil {
		t.Fatal(err)
	}
	expr, args, _ := bld.Build()
	rows, err := db.Query("SELECT i, reinterpretAsUInt64("+expr+") FROM pairs ORDER BY i", args...)
	if err != nil {
		t.Fatalf("%v\nSQL: %s", err, expr)
	}
	defer func() { _ = rows.Close() }()
	seen, mismatches := 0, 0
	for rows.Next() {
		var i uint32
		var bits uint64
		if err := rows.Scan(&i, &bits); err != nil {
			t.Fatal(err)
		}
		seen++
		p := pairs[i]
		got, want := math.Float64frombits(bits), math.Mod(p.x, p.y)
		if math.IsNaN(got) && math.IsNaN(want) || bits == math.Float64bits(want) {
			continue
		}
		if mismatches++; mismatches <= 20 {
			t.Errorf("math.Mod(%v, %v): chDB %v (bits %#016x), Go %v (bits %#016x)", p.x, p.y, got, bits, want, math.Float64bits(want))
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if seen != len(pairs) {
		t.Fatalf("chDB answered %d pairs of %d", seen, len(pairs))
	}
	if mismatches > 0 {
		t.Errorf("%d of %d pairs differ from math.Mod", mismatches, len(pairs))
	}
}
