package chsql

import (
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

// hqNativeMutationPlan returns a HistogramQuantileNative over the default
// OTel-CH exp-histogram column names, parameterised only by the literal phi —
// phi is what selects the rank-walk direction at emit time, which is the axis
// every test in this file varies.
func hqNativeMutationPlan(phi float64) *chplan.HistogramQuantileNative {
	return &chplan.HistogramQuantileNative{
		Input:                      nativeQuantileInput(true),
		Phi:                        phi,
		ScaleColumn:                "Scale",
		ZeroCountColumn:            "ZeroCount",
		PositiveOffsetColumn:       "PositiveOffset",
		PositiveBucketCountsColumn: "PositiveBucketCounts",
		NegativeOffsetColumn:       "NegativeOffset",
		NegativeBucketCountsColumn: "NegativeBucketCounts",
		CountColumn:                "Count",
		SumColumn:                  "Sum",
	}
}

// hqNativeComputedPhiMutationPlan returns hqNativeMutationPlan with phi read
// per row from the PhiCol column, so every arm and helper is reachable.
func hqNativeComputedPhiMutationPlan() *chplan.HistogramQuantileNative {
	plan := hqNativeMutationPlan(0)
	plan.PhiExpr = &chplan.ColumnRef{Name: "PhiCol"}
	return plan
}

// The exhausted-walk branch: Sum not NaN, the iterator yielded at least one
// bucket, and the fallback reads the upper edge at the position bound as
// `_cerb_hq_edge_pos`. That binding is armSelectFiniteSum's choice, and it is
// the ONLY place in the emitted chain where that helper's output lands, so
// the assertions below anchor on it and read the arm selection and nothing
// else.
const hqExhaustedFiniteSumHead = "if(isNaN(`Sum`), nan, " +
	"if(length(`NegativeBucketCounts`) = 0 AND length(`PositiveBucketCounts`) = 0 AND `ZeroCount` = 0, 0., " +
	"if(`_cerb_hq_edge_pos` <= length(`NegativeBucketCounts`), "

// The alias the exhausted-walk fallback's walk position is bound to.
const hqEdgePosBinding = " AS `_cerb_hq_edge_pos`"

// The forward arm's fallback position: w.lastIterated, the top of the walk
// order.
const hqLastIteratedEdge = "if(length(`PositiveBucketCounts`) > 0, " +
	"length(`NegativeBucketCounts`) + 1 + length(`PositiveBucketCounts`), " +
	"if(`ZeroCount` > 0, length(`NegativeBucketCounts`) + 1, length(`NegativeBucketCounts`)))"

// The backward arm's fallback position: w.firstIterated, the bottom of the
// walk order.
const hqFirstIteratedEdge = "if(length(`NegativeBucketCounts`) > 0 OR `ZeroCount` > 0, 1, 2)"

// TestMutation_HQNativeArmSelectFiniteSum_ForwardBelowReverseWalkPhi pins the
// exhausted-walk fallback for a literal phi BELOW reverseWalkPhi: reference
// Prometheus walks forward there, so the bucket its iterator is left sitting
// on is the LAST one the walk order yields, and the arm must be resolved at
// emit time — a literal phi is query shape, not per-row data, so no runtime
// branch belongs in the SQL.
//
// Kills, in
// histogram_quantile_native.go:`w.armSelectFiniteSum = func(fwd, rev Frag) Frag`,
// the CONDITIONALS_NEGATION on `h.Phi < reverseWalkPhi` (-> `>=`), which picks
// the backward arm's firstIterated edge for phi = 0.25, and the
// CONDITIONALS_NEGATION on `h.PhiExpr == nil` (-> `!= nil`), which drops
// through to the computed-phi form and emits a runtime `if(0.25 < 0.5, …)`
// over two arms, so neither arm is followed directly by the binding's alias.
func TestMutation_HQNativeArmSelectFiniteSum_ForwardBelowReverseWalkPhi(t *testing.T) {
	t.Parallel()

	sql := emitNodeSQL(t, hqNativeMutationPlan(0.25))
	if !strings.Contains(sql, hqExhaustedFiniteSumHead) || !strings.Contains(sql, hqLastIteratedEdge+hqEdgePosBinding) {
		t.Fatalf("a literal phi below reverseWalkPhi must resolve the exhausted-walk fallback to the "+
			"forward arm's lastIterated edge at emit time, got %q", sql)
	}
}

// TestMutation_HQNativeArmSelectFiniteSum_BackwardAtReverseWalkPhi pins the
// BOUNDARY of the same choice. reverseWalkPhi is reference Prometheus's own
// `q < 0.5` test, so phi EQUAL to it belongs to the backward arm — its
// fallback edge is the FIRST position the walk order yields.
//
// Kills, in the same
// histogram_quantile_native.go:`w.armSelectFiniteSum = func(fwd, rev Frag) Frag`,
// the CONDITIONALS_BOUNDARY on `h.Phi < reverseWalkPhi` (-> `<=`), the only
// mutant that changes behaviour at exactly phi == 0.5, and again its
// CONDITIONALS_NEGATION (`>=`, also forward here) and the
// CONDITIONALS_NEGATION on `h.PhiExpr == nil` (which emits the runtime
// `if(0.5 < 0.5, …)` form instead, so the backward arm is followed by the
// runtime if's closing parenthesis, not directly by the binding's alias).
func TestMutation_HQNativeArmSelectFiniteSum_BackwardAtReverseWalkPhi(t *testing.T) {
	t.Parallel()

	sql := emitNodeSQL(t, hqNativeMutationPlan(reverseWalkPhi))
	if !strings.Contains(sql, hqExhaustedFiniteSumHead) || !strings.Contains(sql, hqFirstIteratedEdge+hqEdgePosBinding) {
		t.Fatalf("a literal phi AT reverseWalkPhi must resolve the exhausted-walk fallback to the "+
			"backward arm's firstIterated edge at emit time, got %q", sql)
	}
}

// TestMutation_HQNativeHelperColumns_MaterializedOnceAndReadBack pins the
// helper-name protocol emitHistogramQuantileNative's let-bindings run on. Each
// binding builds its writers with the helper names bound SO FAR: an EMPTY name
// means "this binding is the one that computes the quantity, so expand the
// expression", and a non-empty one means "an enclosing binding already holds
// it, read the parameter". Inverting that test makes every writer do exactly
// the wrong thing — the defining binding emits `Col("")`, which renders as an
// empty backtick-quoted identifier, and every consumer re-expands the full
// array walk per use, which is the unbounded-cost shape the binding exists to
// avoid.
//
// Kills the surviving CONDITIONALS_NEGATION mutants of that test:
// histogram_quantile_native.go:`helpers.revCum != ""` and
// histogram_quantile_native.go:`helperCol != ""` (shared by firstPopulated
// and lastPopulated).
//
// phi is computed, so reachesReverseArm and readsPopulatedEdges both hold and
// revCum and the populated positions are all bound.
func TestMutation_HQNativeHelperColumns_MaterializedOnceAndReadBack(t *testing.T) {
	t.Parallel()

	sql := emitNodeSQL(t, hqNativeComputedPhiMutationPlan())

	// Each helper is DEFINED once, by expansion, as the value its alias is
	// bound to …
	for _, want := range []string{
		"arrayReverse(arrayCumSum(arrayReverse(`_cerb_hq_buckets`))) AS `_cerb_hq_revcum`",
		"arrayFirstIndex(c -> c > 0, `_cerb_hq_buckets`) AS `_cerb_hq_first_populated`",
		"arrayLastIndex(c -> c > 0, `_cerb_hq_buckets`) AS `_cerb_hq_last_populated`",
	} {
		if got := strings.Count(sql, want); got != 1 {
			t.Fatalf("helper must be bound once by expansion: expected %q once, got %d, in\n%s", want, got, sql)
		}
	}
	// … and READ BACK through that alias everywhere it is used.
	for _, want := range []string{
		"`_cerb_hq_revcum`[`_cerb_hq_idx`]",
		"multiIf(`PhiCol` = 0, `_cerb_hq_first_populated`, `PhiCol` = 1, `_cerb_hq_last_populated`, `_cerb_hq_idx`) AS `_cerb_hq_interp_pos`",
		"`_cerb_hq_buckets`[`_cerb_hq_first_populated`]",
		"`_cerb_hq_buckets`[`_cerb_hq_last_populated`]",
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("bound helper must be read back by name: expected %q in\n%s", want, sql)
		}
	}
	// The negated guard's signature: Col("") renders as a bare pair of
	// backticks, which no legitimate identifier in this query produces.
	if strings.Contains(sql, "``") {
		t.Fatalf("emitted SQL contains an empty backtick-quoted identifier:\n%s", sql)
	}
}

