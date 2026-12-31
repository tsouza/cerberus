// Tests in this file pin behaviour that the gremlins mutation suite had
// reported as LIVED on internal/promql/subquery.go — each one constructs
// an input that observably differentiates the original code from the
// mutated branch, so the test fails when the mutant is applied and the
// mutant is reported KILLED. See gremlins_kill_test.go's own header for
// the mutant-citation convention.
package promql

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestLowerOuterRangeFnOverSubquery_PinnedRangeModeWidensByOffsetPlusRange
// kills the ARITHMETIC_BASE + INVERT_NEGATIVES pair on the `-rw.Offset`
// term of the `@`-pinned + range-mode arm's
// `widenSubquerySpine(inner, anchor.End.Add(-rw.Offset-sub.Range), anchor.End)`
// call, subquery.go:`case rangeMode && pinned:`. Both mutants flip the Offset term's sign (one by swapping the
// arithmetic operator, one by inverting the unary negation — the
// observable effect is identical: the inner spine gets widened starting
// `+rw.Offset` early instead of `-rw.Offset` late).
//
// TestLowerOuterRangeFnOverSubquery_WidensInnerByOffsetPlusRange
// (subquery_time_offset_test.go) already pins the neighbouring
// "range mode, not pinned" arm; this test is its `@`-pinned sibling,
// the one branch that actually reaches that call.
func TestLowerOuterRangeFnOverSubquery_PinnedRangeModeWidensByOffsetPlusRange(t *testing.T) {
	t.Parallel()

	const query = `max_over_time(rate(demo_cpu[5m])[1h:5m] offset 10m @ 1700010000)`
	offset := 10 * time.Minute
	subRange := time.Hour
	pinnedTS := time.Unix(1700010000, 0).UTC()
	s := schema.DefaultOTelMetrics()

	expr, err := parser.NewParser(parser.Options{}).ParseExpr(query)
	if err != nil {
		t.Fatalf("ParseExpr(%q): %v", query, err)
	}

	start := time.Unix(1_700_000_000, 0).UTC()
	end := start.Add(2 * time.Hour)
	plan, err := LowerAtRange(context.Background(), expr, s, start, end, time.Minute)
	if err != nil {
		t.Fatalf("LowerAtRange(%q): %v", query, err)
	}
	outerProj, ok := plan.(*chplan.Project)
	if !ok {
		t.Fatalf("plan = %T, want *chplan.Project (wrapRangeWindowAtBroadcast)", plan)
	}
	joined, ok := outerProj.Input.(*chplan.CrossJoin)
	if !ok {
		t.Fatalf("Project.Input = %T, want *chplan.CrossJoin", outerProj.Input)
	}
	rw, ok := joined.Right.(*chplan.RangeWindow)
	if !ok {
		t.Fatalf("CrossJoin.Right = %T, want *chplan.RangeWindow", joined.Right)
	}
	inner := firstRangeWindow(rw.Input)
	if inner == nil {
		t.Fatal("no inner RangeWindow found under the outer reducer's Input")
	}
	wantStart := pinnedTS.Add(-offset).Add(-subRange)
	if got := innerReadStart(inner); !got.Equal(wantStart) {
		t.Errorf("inner read start = %s, want %s (pinnedTS - offset - subRange) — "+
			"mutants on subquery.go:`case rangeMode && pinned:`'s widenSubquerySpine call "+
			"would yield %s (pinnedTS + offset - subRange)",
			got, wantStart, pinnedTS.Add(offset).Add(-subRange))
	}
}

