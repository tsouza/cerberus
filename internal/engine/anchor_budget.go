package engine

import (
	"math"
	"time"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chplan"
)

// requireSubquerySampleBudget fail-closes a PromQL subquery whose anchor grid
// alone would exceed the per-query sample budget (Config.MaxQuerySamples).
//
// A subquery <reducer>_over_time(<inner>[OuterRange:Step]) materialises
// OuterRange/Step + 1 anchor rows PER SERIES as an intermediate (the
// GROUP BY (Attributes, anchor_ts) regroup) before collapsing them. cerberus's
// MaxQuerySamples budget is enforced on the Go-side RESULT drain
// (chclient.SampleBudget), which sees ~1 row/series for an instant reducer and
// so never trips — the millions of intermediate anchor rows OOM ClickHouse
// before any result is drained (resource-bound audit GAP-2; #1112's spill
// bounds the anchor axis, but the cardinality axis still busts a fixed memory
// cap at C>=10 series for a 90d:1s grid).
//
// This bounds the intermediate the way upstream Prometheus bounds a subquery:
// it REJECTS rather than streams-and-OOMs (Prometheus returns "too many
// samples" once a subquery would load more than query.max-samples into memory).
// We reject when a single series' anchor grid alone exceeds the budget,
// returning the same chclient.ErrTooManySamples that maps to the Prom-shaped
// 422 — so the worst case is a fast honest rejection, never a process OOM that
// takes down all three heads sharing the cerberus process.
//
// maxSamples <= 0 disables the budget (matching the cursor's per-query budget
// semantics), so the gate is inert by default in tests that don't wire it.
//
// Scope. NumAnchors is non-zero for ANY RangeWindow with OuterRange>0 && Step>0
// — a subquery [range:step] grid, OR a plain query_range matrix's outer step
// grid. A plain query_range alone is already capped at format.MaxResolutionPoints
// (11000) in the head handlers, far below any sane budget; SUBQUERY inner grids
// have no such cap, so this budget is the subquery counterpart to
// MaxResolutionPoints. The two compose: a query_range OVER a subquery stacks the
// 11000-point outer grid above the subquery grid, and the outer level holds, per
// anchor, the subquery grid points its window covers — subqueryAnchorLoad counts
// that product of the outer anchors and the window's points, not the product of
// the two grids' whole anchor counts, because the subquery grid is laid once and
// each outer window reads only its own stretch of it.
//
// The bound is per-series and conservative on the cardinality axis by design: it
// counts a single series' rows, not rows x series; the cardinality axis is
// bounded elsewhere (#1112 spill + the result-drain SampleBudget). So a
// sub-budget grid at high cardinality is backstopped at runtime, not here.
//
// Nesting is counted per level: each stacked level holds its anchors times the
// points of the grid beneath it that one window covers, and the plan's load is
// its heaviest level (see subqueryAnchorLoad). The refusal therefore fires only
// for a level whose own per-series intermediate genuinely exceeds the budget.
func requireSubquerySampleBudget(plan chplan.Node, maxSamples int64) error {
	if maxSamples <= 0 || plan == nil {
		return nil
	}
	worst := subqueryAnchorLoad(plan)
	if worst > maxSamples {
		return &chclient.TooManySamplesError{Limit: maxSamples}
	}
	return nil
}

