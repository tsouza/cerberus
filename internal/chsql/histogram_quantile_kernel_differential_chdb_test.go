//go:build chdb

// chDB differential of the classic-bucket kernel against Prometheus's own
// BucketQuantile and BucketFraction (promql/quantile.go), over ladders the
// promql-level tests cannot store: cumulative ladders whose rungs dip,
// repeat a bound, sit within the repair's relative tolerance of each other,
// or carry a NaN — what a merged or float-evaluated ladder hands the kernel.
package chsql_test

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	prom "github.com/prometheus/prometheus/promql"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/chsqltest"
	"github.com/tsouza/cerberus/internal/testsql"
)

// kdLadder is one ladder: ascending finite bounds and, per bound and then
// for the +Inf bucket, a count — cumulative or per-bucket as the table it
// is stored in says.
type kdLadder struct {
	bounds []float64
	counts []float64
}

// kdBuckets is l as Prometheus's bucket functions read it.
func kdBuckets(l kdLadder, cumulative bool) prom.Buckets {
	buckets := make(prom.Buckets, 0, len(l.counts))
	running := 0.0
	for i, count := range l.counts {
		bound := math.Inf(1)
		if i < len(l.bounds) {
			bound = l.bounds[i]
		}
		if cumulative {
			running = count
		} else {
			running += count
		}
		buckets = append(buckets, prom.Bucket{UpperBound: bound, Count: running})
	}
	return buckets
}

// kdFixedCumulative are hand-built cumulative ladders, each pinning one
// step of BucketQuantile's preparation.
var kdFixedCumulative = []kdLadder{
	// A dip the repair lifts.
	{[]float64{1, 2, 3}, []float64{5, 3, 7, 7}},
	// A run of rungs each within 1e-12 of the KEPT rung, drifting past it
	// in total: every one snaps to the first.
	{[]float64{1, 2, 3, 4}, []float64{1e13, 1e13 + 6, 1e13 + 12, 1e13 + 18, 1e13 + 18}},
	// One just past the tolerance.
	{[]float64{1, 2}, []float64{1e12, 1e12 + 3, 1e12 + 3}},
	// The top rung within the tolerance of the one below: the repair lowers
	// the observations.
	{[]float64{1, 2}, []float64{10, 1e13, 1e13 + 1}},
	// Equal bounds, summed (le="1" and le="1.0").
	{[]float64{1, 1, 2}, []float64{2, 3, 8, 10}},
	{[]float64{1, 2, 2, 2}, []float64{1, 2, 3, 4, 12}},
	// A NaN rung stays NaN and becomes the kept rung.
	{[]float64{1, 2, 3}, []float64{1, math.NaN(), 2, 4}},
	// A negative ladder, as a delta over buckets reads.
	{[]float64{1, 2}, []float64{-1, -3, -2}},
	// No observations, and a lone +Inf bucket.
	{[]float64{1, 2}, []float64{0, 0, 0}},
	{nil, []float64{4}},
	// Bounds at and below zero.
	{[]float64{-1, 0, 1}, []float64{1, 2, 2, 5}},
}

// kdRandomLadders draws cumulative ladders of integer-valued rungs — so
// every sum the coalescing takes is exact whichever order adds it — with
// dips, repeated bounds and near-equal rungs. nonNegative keeps every rung
// at or above zero, as a fold of counter rates is.
func kdRandomLadders(r *rand.Rand, n int, nonNegative bool) []kdLadder {
	const (
		maxFinite   = 6
		maxStep     = 4
		boundStride = 0.5
		nearBase    = 1e13
	)
	ladders := make([]kdLadder, 0, n)
	for range n {
		finite := r.IntN(maxFinite + 1)
		l := kdLadder{}
		bound := float64(r.IntN(3)-1) * boundStride
		base := 0.0
		if r.IntN(4) == 0 {
			base = nearBase
		}
		rung := base
		for range finite {
			if r.IntN(4) != 0 {
				bound += boundStride * float64(1+r.IntN(2))
			}
			l.bounds = append(l.bounds, bound)
			rung += float64(r.IntN(2*maxStep+1) - maxStep/2)
			if nonNegative {
				rung = math.Max(rung, 0)
			}
			l.counts = append(l.counts, rung)
		}
		rung += float64(r.IntN(maxStep))
		l.counts = append(l.counts, rung)
		ladders = append(ladders, l)
	}
	return ladders
}