// TestLowerAbsentOverTimeOverSubquery_RangeModeWidensByOffsetPlusRange
// kills the ARITHMETIC_BASE + INVERT_NEGATIVES pair on the `-a.Offset`
// term of lowerAbsentOverTimeOverSubquery's range-mode (not pinned) arm,
// subquery.go:`widenSubquerySpineReadBy(a.Input, ctx.start, ctx.end, a.Offset, sub.Range)`,
// whose span is [chplan.OffsetSpan].
func TestLowerAbsentOverTimeOverSubquery_RangeModeWidensByOffsetPlusRange(t *testing.T) {
	t.Parallel()

	const query = `absent_over_time(demo_cpu[5m:1m] offset 10m)`
	offset := 10 * time.Minute
	subRange := 5 * time.Minute
	s := schema.DefaultOTelMetrics()

	expr, err := parser.NewParser(parser.Options{}).ParseExpr(query)
	if err != nil {
		t.Fatalf("ParseExpr(%q): %v", query, err)
	}

	start := time.Unix(1_700_000_000, 0).UTC()
	end := start.Add(2 * time.Hour)
	plan, err := LowerAtRange(context.Background(), expr, s, start, end, time.Minute)
	if err != nil {
		t.Fatalf("LowerAtRange(%q): %v", query, err)
	}
	a := firstAbsentOverTime(plan)
	if a == nil {
		t.Fatalf("no chplan.AbsentOverTime under the lowered %q", query)
	}
	inner := firstRangeWindow(a.Input)
	if inner == nil {
		t.Fatal("no RangeWindow found under AbsentOverTime.Input")
	}
	wantStart := start.Add(-offset).Add(-subRange)
	if got := innerReadStart(inner); !got.Equal(wantStart) {
		t.Errorf("inner read start = %s, want %s (ctx.start - offset - subRange) — "+
			"mutants on subquery.go:`widenSubquerySpineReadBy(a.Input, ctx.start, ctx.end, a.Offset, sub.Range)` would yield %s (ctx.start + offset - subRange)",
			got, wantStart, start.Add(offset).Add(-subRange))
	}
}

// TestLowerAbsentOverTimeOverSubquery_InstantModeWidensByOffsetPlusRange
// kills the ARITHMETIC_BASE + INVERT_NEGATIVES pair on the `-a.Offset`
// term of the default (instant-mode) arm's widenSubquerySpine call,
// subquery.go:`widenSubquerySpineReadBy(a.Input, a.End, a.End, a.Offset, sub.Range)`,
// whose span is [chplan.OffsetSpan].
func TestLowerAbsentOverTimeOverSubquery_InstantModeWidensByOffsetPlusRange(t *testing.T) {
	t.Parallel()

	const query = `absent_over_time(demo_cpu[5m:1m] offset 7m)`
	offset := 7 * time.Minute
	subRange := 5 * time.Minute
	evalTS := time.Unix(1_700_010_000, 0).UTC()
	s := schema.DefaultOTelMetrics()

	expr, err := parser.NewParser(parser.Options{}).ParseExpr(query)
	if err != nil {
		t.Fatalf("ParseExpr(%q): %v", query, err)
	}

	plan, err := LowerAt(context.Background(), expr, s, evalTS, evalTS)
	if err != nil {
		t.Fatalf("LowerAt(%q): %v", query, err)
	}
	a := firstAbsentOverTime(plan)
	if a == nil {
		t.Fatalf("no chplan.AbsentOverTime under the lowered %q", query)
	}
	inner := firstRangeWindow(a.Input)
	if inner == nil {
		t.Fatal("no RangeWindow found under AbsentOverTime.Input")
	}
	wantStart := evalTS.Add(-offset).Add(-subRange)
	if got := innerReadStart(inner); !got.Equal(wantStart) {
		t.Errorf("inner read start = %s, want %s (a.End - offset - subRange) — "+
			"mutants on subquery.go:`widenSubquerySpineReadBy(a.Input, a.End, a.End, a.Offset, sub.Range)` would yield %s (a.End + offset - subRange)",
			got, wantStart, evalTS.Add(offset).Add(-subRange))
	}
}

