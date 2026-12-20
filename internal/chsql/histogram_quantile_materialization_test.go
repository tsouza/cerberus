package chsql_test

import (
	"context"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// TestEmitHistogramQuantile_MaterialisesEveryArrayWalkOnce pins the
// classic-quantile emitter's staging contract: each expensive per-row
// array walk it needs — the coalescing keep mask, the Float64 bucket
// cast, the coalesced bound array, the cumulative ladder, its monotonic
// repair and the rank walk's stop index — appears EXACTLY ONCE
// in the emitted SQL: a column of the preparation stage, or a lambda
// parameter the kernel binds it to.
//
// Why this is a hard assertion and not a style preference. The
// interpolation reads those quantities four to eight times each, and
// when they are written inline every reference re-renders the whole
// underlying expression tree. Such a query is only affordable because
// ClickHouse's query analyzer folds the repeated occurrences into one
// evaluation — and that fold is not a property of the SQL, it is a
// property of a setting that can be switched off per query
// (internal/engine/query_settings_rules.go stamps `enable_analyzer=0`
// on some plan shapes). With the analyzer off, every repeat is
// evaluated for real: on the native (exponential) quantile path exactly
// that combination exhausted the server's memory limit inside
// arrayMap/arraySum scalar evaluation. Counting occurrences here makes
// the single evaluation a property of the emitted bytes, so re-inlining
// any of these quantities fails the build instead of waiting for an
// analyzer setting to expose it in production.
func TestEmitHistogramQuantile_MaterialisesEveryArrayWalkOnce(t *testing.T) {
	t.Parallel()

	// The two Attributes-canonicalising arrayMap calls the Scan-side
	// projection contributes are not part of the quantile arithmetic;
	// this plan has none of them, so every arrayMap counted below belongs
	// to the quantile itself.
	plan := &chplan.HistogramQuantile{
		Input:                classicQuantileTestInput(),
		Phi:                  0.9,
		BucketCountsColumn:   "BucketCounts",
		ExplicitBoundsColumn: "ExplicitBounds",
		GroupBy:              []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}},
		GroupByAliases:       []string{"Attributes"},
	}

	// The monotonic repair's own array walks (hqPrefixMax), each rendered
	// once: the two sorts that rank the rungs, the running maximum's fill,
	// and the maps that number the NaN runs, rank, bind the ranks once,
	// negate the rank differences, sum the drawdown, flag the records and
	// restore the equal rungs.
	const (
		repairSorts = 2
		repairFills = 1
		repairMaps  = 7
	)
	// The tolerance repair's own walks (hqMonotonicRepairUnsettled and
	// hqMonotonicRepairScan), each rendered once: the running maximum moved
	// one rung up (one concat), the chunks of the ladder, the running maximum
	// and the near-record flags (three splits), the scan's fold and its
	// carry-forward fill, and the maps that bind the running maximum, its
	// shifted copy, the near-record flags, the chunk starts and the kept
	// positions (five), flag the near records and the chunk starts (two),
	// repair each chunk, expand the kept positions into marks and restore the
	// held rungs.
	const (
		toleranceConcats = 1
		toleranceSplits  = 3
		toleranceFolds   = 1
		toleranceFills   = 1
		toleranceMaps    = 5 + 2 + 3
	)
	// The kernel binds the repaired ladder, its observations and the rank
	// walk's stop index (hqLet), one map each.
	const kernelBindings = 3

	want := map[string]int{
		"arrayFilter(": 1, // coalesced bounds
		// the summed runs extended over the overflow rung.
		"arrayConcat(": 1 + toleranceConcats,
		"arrayCumSum(": 1, // the repair's NaN-run numbering; the input IS the ladder
		// the runs of equal bounds.
		"arraySplit(": 1 + toleranceSplits,
		// the run sum.
		"arrayFold(":       1 + toleranceFolds,
		"arraySum(":        0, // the total is the repaired ladder's top rung
		"arrayFirstIndex(": 1, // the rank walk
		"arraySort(":       repairSorts,
		"arrayFill(":       repairFills + toleranceFills,
		// the coalescing keep mask + the bucket cast + the run sums.
		"arrayMap(": 3 + repairMaps + toleranceMaps + kernelBindings,
	}

	sql, _, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	for fn, n := range want {
		if got := strings.Count(sql, fn); got != n {
			t.Errorf("%s occurs %d time(s), want %d — a quantile array walk is being re-derived at its use sites instead of read from its prepared column or bound parameter\nsql=%s", fn, got, n, sql)
		}
	}
}
