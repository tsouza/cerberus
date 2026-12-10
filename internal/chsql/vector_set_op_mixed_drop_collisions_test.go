package chsql

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
)

// mixedDropCollisionsPlan builds the minimal Mixed VectorSetOr shape
// internal/promql's combineMixedAggregateBranches emits: a histogram-shaped
// arm, a float-shaped arm, and the survival rule under test.
func mixedDropCollisionsPlan(drop bool) *chplan.VectorSetOp {
	histArm := &chplan.HistogramProjection{
		Input:                      vectorSetOpHistogramTestScan("otel_metrics_exponential_histogram"),
		CountColumn:                "Count",
		SumColumn:                  "Sum",
		ScaleColumn:                "Scale",
		ZeroCountColumn:            "ZeroCount",
		PositiveOffsetColumn:       "PositiveOffset",
		PositiveBucketCountsColumn: "PositiveBucketCounts",
		NegativeOffsetColumn:       "NegativeOffset",
		NegativeBucketCountsColumn: "NegativeBucketCounts",
		MetricNameColumn:           "MetricName",
		AttributesColumn:           "Attributes",
		TimestampColumn:            "TimeUnix",
		GroupBy: []chplan.Expr{
			&chplan.ColumnRef{Name: "MetricName"},
			&chplan.ColumnRef{Name: "Attributes"},
			&chplan.ColumnRef{Name: "TimeUnix"},
			&chplan.LitFloat{V: 0},
		},
		GroupByAliases: []string{"MetricName", "Attributes", "TimeUnix", "Value"},
	}
	floatArm := &chplan.Project{
		Input: vectorSetOpTestScan("otel_metrics_gauge"),
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: "MetricName"}, Alias: "MetricName"},
			{Expr: &chplan.ColumnRef{Name: "Attributes"}, Alias: "Attributes"},
			{Expr: &chplan.ColumnRef{Name: "TimeUnix"}, Alias: "TimeUnix"},
			{Expr: &chplan.ColumnRef{Name: "Value"}, Alias: "Value"},
		},
		Roles: vectorSetOpTestRoles(),
	}
	return &chplan.VectorSetOp{
		Left:                histArm,
		Right:               floatArm,
		Op:                  chplan.VectorSetOr,
		Mixed:               true,
		MixedDropCollisions: drop,
		StepAligned:         true,
		MetricNameColumn:    "MetricName",
		AttributesColumn:    "Attributes",
		TimestampColumn:     "TimeUnix",
		ValueColumn:         "Value",
	}
}

func vectorSetOpTestRoles() []chplan.Column {
	return []chplan.Column{
		{Name: "MetricName", Role: chplan.RoleMetricName},
		{Name: "Attributes", Role: chplan.RoleAttributes},
		{Name: "TimeUnix", Role: chplan.RoleTimestamp},
		{Name: "Value", Role: chplan.RoleValue},
	}
}

func vectorSetOpTestScan(table string) *chplan.Scan {
	roles := vectorSetOpTestRoles()
	columns := make([]string, len(roles))
	for i, role := range roles {
		columns[i] = role.Name
	}
	return &chplan.Scan{Table: table, Columns: columns, Roles: roles}
}

func vectorSetOpHistogramTestScan(table string) *chplan.Scan {
	roles := append(vectorSetOpTestRoles(), chplan.HistogramPayloadColumns()...)
	columns := make([]string, len(roles))
	for i, role := range roles {
		columns[i] = role.Name
	}
	return &chplan.Scan{Table: table, Columns: columns, Roles: roles}
}