// TestLowerAbsentOverTimeOverSubquery_InstantModeKeepsExistingPin kills the
// INVERT_LOGICAL mutant on the `&&` of
// subquery.go:lowerAbsentOverTimeOverSubquery:`if a.End.IsZero() && !ctx.end.IsZero()`.
// That guard only fills a.End
// from ctx.end when a.End was NOT already set (i.e. the subquery has no
// `@` pin of its own). Flipping `&&` to `||` makes the guard fire whenever
// ctx.end is merely non-zero, unconditionally overwriting an existing `@`
// pin with the query's own eval timestamp.
//
// The query pins the subquery at a timestamp deliberately different from
// the instant query's own eval time, so an overwrite is observable.
func TestLowerAbsentOverTimeOverSubquery_InstantModeKeepsExistingPin(t *testing.T) {
	t.Parallel()

	const query = `absent_over_time(demo_cpu[5m:1m] @ 1700000000)`
	pinnedTS := time.Unix(1_700_000_000, 0).UTC()
	evalTS := time.Unix(1_700_010_000, 0).UTC() // deliberately different from the pin
	s := schema.DefaultOTelMetrics()

	expr, err := parser.NewParser(parser.Options{}).ParseExpr(query)
	if err != nil {
		t.Fatalf("ParseExpr(%q): %v", query, err)
	}

	plan, err := LowerAt(context.Background(), expr, s, evalTS, evalTS)
	if err != nil {
		t.Fatalf("LowerAt(%q): %v", query, err)
	}
	a := firstAbsentOverTime(plan)
	if a == nil {
		t.Fatalf("no chplan.AbsentOverTime under the lowered %q", query)
	}
	if !a.End.Equal(pinnedTS) {
		t.Errorf("AbsentOverTime.End = %s, want %s (the `@` pin) — mutant `&&`->`||` at "+
			"subquery.go:lowerAbsentOverTimeOverSubquery:`if a.End.IsZero() && !ctx.end.IsZero()` "+
			"would overwrite the pin with the eval timestamp %s", a.End, pinnedTS, evalTS)
	}
}

// TestLowerSubqueryOverCall_UnsafeInstantTransformSkipsIdentityWrap kills
// the INVERT_LOGICAL mutant at subquery.go:`if isInstantTransformCall(call) && subqueryInstantSafe(call, s, ctx)` — the `&&` in
// `if isInstantTransformCall(call) && subqueryInstantSafe(call, s, ctx)`. abs() is
// an instant-transform call, but its argument here is rate(...), which is
// NOT sample-preserving, so subqueryInstantSafe must be false and the
// conjunction must skip the Identity-wrap branch. Flipping `&&` to `||`
// would take the Identity-wrap branch anyway (since isInstantTransformCall
// alone is true), returning a *chplan.RangeWindow instead of the
// *chplan.Project the per-anchor fallback (subqueryAnchorShape) builds.
func TestLowerSubqueryOverCall_UnsafeInstantTransformSkipsIdentityWrap(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	expr := mustParse(t, `abs(rate(demo_cpu[1m]))[5m:1m]`)
	sub, ok := expr.(*parser.SubqueryExpr)
	if !ok {
		t.Fatalf("parsed %T, want *parser.SubqueryExpr", expr)
	}
	call, ok := sub.Expr.(*parser.Call)
	if !ok {
		t.Fatalf("sub.Expr = %T, want *parser.Call", sub.Expr)
	}

	evalTS := time.Date(2026, time.January, 1, 0, 10, 0, 0, time.UTC)
	ctx := lowerCtx{end: evalTS, lowerers: RangeLowerers{}.withDefaults()}
	plan, err := lowerSubqueryOverCall(sub, call, sub.Step, s, ctx)
	if err != nil {
		t.Fatalf("lowerSubqueryOverCall(%q): %v", `abs(rate(demo_cpu[1m]))[5m:1m]`, err)
	}
	if _, isRW := plan.(*chplan.RangeWindow); isRW {
		t.Fatalf("plan = *chplan.RangeWindow (the Identity wrap); want the per-anchor *chplan.Project " +
			"fallback (subqueryInstantSafe must be false for abs(rate(...)), so the && must skip the " +
			"Identity branch — mutant `&&`->`||` at " +
			"subquery.go:`if isInstantTransformCall(call) && subqueryInstantSafe(call, s, ctx)` would take it anyway)")
	}
	if _, isProj := plan.(*chplan.Project); !isProj {
		t.Fatalf("plan = %T, want *chplan.Project (subqueryAnchorShape's per-anchor fallback)", plan)
	}
}