// kdRandomLongLadders draws cumulative ladders of a few hundred rungs on a
// 1e13 base, so a step of a few counts is within the repair's tolerance and
// a step of a few hundred is past it: long chunks of near records, records
// inside them that pass the kept rung but not the running maximum, dips,
// and repeated rungs. withNaN adds NaN rungs, as only a signed ladder holds
// them.
func kdRandomLongLadders(r *rand.Rand, n int, withNaN bool) []kdLadder {
	const (
		rungs    = 300
		base     = 1e13
		nearStep = 7   // below the tolerance at base: 1e13 * 2e-12 = 20
		farStep  = 400 // past it
		nanOdds  = 40
	)
	ladders := make([]kdLadder, 0, n)
	for range n {
		l := kdLadder{}
		rung := base
		for i := range rungs {
			l.bounds = append(l.bounds, float64(i+1))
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
			l.counts = append(l.counts, v)
		}
		l.counts = append(l.counts, rung+float64(r.IntN(nearStep)))
		ladders = append(ladders, l)
	}
	return ladders
}

// kdRandomPerBucket draws per-bucket ladders over strictly ascending
// bounds, as a stored classic histogram holds them.
func kdRandomPerBucket(r *rand.Rand, n int) []kdLadder {
	const maxFinite, maxCount = 6, 5
	ladders := make([]kdLadder, 0, n)
	for range n {
		finite := r.IntN(maxFinite + 1)
		l := kdLadder{}
		bound := float64(r.IntN(3) - 1)
		for range finite {
			bound += float64(1 + r.IntN(2))
			l.bounds = append(l.bounds, bound)
			l.counts = append(l.counts, float64(r.IntN(maxCount)))
		}
		l.counts = append(l.counts, float64(r.IntN(maxCount)))
		ladders = append(ladders, l)
	}
	return ladders
}

