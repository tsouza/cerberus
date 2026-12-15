//go:build chdb

package promql

import (
	"context"
	"database/sql"
	"strconv"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
)

// cbmDiffWindowRowsTable holds the window table's samples one row each:
// the group, and the sample's ExplicitBounds and BucketCounts under the
// schema's column names, which is what the two-level stage reads.
const cbmDiffWindowRowsTable = "cbm_window_rows"

// TestClassicBucketRuns_LayoutWindowMatchesHasFilterReference compares the
// two-level window stage of classic_bucket_window_layouts.go — each row
// reduced to its ladder, the rows of one layout folded under -ForEach, and
// the layouts folded per bound — with the has-filter construction over the
// same window's rows, for every window function the stage lowers. The
// generated windows carry layout changes, repeated and unordered bounds,
// non-finite and signed-zero bounds, and +Inf-only rows. Every count is an
// integer, so every sum is exact and the two must agree exactly.
func TestClassicBucketRuns_LayoutWindowMatchesHasFilterReference(t *testing.T) {
	db := cbmDiffOpenSeeded(t)
	s := schema.DefaultOTelMetrics()
	if _, err := db.Exec("CREATE OR REPLACE TABLE " + cbmDiffWindowRowsTable + " ENGINE = Memory AS SELECT " +
		cbmDiffGroupColumn + ", b AS " + s.ExplicitBoundsColumn + ", c AS " + s.BucketCountsColumn +
		" FROM " + cbmDiffWindowTable + " ARRAY JOIN " + hqAggBoundsListAlias + " AS b, " + hqAggCountsListAlias + " AS c"); err != nil {
		t.Fatalf("split the window table into rows: %v", err)
	}
	if len(classicLayoutWindowReductions) == 0 {
		t.Fatal("classicLayoutWindowReductions is empty")
	}
	const (
		refUnion, refLadder = "ref_union", "ref_ladder"
		newUnion, newLadder = "new_union", "new_ladder"
	)
	group := &chplan.ColumnRef{Name: cbmDiffGroupColumn}
	for fn, red := range classicLayoutWindowReductions {
		ref := &chplan.Project{
			Input: &chplan.Scan{Table: cbmDiffWindowTable},
			Projections: []chplan.Projection{
				{Expr: group, Alias: cbmDiffGroupColumn},
				{Expr: refClassicBucketUnionBoundsExpr(), Alias: refUnion},
				{Expr: refClassicBucketWindowLadderExpr(histogramWindowFold(fn, histogramWindowInputs{})), Alias: refLadder},
			},
		}
		layouts := &chplan.Aggregate{
			Input:          classicBucketLadderRows(&chplan.Scan{Table: cbmDiffWindowRowsTable}, s),
			GroupBy:        []chplan.Expr{group, &chplan.ColumnRef{Name: s.ExplicitBoundsColumn}},
			GroupByAliases: []string{cbmDiffGroupColumn, hqWindowLayoutAlias},
			AggFuncs:       classicLayoutWindowPartialAggs(red, s),
		}
		series := &chplan.Aggregate{
			Input:          layouts,
			GroupBy:        []chplan.Expr{group},
			GroupByAliases: []string{cbmDiffGroupColumn},
			AggFuncs:       classicLayoutWindowSeriesAggs(red),
		}
		got := &chplan.Project{
			Input: &chplan.Project{
				Input: series,
				Projections: []chplan.Projection{
					{Expr: group, Alias: cbmDiffGroupColumn},
					{Expr: classicLayoutWindowLadderExpr(red), Alias: hqWindowLadderAlias},
				},
			},
			Projections: []chplan.Projection{
				{Expr: group, Alias: cbmDiffGroupColumn},
				{Expr: tupleAt(&chplan.ColumnRef{Name: hqWindowLadderAlias}, runsTupleBounds), Alias: newUnion},
				{Expr: tupleAt(&chplan.ColumnRef{Name: hqWindowLadderAlias}, runsTupleValues), Alias: newLadder},
			},
		}
		if n := cbmDiffCompareJoined(t, db, fn, ref, got, refUnion, refLadder, newUnion, newLadder); n != cbmDiffGroups {
			t.Fatalf("%s: compared %d groups, seeded %d", fn, n, cbmDiffGroups)
		}
	}
}

// cbmDiffCompareJoined is cbmDiffCompare for a reference and a candidate
// read from different relations: it emits both, joins them on the group
// column, and compares each group's (union, ladder) pair after coalescing.
// The unions must hold the same values and the ladders be equal rung for
// rung. It fails on every group that disagrees and returns how many it
// compared.
//
// Unions compare by value, each bound rendered as x + 0, which turns -0.0
// into 0.0 and leaves every other bound as it is. A run of equal bounds is
// headed by the spelling its construction collects first: the reference
// collects a window's rows in sample order, the layout fold its layouts in
// the order the level-one aggregation emits them, and in a fan-out on
// several threads neither order is fixed. Which zero heads a run that holds
// both is therefore not part of either construction's answer; which bounds
// the union holds, and every rung, are.
func cbmDiffCompareJoined(t *testing.T, db *sql.DB, label string, ref, got chplan.Node, refUnion, refLadder, newUnion, newLadder string) int {
	t.Helper()
	refSQL, refArgs, err := chsql.Emit(context.Background(), ref)
	if err != nil {
		t.Fatalf("%s: Emit the reference: %v", label, err)
	}
	gotSQL, gotArgs, err := chsql.Emit(context.Background(), got)
	if err != nil {
		t.Fatalf("%s: Emit the candidate: %v", label, err)
	}
	ru, rl := cbmDiffCoalesced(refUnion, refLadder)
	nu, nl := cbmDiffCoalesced(newUnion, newLadder)
	ru, nu = cbmDiffUnsignedZero(ru), cbmDiffUnsignedZero(nu)
	agree := "length(" + rl + ") = length(" + nl + ") AND arrayAll((x, y) -> x = y OR (isNaN(x) AND isNaN(y)), " + rl + ", " + nl + ")"
	rows, err := db.Query("SELECT "+cbmDiffGroupColumn+", toString("+ru+"), toString("+nu+"), toString("+rl+"), toString("+nl+"), "+
		agree+" FROM ("+refSQL+") AS r INNER JOIN ("+gotSQL+") AS n USING ("+cbmDiffGroupColumn+") ORDER BY "+cbmDiffGroupColumn,
		append(refArgs, gotArgs...)...)
	if err != nil {
		t.Fatalf("%s: query: %v", label, err)
	}
	defer func() { _ = rows.Close() }()
	compared := 0
	for rows.Next() {
		var grp uint32
		var wantUnion, gotUnion, wantLadder, gotLadder string
		var ladderAgrees bool
		if err := rows.Scan(&grp, &wantUnion, &gotUnion, &wantLadder, &gotLadder, &ladderAgrees); err != nil {
			t.Fatalf("%s: scan: %v", label, err)
		}
		compared++
		if gotUnion != wantUnion || !ladderAgrees {
			t.Errorf("%s group %s: the layout fold answers %s %s, the has-filter reference answers %s %s",
				label, strconv.FormatUint(uint64(grp), 10), gotUnion, gotLadder, wantUnion, wantLadder)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: rows.Err: %v", label, err)
	}
	return compared
}

// cbmDiffUnsignedZero renders union with every bound as x + 0 — see
// cbmDiffCompareJoined.
func cbmDiffUnsignedZero(union string) string {
	return "arrayMap(uz -> uz + 0, " + union + ")"
}