// TestNodeCarriesMetricName_VectorSetOp_OrChecksBothSidesAndUnlessDoesNot
// kills the CONDITIONALS_NEGATION mutant on the `==` of
// subquery.go:`if v.Op == chplan.VectorSetOr && !nodeCarriesMetricName(v.Right, s)`.
// `or` must check BOTH arms (it unions rows from both); `and`/`unless`
// must check ONLY the left arm (they only ever emit LHS rows). Flipping
// `==` to `!=` swaps which operator gets the Right-arm check.
func TestNodeCarriesMetricName_VectorSetOp_OrChecksBothSidesAndUnlessDoesNot(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	named := &chplan.Scan{}
	unnamed := &chplan.StepGrid{}

	orOp := &chplan.VectorSetOp{Op: chplan.VectorSetOr, Left: named, Right: unnamed}
	if nodeCarriesMetricName(orOp, s) {
		t.Fatalf("or: Left carries a name but Right does not; `or` must check BOTH sides and answer " +
			"false (mutant `==`->`!=` at " +
			"subquery.go:`if v.Op == chplan.VectorSetOr && !nodeCarriesMetricName(v.Right, s)` " +
			"would only check Left here)")
	}

	andOp := &chplan.VectorSetOp{Op: chplan.VectorSetAnd, Left: named, Right: unnamed}
	if !nodeCarriesMetricName(andOp, s) {
		t.Fatalf("and: Left carries a name; `and`/`unless` must ignore Right and answer true " +
			"(mutant `==`->`!=` at " +
			"subquery.go:`if v.Op == chplan.VectorSetOr && !nodeCarriesMetricName(v.Right, s)` " +
			"would incorrectly also check Right here)")
	}
}

// TestSubqueryInstantSafe_PiExceptionNotRejected kills the
// CONDITIONALS_NEGATION mutant on the `!=` of
// subquery.go:`if !isInstantTransformCall(v) && v.Func.Name != "pi"`. pi() is the
// documented parse-time-constant exception: a zero-arg call that is not
// itself an instant-transform call, but must still be treated as safe.
// Flipping `!=` to `==` rejects any call subtree containing pi().
func TestSubqueryInstantSafe_PiExceptionNotRejected(t *testing.T) {
	t.Parallel()

	call, ok := mustParse(t, `clamp_min(demo_cpu, pi())`).(*parser.Call)
	if !ok {
		t.Fatalf("expected *parser.Call")
	}
	if !subqueryInstantSafe(call, schema.DefaultOTelMetrics(), lowerCtx{}) {
		t.Fatalf("subqueryInstantSafe(clamp_min(demo_cpu, pi())) = false, want true — pi() is the " +
			"documented exception (mutant `!=`->`==` at " +
			"subquery.go:`if !isInstantTransformCall(v) && v.Func.Name != \"pi\"` would reject any call " +
			"tree containing pi())")
	}
}

// TestSubqueryInstantSafe_HistogramValueFn pins which native-histogram value
// functions a subquery reads one row a stored sample from: those over a bare
// selector that reads native histograms alone. Every other one answers its
// evaluation instants, so the subquery has to evaluate it at its own steps.
func TestSubqueryInstantSafe_HistogramValueFn(t *testing.T) {
	t.Parallel()

	for query, want := range map[string]bool{
		`histogram_count(m)`:                                         true,
		`histogram_sum((m offset 1m))`:                               true,
		`histogram_fraction(0, 3, m)`:                                true,
		`histogram_fraction(0, 3, m_exp_hist)`:                       true,
		`abs(histogram_fraction(0, 3, m))`:                           true,
		`histogram_fraction(0, 3, m_bucket)`:                         false,
		`abs(histogram_fraction(0, 3, m_bucket))`:                    false,
		`histogram_fraction(0, 3, {__name__=~"m.*"})`:                false,
		`histogram_fraction(0, 3, {__name__=~"m_bucket|n_bucket"})`:  false,
		`histogram_fraction(0, 3, m_bucket * 2)`:                     false,
		`histogram_fraction(0, 3, m_exp_hist * 2)`:                   false,
		`histogram_count(m_exp_hist * 2)`:                            false,
		`abs(histogram_avg(-m_exp_hist))`:                            false,
		`label_replace(histogram_stdvar(m * 2), "a", "b", "c", "d")`: false,
	} {
		call, ok := mustParse(t, query).(*parser.Call)
		if !ok {
			t.Fatalf("%s: expected *parser.Call", query)
		}
		if got := subqueryInstantSafe(call, schema.DefaultOTelMetrics(), lowerCtx{}); got != want {
			t.Errorf("subqueryInstantSafe(%s) = %v, want %v", query, got, want)
		}
	}
}

