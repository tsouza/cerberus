//go:build chdb

package promql

import (
	"context"
	"database/sql"
	"math"
	"math/rand/v2"
	"testing"

	_ "github.com/chdb-io/chdb-go/chdb/driver"

	"github.com/tsouza/cerberus/internal/chdbsession"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// Columns of the probe rows the SQL mirrors are evaluated over.
const (
	mirrorProbeInput  = "x"
	mirrorProbeScale  = "s"
	mirrorProbeIndex  = "i"
	mirrorProbeOutput = "v"
)

// mirrorProbe evaluates expr over one row per entry of inputs, whose
// columns are named by inputs' keys and hold the entry's values, and
// returns expr's value per row in input order.
func mirrorProbe(t *testing.T, inputs []map[string]chplan.Expr, expr chplan.Expr) []float64 {
	t.Helper()
	db, err := sql.Open("chdb", "")
	if err != nil {
		t.Fatalf("open chdb: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var names []string
	for name := range inputs[0] {
		names = append(names, name)
	}
	tuples := make([]chplan.Expr, len(inputs))
	for i, in := range inputs {
		fields := []chplan.Expr{hvInt(int64(i))}
		for _, name := range names {
			fields = append(fields, in[name])
		}
		tuples[i] = hvCall(chplan.FnTuple, fields...)
	}
	const rowAlias = "_row"
	rows := &chplan.Project{Input: &chplan.OneRow{}, Projections: []chplan.Projection{
		{Expr: hvCall(chplan.FnArrayJoin, hvCall(chplan.FnArray, tuples...)), Alias: rowAlias},
	}}
	unpacked := []chplan.Projection{{Expr: hvCall(chplan.FnTupleElement, hvCol(rowAlias), hvInt(1)), Alias: "_ord"}}
	for i, name := range names {
		const firstFieldAfterOrdinal = 2
		unpacked = append(unpacked, chplan.Projection{Expr: hvCall(chplan.FnTupleElement, hvCol(rowAlias), hvInt(int64(i+firstFieldAfterOrdinal))), Alias: name})
	}
	plan := &chplan.Project{
		Input:       &chplan.Project{Input: rows, Projections: unpacked},
		Projections: []chplan.Projection{{Expr: hvCol("_ord"), Alias: "_ord"}, {Expr: expr, Alias: mirrorProbeOutput}},
	}
	query, args, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("emit: %v", err)
	}
	result, err := chdbsession.SafeQuery(context.Background(), db, "SELECT "+mirrorProbeOutput+" FROM ("+query+") ORDER BY _ord", args...)
	if err != nil {
		t.Fatalf("query: %v\n%s", err, query)
	}
	defer result.Close()
	var out []float64
	for result.Next() {
		var v float64
		if err := result.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	if err := result.Err(); err != nil {
		t.Fatal(err)
	}
	if len(out) != len(inputs) {
		t.Fatalf("%d results for %d inputs", len(out), len(inputs))
	}
	return out
}

// TestGoLog2Expr_ChDB_MatchesMathLog2 holds goLog2Expr to Go's math.Log2
// bit for bit on the substrate: powers of two, the trim points and bucket
// bounds whose log2 ClickHouse's own log2 rounds differently (3, 2.5,
// 0.3), subnormals, the special values, and random positive floats across
// the exponent range.
func TestGoLog2Expr_ChDB_MatchesMathLog2(t *testing.T) {
	values := []float64{
		1, 2, 0.5, 3, 2.5, 0.3, 1.5, 0.75, 1e-300, 1e300, math.MaxFloat64,
		math.SmallestNonzeroFloat64, 3 * math.SmallestNonzeroFloat64, 0x1p-1023,
		0, math.Inf(1), math.NaN(), ExponentialBucketBound(13, 3), ExponentialBucketBound(-7, 8),
	}
	const randomValues = 2000
	rng := rand.New(rand.NewPCG(1, 2))
	for range randomValues {
		values = append(values, math.Float64frombits(rng.Uint64()&^(1<<63)))
	}
	inputs := make([]map[string]chplan.Expr, len(values))
	for i, v := range values {
		if math.IsNaN(v) {
			// A random bit pattern can be a NaN: it stays a NaN.
			v = math.NaN()
		}
		inputs[i] = map[string]chplan.Expr{mirrorProbeInput: hvLit(v)}
	}
	got := mirrorProbe(t, inputs, goLog2Expr(hvCol(mirrorProbeInput)))
	for i, v := range values {
		want := math.Log2(v)
		if math.IsNaN(want) && math.IsNaN(got[i]) {
			continue
		}
		if math.Float64bits(got[i]) != math.Float64bits(want) {
			t.Errorf("log2(%v) = %v, Go %v", v, got[i], want)
		}
	}
}

// TestExponentialBoundExpr_ChDB_MatchesReference holds exponentialBoundExpr
// to the bounds the reference's own bucket iterator reports, bit for bit,
// for every schema from OTel's coarsest to the reference's finest: indices
// on both sides of zero and the buckets at each end of the schema's range,
// the top bucket of regular numbers (upper bound math.MaxFloat64), the
// buckets just below it, whose bounds are 2^1023 and above, and the +Inf
// bucket past it.
func TestExponentialBoundExpr_ChDB_MatchesReference(t *testing.T) {
	const (
		firstIdx = -60
		lastIdx  = 60
	)
	var want []float64
	var inputs []map[string]chplan.Expr
	for schema := int32(otelMinScale); schema <= referenceMaxSchema; schema++ {
		first, last := exponentialIndexRange(schema)
		for _, span := range [][2]int32{{first, first + edgeBuckets}, {firstIdx, lastIdx}, {last - edgeBuckets, last}} {
			for _, b := range referenceLadder(t, schema, span[0], span[1], false) {
				want = append(want, b.Upper)
				inputs = append(inputs, map[string]chplan.Expr{
					mirrorProbeScale: hvInt(int64(schema)),
					mirrorProbeIndex: hvCall(chplan.FnToInt64, hvInt(int64(b.Index))),
				})
			}
		}
	}
	table := exponentialBoundsTableExpr()
	got := mirrorProbe(t, inputs, exponentialBoundExpr(
		func() chplan.Expr { return hvCol(mirrorProbeIndex) },
		func() chplan.Expr { return hvCol(mirrorProbeScale) },
		table,
	))
	for i := range want {
		if math.Float64bits(got[i]) != math.Float64bits(want[i]) {
			t.Errorf("bound %d (%v) = %v, reference %v", i, inputs[i], got[i], want[i])
		}
	}
}
