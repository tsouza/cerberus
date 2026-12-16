//go:build chdb

package chsql

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/util/almost"

	"github.com/tsouza/cerberus/internal/chsqltest"
)

// promRepair transcribes the repair of Prometheus's
// ensureMonotonicAndIgnoreSmallDeltas (promql/quantile.go:685-725, v3.16.0)
// over a ladder's counts: a rung equal to the previous kept value, within
// tolerance of it (almost.Equal) or below it takes the kept value, and any
// other rung becomes the kept value. Tolerance 0 is the repair a ladder
// longer than classicRepairExactRungCap gets.
func promRepair(counts []float64, tolerance float64) []float64 {
	out := slices.Clone(counts)
	if len(out) == 0 {
		return out
	}
	prev := out[0]
	for i := 1; i < len(out); i++ {
		curr := out[i]
		switch {
		case curr == prev:
		case almost.Equal(prev, curr, tolerance), curr < prev:
			out[i] = prev
		default:
			prev = curr
		}
	}
	return out
}

// repairTolerance is the tolerance Prometheus's repair applies to a ladder of
// n rungs as cerberus answers it.
func repairTolerance(n int) float64 {
	if n <= classicRepairExactRungCap {
		return promSmallDeltaTolerance
	}
	return 0
}

// nearEdge is the largest value above base that almost.Equal still holds
// within the repair's tolerance of base: one ULP past it a rung is kept.
func nearEdge(base float64) float64 {
	edge := base
	for {
		next := math.Nextafter(edge, math.Inf(1))
		if !almost.Equal(base, next, promSmallDeltaTolerance) {
			return edge
		}
		edge = next
	}
}

// repairBoundaryLadders straddles the tolerance by one ULP at several
// magnitudes, including almost.Equal's zero and subnormal branches: a rung at
// the edge snaps to the rung below it, one ULP past it is kept, and a rung
// within the tolerance of the snapped rung but past it of the kept one is
// kept.
func repairBoundaryLadders() [][]float64 {
	var ladders [][]float64
	for _, base := range []float64{1e13, 1, 0.1, -5, 3e-300, 0, math.SmallestNonzeroFloat64 * 7} {
		edge := nearEdge(base)
		past := math.Nextafter(edge, math.Inf(1))
		ladders = append(
			ladders,
			[]float64{base, edge, edge},
			[]float64{base, past, past},
			[]float64{base, edge, nearEdge(edge), nearEdge(edge)},
			[]float64{base, edge, past, edge},
			[]float64{base, math.Nextafter(base, math.Inf(-1)), edge},
		)
	}
	return ladders
}

// repairSpecialLadders holds NaN, the infinities and signed zeros.
func repairSpecialLadders() [][]float64 {
	nan, inf := math.NaN(), math.Inf(1)
	negZero := math.Copysign(0, -1)
	return [][]float64{
		{1, nan, 2},
		{nan, nan, 1},
		{1, nan, nan},
		{nan, 1e13, 1e13 + 1},
		{1e13, nan, 1e13 + 1, 1e13 + 1},
		{1e13, 1e13 + 1, nan, 1e13 + 1},
		{1, inf, inf},
		{inf, 1, inf},
		{-inf, 1, 1},
		{-inf, -inf, 0},
		{math.MaxFloat64, inf},
		{math.MaxFloat64, math.Nextafter(math.MaxFloat64, 0), math.MaxFloat64},
		{0, negZero, 0},
		{negZero, 0, math.SmallestNonzeroFloat64},
		{5},
		{},
	}
}

// repairRandomLadders draws ladders of up to a few hundred rungs on a 1e13
// base, where a step of a few counts is within the tolerance and a step of a
// few hundred is past it: chunks of near records, records inside them that
// pass the kept rung but not the running maximum, dips and repeated rungs.
// withNaN adds NaN rungs.
func repairRandomLadders(r *rand.Rand, n int, withNaN bool) [][]float64 {
	const (
		maxRungs = 300
		base     = 1e13
		nearStep = 7   // below the tolerance at base: 1e13 * 2e-12 = 20
		farStep  = 400 // past it
		nanOdds  = 40
	)
	ladders := make([][]float64, 0, n)
	for range n {
		rung := float64(base)
		var l []float64
		for range 1 + r.IntN(maxRungs) {
			switch r.IntN(6) {
			case 0:
				rung += float64(r.IntN(farStep))
			case 1:
				rung -= float64(r.IntN(nearStep))
			default:
				rung += float64(r.IntN(nearStep))
			}
			v := rung
			if withNaN && r.IntN(nanOdds) == 0 {
				v = math.NaN()
			}
			l = append(l, v)
		}
		ladders = append(ladders, l)
	}
	return ladders
}