// TestLowerSubqueryOverBinary_PlainShapeSucceedsWithNoEvalAnchor kills the
// CONDITIONALS_NEGATION mutant at histogram_shape_guard.go:rowsMayContainHistograms:`return liveSampleKind(inner) != chplan.SampleKindFloat`.
// A plain `or` composition has a float sample kind, so the live guard must
// return false and allow lowering without query
// evaluation context. Negating that result wrongly sends this query through
// the conservative histogram rejection path.
func TestLowerSubqueryOverBinary_PlainShapeSucceedsWithNoEvalAnchor(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	expr := mustParse(t, `(demo_cpu or demo_mem)[5m:1m]`)
	sub, ok := expr.(*parser.SubqueryExpr)
	if !ok {
		t.Fatalf("parsed %T, want *parser.SubqueryExpr", expr)
	}
	plan, err := lowerSubquery(sub, s, lowerCtx{lowerers: RangeLowerers{}.withDefaults()})
	if err != nil {
		t.Fatalf("bare lowerSubquery(%q) with no eval anchor: %v (want success — the shape is plain, "+
			"not histogram/mixed)", `(demo_cpu or demo_mem)[5m:1m]`, err)
	}
	if plan == nil {
		t.Fatal("lowerSubquery returned nil plan with nil error")
	}
}

// TestSubqueryOffsetCtx_NonZeroOffsetShiftsBothBounds kills the
// CONDITIONALS_NEGATION mutant on the `==` of
// subquery.go:`if sub.OriginalOffset == 0`. With a non-zero offset and
// non-zero start/end bounds, the function must shift both bounds by
// -offset. Flipping `==` to `!=` returns ctx UNSHIFTED whenever the
// offset is non-zero — the one case where a shift is actually required.
func TestSubqueryOffsetCtx_NonZeroOffsetShiftsBothBounds(t *testing.T) {
	t.Parallel()

	sub := &parser.SubqueryExpr{OriginalOffset: 10 * time.Minute}
	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	got := subqueryOffsetCtx(sub, lowerCtx{start: start, end: end})

	wantStart := start.Add(-10 * time.Minute)
	wantEnd := end.Add(-10 * time.Minute)
	if !got.start.Equal(wantStart) {
		t.Errorf("start = %s, want %s (mutant `==`->`!=` at subquery.go:`if sub.OriginalOffset == 0` would leave it at %s)",
			got.start, wantStart, start)
	}
	if !got.end.Equal(wantEnd) {
		t.Errorf("end = %s, want %s (mutant `==`->`!=` at subquery.go:`if sub.OriginalOffset == 0` would leave it at %s)",
			got.end, wantEnd, end)
	}
}

// TestProjectCarriesMetricName_ContinuesPastNonMatchingProjections kills
// the INVERT_LOOPCTRL mutant at subquery.go:projectCarriesMetricName:`continue`
// — the `continue` inside its loop over p.Projections. The MetricName
// projection is deliberately placed SECOND so the loop must skip past a
// non-matching first entry to find it. Flipping `continue` to `break`
// stops at the first non-matching projection and falls through to
// `return false`, regardless of what a later projection carries.
func TestProjectCarriesMetricName_ContinuesPastNonMatchingProjections(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := &chplan.Project{
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: &chplan.LitString{V: "http_requests_total"}, Alias: s.MetricNameColumn},
		},
	}
	if !projectCarriesMetricName(p, s) {
		t.Fatalf("projectCarriesMetricName = false, want true — the MetricName projection is the " +
			"SECOND entry and carries a real name; mutant `continue`->`break` at " +
			"subquery.go:projectCarriesMetricName:`continue` " +
			"would stop at the first (non-matching) entry and answer false")
	}
}