// TestEmitMixedVectorSetOp_DropCollisionsSurvivalRule pins the ONE thing
// [chplan.VectorSetOp.MixedDropCollisions] changes about the emitted SQL:
// the survival test.
//
//   - The left-biased `or` keeps a row when it came from the LEFT arm, or
//     when no left row shares its signature — so it projects the row's own
//     `_setop_side` and reads it back in the WHERE.
//   - The drop-collisions union keeps a row only when its signature is
//     owned by exactly ONE arm, which is a test on the two partition-wide
//     flags alone — so `_setop_side` never reaches the outer WHERE, and a
//     second `max(_setop_side = 1) OVER (…)` flag appears beside the first.
//
// Both shapes must still make a SINGLE pass over one UNION ALL of the two
// arms: that is what makes this node the one-reference spelling of the
// drop-the-disagreeing-group rule.
func TestEmitMixedVectorSetOp_DropCollisionsSurvivalRule(t *testing.T) {
	t.Parallel()

	biased, _, err := Emit(context.Background(), mixedDropCollisionsPlan(false))
	if err != nil {
		t.Fatalf("Emit(left-biased): %v", err)
	}
	dropped, _, err := Emit(context.Background(), mixedDropCollisionsPlan(true))
	if err != nil {
		t.Fatalf("Emit(drop-collisions): %v", err)
	}

	const (
		hasLeftFlag  = "max(`_setop_side` = 0) OVER"
		hasRightFlag = "max(`_setop_side` = 1) OVER"
		biasedWhere  = "WHERE `_setop_side` = 0 OR `_setop_has_left` = 0"
		droppedWhere = "WHERE `_setop_has_left` = 0 OR `_setop_has_right` = 0"
	)

	if !strings.Contains(biased, biasedWhere) {
		t.Errorf("left-biased union: missing %q\nSQL: %s", biasedWhere, biased)
	}
	if strings.Contains(biased, hasRightFlag) {
		t.Errorf("left-biased union: projects the right-side flag it never reads\nSQL: %s", biased)
	}

	if !strings.Contains(dropped, droppedWhere) {
		t.Errorf("drop-collisions union: missing %q\nSQL: %s", droppedWhere, dropped)
	}
	if strings.Contains(dropped, biasedWhere) {
		t.Errorf("drop-collisions union: still carries the left-biased survival test — a signature both arms claim would survive through the left arm instead of being dropped\nSQL: %s", dropped)
	}
	for _, want := range []string{hasLeftFlag, hasRightFlag} {
		if !strings.Contains(dropped, want) {
			t.Errorf("drop-collisions union: missing %q — the symmetric test needs both partition-wide flags\nSQL: %s", want, dropped)
		}
	}

	// One UNION ALL, one reference per arm, in BOTH shapes.
	for name, sql := range map[string]string{"left-biased": biased, "drop-collisions": dropped} {
		if got := strings.Count(sql, "UNION ALL"); got != 1 {
			t.Errorf("%s union: %d UNION ALL clauses, want exactly 1 (a single pass over both arms)", name, got)
		}
		for _, table := range []string{"otel_metrics_exponential_histogram", "otel_metrics_gauge"} {
			if got := strings.Count(sql, table); got != 1 {
				t.Errorf("%s union: table %s appears %d times, want exactly 1 (each arm read once)", name, table, got)
			}
		}
	}
}

// TestValidateVectorSetOpCols_DropCollisionsNeedsMixedOr pins that the
// flag is REJECTED wherever it has no meaning rather than silently
// ignored: only emitMixedVectorSetOp reads it, and only a Mixed `or`
// reaches that emitter. Ignoring it would let a mis-built plan emit a
// left-biased union where the caller asked for a symmetric difference —
// a wrong ANSWER, with no error to notice it by.
func TestValidateVectorSetOpCols_DropCollisionsNeedsMixedOr(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		mutate  func(*chplan.VectorSetOp)
		wantErr bool
	}{
		{name: "mixed or", mutate: func(*chplan.VectorSetOp) {}},
		{name: "mixed unless", mutate: func(s *chplan.VectorSetOp) { s.Op = chplan.VectorSetUnless }, wantErr: true},
		{name: "mixed and", mutate: func(s *chplan.VectorSetOp) { s.Op = chplan.VectorSetAnd }, wantErr: true},
		{name: "non-mixed or", mutate: func(s *chplan.VectorSetOp) { s.Mixed = false }, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plan := mixedDropCollisionsPlan(true)
			tc.mutate(plan)
			_, _, err := Emit(context.Background(), plan)
			if tc.wantErr {
				// The error must name the flag: a plan this mis-built can
				// also fail a later sample-kind check, which would hide a
				// validator that let the flag through.
				if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "MixedDropCollisions") {
					t.Fatalf("Emit = %v, want ErrUnsupported naming MixedDropCollisions (it is meaningless here and must not be ignored)", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Emit = %v, want success", err)
			}
		})
	}
}