// nearRecordLadder is n rungs 1e13 + k: every rung a near record of the rung
// below it, so the tolerance repair and the prefix maximum disagree from the
// second rung on.
func nearRecordLadder(n int) []float64 {
	const base = 1e13
	l := make([]float64, n)
	for k := range l {
		l[k] = base + float64(k)
	}
	return l
}

// runRepair renders hqMonotonicRepair over each ladder, an Array(Float64) as
// the kernel's ladder always is (its counts pass through toFloat64), and
// returns the repaired rungs per ladder.
func runRepair(t *testing.T, ladders [][]float64) [][]float64 {
	t.Helper()
	db := chsqltest.OpenIsolatedChDB(t)
	if _, err := db.Exec("CREATE TABLE repair_ladders (id UInt32, bits Array(UInt64)) ENGINE = Memory"); err != nil {
		t.Fatal(err)
	}
	for id, l := range ladders {
		bits := make([]string, len(l))
		for i, v := range l {
			bits[i] = strconv.FormatUint(math.Float64bits(v), 10)
		}
		if _, err := db.Exec(fmt.Sprintf("INSERT INTO repair_ladders VALUES (%d, [%s])", id, strings.Join(bits, ","))); err != nil {
			t.Fatal(err)
		}
	}
	repaired, _ := Render(hqMonotonicRepair(Col("ladder")))
	query := "SELECT id, arrayStringConcat(arrayMap(x -> toString(reinterpretAsUInt64(x)), r), ',') FROM (SELECT id, " +
		repaired + " AS r FROM (SELECT id, arrayMap(b -> reinterpretAsFloat64(b), bits) AS ladder FROM repair_ladders)) ORDER BY id"
	rows, err := db.Query(query)
	if err != nil {
		t.Fatalf("query: %v\nSQL: %s", err, query)
	}
	defer func() { _ = rows.Close() }()
	got := make([][]float64, len(ladders))
	seen := 0
	for rows.Next() {
		var id uint32
		var text string
		if err := rows.Scan(&id, &text); err != nil {
			t.Fatal(err)
		}
		seen++
		if text == "" {
			got[id] = []float64{}
			continue
		}
		for _, field := range strings.Split(text, ",") {
			b, err := strconv.ParseUint(field, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			got[id] = append(got[id], math.Float64frombits(b))
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if seen != len(ladders) {
		t.Fatalf("answered %d ladders, stored %d", seen, len(ladders))
	}
	return got
}

// sameRungs reports whether two ladders hold the same rungs bit for bit, any
// NaN matching any NaN.
func sameRungs(a, b []float64) bool {
	return slices.EqualFunc(a, b, func(x, y float64) bool {
		return math.Float64bits(x) == math.Float64bits(y) || (math.IsNaN(x) && math.IsNaN(y))
	})
}

// TestHQMonotonicRepair_MatchesPrometheus_ChDB executes hqMonotonicRepair over
// ladders straddling the tolerance by one ULP, ladders holding NaN, the
// infinities and signed zeros, and random near-equal ladders, and requires
// Prometheus's repaired rungs bit for bit.
func TestHQMonotonicRepair_MatchesPrometheus_ChDB(t *testing.T) {
	const (
		randomLadders = 300
		seedValue     = 4217
	)
	r := rand.New(rand.NewPCG(seedValue, seedValue))
	ladders := slices.Concat(repairBoundaryLadders(), repairSpecialLadders(),
		repairRandomLadders(r, randomLadders, true), repairRandomLadders(r, randomLadders, false))
	got := runRepair(t, ladders)
	for id, l := range ladders {
		if want := promRepair(l, promSmallDeltaTolerance); !sameRungs(got[id], want) {
			t.Errorf("ladder %d %v: repaired %v, Prometheus %v", id, l, got[id], want)
		}
	}
}

// TestHQMonotonicRepair_ExactUpToRungCap_ChDB pins where the tolerance stops:
// a ladder of classicRepairExactRungCap near records gets Prometheus's repair,
// and one rung more gets the repair without the tolerance.
func TestHQMonotonicRepair_ExactUpToRungCap_ChDB(t *testing.T) {
	ladders := [][]float64{nearRecordLadder(classicRepairExactRungCap), nearRecordLadder(classicRepairExactRungCap + 1)}
	got := runRepair(t, ladders)
	for id, l := range ladders {
		want, other := promRepair(l, repairTolerance(len(l))), promRepair(l, promSmallDeltaTolerance-repairTolerance(len(l)))
		if sameRungs(want, other) {
			t.Fatalf("ladder of %d rungs repairs the same with and without the tolerance", len(l))
		}
		if !sameRungs(got[id], want) {
			t.Errorf("ladder of %d rungs: repaired %v, want the repair with tolerance %g", len(l), got[id], repairTolerance(len(l)))
		}
	}
}
