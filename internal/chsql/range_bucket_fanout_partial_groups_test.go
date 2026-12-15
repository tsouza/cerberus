package chsql_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// resourceBoundPartialGroupsPlan is resourceBoundFanoutPlan's PartialGroups
// sibling: the same shape, folding an array column per group with a
// -ForEach aggregate, as the classic per-layout window stage does.
func resourceBoundPartialGroupsPlan() *chplan.RangeBucketFanout {
	plan := resourceBoundFanoutPlan()
	plan.GroupBy = append(plan.GroupBy, &chplan.ColumnRef{Name: "Value"})
	plan.GroupByAliases = []string{"Attributes", "Layout"}
	plan.AggFuncs = []chplan.AggFunc{{
		Fn:          chplan.FnSum,
		Combinators: []chplan.AggCombinator{chplan.CombForEach},
		Alias:       "Ladder",
		Args:        []chplan.Expr{&chplan.ColumnRef{Name: "Value"}},
	}}
	plan.PartialGroups = true
	return plan
}

// TestRangeBucketFanoutPartialGroups_GuardChargesEveryGroupItsWidth pins the
// partial-groups guard's emitted shape: one probe over the fan-out the
// collapse reads, grouping by the anchor and one hash of every user key,
// charging 2w + 2 per group for its -ForEach width w, against twice the
// fold-cost ceiling.
func TestRangeBucketFanoutPartialGroups_GuardChargesEveryGroupItsWidth(t *testing.T) {
	t.Parallel()

	ctx := chsql.WithRangeBucketFanoutFoldCostMaxUnits(context.Background(), 999)
	sql, _, err := chsql.Emit(ctx, resourceBoundPartialGroupsPlan())
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	for _, want := range []string{
		"any(length(`Value`)) AS `_rbf_width`",
		"sipHash128(`_rbf_key_1`, `_rbf_key_2`) AS _rbf_key_hash",
		"GROUP BY sipHash128(anchor_ts, `_rbf_key_hash`)",
		"sum(2 + 2 * `_rbf_width`)",
		"> 1998, 'histogram window fold exceeds the collapsed-payload resource bound'",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("partial-groups guard missing %q\nSQL:\n%s", want, sql)
		}
	}
	// The probe reads the collapse's own fan-out through one CTE, so the
	// fan-out, its row bound and its hoisted keys each render once.
	if got := strings.Count(sql, "LIMIT 4000001"); got != 2 {
		t.Errorf("expected the pre-collapse row bound's two LIMITs once, got %d\nSQL:\n%s", got, sql)
	}
	if got := strings.Count(sql, " AS _rbf_key_1,"); got != 1 {
		t.Errorf("expected the hoisted key rendered once, got %d\nSQL:\n%s", got, sql)
	}
}

// TestRangeBucketFanoutPartialGroups_UnflaggedCollapseUncharged is the
// control: the same collapse without PartialGroups carries no partial-groups
// probe, whatever the ceiling.
func TestRangeBucketFanoutPartialGroups_UnflaggedCollapseUncharged(t *testing.T) {
	t.Parallel()

	plan := resourceBoundPartialGroupsPlan()
	plan.PartialGroups = false
	ctx := chsql.WithRangeBucketFanoutFoldCostMaxUnits(context.Background(), 1)
	sql, _, err := chsql.Emit(ctx, plan)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if strings.Contains(sql, "_rbf_width") || strings.Contains(sql, "collapsed-payload") {
		t.Errorf("an unflagged collapse must carry no partial-groups guard\nSQL:\n%s", sql)
	}
}

// TestRangeBucketFanoutPartialGroups_RequiresForEach pins that a flagged
// collapse with no -ForEach aggregate to read a width from is an emit error,
// never an unguarded statement.
func TestRangeBucketFanoutPartialGroups_RequiresForEach(t *testing.T) {
	t.Parallel()

	plan := resourceBoundFanoutPlan()
	plan.PartialGroups = true
	if _, _, err := chsql.Emit(context.Background(), plan); !errors.Is(err, chsql.ErrUnsupported) {
		t.Fatalf("Emit error = %v; want ErrUnsupported", err)
	}
}