// TestMutation_HQNativePopulatedEdges_BoundOnlyWhereRead pins
// readsPopulatedEdges: the first/last populated positions are bound when phi
// is 0, 1 or computed, the only plans that read them, and are not bound for a
// literal phi strictly inside (0, 1), where binding them would be two array
// walks per row that nothing reads. Kills the CONDITIONALS_NEGATION mutants
// of each term of readsPopulatedEdges and of hqNativeBindPrepared's
// `if needsEdges`.
func TestMutation_HQNativePopulatedEdges_BoundOnlyWhereRead(t *testing.T) {
	t.Parallel()

	const firstBound = "AS `_cerb_hq_first_populated`"
	const lastBound = "AS `_cerb_hq_last_populated`"
	for _, tc := range []struct {
		name  string
		plan  *chplan.HistogramQuantileNative
		bound bool
	}{
		{"phi=0", hqNativeMutationPlan(0), true},
		{"phi=1", hqNativeMutationPlan(1), true},
		{"computed phi", hqNativeComputedPhiMutationPlan(), true},
		{"phi=0.25", hqNativeMutationPlan(0.25), false},
		{"phi=reverseWalkPhi", hqNativeMutationPlan(reverseWalkPhi), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sql := emitNodeSQL(t, tc.plan)
			for _, alias := range []string{firstBound, lastBound} {
				if got := strings.Contains(sql, alias); got != tc.bound {
					t.Fatalf("%s bound = %v, want %v, in\n%s", alias, got, tc.bound, sql)
				}
			}
		})
	}
}