// TestLowerSubqueryOverCountValues_MapArgsCapacityIsTight kills the
// ARITHMETIC_BASE mutant on the `by(...)` capacity hint
// lowerSubqueryOverCountValues reaches through countValuesPartition,
// lower.go:`mapArgs := make([]chplan.Expr, 0, (len(p.byLabels)+1)*2)`.
//
// With 2 grouping labels, the original pre-allocates exactly enough room
// for all 6 appends (2 labels * 2 + the synthetic value-as-label pair),
// so no reallocation ever happens and cap stays at 6. The `*` -> `/`
// mutant starts at cap (2+1)/2 = 1, forcing append's growth path to
// reallocate — empirically verified (via a standalone simulation) to
// settle at cap 8, not 6, for this specific grouping count.
func TestLowerSubqueryOverCountValues_MapArgsCapacityIsTight(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	expr := mustParse(t, `count_values("val", demo_cpu) by (job, instance)[5m:1m]`)
	sub, ok := expr.(*parser.SubqueryExpr)
	if !ok {
		t.Fatalf("parsed %T, want *parser.SubqueryExpr", expr)
	}
	plan, err := lowerSubquery(sub, s, lowerCtx{lowerers: RangeLowerers{}.withDefaults()})
	if err != nil {
		t.Fatalf("lowerSubquery: %v", err)
	}
	proj, ok := plan.(*chplan.Project)
	if !ok {
		t.Fatalf("plan = %T, want *chplan.Project", plan)
	}
	if len(proj.Projections) == 0 {
		t.Fatal("no projections")
	}
	mw, ok := proj.Projections[0].Expr.(*chplan.MapWithoutEmptyValues)
	if !ok {
		t.Fatalf("Projections[0].Expr = %T, want *chplan.MapWithoutEmptyValues", proj.Projections[0].Expr)
	}
	fc, ok := mw.Map.(*chplan.FuncCall)
	if !ok || fc.Fn != chplan.FnMap {
		t.Fatalf("MapWithoutEmptyValues.Map = %#v, want a Map FuncCall", mw.Map)
	}
	const wantArgs = 6 // 2 labels * 2 + (value literal, cv_val column ref)
	if got := len(fc.Args); got != wantArgs {
		t.Fatalf("len(Args) = %d, want %d", got, wantArgs)
	}
	if got := cap(fc.Args); got != wantArgs {
		t.Fatalf("cap(Args) = %d, want %d (mutant `*`->`/` at "+
			"lower.go:`mapArgs := make([]chplan.Expr, 0, (len(p.byLabels)+1)*2)` would yield a "+
			"different cap via append's reallocation growth path)", got, wantArgs)
	}
}