// TestVectorSetOpArmTimestampCol_BroadcastCrossJoin pins the second half
// of the `@`-pinned broadcast fix. [chplan.IsDerivedShape] classifies a
// broadcast Project over `StepGrid × <reduced relation>` as DERIVED, so
// vectorSetOpCanonicalQuartetFrags synthesises MetricName for it — and
// then reaches for a timestamp. Without a matrix answer it would take the
// synthesised-INSTANT-anchor branch, stamping every broadcast step with
// one shared timestamp and collapsing a whole query_range matrix onto a
// single point. The grid's own per-row anchor is the right answer, and
// the broadcast Project republishes it under its own name.
func TestVectorSetOpArmTimestampCol_BroadcastCrossJoin(t *testing.T) {
	t.Parallel()

	setOp := &chplan.VectorSetOp{
		Op:               chplan.VectorSetOr,
		MetricNameColumn: "MetricName",
		AttributesColumn: "Attributes",
		TimestampColumn:  "TimeUnix",
		ValueColumn:      "Value",
	}
	broadcast := &chplan.Project{
		Input: &chplan.CrossJoin{
			Left:  &chplan.StepGrid{Step: time.Minute},
			Right: &chplan.RangeWindow{Input: &chplan.Scan{Table: "otel_metrics_gauge"}, Func: "sum_over_time"},
		},
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: "Attributes"}, Alias: "Attributes"},
			{Expr: &chplan.ColumnRef{Name: chplan.RangeWindowAnchorColumn}, Alias: chplan.RangeWindowAnchorColumn},
			{Expr: &chplan.ColumnRef{Name: chplan.RangeWindowAnchorColumn}, Alias: "TimeUnix"},
			{Expr: &chplan.ColumnRef{Name: "Value"}, Alias: "Value"},
		},
	}

	if !chplan.IsDerivedShape(broadcast, vectorSetOpSampleColumns(setOp)) {
		t.Fatal("the broadcast Project must classify as derived — it publishes no MetricName and neither side of its cross join does")
	}
	col, matrix := vectorSetOpArmTimestampCol(broadcast, setOp)
	if !matrix {
		t.Fatalf("vectorSetOpArmTimestampCol reported no matrix answer; a derived arm with none takes the synthesised-instant-anchor branch and collapses every broadcast step onto one timestamp")
	}
	if col != chplan.RangeWindowAnchorColumn {
		t.Errorf("timestamp column = %q, want %q (the grid's own per-row anchor, which the broadcast Project republishes)", col, chplan.RangeWindowAnchorColumn)
	}
}

// mixedAbortOnCollisionPlan is [mixedDropCollisionsPlan]'s abort-mode
// twin — the shape internal/promql's combineMixedFoldBranches emits.
func mixedAbortOnCollisionPlan() *chplan.VectorSetOp {
	s := mixedDropCollisionsPlan(false)
	s.MixedAbortOnCollision = true
	return s
}

// TestEmitMixedVectorSetOp_AbortOnCollisionSurvivalRule pins the third
// survival rule (cerberus issue #3253): a match key claimed by BOTH arms
// is neither dropped nor resolved in the left arm's favour — it is two
// series on one label set, which reference Prometheus refuses to answer.
//
// It reads the SAME two partition-wide flags the drop mode computes, so
// the assertions here are that both flags are projected, that the outer
// WHERE is a throwIf on their conjunction carrying upstream's own message,
// and that neither of the other two survival tests survives beside it —
// which is what would happen if the emitter's arms were additive rather
// than exclusive.
func TestEmitMixedVectorSetOp_AbortOnCollisionSurvivalRule(t *testing.T) {
	t.Parallel()

	aborting, _, err := Emit(context.Background(), mixedAbortOnCollisionPlan())
	if err != nil {
		t.Fatalf("Emit(abort-on-collision): %v", err)
	}

	for _, want := range []string{
		"max(`_setop_side` = 0) OVER",
		"max(`_setop_side` = 1) OVER",
		"throwIf(",
		chplan.DuplicateLabelsetMessage,
		"`_setop_has_left` = 1",
		"`_setop_has_right` = 1",
	} {
		if !strings.Contains(aborting, want) {
			t.Errorf("abort-on-collision union: missing %q\nSQL: %s", want, aborting)
		}
	}
	for _, unwanted := range []string{
		"WHERE `_setop_side` = 0 OR `_setop_has_left` = 0",
		"WHERE `_setop_has_left` = 0 OR `_setop_has_right` = 0",
	} {
		if strings.Contains(aborting, unwanted) {
			t.Errorf("abort-on-collision union: still carries %q — a colliding key would be silently resolved instead of refused\nSQL: %s", unwanted, aborting)
		}
	}
	if got := strings.Count(aborting, "UNION ALL"); got != 1 {
		t.Errorf("abort-on-collision union: %d UNION ALL clauses, want exactly 1 (a single pass over both arms)", got)
	}
}

