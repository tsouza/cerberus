package chsql

import (
	"context"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

func TestHistogramQuantileValueFrag_DividesRankBeforeWidth(t *testing.T) {
	t.Parallel()

	b := NewBuilder()
	histogramQuantileValueFrag(&chplan.HistogramQuantile{
		Phi:                  0.5,
		BucketCountsColumn:   "BucketCounts",
		ExplicitBoundsColumn: "ExplicitBounds",
	}, hqClassicHelperColumns{})(b)

	if !strings.Contains(b.String(), " * (((0.5 *") {
		t.Fatalf("interpolation must divide the rank offset before multiplying by the bucket width:\n%s", b.String())
	}
}

// TestHistogramQuantileValueFrag_PhiExprGating kills the
// CONDITIONALS_NEGATION mutants that gate the rank search: the `!w.signed`
// choosing a first-index scan over the bisecting fold in
// histogram_quantile.go:`func (w hqClassicWriters) rankSearch`, the
// `!w.computed` choosing the bare predicate in
// histogram_quantile.go:`func (w hqClassicWriters) firstIndexWhere`, and
// histogram_quantile.go:`h.PhiExpr == nil`, hqPhiDomain's early return
// before the isNaN wrapper.
//
// The literal-Phi path (h.PhiExpr == nil) must render the BARE `c >=
// <target>` comparison as the arrayFirstIndex predicate and must NOT
// wrap the whole expression in an `isNaN(phi) → nan` guard (h.Phi is a
// query-shape constant, resolved at emit time). The computed-PhiExpr path
// is the mirror: CH 24.8 rejects a scalar subquery inside
// arrayFirstIndex's filter unless the comparison is re-folded through
// `if(...)`, so the predicate must render as `(if(c >= <target>, 1, 0) =
// 1)`, and the runtime phi CAN be NaN, so the isNaN guard must wrap the
// whole expression. A signed ladder searches with the bisecting fold and
// no first-index scan at all.
func TestHistogramQuantileValueFrag_PhiExprGating(t *testing.T) {
	t.Parallel()

	const bisect = "arrayFold((_cerb_hqc_search, _cerb_hqc_step) -> "
	render := func(h *chplan.HistogramQuantile) string {
		h.BucketCountsColumn, h.ExplicitBoundsColumn = "BucketCounts", "ExplicitBounds"
		b := NewBuilder()
		histogramQuantileValueFrag(h, hqClassicHelperColumns{})(b)
		return b.String()
	}

	t.Run("literal phi: bare predicate, no isNaN guard", func(t *testing.T) {
		t.Parallel()
		sql := render(&chplan.HistogramQuantile{Phi: 0.5})
		if !strings.Contains(sql, "arrayFirstIndex(c -> c >=") {
			t.Errorf("literal phi must use the bare `c >= target` predicate (histogram_quantile.go:`func (w hqClassicWriters) firstIndexWhere`'s guard flipped?):\n%s", sql)
		}
		if strings.Contains(sql, "arrayFirstIndex(c -> (if(") {
			t.Errorf("literal phi must NOT wrap the predicate in if(...)=1 (histogram_quantile.go:`func (w hqClassicWriters) firstIndexWhere`'s guard flipped?):\n%s", sql)
		}
		if strings.Contains(sql, bisect) {
			t.Errorf("an unsigned ladder must not bisect (histogram_quantile.go:`func (w hqClassicWriters) rankSearch`'s guard flipped?):\n%s", sql)
		}
		if strings.HasPrefix(sql, "if(isNaN(") {
			t.Errorf("literal phi must NOT carry the isNaN guard (histogram_quantile.go:`h.PhiExpr == nil` flipped?):\n%s", sql)
		}
	})

	t.Run("computed phi: wrapped predicate and isNaN guard", func(t *testing.T) {
		t.Parallel()
		sql := render(&chplan.HistogramQuantile{PhiExpr: &chplan.ColumnRef{Name: "PhiCol"}})
		if !strings.Contains(sql, "arrayFirstIndex(c -> (if(c >=") {
			t.Errorf("computed phi must wrap the predicate as (if(c >= ..., 1, 0) = 1) (histogram_quantile.go:`func (w hqClassicWriters) firstIndexWhere`'s guard flipped?):\n%s", sql)
		}
		if !strings.Contains(sql, "= 1),") {
			t.Errorf("computed phi predicate must close with `= 1)` "+
				"(histogram_quantile.go:`func (w hqClassicWriters) firstIndexWhere`'s guard flipped?):\n%s", sql)
		}
		if !strings.HasPrefix(sql, "if(isNaN(") {
			t.Errorf("computed phi must lead with the isNaN(phi) guard "+
				"(histogram_quantile.go:`h.PhiExpr == nil` flipped?):\n%s", sql)
		}
	})

	t.Run("signed ladder: bisecting fold, no scan", func(t *testing.T) {
		t.Parallel()
		sql := render(&chplan.HistogramQuantile{Phi: 0.5, BucketCountsSigned: true})
		if !strings.Contains(sql, bisect) {
			t.Errorf("a signed ladder must search with the bisecting fold (histogram_quantile.go:`func (w hqClassicWriters) rankSearch`'s guard flipped?):\n%s", sql)
		}
		if strings.Contains(sql, "arrayFirstIndex(") {
			t.Errorf("a signed ladder must not scan for its rung:\n%s", sql)
		}
	})
}

func TestEmitHistogramQuantile_LegacyColumnsDoNotDriveInput(t *testing.T) {
	t.Parallel()
	base := func() *chplan.HistogramQuantile {
		return &chplan.HistogramQuantile{
			Input:                classicQuantileInput(),
			Phi:                  0.5,
			BucketCountsColumn:   "BucketCounts",
			ExplicitBoundsColumn: "ExplicitBounds",
		}
	}
	cases := []struct {
		name   string
		mutate func(*chplan.HistogramQuantile)
	}{
		{"BucketCountsColumn empty", func(h *chplan.HistogramQuantile) { h.BucketCountsColumn = "" }},
		{"ExplicitBoundsColumn empty", func(h *chplan.HistogramQuantile) { h.ExplicitBoundsColumn = "" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := base()
			c.mutate(h)
			_, _, err := Emit(context.Background(), h)
			if err != nil {
				t.Errorf("Emit: %v", err)
			}
		})
	}
}

// TestEmitHistogramQuantile_GroupByAliasFallback kills both the
// CONDITIONALS_BOUNDARY (`<` -> `<=`) and CONDITIONALS_NEGATION (`<` ->
// `>=`) mutants at histogram_quantile_outputs.go:`if i < len(h.GroupByAliases) {`.
// Placing the alias slice ONE ENTRY SHORT of GroupBy hits the exact boundary index (i == len(h.GroupByAliases)):
// under either mutant that index tries h.GroupByAliases[i], which is out
// of range and panics; under the original code it falls back to an
// unaliased projection.
func TestEmitHistogramQuantile_GroupByAliasFallback(t *testing.T) {
	t.Parallel()
	h := &chplan.HistogramQuantile{
		Input:                classicQuantileInput(),
		Phi:                  0.5,
		BucketCountsColumn:   "BucketCounts",
		ExplicitBoundsColumn: "ExplicitBounds",
		GroupBy: []chplan.Expr{
			&chplan.ColumnRef{Name: "ServiceName"},
			&chplan.ColumnRef{Name: "SpanName"},
		},
		// One alias only — the second group key must render unaliased
		// without panicking.
		GroupByAliases: []string{"service"},
	}
	sql, _, err := Emit(context.Background(), h)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if !strings.Contains(sql, "`ServiceName` AS `service`") {
		t.Errorf("expected `ServiceName AS service`, SQL=%s", sql)
	}
	if !strings.Contains(sql, "`SpanName`") {
		t.Errorf("expected bare `SpanName` group key, SQL=%s", sql)
	}
}

// TestHistogramQuantileValueFrag_EmptyLadderGuardIsAFactor pins the
// empty-ladder guard of both singular classic kernels as a factor of the
// value, never the condition of a branch around it: ClickHouse filters every
// array column a row-dependent `if` branch reads down to that branch's rows,
// which raised the per-series range quantile of a rate several-fold (#4518).
func TestHistogramQuantileValueFrag_EmptyLadderGuardIsAFactor(t *testing.T) {
	t.Parallel()

	const factor = " * if(`_cerb_hqc_observations` = 0, nan, 1)"
	helpers := hqClassicHelperColumns{observations: hqClassicObservationsColumn}
	h := &chplan.HistogramQuantile{
		Phi:                  0.5,
		BucketCountsColumn:   "BucketCounts",
		ExplicitBoundsColumn: "ExplicitBounds",
	}
	for name, frag := range map[string]Frag{
		"interpolating": histogramQuantileValueFrag(h, helpers),
		"native":        histogramQuantileRankWalkNativeValueFrag(h, helpers),
	} {
		sql := renderFragToSQL(frag)
		if !strings.HasSuffix(sql, factor) {
			t.Errorf("%s kernel must end in the empty-ladder factor %q:\n%s", name, factor, sql)
		}
		if strings.Contains(sql, "if(`_cerb_hqc_observations` = 0, nan, if") ||
			strings.Contains(sql, "length(`BucketCounts`) = 0") {
			t.Errorf("%s kernel branches on an empty ladder:\n%s", name, sql)
		}
	}
}

// TestEmitHistogramQuantile_AnswerIsTheKernelSelect pins that both singular
// classic kernels answer straight from the SELECT that
// computes `Value`: no further stage, such as a singleton ARRAY JOIN over the
// answer row, sits above it. Such a stage keeps the kernel beneath the range
// result's series-order sort, which cost the range quantile over a bare
// bucket selector CPU time on 26.8 and every small statement a fixed
// 0.1-0.5 MiB, and bounded no memory the empty-ladder factor had not
// already bounded (#4529). Nor does any stage sit between that SELECT and
// the repaired ladder: `Value` binds the kernel's quantities in its own
// expression (hqLet) over the ladder, read straight off the query that
// repairs it (classicLadderStages). Every derived query between the two is
// analysed and planned once more for each one above it, a fixed cost of
// every statement (#4964).
func TestEmitHistogramQuantile_AnswerIsTheKernelSelect(t *testing.T) {
	t.Parallel()
	const (
		outer  = "SELECT `Attributes` AS `AttrsAlias`, "
		valued = " AS `Value` FROM (SELECT "
		ladder = " AS `" + hqClassicCumColumn + "` FROM ("
	)
	answered := func(sql string) bool {
		_, afterValue, ok := strings.Cut(sql, valued)
		if !ok {
			return false
		}
		prepared, _, ok := strings.Cut(afterValue, ladder)
		return ok && !strings.Contains(prepared, "FROM (")
	}
	for _, native := range []bool{false, true} {
		h := rankWalkNativePlan()
		h.UseNativeQuantileAggregate = native
		sql, _, err := Emit(context.Background(), h)
		if err != nil {
			t.Fatalf("native=%v: Emit: %v", native, err)
		}
		if !strings.HasPrefix(sql, outer) {
			t.Errorf("native=%v: the statement must be the kernel's own SELECT, want prefix %q\nSQL: %s", native, outer, sql)
		}
		if !answered(sql) {
			t.Errorf("native=%v: the kernel's SELECT must compute Value straight over the repaired ladder\nSQL: %s", native, sql)
		}
		if strings.Contains(sql, "arrayJoin([(`AttrsAlias`") {
			t.Errorf("native=%v: the answer row passes through a singleton ARRAY JOIN\nSQL: %s", native, sql)
		}
	}
}

// TestEmitHistogramQuantile_InputIsABoundary pins that every classic-bucket
// kernel — the interpolating quantile, the native rank walk and the fraction
// — reads its input through an execution boundary joined on the two bucket
// columns, and that the preparation reads the two arrays back off the
// boundary's tuple, never off the input's own columns. Without it ClickHouse
// merges the input's projection into the preparation, and a producer that
// builds the bucket arrays in a row-dependent if() has them computed once
// per reading (classicLadderStages).
func TestEmitHistogramQuantile_InputIsABoundary(t *testing.T) {
	t.Parallel()
	const (
		boundary = "arrayJoin([tuple(`BucketCounts`, `ExplicitBounds`)]) AS `" + hqClassicStageColumn + "`"
		unpacked = "`" + hqClassicStageColumn + "`.1 AS `" + hqClassicCountsColumn + "`, `" +
			hqClassicStageColumn + "`.2 AS `" + hqClassicExplicitBoundsCol + "`"
		// keptMask opens the coalescing keep mask, the first expression that
		// reads the bounds.
		keptMask = "arrayMap((b, p) -> b != p, `" + hqClassicExplicitBoundsCol + "`"
	)
	fraction := rankWalkNativePlan()
	fraction.UseNativeQuantileAggregate = false
	fraction.Fraction = &chplan.HistogramFraction{Lower: &chplan.LitFloat{V: 0}, Upper: &chplan.LitFloat{V: 1}}
	interpolating := rankWalkNativePlan()
	interpolating.UseNativeQuantileAggregate = false
	for name, h := range map[string]*chplan.HistogramQuantile{
		"interpolating": interpolating,
		"native":        rankWalkNativePlan(),
		"fraction":      fraction,
	} {
		sql, _, err := Emit(context.Background(), h)
		if err != nil {
			t.Fatalf("%s: Emit: %v", name, err)
		}
		at := strings.Index(sql, boundary)
		if at < 0 {
			t.Errorf("%s: the input must be a boundary joined on the bucket columns, want %q\nSQL: %s", name, boundary, sql)
			continue
		}
		// The preparation is the boundary's own SELECT: the arrays read back
		// off its tuple, then the keep mask over them, before its FROM.
		preparation, _, _ := strings.Cut(sql[at:], " FROM (")
		if !strings.Contains(preparation, unpacked) || !strings.Contains(preparation, keptMask) {
			t.Errorf("%s: the preparation must read the bucket arrays back off the boundary, want %q and %q in\n%s", name, unpacked, keptMask, preparation)
		}
	}
}