// TestBuildAttributesFromAggregate_ArgsCapacityIsTight kills the
// ARITHMETIC_BASE mutant on buildAttributesFromAggregate's `by(...)`
// capacity hint,
// subquery.go:`args := make([]chplan.Expr, 0, len(agg.Grouping)*2)`.
//
// With 3 grouping labels, the original pre-allocates exactly enough room
// for all 6 appends, so cap stays at 6. The `*` -> `/` mutant starts at
// cap 3/2 = 1, forcing append's growth path to reallocate — empirically
// verified to settle at cap 8, not 6, for this specific grouping count.
func TestBuildAttributesFromAggregate_ArgsCapacityIsTight(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	expr := mustParse(t, `(sum by (job, instance, region) (demo_cpu))[5m:1m]`)
	sub, ok := expr.(*parser.SubqueryExpr)
	if !ok {
		t.Fatalf("parsed %T, want *parser.SubqueryExpr", expr)
	}
	plan, err := lowerSubquery(sub, s, lowerCtx{lowerers: RangeLowerers{}.withDefaults()})
	if err != nil {
		t.Fatalf("lowerSubquery: %v", err)
	}
	proj, ok := plan.(*chplan.Project)
	if !ok {
		t.Fatalf("plan = %T, want *chplan.Project", plan)
	}
	if len(proj.Projections) == 0 {
		t.Fatal("no projections")
	}
	fc, ok := proj.Projections[0].Expr.(*chplan.FuncCall)
	if !ok || fc.Fn != chplan.FnMap {
		t.Fatalf("Projections[0].Expr = %#v, want a Map FuncCall (buildAttributesFromAggregate's "+
			"by-clause branch)", proj.Projections[0].Expr)
	}
	const wantArgs = 6 // 3 labels * 2
	if got := len(fc.Args); got != wantArgs {
		t.Fatalf("len(Args) = %d, want %d", got, wantArgs)
	}
	if got := cap(fc.Args); got != wantArgs {
		t.Fatalf("cap(Args) = %d, want %d (mutant `*`->`/` at "+
			"subquery.go:`args := make([]chplan.Expr, 0, len(agg.Grouping)*2)` would yield a "+
			"different cap via append's reallocation growth path)", got, wantArgs)
	}
}

// TestLowerSubqueryOverCallSubquery_WidensToSumOfBothRanges kills the
// ARITHMETIC_BASE mutant on the `+` of
// subquery.go:lowerSubqueryOverCallSubquery:`widened.Range = sub.Range + innerSub.Range`.
// The nested-subquery shape
// `max_over_time(rate(m[1m])[5m:30s])[1h:5m]` must widen the inner
// subquery's own matrix to cover the OUTER range PLUS the inner range,
// which surfaces as the widened RangeWindow's OuterRange field. Flipping
// `+` to `-` would shrink it instead (1h - 5m = 55m rather than 65m).
func TestLowerSubqueryOverCallSubquery_WidensToSumOfBothRanges(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	expr := mustParse(t, `max_over_time(rate(demo_cpu[1m])[5m:30s])[1h:5m]`)
	topSub, ok := expr.(*parser.SubqueryExpr)
	if !ok {
		t.Fatalf("parsed %T, want *parser.SubqueryExpr", expr)
	}

	plan, err := lowerSubquery(topSub, s, lowerCtx{lowerers: RangeLowerers{}.withDefaults()})
	if err != nil {
		t.Fatalf("lowerSubquery: %v", err)
	}
	rw, ok := plan.(*chplan.RangeWindow)
	if !ok {
		t.Fatalf("plan = %T, want *chplan.RangeWindow", plan)
	}
	wideInner, ok := rw.Input.(*chplan.RangeWindow)
	if !ok {
		t.Fatalf("rw.Input = %T, want *chplan.RangeWindow (the widened nested subquery)", rw.Input)
	}
	const want = time.Hour + 5*time.Minute
	if wideInner.OuterRange != want {
		t.Fatalf("wideInner.OuterRange = %s, want %s (sub.Range + innerSub.Range) — mutant `+`->`-` "+
			"at subquery.go:lowerSubqueryOverCallSubquery:`widened.Range = sub.Range + innerSub.Range` "+
			"would yield %s", wideInner.OuterRange, want, time.Hour-5*time.Minute)
	}
}

// TestLowerSubqueryDefaultsAnOmittedStep kills the CONDITIONALS_BOUNDARY
// mutant on subquery.go:`if e.Step < 0`: an omitted step (`[5m:]`) parses
// to zero, which the default replaces rather than the negative-step check
// rejecting.
func TestLowerSubqueryDefaultsAnOmittedStep(t *testing.T) {
	t.Parallel()

	sub := parseSubquery(t, `up[5m:]`)
	if sub.Step != 0 {
		t.Fatalf("positive control: `up[5m:]` parsed with step %s, want 0", sub.Step)
	}
	if _, err := lowerSubquery(sub, schema.DefaultOTelMetrics(), lowerCtx{
		end:      gridTestQueryEnd,
		lowerers: RangeLowerers{}.withDefaults(),
	}); err != nil {
		t.Fatalf("lowerSubquery(`up[5m:]`) = %v; an omitted step takes the default", err)
	}
}