// TestValidateVectorSetOpCols_AbortOnCollisionRejections pins the two
// mis-builds the validator refuses. The Mixed/`or` requirement is the
// same one the drop flag carries and for the same reason. The mutual
// exclusion is new: the two flags name incompatible answers to one
// question, and emitting either silently would make the plan's own intent
// unreadable — the drop arm is checked FIRST in the emitter, so a plan
// setting both would silently drop where its author asked for a refusal.
func TestValidateVectorSetOpCols_AbortOnCollisionRejections(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		mutate  func(*chplan.VectorSetOp)
		wantErr bool
	}{
		{name: "mixed or", mutate: func(*chplan.VectorSetOp) {}},
		{name: "mixed unless", mutate: func(s *chplan.VectorSetOp) { s.Op = chplan.VectorSetUnless }, wantErr: true},
		{name: "mixed and", mutate: func(s *chplan.VectorSetOp) { s.Op = chplan.VectorSetAnd }, wantErr: true},
		{name: "non-mixed or", mutate: func(s *chplan.VectorSetOp) { s.Mixed = false }, wantErr: true},
		{name: "both policies", mutate: func(s *chplan.VectorSetOp) { s.MixedDropCollisions = true }, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plan := mixedAbortOnCollisionPlan()
			tc.mutate(plan)
			_, _, err := Emit(context.Background(), plan)
			switch {
			case tc.wantErr && err == nil:
				t.Fatalf("Emit: got nil error, want one naming the mis-built flag")
			case tc.wantErr && !errors.Is(err, ErrUnsupported):
				t.Fatalf("Emit: got %v, want an ErrUnsupported", err)
			case tc.wantErr && !strings.Contains(err.Error(), "MixedAbortOnCollision"):
				// A later sample-kind check also rejects some of these
				// plans; only an error naming the flag proves the
				// validator refused it.
				t.Fatalf("Emit: got %v, want an error naming MixedAbortOnCollision", err)
			case !tc.wantErr && err != nil:
				t.Fatalf("Emit: %v", err)
			}
		})
	}
}

// TestEmitMixedVectorSetOp_DisjointKeepsEveryRow pins
// [chplan.VectorSetOp.MixedDisjoint]: the union of both arms' rows, with
// no side marker and no partition over a match key to shadow, drop or
// refuse a row by.
func TestEmitMixedVectorSetOp_DisjointKeepsEveryRow(t *testing.T) {
	t.Parallel()

	plan := mixedDropCollisionsPlan(false)
	plan.MixedDisjoint = true
	sql, _, err := Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit = %v", err)
	}
	if !strings.Contains(sql, " UNION ALL ") {
		t.Errorf("SQL holds no UNION ALL of the arms:\n%s", sql)
	}
	for _, absent := range []string{setOpSideCol, setOpHasLeftCol, setOpHasRightCol, " OVER ", "throwIf"} {
		if strings.Contains(sql, absent) {
			t.Errorf("SQL holds %q; a disjoint union filters no row:\n%s", absent, sql)
		}
	}
}

// TestValidateVectorSetOpCols_DisjointNeedsMixedOrAlone pins that
// [chplan.VectorSetOp.MixedDisjoint] is refused where it cannot mean what
// it says — outside a Mixed `or`, or beside a flag that decides what a
// shared match key means — rather than silently ignored.
func TestValidateVectorSetOpCols_DisjointNeedsMixedOrAlone(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		mutate func(*chplan.VectorSetOp)
	}{
		{name: "mixed unless", mutate: func(s *chplan.VectorSetOp) { s.Op = chplan.VectorSetUnless }},
		{name: "non-mixed or", mutate: func(s *chplan.VectorSetOp) { s.Mixed = false }},
		{name: "beside drop collisions", mutate: func(s *chplan.VectorSetOp) { s.MixedDropCollisions = true }},
		{name: "beside abort on collision", mutate: func(s *chplan.VectorSetOp) { s.MixedAbortOnCollision = true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plan := mixedDropCollisionsPlan(false)
			plan.MixedDisjoint = true
			tc.mutate(plan)
			if _, _, err := Emit(context.Background(), plan); !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "MixedDisjoint") {
				t.Fatalf("Emit = %v, want ErrUnsupported naming MixedDisjoint", err)
			}
		})
	}
}
