package chsql

import (
	"strconv"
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

// hqNativeField renders the histogram field at 1-based position at of
// nativeQuantileInput's row, read off the input boundary's tuple: with no
// group key the quantile reads every field there.
func hqNativeField(at int) string { return "`_cerb_histogram_input`." + strconv.Itoa(at) }

// Positions of the fields the exhausted-walk assertions read, in
// nativeQuantileInput's row.
const (
	hqFieldSum      = 2
	hqFieldZero     = 5
	hqFieldPositive = 7
	hqFieldNegative = 9
)

// hqExhaustedFiniteSumHead is the exhausted-walk branch up to the fallback's
// walk position: Sum not NaN, the iterator yielded at least one bucket, and
// the fallback reads the upper edge at edge, the position armSelectFiniteSum
// chose. The position is written out where it is read, so the assertions
// below anchor on this head and read the arm selection and nothing else.
func hqExhaustedFiniteSumHead(edge string) string {
	n, p, z := hqNativeField(hqFieldNegative), hqNativeField(hqFieldPositive), hqNativeField(hqFieldZero)
	return "if(isNaN(" + hqNativeField(hqFieldSum) + "), nan, " +
		"if(if(length(" + n + ") = 0, if(length(" + p + ") = 0, " + z + " = 0, 0), 0), 0., " +
		"if(" + edge + " <= length(" + n + "), "
}

// The forward arm's fallback position: w.lastIterated, the top of the walk
// order.
func hqLastIteratedEdge() string {
	n, p, z := hqNativeField(hqFieldNegative), hqNativeField(hqFieldPositive), hqNativeField(hqFieldZero)
	return "if(length(" + p + ") > 0, length(" + n + ") + 1 + length(" + p + "), " +
		"if(" + z + " > 0, length(" + n + ") + 1, length(" + n + ")))"
}

// The backward arm's fallback position: w.firstIterated, the bottom of the
// walk order.
func hqFirstIteratedEdge() string {
	return "if(length(" + hqNativeField(hqFieldNegative) + ") > 0 OR " + hqNativeField(hqFieldZero) + " > 0, 1, 2)"
}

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
// over two arms, so neither arm directly follows the exhausted-walk head.
func TestMutation_HQNativeArmSelectFiniteSum_ForwardBelowReverseWalkPhi(t *testing.T) {
	t.Parallel()

	sql := emitNodeSQL(t, hqNativeMutationPlan(0.25))
	if !strings.Contains(sql, hqExhaustedFiniteSumHead(hqLastIteratedEdge())) {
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
// runtime if's closing parenthesis, not directly by the head's comparison).
func TestMutation_HQNativeArmSelectFiniteSum_BackwardAtReverseWalkPhi(t *testing.T) {
	t.Parallel()

	sql := emitNodeSQL(t, hqNativeMutationPlan(reverseWalkPhi))
	if !strings.Contains(sql, hqExhaustedFiniteSumHead(hqFirstIteratedEdge())) {
		t.Fatalf("a literal phi AT reverseWalkPhi must resolve the exhausted-walk fallback to the "+
			"backward arm's firstIterated edge at emit time, got %q", sql)
	}
}

// TestMutation_HQNativeStopIndex_StagedOnceAndReadBack pins the stage
// protocol the native quantile's writers run on: the writer set that stages
// the stop index renders the rank walk (its helper names hold no staged
// index), and every writer built after it reads the staged column. Inverting
// that test makes the defining stage dereference an index it has not staged
// yet, and every consumer re-render the rank walk, the expansion the stage
// exists to avoid.
//
// Kills the CONDITIONALS_NEGATION mutant of
// histogram_quantile_native.go:`helpers.idx != nil`.
//
// phi is computed, so both walk directions and the phi = 0 / phi = 1
// populated positions are reachable and the walk position is staged on its
// own, reading the stop index as its fallback.
func TestMutation_HQNativeStopIndex_StagedOnceAndReadBack(t *testing.T) {
	t.Parallel()

	sql := emitNodeSQL(t, hqNativeComputedPhiMutationPlan())

	// The stop index is DEFINED once, by expansion: each walk direction's
	// search renders once, in the first stage.
	for _, walk := range []string{"arrayFirstIndex(c -> (if(c >= (", "arrayLastIndex(c -> (if(c >= (("} {
		if got := strings.Count(sql, walk); got != 1 {
			t.Fatalf("the rank walk must render once, in the stop index's stage: expected %q once, got %d, in\n%s", walk, got, sql)
		}
	}
	if got := strings.Count(sql, " AS `_cerb_hq_s1`"); got != 1 {
		t.Fatalf("the stop index must be staged once as `_cerb_hq_s1`, got %d, in\n%s", got, sql)
	}
	// … and READ BACK through its column: the walk position falls back to it.
	walk := "arrayConcat(arrayReverse(" + hqNativeField(hqFieldNegative) + "), [" + hqNativeField(hqFieldZero) + "], " + hqNativeField(hqFieldPositive) + ")"
	position := "multiIf(`PhiCol` = 0, arrayFirstIndex(c -> c > 0, " + walk + "), `PhiCol` = 1, arrayLastIndex(c -> c > 0, " + walk + "), `_cerb_hq_s1`) AS `_cerb_hq_s2`"
	if !strings.Contains(sql, position) {
		t.Fatalf("the staged stop index must be read back by name: expected %q in\n%s", position, sql)
	}
}

// TestMutation_HQNativePopulatedEdges_RenderedOnlyWhereRead pins
// hqNativeBindInterpolation's atEdge: the first/last populated positions are
// rendered when phi is 0, 1 or computed, the only plans that read them, and
// not for a literal phi strictly inside (0, 1), where they would be two array
// walks per row that nothing reads. Kills the mutants of atEdge's literal-phi
// switch and of its `h.PhiExpr == nil` test.
func TestMutation_HQNativePopulatedEdges_RenderedOnlyWhereRead(t *testing.T) {
	t.Parallel()

	const firstPopulated = "arrayFirstIndex(c -> c > 0, "
	const lastPopulated = "arrayLastIndex(c -> c > 0, "
	for _, tc := range []struct {
		name        string
		plan        *chplan.HistogramQuantileNative
		first, last bool
	}{
		{"phi=0", hqNativeMutationPlan(0), true, false},
		{"phi=1", hqNativeMutationPlan(1), false, true},
		{"computed phi", hqNativeComputedPhiMutationPlan(), true, true},
		{"phi=0.25", hqNativeMutationPlan(0.25), false, false},
		{"phi=reverseWalkPhi", hqNativeMutationPlan(reverseWalkPhi), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sql := emitNodeSQL(t, tc.plan)
			for _, edge := range []struct {
				walk string
				want bool
			}{{firstPopulated, tc.first}, {lastPopulated, tc.last}} {
				if got := strings.Contains(sql, edge.walk); got != edge.want {
					t.Fatalf("%s rendered = %v, want %v, in\n%s", edge.walk, got, edge.want, sql)
				}
			}
		})
	}
}
