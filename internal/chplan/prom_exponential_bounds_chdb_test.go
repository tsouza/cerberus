//go:build chdb

package chplan_test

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
		fields := []chplan.Expr{probeInt(int64(i))}
		for _, name := range names {
			fields = append(fields, in[name])
		}
		tuples[i] = probeCall(chplan.FnTuple, fields...)
	}
	const rowAlias = "_row"
	rows := &chplan.Project{Input: &chplan.OneRow{}, Projections: []chplan.Projection{
		{Expr: probeCall(chplan.FnArrayJoin, probeCall(chplan.FnArray, tuples...)), Alias: rowAlias},
	}}
	unpacked := []chplan.Projection{{Expr: probeCall(chplan.FnTupleElement, probeCol(rowAlias), probeInt(1)), Alias: "_ord"}}
	for i, name := range names {
		const firstFieldAfterOrdinal = 2
		unpacked = append(unpacked, chplan.Projection{Expr: probeCall(chplan.FnTupleElement, probeCol(rowAlias), probeInt(int64(i+firstFieldAfterOrdinal))), Alias: name})
	}
	plan := &chplan.Project{
		Input:       &chplan.Project{Input: rows, Projections: unpacked},
		Projections: []chplan.Projection{{Expr: probeCol("_ord"), Alias: "_ord"}, {Expr: expr, Alias: mirrorProbeOutput}},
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

// TestGoLog2Expr_ChDB_MatchesMathLog2 holds chplan.GoLog2Expr to Go's math.Log2
// bit for bit on the substrate: powers of two, the trim points and bucket
// bounds whose log2 ClickHouse's own log2 rounds differently (3, 2.5,
// 0.3), subnormals, the special values, and random positive floats across
// the exponent range.
func TestGoLog2Expr_ChDB_MatchesMathLog2(t *testing.T) {
	values := []float64{
		1, 2, 0.5, 3, 2.5, 0.3, 1.5, 0.75, 1e-300, 1e300, math.MaxFloat64,
		math.SmallestNonzeroFloat64, 3 * math.SmallestNonzeroFloat64, 0x1p-1023,
		0, math.Inf(1), math.NaN(), chplan.ExponentialBucketBound(13, 3), chplan.ExponentialBucketBound(-7, 8),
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
		inputs[i] = map[string]chplan.Expr{mirrorProbeInput: probeLit(v)}
	}
	got := mirrorProbe(t, inputs, chplan.GoLog2Expr(probeCol(mirrorProbeInput)))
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

// TestExponentialBoundExpr_ChDB_MatchesReference holds chplan.ExponentialBoundExpr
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
					mirrorProbeScale: probeInt(int64(schema)),
					mirrorProbeIndex: probeCall(chplan.FnToInt64, probeInt(int64(b.Index))),
				})
			}
		}
	}
	table := chplan.ExponentialBoundsTableExpr()
	got := mirrorProbe(t, inputs, chplan.ExponentialBoundExpr(
		func() chplan.Expr { return probeCol(mirrorProbeIndex) },
		func() chplan.Expr { return probeCol(mirrorProbeScale) },
		table,
	))
	for i := range want {
		if math.Float64bits(got[i]) != math.Float64bits(want[i]) {
			t.Errorf("bound %d (%v) = %v, reference %v", i, inputs[i], got[i], want[i])
		}
	}
}

// probe* build the probe rows' expressions.
func probeLit(v float64) chplan.Expr { return &chplan.LitFloat{V: v} }
func probeInt(v int64) chplan.Expr   { return &chplan.LitInt{V: v} }
func probeCol(name string) chplan.Expr {
	return &chplan.ColumnRef{Name: name}
}

func probeCall(fn chplan.Fn, args ...chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: fn, Args: args}
}