func kdLiteral(v float64) string {
	switch {
	case math.IsNaN(v):
		return "nan"
	case math.IsInf(v, 1):
		return "inf"
	case math.IsInf(v, -1):
		return "-inf"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func kdArray(values []float64) string {
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = kdLiteral(v)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// kdSeed stores ladders in table, one row per ladder keyed by Id.
func kdSeed(t *testing.T, db *sql.DB, table, countType string, ladders []kdLadder) {
	t.Helper()
	rows := make([]string, len(ladders))
	for i, l := range ladders {
		rows[i] = fmt.Sprintf("(%d, CAST(%s, 'Array(%s)'), CAST(%s, 'Array(Float64)'))", i, kdArray(l.counts), countType, kdArray(l.bounds))
	}
	for _, stmt := range []string{
		"CREATE TABLE " + table + " (Id UInt32, BucketCounts Array(" + countType + "), ExplicitBounds Array(Float64)) ENGINE = Memory",
		"INSERT INTO " + table + " VALUES " + strings.Join(rows, ", "),
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("seed: %v\n%s", err, stmt)
		}
	}
}

// kdKernel is one kernel the differential runs: its plan fields and the
// reference function over a ladder's buckets.
type kdKernel struct {
	name      string
	configure func(h *chplan.HistogramQuantile)
	reference func(prom.Buckets) float64
}

// kdKernels is every kernel a table's ladders are answered by: the
// interpolating quantile, ClickHouse's native rank walk when the table
// holds ladders the lowering hands it (see
// promql.NativeQuantileRankWalkLowerer), and the fraction.
func kdKernels(nativeEligible bool) []kdKernel {
	var kernels []kdKernel
	natives := []bool{false}
	if nativeEligible {
		natives = append(natives, true)
	}
	for _, phi := range []float64{-0.1, 0, 0.1, 0.3, 0.5, 0.75, 0.9, 0.99, 1, 1.1, math.NaN()} {
		reference := func(b prom.Buckets) float64 {
			v, _, _, _, _, _ := prom.BucketQuantile(phi, b)
			return v
		}
		for _, native := range natives {
			name := "quantile_" + kdLiteral(phi)
			if native {
				name = "native_" + name
			}
			kernels = append(kernels, kdKernel{
				name: name,
				configure: func(h *chplan.HistogramQuantile) {
					h.Phi = phi
					h.UseNativeQuantileAggregate = native
				},
				reference: reference,
			})
		}
	}
	inf := math.Inf(1)
	for _, bounds := range [][2]float64{
		{0, 1}, {-inf, 0.75}, {0.75, inf}, {-inf, inf}, {1.25, 2.6}, {-0.5, 0}, {2, 1}, {math.NaN(), 1}, {-inf, -inf},
	} {
		lower, upper := bounds[0], bounds[1]
		kernels = append(kernels, kdKernel{
			name: "fraction_" + kdLiteral(lower) + "_" + kdLiteral(upper),
			configure: func(h *chplan.HistogramQuantile) {
				h.Fraction = &chplan.HistogramFraction{Lower: &chplan.LitFloat{V: lower}, Upper: &chplan.LitFloat{V: upper}}
			},
			reference: func(b prom.Buckets) float64 { return prom.BucketFraction(lower, upper, b) },
		})
	}
	return kernels
}

// TestClassicBucketKernel_DifferentialAgainstPrometheus_ChDB emits the
// kernel over every ladder — per-bucket, cumulative non-negative as a fold
// of rates is, and cumulative signed as a float expression's is — for every
// kernel, and requires Prometheus's answer for each ladder exactly, NaN for
// NaN.
func TestClassicBucketKernel_DifferentialAgainstPrometheus_ChDB(t *testing.T) {
	const (
		randomLadders = 300
		longLadders   = 20
		seedValue     = 4217
	)
	db := chsqltest.OpenIsolatedChDB(t)
	r := rand.New(rand.NewPCG(seedValue, seedValue))
	signed := append(append(append([]kdLadder(nil), kdFixedCumulative...), kdRandomLadders(r, randomLadders, false)...), kdRandomLongLadders(r, longLadders, true)...)
	rates := append(kdRandomLadders(r, randomLadders, true), kdRandomLongLadders(r, longLadders, false)...)
	perBucket := kdRandomPerBucket(r, randomLadders)
	kdSeed(t, db, "kd_signed", "Float64", signed)
	kdSeed(t, db, "kd_rates", "Float64", rates)
	kdSeed(t, db, "kd_per_bucket", "UInt64", perBucket)

	for _, table := range []struct {
		name               string
		ladders            []kdLadder
		cumulative, signed bool
	}{
		{"kd_per_bucket", perBucket, false, false},
		{"kd_rates", rates, true, false},
		{"kd_signed", signed, true, true},
	} {
		for _, k := range kdKernels(!table.signed) {
			t.Run(table.name+"/"+k.name, func(t *testing.T) {
				roles := []chplan.Column{
					{Name: "Id"},
					{Name: "BucketCounts", Role: chplan.RoleHistogramField, HistogramField: chplan.HistogramFieldBucketCounts},
					{Name: "ExplicitBounds", Role: chplan.RoleHistogramField, HistogramField: chplan.HistogramFieldExplicitBounds},
				}
				h := &chplan.HistogramQuantile{
					Input:                  &chplan.Scan{Table: table.name, Columns: []string{"Id", "BucketCounts", "ExplicitBounds"}, Roles: roles},
					BucketCountsColumn:     "BucketCounts",
					ExplicitBoundsColumn:   "ExplicitBounds",
					BucketCountsCumulative: table.cumulative,
					BucketCountsSigned:     table.signed,
					GroupBy:                []chplan.Expr{&chplan.ColumnRef{Name: "Id"}},
					GroupByAliases:         []string{"Id"},
				}
				k.configure(h)
				query, args, err := chsql.Emit(context.Background(), h)
				if err != nil {
					t.Fatalf("Emit: %v", err)
				}
				rows, err := db.Query("SELECT `Id`, `Value` FROM ("+query+")", args...)
				if err != nil {
					t.Fatalf("query: %v\nSQL: %s", err, query)
				}
				defer func() { _ = rows.Close() }()
				seen := 0
				for rows.Next() {
					var id uint32
					var got float64
					if err := rows.Scan(&id, &got); err != nil {
						t.Fatalf("scan: %v", err)
					}
					seen++
					l := table.ladders[id]
					want := k.reference(kdBuckets(l, table.cumulative))
					if math.Float64bits(got) != math.Float64bits(want) && !(math.IsNaN(got) && math.IsNaN(want)) {
						t.Errorf("ladder %d (bounds %v, counts %v): got %v, Prometheus answers %v", id, l.bounds, l.counts, got, want)
					}
				}
				if err := testsql.TolerantRowsErr(rows.Err()); err != nil {
					t.Fatalf("rows: %v", err)
				}
				if seen != len(table.ladders) {
					t.Fatalf("answered %d ladders, stored %d", seen, len(table.ladders))
				}
			})
		}
	}
}