// TestSubqueryMathReorderTakesTwoArgumentRound kills the
// CONDITIONALS_NEGATION mutant on subquery.go:`if len(call.Args) == 2`:
// the two-argument round reaches lowerRoundOverInput, where the generic
// instantFnCH tail would turn it away for its arity.
func TestSubqueryMathReorderTakesTwoArgumentRound(t *testing.T) {
	t.Parallel()

	sub := parseSubquery(t, `round(up, 5)[5m:1m]`)
	call, ok := sub.Expr.(*parser.Call)
	if !ok {
		t.Fatalf("subquery inner is %T, want *parser.Call", sub.Expr)
	}
	vs, ok := call.Args[0].(*parser.VectorSelector)
	if !ok {
		t.Fatalf("round argument is %T, want *parser.VectorSelector", call.Args[0])
	}
	_, matched, err := lowerSubqueryIdentityMathReorder(sub, call, vs, time.Minute, schema.DefaultOTelMetrics(), lowerCtx{
		end:      gridTestQueryEnd,
		lowerers: RangeLowerers{}.withDefaults(),
	})
	if err != nil {
		t.Fatalf("lowerSubqueryIdentityMathReorder(round(up, 5)): %v", err)
	}
	if !matched {
		t.Fatal("lowerSubqueryIdentityMathReorder did not take the two-argument round")
	}
}

// TestProjectIsIdentity kills the CONDITIONALS_NEGATION and INVERT_LOGICAL
// mutants on subquery.go:`len(p.Projections) == 0 || len(p.Replacements) != 0`
// and the CONDITIONALS_NEGATION mutants on
// subquery.go:`!ok || ref.Name == "" || chplan.ProjectionOutputName(projection) != ref.Name`:
// only a non-empty, replacement-free projection of bare column references,
// each under its own name, is the identity.
func TestProjectIsIdentity(t *testing.T) {
	t.Parallel()

	col := func(name string) chplan.Expr { return &chplan.ColumnRef{Name: name} }
	for _, tc := range []struct {
		name string
		p    *chplan.Project
		want bool
	}{
		{"bare columns", &chplan.Project{Projections: []chplan.Projection{{Expr: col("a")}, {Expr: col("b"), Alias: "b"}}}, true},
		{"no projections", &chplan.Project{}, false},
		{"replacements", &chplan.Project{
			Projections:  []chplan.Projection{{Expr: col("a")}},
			Replacements: []chplan.Projection{{Expr: col("b"), Alias: "a"}},
		}, false},
		{"renamed column", &chplan.Project{Projections: []chplan.Projection{{Expr: col("a"), Alias: "b"}}}, false},
		{"computed expression", &chplan.Project{Projections: []chplan.Projection{{Expr: &chplan.LitInt{V: 1}, Alias: "a"}}}, false},
		{"unnamed column", &chplan.Project{Projections: []chplan.Projection{{Expr: col("")}}}, false},
	} {
		if got := projectIsIdentity(tc.p); got != tc.want {
			t.Errorf("%s: projectIsIdentity = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestWidenSubquerySpineLeavesAClassicBucketFanout kills the
// CONDITIONALS_BOUNDARY mutant on subquery.go:`if v.Step <= 0 || v.OuterRange <= 0`:
// a RangeBucketFanout with no step of its own is not part of the
// subquery's outer-range chain and keeps its grid.
func TestWidenSubquerySpineLeavesAClassicBucketFanout(t *testing.T) {
	t.Parallel()

	const outerRange = 5 * time.Minute
	fanout := &chplan.RangeBucketFanout{Input: &chplan.OneRow{}, OuterRange: outerRange}
	widenSubquerySpine(fanout, gridTestQueryEnd.Add(-time.Hour), gridTestQueryEnd)
	if !fanout.Start.IsZero() || !fanout.End.IsZero() || fanout.OuterRange != outerRange || fanout.StepAlign {
		t.Fatalf("widenSubquerySpine re-anchored a step-less fanout: %+v", fanout)
	}
}