// TestGoExp2Expr_ChDB_MatchesMathExp2 holds chplan.GoExp2Expr to Go's
// math.Exp2 bit for bit on the substrate: integers, the halves the argument
// reduction rounds away from zero, both thresholds and their neighbours, the
// exponents past the largest normal power of two and inside the subnormal
// range, the special values, and random arguments across the whole domain.
func TestGoExp2Expr_ChDB_MatchesMathExp2(t *testing.T) {
	values := []float64{
		0, 1, -1, 0.5, -0.5, 1.5, -1.5, 2.5, 0.1, -0.3, 10.75, 1.3333333333333333,
		1023, 1023.4, 1023.5, 1023.75, 1023.9999999999999, 1024, 1e300,
		-1022, -1022.5, -1023.25, -1050.7, -1073.9, -1074, -1074.0000000000002, -1e300,
		math.Inf(1), math.Inf(-1), math.NaN(),
	}
	const (
		randomValues = 4000
		domainWidth  = 2100
		domainLow    = -1076
	)
	rng := rand.New(rand.NewPCG(3, 4))
	for range randomValues {
		values = append(values, domainLow+rng.Float64()*domainWidth)
	}
	inputs := make([]map[string]chplan.Expr, len(values))
	for i, v := range values {
		inputs[i] = map[string]chplan.Expr{mirrorProbeInput: probeLit(v)}
	}
	got := mirrorProbe(t, inputs, chplan.GoExp2Expr(probeCol(mirrorProbeInput)))
	for i, v := range values {
		want := math.Exp2(v)
		if math.IsNaN(want) && math.IsNaN(got[i]) {
			continue
		}
		if math.Float64bits(got[i]) != math.Float64bits(want) {
			t.Errorf("exp2(%v) = %v, Go %v", v, got[i], want)
		}
	}
}

// TestExponentialBoundIndexExpr_ChDB_MatchesBoundOrder holds
// chplan.ExponentialBoundIndexExpr to the index the bounds themselves order
// a value into, at every schema from OTel's coarsest to the reference's
// finest: each bound exactly, its two neighbouring floats, and random
// values between neighbouring bounds, both the at-most and the
// strictly-below reading.
func TestExponentialBoundIndexExpr_ChDB_MatchesBoundOrder(t *testing.T) {
	const (
		firstIdx      = -24
		lastIdx       = 24
		randomPerSpan = 1
	)
	rng := rand.New(rand.NewPCG(5, 6))
	type probe struct {
		x      float64
		schema int32
		le, lt int64
	}
	// orderIndex is the largest index whose bound is at most x (lt: below
	// x), searched over the probed span and one index past each end.
	orderIndex := func(x float64, schema int32, strict bool) int64 {
		k := int64(firstIdx - 1)
		for i := int32(firstIdx); i <= lastIdx+1; i++ {
			b := chplan.ExponentialBucketBound(i, schema)
			if b < x || (!strict && b == x) {
				k = int64(i)
			}
		}
		return k
	}
	var probes []probe
	for schema := int32(otelMinScale); schema <= referenceMaxSchema; schema++ {
		var xs []float64
		for i := int32(firstIdx); i <= lastIdx; i++ {
			b := chplan.ExponentialBucketBound(i, schema)
			next := chplan.ExponentialBucketBound(i+1, schema)
			if b == 0 || math.IsInf(next, 1) {
				continue
			}
			xs = append(xs, b, math.Nextafter(b, 0), math.Nextafter(b, math.Inf(1)))
			for range randomPerSpan {
				xs = append(xs, b+(next-b)*rng.Float64())
			}
		}
		for _, x := range xs {
			probes = append(probes, probe{x, schema, orderIndex(x, schema, false), orderIndex(x, schema, true)})
		}
	}
	inputs := make([]map[string]chplan.Expr, len(probes))
	for i, p := range probes {
		inputs[i] = map[string]chplan.Expr{mirrorProbeInput: probeLit(p.x), mirrorProbeScale: probeInt(int64(p.schema))}
	}
	table := chplan.ExponentialBoundsTableExpr()
	// probeBatch keeps each probe query under ClickHouse's query-size cap.
	const probeBatch = 1000
	for _, strict := range []bool{false, true} {
		var got []float64
		for start := 0; start < len(inputs); start += probeBatch {
			batch := inputs[start:min(start+probeBatch, len(inputs))]
			got = append(got, mirrorProbe(t, batch, probeCall(chplan.FnToFloat64, chplan.ExponentialBoundIndexExpr(
				probeCol(mirrorProbeInput),
				func() chplan.Expr { return probeCol(mirrorProbeScale) },
				func() chplan.Expr { return table },
				strict,
			)))...)
		}
		for i, p := range probes {
			want := p.le
			if strict {
				want = p.lt
			}
			if int64(got[i]) != want {
				t.Errorf("schema %d x=%v strict=%v: index %v, bounds order it at %d", p.schema, p.x, strict, got[i], want)
			}
		}
	}
}