// subqueryAnchorLoad returns the largest per-series intermediate row count
// any one windowing level of the plan materialises.
//
// A level's load is its anchor count times the rows each of its windows
// reads ([gridWindowLoad]). A subquery grid is laid once across the whole
// span its consumer reads — the spine widening in internal/promql and
// chplan.ReanchorRange stretch an inner grid to cover every outer anchor's
// window — so an outer level never re-evaluates its inner grid per anchor.
// What an outer level holds is, per anchor, the inner grid points its own
// window covers: `rate(sum_over_time(m[30s:10s])[50s:10s])` over a 1 h
// query_range holds 61 windows of at most 6 points at the rate level and
// 365 windows of at most 4 points at the sum_over_time level, not the
// 61·365·368 a product of the stacked grids' anchor counts claims. The
// plan's load is the heaviest level, wherever it sits; sibling grids (the
// two arms of a binary operator) do not combine either.
//
// [chplan.RangeBucketFanout], [chplan.RangeLWR] and
// [chplan.RangeBucketGridNative] contribute their own NumAnchors the
// same way (#2408): each materialises
// exactly the same "one row per Step across [Start, End]" per-series
// intermediate RangeWindow does, and the histogram range-function lowerings
// (internal/promql) build one of these DIRECTLY off a subquery's own
// [OuterRange:Step] grid — `histogram_quantile(...)[range:step]` nested
// inside an outer `<reducer>_over_time(...)` — without ever wrapping that
// grid in an OuterRange-bearing RangeWindow (the histogram lowering absorbs
// the subquery's materialisation into the fan-out node itself). Before this
// case existed, that grid was invisible to this walk: a bare-selector
// subquery `<reducer>_over_time(m[range:step])` was rejected once its inner
// grid crossed the budget, but the histogram-valued analogue
// `<reducer>_over_time(histogram_quantile(...)[range:step])` was not,
// despite materialising the identical per-series row count. Because these
// nodes are the SOLE representation of their own subquery grid — no
// RangeWindow duplicates it above or below them — adding them here cannot
// double-count an already-counted grid; it only closes the gap for the one
// grid shape nothing else on this walk could see. Their windows read raw
// samples, whose density the anchor budget does not bound (see
// requireSubquerySampleBudget), so they count anchors alone. Saturates at
// math.MaxInt64 so a pathological level can never wrap negative and slip
// under the budget.
func subqueryAnchorLoad(n chplan.Node) int64 {
	if n == nil {
		return 0
	}
	load := gridWindowLoad(n)
	for _, c := range n.Children() {
		load = max(load, subqueryAnchorLoad(c))
	}
	return max(load, exprSlotAnchorLoad(n))
}

// gridAnchors is the anchor count of a node that lays a per-series step
// grid, and zero for any other node.
func gridAnchors(n chplan.Node) int64 {
	switch v := n.(type) {
	case *chplan.RangeWindow:
		return v.NumAnchors()
	case *chplan.RangeBucketFanout:
		return v.NumAnchors()
	case *chplan.RangeLWR:
		return v.NumAnchors()
	case *chplan.RangeBucketGridNative:
		return v.NumAnchors()
	}
	return 0
}

// gridWindowLoad is the per-series row count n's own windows hold: its
// anchor count (one, for an instant window) times the points of the grid
// beneath it that one window covers. A window over raw samples, or a node
// that windows nothing, holds its anchor count.
func gridWindowLoad(n chplan.Node) int64 {
	anchors := gridAnchors(n)
	rw, ok := n.(*chplan.RangeWindow)
	if !ok || rw.Range <= 0 {
		return anchors
	}
	step, inputAnchors := inputGrid(rw.Input)
	if step <= 0 {
		return anchors
	}
	// A window of length Range covers at most Range/step + 1 points of a
	// step-spaced grid whichever ends it closes, and never more points than
	// the grid holds.
	points := min(int64(rw.Range/step)+1, inputAnchors)
	return satMulInt64(max(anchors, 1), points)
}

// inputGrid finds the densest step grid a window over n reads: the
// smallest Step among the first grid-laying nodes on each path down from
// n, with that grid's anchor count. A step of zero means n reads raw
// samples.
func inputGrid(n chplan.Node) (step time.Duration, anchors int64) {
	if n == nil {
		return 0, 0
	}
	if a := gridAnchors(n); a > 0 {
		return gridStep(n), a
	}
	for _, c := range n.Children() {
		s, a := inputGrid(c)
		if s > 0 && (step == 0 || s < step) {
			step, anchors = s, a
		}
	}
	return step, anchors
}

// gridStep is the step of a grid-laying node.
func gridStep(n chplan.Node) time.Duration {
	switch v := n.(type) {
	case *chplan.RangeWindow:
		return v.Step
	case *chplan.RangeBucketFanout:
		return v.Step
	case *chplan.RangeLWR:
		return v.Step
	case *chplan.RangeBucketGridNative:
		return v.Step
	}
	return 0
}

// exprSlotAnchorLoad returns the heaviest subqueryAnchorLoad among the plan
// subtrees embedded in n's own Expr slots — the ones chplan.Walk and
// chplan.Node.Children cannot reach.
func exprSlotAnchorLoad(n chplan.Node) int64 {
	var worst int64
	chplan.InspectNodeExprs(n, func(e chplan.Expr) {
		chplan.InspectExprNodes(e, func(chplan.Expr) bool { return true }, func(sub chplan.Node) {
			if l := subqueryAnchorLoad(sub); l > worst {
				worst = l
			}
		})
	})
	return worst
}

// satMulInt64 multiplies two non-negative int64s, saturating at math.MaxInt64
// instead of overflowing (a fine-step grid's anchors times its windows'
// points can exceed 1e18).
func satMulInt64(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return a * b
}
