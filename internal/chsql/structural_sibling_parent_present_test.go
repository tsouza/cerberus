package chsql_test

import (
	"context"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// siblingPlan returns a `~`-family structural join over the spans table.
// op selects the flavour (`~` / `!~` / `&~`), all three of which read their
// L side through the same root-reachability gate.
func siblingPlan(op chplan.StructuralOp) *chplan.StructuralJoin {
	return &chplan.StructuralJoin{
		Left:               &chplan.Scan{Table: "otel_traces"},
		Right:              &chplan.Scan{Table: "otel_traces"},
		Op:                 op,
		TraceIDColumn:      "TraceId",
		SpanIDColumn:       "SpanId",
		ParentSpanIDColumn: "ParentSpanId",
	}
}

// TestEmitSibling_GateRequiresRootReachability pins the full rootedness gate
// in every flavour of the operator.
//
// Upstream answers `~` from the nested-set numbering: two spans are siblings
// when their nested-set parents agree. Tempo numbers only spans reachable from
// a real root, so a shallow "parent row exists" probe is insufficient: an
// orphaned parent and its children all remain unnumbered. The climb's
// child-to-parent edge, its parentless terminal, and the final
// tuple-membership gate are each load-bearing.
func TestEmitSibling_GateRequiresRootReachability(t *testing.T) {
	t.Parallel()

	for _, op := range []chplan.StructuralOp{
		chplan.StructuralSibling,
		chplan.StructuralNotSibling,
		chplan.StructuralUnionSibling,
	} {
		t.Run(string(op), func(t *testing.T) {
			t.Parallel()

			sql, _, err := chsql.Emit(context.Background(), siblingPlan(op))
			if err != nil {
				t.Fatalf("Emit(%s): %v", op, err)
			}
			for _, want := range []string{
				"WITH RECURSIVE _struct_rooted_",
				"t.`TraceId` = c.`TraceId` AND t.`SpanId` = c.`_cur` WHERE (c._depth = 0 OR c.`_cur` NOT IN ('', '0000000000000000'))",
				"SELECT DISTINCT `TraceId`, `_origin` FROM _struct_rooted_1 WHERE _depth > 0 AND `_cur` IN ('', '0000000000000000')",
				"WHERE (`TraceId`, `SpanId`) GLOBAL IN (WITH RECURSIVE _struct_rooted_",
			} {
				if !strings.Contains(sql, want) {
					t.Errorf("%s: rooted sibling gate missing %q.\nSQL: %s", op, want, sql)
				}
			}
		})
	}
}

// TestEmitSibling_RootedClimbStartsFromPairedSpans pins where the climb
// starts. A climb from every L span would read the window once per level of
// the deepest one; the emitter starts it from the L spans that share a parent
// with an R span, the only ones a sibling relation reads.
func TestEmitSibling_RootedClimbStartsFromPairedSpans(t *testing.T) {
	t.Parallel()

	sql, _, err := chsql.Emit(context.Background(), siblingPlan(chplan.StructuralSibling))
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if !strings.Contains(sql, "L.`SpanId` AS `_cur`, 0 AS _depth FROM (SELECT `TraceId`, `SpanId`, `ParentSpanId` FROM (SELECT * FROM `otel_traces`)) AS L "+
		"INNER JOIN (SELECT `TraceId`, `SpanId`, `ParentSpanId` FROM (SELECT * FROM `otel_traces`)) AS R ON L.`TraceId` = R.`TraceId` AND L.`ParentSpanId` = R.`ParentSpanId` UNION ALL") {
		t.Fatalf("the rooted climb must start from the L spans paired with an R span:\n%s", sql)
	}
}

// TestEmitSibling_RootedWalkCarriesWindowAndPhaseB pins that the recursive
// walk folds the two optional bounds the plan can carry. Both are pure pruning:
// a window-stamped node must partition-prune the walk, and a phase-B node must
// granule-prune it to the top-N traces. Either one dropped turns a bounded walk
// into a wide read that no result-set assertion would notice.
func TestEmitSibling_RootedWalkCarriesWindowAndPhaseB(t *testing.T) {
	t.Parallel()

	plan := siblingPlan(chplan.StructuralSibling)
	plan.TimestampColumn = "Timestamp"
	plan.WindowStartNano = 1_700_000_000_000_000_000
	plan.WindowEndNano = 1_700_003_600_000_000_000
	plan.TraceIDRestriction = []string{"aabb", "ccdd"}

	sql, _, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	for _, want := range []string{
		"`Timestamp` >= fromUnixTimestamp64Nano(1700000000000000000)",
		"`Timestamp` <= fromUnixTimestamp64Nano(1700003600000000000)",
		"`TraceId` IN ('aabb', 'ccdd')",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("rooted walk missing bound %q.\nSQL: %s", want, sql)
		}
	}
}

// TestEmitSibling_UnwindowedWalkStaysBare is the complement: a plan carrying
// neither bound must render the walk with the trace scope alone, so the
// assertions above cannot be satisfied by an emitter that always splices a
// window in.
func TestEmitSibling_UnwindowedWalkStaysBare(t *testing.T) {
	t.Parallel()

	sql, _, err := chsql.Emit(context.Background(), siblingPlan(chplan.StructuralSibling))
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if strings.Contains(sql, "fromUnixTimestamp64Nano") {
		t.Fatalf("an unwindowed sibling plan must not invent a window bound:\n%s", sql)
	}
}
