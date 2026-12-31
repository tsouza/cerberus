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

// Positions of the fields the bucket walk reads, in nativeQuantileInput's
// row.
const (
	hqFieldZero     = 5
	hqFieldPositive = 7
	hqFieldNegative = 9
)

// The staged columns the value reads once the row is reduced.
const (
	hqStagedIdx  = "`_cerb_hq_idx`"
	hqStagedNLen = "`_cerb_hq_nlen`"
	hqStagedPLen = "`_cerb_hq_plen`"
	hqStagedSum  = "`_cerb_hq_field_Sum`"
	hqStagedZero = "`_cerb_hq_field_ZeroCount`"
)

// The bound the exhausted walk's fallback reads, in the staged bounds.
const hqStagedEdge = "arrayElement(`_cerb_hq_bounds`, ?)"

// hqExhaustedWalk is the exhausted-walk branch: NaN for a NaN Sum, and
// otherwise the upper bound of the last bucket the walk yields, the first of
// edges its histogram has, or 0 where it has none.
func hqExhaustedWalk(edges ...string) string {
	return "if(" + hqStagedIdx + " = 0, if(isNaN(" + hqStagedSum + "), nan, multiIf(" + strings.Join(edges, ", ") + ", 0.)), "
}

// The three buckets a walk can end on, each under the test that the walk
// yields it, over a schema that stores no zero threshold.
const (
	hqPositiveEdge = hqStagedPLen + " > 0, " + hqStagedEdge
	hqZeroEdge     = hqStagedZero + " > 0, 0."
	hqNegativeEdge = hqStagedNLen + " > 0, -" + hqStagedEdge
)

// TestMutation_HQNativeArmSelectFiniteSum pins the exhausted-walk fallback of
// a literal phi: the reference walks forward below reverseWalkPhi and backward
// from it on (`q < 0.5`), so the bucket its iterator is left on is the topmost
// or the bottommost one. The arm is resolved at emit time, a literal phi being
// query shape and not data, in the branch and in the index of the bound it
// reads.
//
// Kills, in
// histogram_quantile_native.go:`w.armSelectFiniteSum = func(fwd, rev Frag) Frag`,
// every mutant of `h.Phi < reverseWalkPhi` (phi at the boundary tells `<=`
// apart) and the negation of `h.PhiExpr == nil`, which emits a runtime
// `if(0.25 < 0.5, …)` over both arms.
func TestMutation_HQNativeArmSelectFiniteSum(t *testing.T) {
	t.Parallel()

	negative, positive := hqNativeField(hqFieldNegative), hqNativeField(hqFieldPositive)
	negativeOffset, positiveOffset := "toInt64("+hqNativeField(hqFieldNegative-1)+")", "toInt64("+hqNativeField(hqFieldPositive-1)+")"
	for name, tc := range map[string]struct {
		phi         float64
		walk, index string
	}{
		"forward below": {
			0.25,
			hqExhaustedWalk(hqPositiveEdge, hqZeroEdge, hqNegativeEdge),
			", if(length(" + positive + ") > 0, " + positiveOffset + " + toInt64(length(" + positive + ")), " + negativeOffset + ")]",
		},
		"backward at": {
			reverseWalkPhi,
			hqExhaustedWalk(hqNegativeEdge, hqZeroEdge, hqPositiveEdge),
			", if(length(" + negative + ") > 0, " + negativeOffset + " + (toInt64(length(" + negative + ")) - 1), " + positiveOffset + " + 1)]",
		},
	} {
		sql := emitNodeSQL(t, hqNativeMutationPlan(tc.phi))
		for _, want := range []string{tc.walk, tc.index} {
			if !strings.Contains(sql, want) {
				t.Errorf("%s reverseWalkPhi: the exhausted walk does not end on its own arm's bucket: want %q in\n%s", name, want, sql)
			}
		}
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
// populated positions are reachable.
func TestMutation_HQNativeStopIndex_StagedOnceAndReadBack(t *testing.T) {
	t.Parallel()

	sql := emitNodeSQL(t, hqNativeComputedPhiMutationPlan())

	// The stop index is DEFINED once, by expansion: each walk direction's
	// search renders once, in the stage over the staged level.
	for _, walk := range []string{"arrayFirstIndex(c -> (if(c >= (", "arrayLastIndex(c -> (if(c >= (("} {
		if got := strings.Count(sql, walk); got != 1 {
			t.Fatalf("the rank walk must render once, in the stop index's stage: expected %q once, got %d, in\n%s", walk, got, sql)
		}
	}
	if got := strings.Count(sql, "SELECT *, multiIf(`_cerb_hq_phi` = 0, arrayFirstIndex(c -> c > 0, "); got != 1 {
		t.Fatalf("the stop index must be staged once as `_cerb_hq_idx`, got %d, in\n%s", got, sql)
	}
	// … and READ BACK through its column: the stop bucket's own count.
	walk := "arrayConcat(arrayReverse(" + hqNativeField(hqFieldNegative) + "), [" + hqNativeField(hqFieldZero) + "], " + hqNativeField(hqFieldPositive) + ")"
	if count := walk + "[`_cerb_hq_idx`]"; !strings.Contains(sql, count) {
		t.Fatalf("the staged stop index must be read back by name: expected %q in\n%s", count, sql)
	}
}

// TestMutation_HQNativePopulatedEdges_RenderedOnlyWhereRead pins
// the stop index's edges: the first/last populated positions are
// rendered when phi is 0, 1 or computed, the only plans that read them, and
// not for a literal phi strictly inside (0, 1), where they would be two array
// walks per row that nothing reads. Kills the mutants of w.idx's literal-phi
// switch and of its `h.PhiExpr != nil` test.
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

// TestEmit_HistogramQuantileNative_StagesTheComputedLevelInScope pins where a
// level the statement computes is written out: once, in a derived query that
// has every input column the level reads under that column's own name. Over
// the input boundary the row is one tuple, so the query publishes the column
// beside the level; over the unpacked row the column is there already.
func TestEmit_HistogramQuantileNative_StagesTheComputedLevelInScope(t *testing.T) {
	t.Parallel()

	level := &chplan.Binary{Op: chplan.OpMul, Left: &chplan.ColumnRef{Name: "Sum"}, Right: &chplan.ColumnRef{Name: "Count"}}
	packed := hqNativeMutationPlan(0)
	packed.PhiExpr = level
	unpacked := hqNativeMutationPlan(0)
	unpacked.PhiExpr = level
	unpacked.GroupBy = []chplan.Expr{&chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{&chplan.ColumnRef{Name: "Scale"}}}}
	for name, tc := range map[string]struct {
		plan *chplan.HistogramQuantileNative
		want string
	}{
		"packed":   {packed, "SELECT *, `_cerb_histogram_input`.1 AS `Count`, `_cerb_histogram_input`.2 AS `Sum`, (`Sum` * `Count`) AS `_cerb_hq_phi` FROM (SELECT arrayJoin("},
		"unpacked": {unpacked, "SELECT *, (`Sum` * `Count`) AS `_cerb_hq_phi` FROM (SELECT `_cerb_histogram_input`.1 AS "},
	} {
		sql := emitNodeSQL(t, tc.plan)
		if strings.Count(sql, "`Sum` * `Count`") != 1 || !strings.Contains(sql, tc.want) {
			t.Errorf("%s: the level is not computed once, over the columns it reads: want %q\n--- sql ---\n%s", name, tc.want, sql)
		}
	}
}
