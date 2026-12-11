package traceql

import (
	"context"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// Mutation-coverage tests for search_limit.go context plumbing and the
// trace-limit pushdown guard.

// TestWithSearchWindowStoresPartialWindow pins that a window with only one
// endpoint set is still stored on the context. The guard
// `start.IsZero() && end.IsZero()` returns the context untouched only when BOTH
// bounds are zero; turning the `&&` into `||` would discard a half-open window.
func TestWithSearchWindowStoresPartialWindow(t *testing.T) {
	t.Parallel()
	start := time.Unix(1782571392, 0).UTC()

	// Only start set — must be stored.
	gotStart, gotEnd := searchWindowFromCtx(WithSearchWindow(context.Background(), start, time.Time{}))
	if !gotStart.Equal(start) || !gotEnd.IsZero() {
		t.Errorf("partial (start-only) window = (%v, %v); want (%v, zero)", gotStart, gotEnd, start)
	}

	// Only end set — must be stored.
	end := time.Unix(1782573192, 0).UTC()
	gotStart, gotEnd = searchWindowFromCtx(WithSearchWindow(context.Background(), time.Time{}, end))
	if !gotStart.IsZero() || !gotEnd.Equal(end) {
		t.Errorf("partial (end-only) window = (%v, %v); want (zero, %v)", gotStart, gotEnd, end)
	}

	// Both zero — nothing stored.
	gotStart, gotEnd = searchWindowFromCtx(WithSearchWindow(context.Background(), time.Time{}, time.Time{}))
	if !gotStart.IsZero() || !gotEnd.IsZero() {
		t.Errorf("empty window stored (%v, %v); want both zero", gotStart, gotEnd)
	}
}

// TestStampSearchTraceLimitWrapsPlainSource pins that a plain-search row source
// with a positive limit is wrapped in a chplan.SearchTraceLimit. The guard
// `limit <= 0 || plan == nil` is a no-op gate; negating the `plan == nil`
// clause would return the plan unwrapped, dropping the trace-limit pushdown
// (the summaries-drain OOM guard).
func TestStampSearchTraceLimitWrapsPlainSource(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()
	scan := &chplan.Scan{}

	const limit = 25
	got := stampSearchTraceLimit(scan, limit, time.Time{}, time.Time{}, s)
	stl, ok := got.(*chplan.SearchTraceLimit)
	if !ok {
		t.Fatalf("stampSearchTraceLimit returned %T; want *chplan.SearchTraceLimit", got)
	}
	if stl.TraceLimit != limit {
		t.Errorf("TraceLimit = %d; want %d", stl.TraceLimit, limit)
	}

	// limit <= 0 is a no-op: the plan is returned unchanged.
	if got := stampSearchTraceLimit(scan, 0, time.Time{}, time.Time{}, s); got != chplan.Node(scan) {
		t.Errorf("zero-limit stamp = %T; want the input scan unchanged", got)
	}
}

// TestWithSearchTraceLimit_ZeroStoresNothing pins the exact `n <= 0` boundary in
// WithSearchTraceLimit (search_limit.go:WithSearchTraceLimit:`n <= 0`). At n == 0 the `<=` guard returns the
// context UNCHANGED, so the key is never stored. The CONDITIONALS_BOUNDARY mutant
// `n < 0` would fall through at n == 0 and store the int 0 under the key.
// searchTraceLimit masks that (its own `n > 0` check reads it back as 0 either
// way), so the kill has to inspect the raw context value directly.
func TestWithSearchTraceLimit_ZeroStoresNothing(t *testing.T) {
	t.Parallel()
	// n == 0: nothing stored under the key (mutant `n < 0` would store int 0).
	if v := WithSearchTraceLimit(context.Background(), 0).Value(searchTraceLimitKey{}); v != nil {
		t.Errorf("WithSearchTraceLimit(ctx, 0) stored %v under the key; want nothing (n <= 0 must be a no-op)", v)
	}
	// A positive limit must still be stored (guards against the guard inverting
	// wholesale rather than merely shifting the boundary).
	const positiveLimit = 7
	if v := WithSearchTraceLimit(context.Background(), positiveLimit).Value(searchTraceLimitKey{}); v != positiveLimit {
		t.Errorf("WithSearchTraceLimit(ctx, %d) stored %v; want %d", positiveLimit, v, positiveLimit)
	}
}

// TestSearchTraceLimit_NegativeStoredValueGuarded pins the
// search_limit.go:`ok && n >= 1` conjunction in searchTraceLimit. A negative
// int stored directly under the key (bypassing WithSearchTraceLimit's own
// guard) must read back as 0: `ok` is true but `n >= 1` is false, so the AND
// is false. The INVERT_LOGICAL mutant `ok || n >= 1` would be true (ok alone)
// and return the negative value verbatim.
func TestSearchTraceLimit_NegativeStoredValueGuarded(t *testing.T) {
	t.Parallel()
	const storedNegative = -5
	ctx := context.WithValue(context.Background(), searchTraceLimitKey{}, storedNegative)
	if got := searchTraceLimit(ctx); got != 0 {
		t.Errorf("searchTraceLimit with a stored %d = %d; want 0 (ok AND n>0 must reject a negative)", storedNegative, got)
	}
	// The exported accessor must agree — same guard, same 0.
	if got := SearchTraceLimit(ctx); got != 0 {
		t.Errorf("SearchTraceLimit with a stored %d = %d; want 0", storedNegative, got)
	}
}

// TestSearchTraceLimit_MinimumPositiveRoundTrips pins the exact boundary of
// search_limit.go:`ok && n >= 1` in searchTraceLimit. A limit of 1 — the smallest positive
// value — must read back as 1, not fall through to 0. The CONDITIONALS_BOUNDARY
// mutant `n > 1` would reject the boundary value and return 0.
func TestSearchTraceLimit_MinimumPositiveRoundTrips(t *testing.T) {
	t.Parallel()
	const minPositiveLimit = 1
	ctx := WithSearchTraceLimit(context.Background(), minPositiveLimit)
	if got := searchTraceLimit(ctx); got != minPositiveLimit {
		t.Errorf("searchTraceLimit with a stored %d = %d; want %d (n>=1 must accept the boundary)", minPositiveLimit, got, minPositiveLimit)
	}
}

// TestStampTraceWindow_EndOnlyStillStamps pins the
// search_limit.go:stampTraceWindow:`start.IsZero() && end.IsZero()` guard.
// An end-only window (start zero, end set) has exactly one
// operand true, so the AND is false and the walk proceeds to stamp the trace
// window, the request end widened by the maximum trace duration, onto the
// StructuralJoin. The INVERT_LOGICAL mutant `||` would be true and
// short-circuit the stamp, leaving the recursive step scan windowless (full-
// retention scan — the GAP-3 OOM).
func TestStampTraceWindow_EndOnlyStillStamps(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()
	end := time.Unix(1782573192, 0).UTC()
	sj := &chplan.StructuralJoin{Left: &chplan.Scan{}, Right: &chplan.Scan{}}

	got := stampTraceWindow(sj, scanWindowLowerLimit, time.Time{}, end, s, searchOverlap(time.Time{}, end, s)).(*chplan.StructuralJoin)
	if want := end.Add(s.MaxTraceDuration).UnixNano(); got.WindowEndNano != want {
		t.Errorf("WindowEndNano = %d; want %d (end-only window must still be stamped)", got.WindowEndNano, want)
	}
	if got.WindowStartNano != 0 {
		t.Errorf("WindowStartNano = %d; want 0 (an unset start stays unset)", got.WindowStartNano)
	}
	if got.TimestampColumn != s.TimestampColumn {
		t.Errorf("TimestampColumn = %q; want %q (stamp must arm the step-scan window)", got.TimestampColumn, s.TimestampColumn)
	}
	// A fully-zero window is a genuine no-op: nothing stamped.
	unstamped := &chplan.StructuralJoin{Left: &chplan.Scan{}, Right: &chplan.Scan{}}
	if out := stampTraceWindow(unstamped, scanWindowLowerLimit, time.Time{}, time.Time{}, s, nil).(*chplan.StructuralJoin); out.WindowEndNano != 0 || out.TimestampColumn != "" {
		t.Errorf("zero window stamped WindowEndNano=%d TimestampColumn=%q; want unchanged", out.WindowEndNano, out.TimestampColumn)
	}
}

// parentSpanIDColForTest is the ParentSpanId column name the isRootSpanFilter
// tests build their root-span predicates against.
const parentSpanIDColForTest = "ParentSpanId"

// TestIsRootSpanFilter_OnlyTheParentlessTest pins that isRootSpanFilter
// accepts a Filter(Scan) whose predicate is exactly ParentlessCond over the
// parent-span column, and rejects every near miss: its negation, another
// column, another literal set, and the equality against the empty literal
// alone, which leaves out the all-zero spelling of a span without a parent.
func TestIsRootSpanFilter_OnlyTheParentlessTest(t *testing.T) {
	t.Parallel()
	over := func(pred chplan.Expr) *chplan.Filter { return &chplan.Filter{Input: &chplan.Scan{}, Predicate: pred} }
	if !isRootSpanFilter(over(parentlessIn(parentSpanIDColForTest, false)), parentSpanIDColForTest) {
		t.Errorf("isRootSpanFilter rejected ParentlessCond over %s", parentSpanIDColForTest)
	}
	for name, pred := range map[string]chplan.Expr{
		"negated":     parentlessIn(parentSpanIDColForTest, true),
		"wrongColumn": parentlessIn("SpanName", false),
		"otherLiterals": &chplan.InList{
			Left: &chplan.ColumnRef{Name: parentSpanIDColForTest},
			List: []chplan.Expr{&chplan.LitString{V: ""}, &chplan.LitString{V: "srv"}},
		},
		"emptyOnly": &chplan.Binary{Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: parentSpanIDColForTest}, Right: &chplan.LitString{V: ""}},
	} {
		if isRootSpanFilter(over(pred), parentSpanIDColForTest) {
			t.Errorf("%s: isRootSpanFilter accepted %#v; want rejected", name, pred)
		}
	}
}
