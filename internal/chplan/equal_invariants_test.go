package chplan_test

import (
	"math"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
)

// This file adds exhaustive Equal-invariant coverage for every Node and
// Expr type in the chplan IR.
//
// For each concrete type we exercise:
//
//   - a positive case: two structurally-identical values must compare Equal;
//   - one or more negative cases: values differing in exactly one
//     load-bearing field must NOT compare Equal.
//
// Symmetric negative checks (Equal must be commutative across the
// observably-different inputs) follow the same pattern as the existing
// node_negatives_test.go.
//
// Methods NOT covered by this file because the IR does not implement
// them today (left as a follow-up; adding methods is a code change,
// not a test change):
//
//   - Clone() — no Clone method exists on any Node or Expr type.
//   - String() — only chplan.MetricsOp.String() exists; no Node/Expr
//     carries a String() method.
//
// The corresponding Walk() coverage lives in walk_invariants_test.go.

// -----------------------------------------------------------------------
// Node Equal tests — one positive + one or more negative per type.
// -----------------------------------------------------------------------

func TestScan_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := &chplan.Scan{Table: "otel_logs", Columns: []string{"Body", "Timestamp"}}
	b := &chplan.Scan{Table: "otel_logs", Columns: []string{"Body", "Timestamp"}}
	if !a.Equal(b) {
		t.Fatalf("identical Scan trees should be Equal")
	}
	if !b.Equal(a) {
		t.Fatalf("Equal must be symmetric")
	}
}

func TestScan_Equal_Negative_Table(t *testing.T) {
	t.Parallel()
	a := &chplan.Scan{Table: "otel_logs"}
	b := &chplan.Scan{Table: "otel_traces"}
	if a.Equal(b) {
		t.Errorf("different Table should not be Equal")
	}
}

func TestScan_Equal_Negative_ColumnsLen(t *testing.T) {
	t.Parallel()
	a := &chplan.Scan{Table: "t", Columns: []string{"A"}}
	b := &chplan.Scan{Table: "t", Columns: []string{"A", "B"}}
	if a.Equal(b) {
		t.Errorf("different Columns length should not be Equal")
	}
}

func TestScan_Equal_Negative_ColumnsContent(t *testing.T) {
	t.Parallel()
	a := &chplan.Scan{Table: "t", Columns: []string{"A", "B"}}
	b := &chplan.Scan{Table: "t", Columns: []string{"A", "C"}}
	if a.Equal(b) {
		t.Errorf("different Columns content should not be Equal")
	}
}

// TestOneRow_Equal_Positive — OneRow has no fields; two instances must
// compare Equal unconditionally (it's a singleton in spirit).
func TestOneRow_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := &chplan.OneRow{}
	b := &chplan.OneRow{}
	if !a.Equal(b) {
		t.Fatalf("two OneRow values should be Equal")
	}
	if !b.Equal(a) {
		t.Fatalf("Equal must be symmetric")
	}
}

// TestOneRow_Equal_Negative_OtherType — Equal against a non-OneRow node
// must return false; the type-assertion in Equal is what guarantees
// optimizer rules don't accidentally rewrite OneRow into a Scan.
func TestOneRow_Equal_Negative_OtherType(t *testing.T) {
	t.Parallel()
	a := &chplan.OneRow{}
	b := &chplan.Scan{Table: "t"}
	if a.Equal(b) {
		t.Errorf("OneRow should not Equal Scan")
	}
}

func TestFilter_Equal_Positive(t *testing.T) {
	t.Parallel()
	build := func() *chplan.Filter {
		return &chplan.Filter{
			Input: &chplan.Scan{Table: "t"},
			Predicate: &chplan.Binary{
				Op:    chplan.OpEq,
				Left:  &chplan.ColumnRef{Name: "X"},
				Right: &chplan.LitString{V: "v"},
			},
		}
	}
	if !build().Equal(build()) {
		t.Fatalf("identical Filter trees should be Equal")
	}
}

func TestFilter_Equal_Negative_Predicate(t *testing.T) {
	t.Parallel()
	a := &chplan.Filter{
		Input:     &chplan.Scan{Table: "t"},
		Predicate: &chplan.LitBool{V: true},
	}
	b := &chplan.Filter{
		Input:     &chplan.Scan{Table: "t"},
		Predicate: &chplan.LitBool{V: false},
	}
	if a.Equal(b) {
		t.Errorf("different Predicate should not be Equal")
	}
}

func TestFilter_Equal_Negative_Input(t *testing.T) {
	t.Parallel()
	a := &chplan.Filter{Input: &chplan.Scan{Table: "a"}, Predicate: &chplan.LitBool{V: true}}
	b := &chplan.Filter{Input: &chplan.Scan{Table: "b"}, Predicate: &chplan.LitBool{V: true}}
	if a.Equal(b) {
		t.Errorf("different Input should not be Equal")
	}
}

func TestProject_Equal_Positive(t *testing.T) {
	t.Parallel()
	build := func() *chplan.Project {
		return &chplan.Project{
			Input: &chplan.Scan{Table: "t"},
			Projections: []chplan.Projection{
				{Expr: &chplan.ColumnRef{Name: "A"}, Alias: "a"},
				{Expr: &chplan.ColumnRef{Name: "B"}, Alias: "b"},
			},
		}
	}
	if !build().Equal(build()) {
		t.Fatalf("identical Project trees should be Equal")
	}
}

func TestProject_Equal_Negative_ProjectionsLen(t *testing.T) {
	t.Parallel()
	a := &chplan.Project{
		Input:       &chplan.Scan{Table: "t"},
		Projections: []chplan.Projection{{Expr: &chplan.ColumnRef{Name: "A"}}},
	}
	b := &chplan.Project{
		Input: &chplan.Scan{Table: "t"},
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: "A"}},
			{Expr: &chplan.ColumnRef{Name: "B"}},
		},
	}
	if a.Equal(b) {
		t.Errorf("different Projections length should not be Equal")
	}
}

func TestProject_Equal_Negative_ProjectionContent(t *testing.T) {
	t.Parallel()
	a := &chplan.Project{
		Input:       &chplan.Scan{Table: "t"},
		Projections: []chplan.Projection{{Expr: &chplan.ColumnRef{Name: "A"}}},
	}
	b := &chplan.Project{
		Input:       &chplan.Scan{Table: "t"},
		Projections: []chplan.Projection{{Expr: &chplan.ColumnRef{Name: "Z"}}},
	}
	if a.Equal(b) {
		t.Errorf("different Projection content should not be Equal")
	}
}

func TestProjection_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := chplan.Projection{Expr: &chplan.ColumnRef{Name: "x"}, Alias: "alias"}
	b := chplan.Projection{Expr: &chplan.ColumnRef{Name: "x"}, Alias: "alias"}
	if !a.Equal(b) {
		t.Fatalf("identical Projection should be Equal")
	}
}

func TestProjection_Equal_Negative_Alias(t *testing.T) {
	t.Parallel()
	a := chplan.Projection{Expr: &chplan.ColumnRef{Name: "x"}, Alias: "a"}
	b := chplan.Projection{Expr: &chplan.ColumnRef{Name: "x"}, Alias: "z"}
	if a.Equal(b) {
		t.Errorf("different alias should not be Equal")
	}
}

func TestProjection_Equal_Negative_Expr(t *testing.T) {
	t.Parallel()
	a := chplan.Projection{Expr: &chplan.ColumnRef{Name: "x"}, Alias: "a"}
	b := chplan.Projection{Expr: &chplan.ColumnRef{Name: "y"}, Alias: "a"}
	if a.Equal(b) {
		t.Errorf("different expr should not be Equal")
	}
}

func TestAggregate_Equal_Positive(t *testing.T) {
	t.Parallel()
	build := func() *chplan.Aggregate {
		return &chplan.Aggregate{
			Input:          &chplan.Scan{Table: "t"},
			GroupBy:        []chplan.Expr{&chplan.ColumnRef{Name: "Job"}},
			GroupByAliases: []string{"job"},
			AggFuncs: []chplan.AggFunc{
				{Fn: chplan.FnSum, Args: []chplan.Expr{&chplan.ColumnRef{Name: "Value"}}, Alias: "Value"},
			},
		}
	}
	if !build().Equal(build()) {
		t.Fatalf("identical Aggregate trees should be Equal")
	}
}

func TestAggregate_Equal_Negative_GroupByLen(t *testing.T) {
	t.Parallel()
	a := &chplan.Aggregate{Input: &chplan.Scan{Table: "t"}}
	b := &chplan.Aggregate{
		Input:   &chplan.Scan{Table: "t"},
		GroupBy: []chplan.Expr{&chplan.ColumnRef{Name: "Job"}},
	}
	if a.Equal(b) {
		t.Errorf("different GroupBy length should not be Equal")
	}
}

func TestAggregate_Equal_Negative_GroupByAliases(t *testing.T) {
	t.Parallel()
	a := &chplan.Aggregate{
		Input:          &chplan.Scan{Table: "t"},
		GroupBy:        []chplan.Expr{&chplan.ColumnRef{Name: "Job"}},
		GroupByAliases: []string{"a"},
	}
	b := &chplan.Aggregate{
		Input:          &chplan.Scan{Table: "t"},
		GroupBy:        []chplan.Expr{&chplan.ColumnRef{Name: "Job"}},
		GroupByAliases: []string{"b"},
	}
	if a.Equal(b) {
		t.Errorf("different GroupByAliases should not be Equal")
	}
}

func TestAggregate_Equal_Negative_GroupByExpr(t *testing.T) {
	t.Parallel()
	a := &chplan.Aggregate{
		Input:   &chplan.Scan{Table: "t"},
		GroupBy: []chplan.Expr{&chplan.ColumnRef{Name: "Job"}},
	}
	b := &chplan.Aggregate{
		Input:   &chplan.Scan{Table: "t"},
		GroupBy: []chplan.Expr{&chplan.ColumnRef{Name: "Other"}},
	}
	if a.Equal(b) {
		t.Errorf("different GroupBy expr should not be Equal")
	}
}

func TestAggregate_Equal_Negative_AggFuncs(t *testing.T) {
	t.Parallel()
	a := &chplan.Aggregate{
		Input:    &chplan.Scan{Table: "t"},
		AggFuncs: []chplan.AggFunc{{Fn: chplan.FnSum, Args: []chplan.Expr{&chplan.ColumnRef{Name: "V"}}}},
	}
	b := &chplan.Aggregate{
		Input:    &chplan.Scan{Table: "t"},
		AggFuncs: []chplan.AggFunc{{Fn: chplan.FnAvg, Args: []chplan.Expr{&chplan.ColumnRef{Name: "V"}}}},
	}
	if a.Equal(b) {
		t.Errorf("different AggFunc name should not be Equal")
	}
}

func TestAggregate_Equal_Negative_Input(t *testing.T) {
	t.Parallel()
	a := &chplan.Aggregate{Input: &chplan.Scan{Table: "a"}}
	b := &chplan.Aggregate{Input: &chplan.Scan{Table: "b"}}
	if a.Equal(b) {
		t.Errorf("different Input should not be Equal")
	}
}

func TestAggFunc_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := chplan.AggFunc{
		Fn:     chplan.FnQuantile,
		Params: []chplan.Expr{&chplan.LitFloat{V: 0.95}},
		Args:   []chplan.Expr{&chplan.ColumnRef{Name: "V"}},
		Alias:  "Value",
	}
	b := chplan.AggFunc{
		Fn:     chplan.FnQuantile,
		Params: []chplan.Expr{&chplan.LitFloat{V: 0.95}},
		Args:   []chplan.Expr{&chplan.ColumnRef{Name: "V"}},
		Alias:  "Value",
	}
	if !a.Equal(b) {
		t.Fatalf("identical AggFunc should be Equal")
	}
}

func TestAggFunc_Equal_Negative_Name(t *testing.T) {
	t.Parallel()
	a := chplan.AggFunc{Fn: chplan.FnSum}
	b := chplan.AggFunc{Fn: chplan.FnAvg}
	if a.Equal(b) {
		t.Errorf("different Name should not be Equal")
	}
}

func TestAggFunc_Equal_Negative_Alias(t *testing.T) {
	t.Parallel()
	a := chplan.AggFunc{Fn: chplan.FnSum, Alias: "x"}
	b := chplan.AggFunc{Fn: chplan.FnSum, Alias: "y"}
	if a.Equal(b) {
		t.Errorf("different Alias should not be Equal")
	}
}

func TestAggFunc_Equal_Negative_ParamsLen(t *testing.T) {
	t.Parallel()
	a := chplan.AggFunc{Fn: chplan.FnQuantile}
	b := chplan.AggFunc{Fn: chplan.FnQuantile, Params: []chplan.Expr{&chplan.LitFloat{V: 0.5}}}
	if a.Equal(b) {
		t.Errorf("different Params length should not be Equal")
	}
}

func TestAggFunc_Equal_Negative_ParamsValue(t *testing.T) {
	t.Parallel()
	a := chplan.AggFunc{Fn: chplan.FnQuantile, Params: []chplan.Expr{&chplan.LitFloat{V: 0.5}}}
	b := chplan.AggFunc{Fn: chplan.FnQuantile, Params: []chplan.Expr{&chplan.LitFloat{V: 0.95}}}
	if a.Equal(b) {
		t.Errorf("different Params value should not be Equal")
	}
}

func TestAggFunc_Equal_Negative_ArgsValue(t *testing.T) {
	t.Parallel()
	a := chplan.AggFunc{Fn: chplan.FnSum, Args: []chplan.Expr{&chplan.ColumnRef{Name: "X"}}}
	b := chplan.AggFunc{Fn: chplan.FnSum, Args: []chplan.Expr{&chplan.ColumnRef{Name: "Y"}}}
	if a.Equal(b) {
		t.Errorf("different Args value should not be Equal")
	}
}

func TestRangeWindow_Equal_Positive(t *testing.T) {
	t.Parallel()
	build := func() *chplan.RangeWindow {
		return &chplan.RangeWindow{
			Input:           &chplan.Scan{Table: "otel_metrics_sum"},
			Func:            "rate",
			Range:           5 * time.Minute,
			Step:            time.Minute,
			TimestampColumn: "TimeUnix",
			ValueColumn:     "Value",
			GroupBy:         []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}},
			Scalars:         []float64{0.5},
		}
	}
	if !build().Equal(build()) {
		t.Fatalf("identical RangeWindow trees should be Equal")
	}
}

func TestRangeWindow_Equal_Negative_Func(t *testing.T) {
	t.Parallel()
	a := &chplan.RangeWindow{Input: &chplan.Scan{Table: "t"}, Func: "rate", Range: time.Minute}
	b := &chplan.RangeWindow{Input: &chplan.Scan{Table: "t"}, Func: "increase", Range: time.Minute}
	if a.Equal(b) {
		t.Errorf("different Func should not be Equal")
	}
}

func TestRangeWindow_Equal_Negative_Step(t *testing.T) {
	t.Parallel()
	a := &chplan.RangeWindow{Input: &chplan.Scan{Table: "t"}, Func: "rate", Step: time.Minute}
	b := &chplan.RangeWindow{Input: &chplan.Scan{Table: "t"}, Func: "rate", Step: time.Second}
	if a.Equal(b) {
		t.Errorf("different Step should not be Equal")
	}
}

func TestRangeWindow_Equal_Negative_Offset(t *testing.T) {
	t.Parallel()
	a := &chplan.RangeWindow{Input: &chplan.Scan{Table: "t"}, Func: "rate"}
	b := &chplan.RangeWindow{Input: &chplan.Scan{Table: "t"}, Func: "rate", Offset: time.Hour}
	if a.Equal(b) {
		t.Errorf("different Offset should not be Equal")
	}
}

func TestRangeWindow_Equal_Negative_TimestampColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.RangeWindow{Input: &chplan.Scan{Table: "t"}, Func: "rate", TimestampColumn: "TimeUnix"}
	b := &chplan.RangeWindow{Input: &chplan.Scan{Table: "t"}, Func: "rate", TimestampColumn: "Timestamp"}
	if a.Equal(b) {
		t.Errorf("different TimestampColumn should not be Equal")
	}
}

func TestRangeWindow_Equal_Negative_ValueColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.RangeWindow{Input: &chplan.Scan{Table: "t"}, Func: "rate", ValueColumn: "Value"}
	b := &chplan.RangeWindow{Input: &chplan.Scan{Table: "t"}, Func: "rate", ValueColumn: "V"}
	if a.Equal(b) {
		t.Errorf("different ValueColumn should not be Equal")
	}
}

func TestRangeWindow_Equal_Negative_GroupBy(t *testing.T) {
	t.Parallel()
	a := &chplan.RangeWindow{
		Input:   &chplan.Scan{Table: "t"},
		Func:    "rate",
		GroupBy: []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}},
	}
	b := &chplan.RangeWindow{
		Input:   &chplan.Scan{Table: "t"},
		Func:    "rate",
		GroupBy: []chplan.Expr{&chplan.ColumnRef{Name: "Other"}},
	}
	if a.Equal(b) {
		t.Errorf("different GroupBy should not be Equal")
	}
}

func TestRangeWindow_Equal_Negative_Scalars(t *testing.T) {
	t.Parallel()
	a := &chplan.RangeWindow{Input: &chplan.Scan{Table: "t"}, Func: "predict_linear", Scalars: []float64{60}}
	b := &chplan.RangeWindow{Input: &chplan.Scan{Table: "t"}, Func: "predict_linear", Scalars: []float64{120}}
	if a.Equal(b) {
		t.Errorf("different Scalars should not be Equal")
	}
}

func TestRangeWindow_Equal_Negative_StartEnd(t *testing.T) {
	t.Parallel()
	now := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	a := &chplan.RangeWindow{Input: &chplan.Scan{Table: "t"}, Func: "rate", Start: now, End: now}
	b := &chplan.RangeWindow{Input: &chplan.Scan{Table: "t"}, Func: "rate", Start: now, End: now.Add(time.Hour)}
	if a.Equal(b) {
		t.Errorf("different End should not be Equal")
	}
}

func TestAbsentOverTime_Equal_Positive(t *testing.T) {
	t.Parallel()
	build := func() *chplan.AbsentOverTime {
		return &chplan.AbsentOverTime{
			Input:            &chplan.Scan{Table: "otel_metrics_gauge"},
			SynthLabels:      []chplan.SynthLabel{{Key: "job", Value: "x"}},
			Range:            5 * time.Minute,
			Step:             time.Minute,
			TimestampColumn:  "TimeUnix",
			ValueColumn:      "Value",
			MetricNameColumn: "MetricName",
			AttributesColumn: "Attributes",
		}
	}
	if !build().Equal(build()) {
		t.Fatalf("identical AbsentOverTime trees should be Equal")
	}
}

func TestAbsentOverTime_Equal_Negative_Range(t *testing.T) {
	t.Parallel()
	a := &chplan.AbsentOverTime{Input: &chplan.Scan{Table: "t"}, Range: time.Minute}
	b := &chplan.AbsentOverTime{Input: &chplan.Scan{Table: "t"}, Range: 5 * time.Minute}
	if a.Equal(b) {
		t.Errorf("different Range should not be Equal")
	}
}

func TestAbsentOverTime_Equal_Negative_Step(t *testing.T) {
	t.Parallel()
	a := &chplan.AbsentOverTime{Input: &chplan.Scan{Table: "t"}, Step: time.Minute}
	b := &chplan.AbsentOverTime{Input: &chplan.Scan{Table: "t"}, Step: time.Second}
	if a.Equal(b) {
		t.Errorf("different Step should not be Equal")
	}
}

func TestAbsentOverTime_Equal_Negative_SynthLabels(t *testing.T) {
	t.Parallel()
	a := &chplan.AbsentOverTime{
		Input:       &chplan.Scan{Table: "t"},
		SynthLabels: []chplan.SynthLabel{{Key: "job", Value: "x"}},
	}
	b := &chplan.AbsentOverTime{
		Input:       &chplan.Scan{Table: "t"},
		SynthLabels: []chplan.SynthLabel{{Key: "job", Value: "y"}},
	}
	if a.Equal(b) {
		t.Errorf("different SynthLabels should not be Equal")
	}
}

func TestAbsentOverTime_Equal_Negative_Input(t *testing.T) {
	t.Parallel()
	a := &chplan.AbsentOverTime{Input: &chplan.Scan{Table: "a"}}
	b := &chplan.AbsentOverTime{Input: &chplan.Scan{Table: "b"}}
	if a.Equal(b) {
		t.Errorf("different Input should not be Equal")
	}
}

func TestLimit_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := &chplan.Limit{Input: &chplan.Scan{Table: "t"}, Count: 100}
	b := &chplan.Limit{Input: &chplan.Scan{Table: "t"}, Count: 100}
	if !a.Equal(b) {
		t.Fatalf("identical Limit trees should be Equal")
	}
}

func TestLimit_Equal_Negative_Count(t *testing.T) {
	t.Parallel()
	a := &chplan.Limit{Input: &chplan.Scan{Table: "t"}, Count: 100}
	b := &chplan.Limit{Input: &chplan.Scan{Table: "t"}, Count: 200}
	if a.Equal(b) {
		t.Errorf("different Count should not be Equal")
	}
}

func TestLimit_Equal_Negative_Input(t *testing.T) {
	t.Parallel()
	a := &chplan.Limit{Input: &chplan.Scan{Table: "a"}, Count: 10}
	b := &chplan.Limit{Input: &chplan.Scan{Table: "b"}, Count: 10}
	if a.Equal(b) {
		t.Errorf("different Input should not be Equal")
	}
}

func TestOrderBy_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := &chplan.OrderBy{
		Input: &chplan.Scan{Table: "t"},
		Keys:  []chplan.OrderKey{{Expr: &chplan.ColumnRef{Name: "Timestamp"}, Desc: true}},
	}
	b := &chplan.OrderBy{
		Input: &chplan.Scan{Table: "t"},
		Keys:  []chplan.OrderKey{{Expr: &chplan.ColumnRef{Name: "Timestamp"}, Desc: true}},
	}
	if !a.Equal(b) {
		t.Fatalf("identical OrderBy trees should be Equal")
	}
}

func TestOrderBy_Equal_Negative_KeyExpr(t *testing.T) {
	t.Parallel()
	a := &chplan.OrderBy{
		Input: &chplan.Scan{Table: "t"},
		Keys:  []chplan.OrderKey{{Expr: &chplan.ColumnRef{Name: "A"}, Desc: false}},
	}
	b := &chplan.OrderBy{
		Input: &chplan.Scan{Table: "t"},
		Keys:  []chplan.OrderKey{{Expr: &chplan.ColumnRef{Name: "B"}, Desc: false}},
	}
	if a.Equal(b) {
		t.Errorf("different Key expression should not be Equal")
	}
}

func TestTopK_Equal_Positive(t *testing.T) {
	t.Parallel()
	build := func() *chplan.TopK {
		return &chplan.TopK{
			Input:    &chplan.Scan{Table: "t"},
			K:        3,
			By:       []chplan.Expr{&chplan.ColumnRef{Name: "Job"}},
			SortExpr: &chplan.ColumnRef{Name: "Value"},
			Desc:     true,
			Columns:  []string{"a", "b"},
		}
	}
	if !build().Equal(build()) {
		t.Fatalf("identical TopK trees should be Equal")
	}
}

func TestTopK_Equal_Negative_K(t *testing.T) {
	t.Parallel()
	mk := func(k int64) *chplan.TopK {
		return &chplan.TopK{
			Input:    &chplan.Scan{Table: "t"},
			K:        k,
			SortExpr: &chplan.ColumnRef{Name: "Value"},
		}
	}
	if mk(3).Equal(mk(5)) {
		t.Errorf("different K should not be Equal")
	}
}

func TestTopK_Equal_Negative_Desc(t *testing.T) {
	t.Parallel()
	mk := func(d bool) *chplan.TopK {
		return &chplan.TopK{
			Input:    &chplan.Scan{Table: "t"},
			K:        3,
			SortExpr: &chplan.ColumnRef{Name: "Value"},
			Desc:     d,
		}
	}
	if mk(true).Equal(mk(false)) {
		t.Errorf("different Desc should not be Equal")
	}
}

func TestTopK_Equal_Negative_By(t *testing.T) {
	t.Parallel()
	mk := func(by string) *chplan.TopK {
		return &chplan.TopK{
			Input:    &chplan.Scan{Table: "t"},
			K:        3,
			By:       []chplan.Expr{&chplan.ColumnRef{Name: by}},
			SortExpr: &chplan.ColumnRef{Name: "Value"},
		}
	}
	if mk("Job").Equal(mk("Instance")) {
		t.Errorf("different By should not be Equal")
	}
}

func TestTopK_Equal_Negative_SortExpr(t *testing.T) {
	t.Parallel()
	mk := func(s string) *chplan.TopK {
		return &chplan.TopK{
			Input:    &chplan.Scan{Table: "t"},
			K:        3,
			SortExpr: &chplan.ColumnRef{Name: s},
		}
	}
	if mk("Value").Equal(mk("Other")) {
		t.Errorf("different SortExpr should not be Equal")
	}
}

func TestTopK_Equal_Negative_Columns(t *testing.T) {
	t.Parallel()
	mk := func(cols []string) *chplan.TopK {
		return &chplan.TopK{
			Input:    &chplan.Scan{Table: "t"},
			K:        3,
			SortExpr: &chplan.ColumnRef{Name: "Value"},
			Columns:  cols,
		}
	}
	if mk([]string{"a"}).Equal(mk([]string{"a", "b"})) {
		t.Errorf("different Columns length should not be Equal")
	}
	if mk([]string{"a"}).Equal(mk([]string{"b"})) {
		t.Errorf("different Columns content should not be Equal")
	}
}

func TestTopK_Equal_Negative_Input(t *testing.T) {
	t.Parallel()
	mk := func(table string) *chplan.TopK {
		return &chplan.TopK{
			Input:    &chplan.Scan{Table: table},
			K:        3,
			SortExpr: &chplan.ColumnRef{Name: "Value"},
		}
	}
	if mk("a").Equal(mk("b")) {
		t.Errorf("different Input should not be Equal")
	}
}

func TestSetOperation_Equal_Positive(t *testing.T) {
	t.Parallel()
	build := func() *chplan.SetOperation {
		return &chplan.SetOperation{
			Left:          &chplan.Scan{Table: "otel_traces"},
			Right:         &chplan.Scan{Table: "otel_traces"},
			Op:            chplan.SetIntersect,
			TraceIDColumn: "TraceId",
			SpanIDColumn:  "SpanId",
		}
	}
	if !build().Equal(build()) {
		t.Fatalf("identical SetOperation trees should be Equal")
	}
}

func TestSetOperation_Equal_Negative_Op(t *testing.T) {
	t.Parallel()
	a := &chplan.SetOperation{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.SetIntersect,
	}
	b := &chplan.SetOperation{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.SetUnion,
	}
	if a.Equal(b) {
		t.Errorf("different Op should not be Equal")
	}
}

func TestSetOperation_Equal_Negative_TraceIDColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.SetOperation{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.SetIntersect, TraceIDColumn: "TraceId", SpanIDColumn: "SpanId",
	}
	b := &chplan.SetOperation{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.SetIntersect, TraceIDColumn: "Trace_Id", SpanIDColumn: "SpanId",
	}
	if a.Equal(b) {
		t.Errorf("different TraceIDColumn should not be Equal")
	}
}

func TestSetOperation_Equal_Negative_Right(t *testing.T) {
	t.Parallel()
	a := &chplan.SetOperation{
		Left: &chplan.Scan{Table: "x"}, Right: &chplan.Scan{Table: "y"},
		Op: chplan.SetIntersect,
	}
	b := &chplan.SetOperation{
		Left: &chplan.Scan{Table: "x"}, Right: &chplan.Scan{Table: "z"},
		Op: chplan.SetIntersect,
	}
	if a.Equal(b) {
		t.Errorf("different Right should not be Equal")
	}
}

func TestStructuralJoin_Equal_Positive(t *testing.T) {
	t.Parallel()
	build := func() *chplan.StructuralJoin {
		return &chplan.StructuralJoin{
			Left:               &chplan.Scan{Table: "otel_traces"},
			Right:              &chplan.Scan{Table: "otel_traces"},
			Op:                 chplan.StructuralChild,
			TraceIDColumn:      "TraceId",
			SpanIDColumn:       "SpanId",
			ParentSpanIDColumn: "ParentSpanId",
		}
	}
	if !build().Equal(build()) {
		t.Fatalf("identical StructuralJoin trees should be Equal")
	}
}

func TestStructuralJoin_Equal_Negative_Op(t *testing.T) {
	t.Parallel()
	a := &chplan.StructuralJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.StructuralChild,
	}
	b := &chplan.StructuralJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.StructuralDescendant,
	}
	if a.Equal(b) {
		t.Errorf("different Op should not be Equal")
	}
}

func TestStructuralJoin_Equal_Negative_MaxDepth(t *testing.T) {
	t.Parallel()
	a := &chplan.StructuralJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.StructuralDescendant, MaxDepth: 0,
	}
	b := &chplan.StructuralJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.StructuralDescendant, MaxDepth: 5,
	}
	if a.Equal(b) {
		t.Errorf("different MaxDepth should not be Equal")
	}
}

func TestStructuralJoin_Equal_Negative_ParentSpanIDColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.StructuralJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op:                 chplan.StructuralChild,
		ParentSpanIDColumn: "ParentSpanId",
	}
	b := &chplan.StructuralJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op:                 chplan.StructuralChild,
		ParentSpanIDColumn: "OtherParent",
	}
	if a.Equal(b) {
		t.Errorf("different ParentSpanIDColumn should not be Equal")
	}
}

func TestVectorJoin_Equal_Positive(t *testing.T) {
	t.Parallel()
	build := func() *chplan.VectorJoin {
		return &chplan.VectorJoin{
			Left:             &chplan.Scan{Table: "m"},
			Right:            &chplan.Scan{Table: "m"},
			Op:               chplan.OpMul,
			Match:            chplan.VectorMatch{Labels: []string{"job"}, On: true},
			Card:             chplan.CardOneToOne,
			MetricNameColumn: "MetricName",
			AttributesColumn: "Attributes",
			TimestampColumn:  "TimeUnix",
			ValueColumn:      "Value",
		}
	}
	if !build().Equal(build()) {
		t.Fatalf("identical VectorJoin trees should be Equal")
	}
}

func TestVectorJoin_Equal_Negative_Op(t *testing.T) {
	t.Parallel()
	a := &chplan.VectorJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.OpAdd,
	}
	b := &chplan.VectorJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.OpSub,
	}
	if a.Equal(b) {
		t.Errorf("different Op should not be Equal")
	}
}

func TestVectorJoin_Equal_Negative_ValueColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.VectorJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.OpAdd, ValueColumn: "Value",
	}
	b := &chplan.VectorJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.OpAdd, ValueColumn: "V",
	}
	if a.Equal(b) {
		t.Errorf("different ValueColumn should not be Equal")
	}
}

func TestVectorMatch_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := chplan.VectorMatch{Labels: []string{"job", "instance"}, On: true}
	b := chplan.VectorMatch{Labels: []string{"job", "instance"}, On: true}
	if !a.Equal(b) {
		t.Fatalf("identical VectorMatch should be Equal")
	}
}

func TestVectorMatch_Equal_Negative_On(t *testing.T) {
	t.Parallel()
	a := chplan.VectorMatch{Labels: []string{"job"}, On: true}
	b := chplan.VectorMatch{Labels: []string{"job"}, On: false}
	if a.Equal(b) {
		t.Errorf("different On flag should not be Equal")
	}
}

func TestVectorMatch_Equal_Negative_Labels(t *testing.T) {
	t.Parallel()
	a := chplan.VectorMatch{Labels: []string{"job"}, On: true}
	b := chplan.VectorMatch{Labels: []string{"instance"}, On: true}
	if a.Equal(b) {
		t.Errorf("different Labels should not be Equal")
	}
}

func TestOrderKey_DistinguishesDirection(t *testing.T) {
	// OrderKey itself has no Equal method (the OrderBy.Equal does the
	// element-by-element compare). This sub-test asserts that the
	// surrounding OrderBy.Equal correctly distinguishes direction.
	t.Parallel()
	col := &chplan.ColumnRef{Name: "Timestamp"}
	a := &chplan.OrderBy{
		Input: &chplan.Scan{Table: "t"},
		Keys:  []chplan.OrderKey{{Expr: col, Desc: true}},
	}
	b := &chplan.OrderBy{
		Input: &chplan.Scan{Table: "t"},
		Keys:  []chplan.OrderKey{{Expr: col, Desc: false}},
	}
	if a.Equal(b) {
		t.Errorf("OrderKey Desc mismatch should not be Equal")
	}
}

func TestVectorSetOp_Equal_Positive(t *testing.T) {
	t.Parallel()
	build := func() *chplan.VectorSetOp {
		return &chplan.VectorSetOp{
			Left:             &chplan.Scan{Table: "m"},
			Right:            &chplan.Scan{Table: "m"},
			Op:               chplan.VectorSetAnd,
			Match:            chplan.VectorMatch{Labels: []string{"job"}, On: true},
			MetricNameColumn: "MetricName",
			AttributesColumn: "Attributes",
			TimestampColumn:  "TimeUnix",
			ValueColumn:      "Value",
		}
	}
	if !build().Equal(build()) {
		t.Fatalf("identical VectorSetOp trees should be Equal")
	}
}

func TestVectorSetOp_Equal_Negative_Op(t *testing.T) {
	t.Parallel()
	a := &chplan.VectorSetOp{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.VectorSetAnd,
	}
	b := &chplan.VectorSetOp{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.VectorSetUnless,
	}
	if a.Equal(b) {
		t.Errorf("different Op should not be Equal")
	}
}

func TestVectorSetOp_Equal_Negative_Match(t *testing.T) {
	t.Parallel()
	a := &chplan.VectorSetOp{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op:    chplan.VectorSetOr,
		Match: chplan.VectorMatch{Labels: []string{"job"}, On: true},
	}
	b := &chplan.VectorSetOp{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op:    chplan.VectorSetOr,
		Match: chplan.VectorMatch{Labels: []string{"instance"}, On: true},
	}
	if a.Equal(b) {
		t.Errorf("different Match should not be Equal")
	}
}

// TestVectorSetOp_Equal_Negative_StepAligned pins that step alignment
// participates in structural equality. It selects the match key —
// signature alone in instant mode, (signature, timestamp) in range mode
// — so two otherwise-identical set ops that disagree on it emit
// different SQL and must never compare Equal.
func TestVectorSetOp_Equal_Negative_StepAligned(t *testing.T) {
	t.Parallel()
	a := &chplan.VectorSetOp{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.VectorSetOr, StepAligned: true,
	}
	b := &chplan.VectorSetOp{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.VectorSetOr, StepAligned: false,
	}
	if a.Equal(b) {
		t.Errorf("different StepAligned should not be Equal")
	}
}

func TestVectorSetOp_Equal_Negative_ValueColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.VectorSetOp{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.VectorSetAnd, ValueColumn: "Value",
	}
	b := &chplan.VectorSetOp{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.VectorSetAnd, ValueColumn: "V",
	}
	if a.Equal(b) {
		t.Errorf("different ValueColumn should not be Equal")
	}
}

func TestVectorSetOp_Equal_Negative_Right(t *testing.T) {
	t.Parallel()
	a := &chplan.VectorSetOp{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "a"},
		Op: chplan.VectorSetAnd,
	}
	b := &chplan.VectorSetOp{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "b"},
		Op: chplan.VectorSetAnd,
	}
	if a.Equal(b) {
		t.Errorf("different Right child should not be Equal")
	}
}

func TestHistogramQuantile_Equal_Positive(t *testing.T) {
	t.Parallel()
	build := func() *chplan.HistogramQuantile {
		return &chplan.HistogramQuantile{
			Input:                &chplan.Scan{Table: "otel_metrics_histogram"},
			Phi:                  0.95,
			BucketCountsColumn:   "BucketCounts",
			ExplicitBoundsColumn: "ExplicitBounds",
			GroupBy:              []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}},
			GroupByAliases:       []string{"attrs"},
			MetricNameColumn:     "MetricName",
			AttributesColumn:     "Attributes",
			TimestampColumn:      "TimeUnix",
		}
	}
	if !build().Equal(build()) {
		t.Fatalf("identical HistogramQuantile trees should be Equal")
	}
}

func TestHistogramQuantile_Equal_Negative_Phi(t *testing.T) {
	t.Parallel()
	a := &chplan.HistogramQuantile{Input: &chplan.Scan{Table: "t"}, Phi: 0.5}
	b := &chplan.HistogramQuantile{Input: &chplan.Scan{Table: "t"}, Phi: 0.95}
	if a.Equal(b) {
		t.Errorf("different Phi should not be Equal")
	}
}

func TestHistogramQuantile_Equal_Negative_BucketCountsColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.HistogramQuantile{Input: &chplan.Scan{Table: "t"}, BucketCountsColumn: "Buckets"}
	b := &chplan.HistogramQuantile{Input: &chplan.Scan{Table: "t"}, BucketCountsColumn: "BC"}
	if a.Equal(b) {
		t.Errorf("different BucketCountsColumn should not be Equal")
	}
}

func TestHistogramQuantile_Equal_Negative_GroupByAliases(t *testing.T) {
	t.Parallel()
	a := &chplan.HistogramQuantile{
		Input:          &chplan.Scan{Table: "t"},
		GroupBy:        []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}},
		GroupByAliases: []string{"a"},
	}
	b := &chplan.HistogramQuantile{
		Input:          &chplan.Scan{Table: "t"},
		GroupBy:        []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}},
		GroupByAliases: []string{"b"},
	}
	if a.Equal(b) {
		t.Errorf("different GroupByAliases should not be Equal")
	}
}

func TestHistogramQuantile_Equal_NilInput(t *testing.T) {
	t.Parallel()
	a := &chplan.HistogramQuantile{Phi: 0.5}
	b := &chplan.HistogramQuantile{Phi: 0.5}
	if !a.Equal(b) {
		t.Errorf("nil Input on both sides should be Equal")
	}
	c := &chplan.HistogramQuantile{Input: &chplan.Scan{Table: "t"}, Phi: 0.5}
	if a.Equal(c) {
		t.Errorf("nil vs non-nil Input should not be Equal")
	}
}

func TestHistogramQuantileNative_Equal_Positive(t *testing.T) {
	t.Parallel()
	build := func() *chplan.HistogramQuantileNative {
		return &chplan.HistogramQuantileNative{
			Input:                      &chplan.Scan{Table: "otel_metrics_exponential_histogram"},
			Phi:                        0.99,
			ScaleColumn:                "Scale",
			ZeroCountColumn:            "ZeroCount",
			ZeroThresholdColumn:        "ZeroThreshold",
			PositiveOffsetColumn:       "PositiveOffset",
			PositiveBucketCountsColumn: "PositiveBucketCounts",
			NegativeOffsetColumn:       "NegativeOffset",
			NegativeBucketCountsColumn: "NegativeBucketCounts",
			GroupBy:                    []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}},
			GroupByAliases:             []string{"attrs"},
			MetricNameColumn:           "MetricName",
			AttributesColumn:           "Attributes",
			TimestampColumn:            "TimeUnix",
		}
	}
	if !build().Equal(build()) {
		t.Fatalf("identical HistogramQuantileNative trees should be Equal")
	}
}

func TestHistogramQuantileNative_Equal_Negative_ScaleColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.HistogramQuantileNative{Input: &chplan.Scan{Table: "t"}, ScaleColumn: "Scale"}
	b := &chplan.HistogramQuantileNative{Input: &chplan.Scan{Table: "t"}, ScaleColumn: "Other"}
	if a.Equal(b) {
		t.Errorf("different ScaleColumn should not be Equal")
	}
}

func TestHistogramQuantileNative_Equal_Negative_Phi(t *testing.T) {
	t.Parallel()
	a := &chplan.HistogramQuantileNative{Input: &chplan.Scan{Table: "t"}, Phi: 0.5}
	b := &chplan.HistogramQuantileNative{Input: &chplan.Scan{Table: "t"}, Phi: 0.99}
	if a.Equal(b) {
		t.Errorf("different Phi should not be Equal")
	}
}

func TestHistogramQuantileNative_Equal_Negative_NegativeOffsetColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.HistogramQuantileNative{
		Input: &chplan.Scan{Table: "t"}, NegativeOffsetColumn: "A",
	}
	b := &chplan.HistogramQuantileNative{
		Input: &chplan.Scan{Table: "t"}, NegativeOffsetColumn: "B",
	}
	if a.Equal(b) {
		t.Errorf("different NegativeOffsetColumn should not be Equal")
	}
}

func TestMetricsHistogramOverTime_Equal_Positive(t *testing.T) {
	t.Parallel()
	build := func() *chplan.MetricsHistogramOverTime {
		return &chplan.MetricsHistogramOverTime{
			Attr:           &chplan.ColumnRef{Name: "Duration"},
			IsDuration:     true,
			GroupBy:        []chplan.Expr{&chplan.ColumnRef{Name: "ServiceName"}},
			GroupByAliases: []string{"service"},
			BucketAlias:    "__bucket",
			ValueAlias:     "Value",
			Inner:          &chplan.Scan{Table: "otel_traces"},
		}
	}
	if !build().Equal(build()) {
		t.Fatalf("identical MetricsHistogramOverTime trees should be Equal")
	}
}

func TestMetricsHistogramOverTime_Equal_Negative_IsDuration(t *testing.T) {
	t.Parallel()
	a := &chplan.MetricsHistogramOverTime{
		Attr:  &chplan.ColumnRef{Name: "Duration"},
		Inner: &chplan.Scan{Table: "t"}, IsDuration: false,
	}
	b := &chplan.MetricsHistogramOverTime{
		Attr:  &chplan.ColumnRef{Name: "Duration"},
		Inner: &chplan.Scan{Table: "t"}, IsDuration: true,
	}
	if a.Equal(b) {
		t.Errorf("different IsDuration should not be Equal")
	}
}

func TestMetricsHistogramOverTime_Equal_Negative_Attr(t *testing.T) {
	t.Parallel()
	a := &chplan.MetricsHistogramOverTime{
		Attr:  &chplan.ColumnRef{Name: "X"},
		Inner: &chplan.Scan{Table: "t"},
	}
	b := &chplan.MetricsHistogramOverTime{
		Attr:  &chplan.ColumnRef{Name: "Y"},
		Inner: &chplan.Scan{Table: "t"},
	}
	if a.Equal(b) {
		t.Errorf("different Attr should not be Equal")
	}
}

func TestMetricsHistogramOverTime_Equal_Negative_AttrNilPresence(t *testing.T) {
	t.Parallel()
	a := &chplan.MetricsHistogramOverTime{
		Attr:  &chplan.ColumnRef{Name: "X"},
		Inner: &chplan.Scan{Table: "t"},
	}
	b := &chplan.MetricsHistogramOverTime{Inner: &chplan.Scan{Table: "t"}}
	if a.Equal(b) || b.Equal(a) {
		t.Errorf("Attr nil presence should differentiate Equal in both directions")
	}
}

func TestMetricsHistogramOverTime_Equal_Negative_BucketAlias(t *testing.T) {
	t.Parallel()
	a := &chplan.MetricsHistogramOverTime{Inner: &chplan.Scan{Table: "t"}, BucketAlias: "__bucket"}
	b := &chplan.MetricsHistogramOverTime{Inner: &chplan.Scan{Table: "t"}, BucketAlias: "bucket"}
	if a.Equal(b) {
		t.Errorf("different BucketAlias should not be Equal")
	}
}

func TestMetricsHistogramOverTime_Equal_Negative_InnerNilPresence(t *testing.T) {
	t.Parallel()
	a := &chplan.MetricsHistogramOverTime{}
	b := &chplan.MetricsHistogramOverTime{Inner: &chplan.Scan{Table: "t"}}
	if a.Equal(b) || b.Equal(a) {
		t.Errorf("Inner nil presence should differentiate Equal in both directions")
	}
}

func TestMetricsHistogramOverTime_Equal_Negative_GroupByDisplayNames(t *testing.T) {
	t.Parallel()
	// Same SQL alias on both sides, but only one side carries the
	// Tempo-canonical display name. Equal must split them apart so the
	// IR comparator (used by optimizer-rule rewrite tests + Walk
	// invariants) catches a regression that drops the display-name
	// slot.
	a := &chplan.MetricsHistogramOverTime{
		GroupBy:        []chplan.Expr{&chplan.ColumnRef{Name: "X"}},
		GroupByAliases: []string{"service.name"},
		Inner:          &chplan.Scan{Table: "t"},
	}
	b := &chplan.MetricsHistogramOverTime{
		GroupBy:             []chplan.Expr{&chplan.ColumnRef{Name: "X"}},
		GroupByAliases:      []string{"service.name"},
		GroupByDisplayNames: []string{"resource.service.name"},
		Inner:               &chplan.Scan{Table: "t"},
	}
	if a.Equal(b) || b.Equal(a) {
		t.Errorf("display-name presence should differentiate Equal in both directions")
	}
	// Same alias, different display prefixes.
	c := *b
	c.GroupByDisplayNames = []string{"span.service.name"}
	if b.Equal(&c) {
		t.Errorf("different GroupByDisplayNames should not be Equal")
	}
}

// -----------------------------------------------------------------------
// Expr Equal tests — coverage parallel to node_negatives_test.go,
// focused on positive cases the existing file does not exercise.
// -----------------------------------------------------------------------

func TestColumnRef_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := &chplan.ColumnRef{Name: "X", Qualifier: "L"}
	b := &chplan.ColumnRef{Name: "X", Qualifier: "L"}
	if !a.Equal(b) {
		t.Fatalf("identical ColumnRef should be Equal")
	}
}

func TestLitString_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := &chplan.LitString{V: "hello"}
	b := &chplan.LitString{V: "hello"}
	if !a.Equal(b) {
		t.Fatalf("identical LitString should be Equal")
	}
}

func TestLitInt_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := &chplan.LitInt{V: 42}
	b := &chplan.LitInt{V: 42}
	if !a.Equal(b) {
		t.Fatalf("identical LitInt should be Equal")
	}
}

func TestLitFloat_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := &chplan.LitFloat{V: 3.14}
	b := &chplan.LitFloat{V: 3.14}
	if !a.Equal(b) {
		t.Fatalf("identical LitFloat should be Equal")
	}
}

func TestLitFloat_Equal_NaN(t *testing.T) {
	t.Parallel()
	a := &chplan.LitFloat{V: math.NaN()}
	b := &chplan.LitFloat{V: math.NaN()}
	if !a.Equal(b) {
		t.Errorf("NaN == NaN must be Equal (Equal contract handles NaN specially)")
	}
	c := &chplan.LitFloat{V: 0.0}
	if a.Equal(c) {
		t.Errorf("NaN must not equal 0.0")
	}
}

func TestLitBool_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := &chplan.LitBool{V: true}
	b := &chplan.LitBool{V: true}
	if !a.Equal(b) {
		t.Fatalf("identical LitBool should be Equal")
	}
}

func TestBinary_Equal_Positive(t *testing.T) {
	t.Parallel()
	build := func() *chplan.Binary {
		return &chplan.Binary{
			Op:    chplan.OpEq,
			Left:  &chplan.ColumnRef{Name: "X"},
			Right: &chplan.LitInt{V: 1},
		}
	}
	if !build().Equal(build()) {
		t.Fatalf("identical Binary should be Equal")
	}
}

func TestFuncCall_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := &chplan.FuncCall{Fn: chplan.FnRound, Args: []chplan.Expr{&chplan.LitFloat{V: 1.5}}}
	b := &chplan.FuncCall{Fn: chplan.FnRound, Args: []chplan.Expr{&chplan.LitFloat{V: 1.5}}}
	if !a.Equal(b) {
		t.Fatalf("identical FuncCall should be Equal")
	}
}

func TestFieldAccess_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := &chplan.FieldAccess{Source: &chplan.ColumnRef{Name: "SpanAttributes"}, Path: "http.method"}
	b := &chplan.FieldAccess{Source: &chplan.ColumnRef{Name: "SpanAttributes"}, Path: "http.method"}
	if !a.Equal(b) {
		t.Fatalf("identical FieldAccess should be Equal")
	}
}

func TestMapAccess_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := &chplan.MapAccess{
		Map: &chplan.ColumnRef{Name: "Attributes"},
		Key: &chplan.LitString{V: "k"},
	}
	b := &chplan.MapAccess{
		Map: &chplan.ColumnRef{Name: "Attributes"},
		Key: &chplan.LitString{V: "k"},
	}
	if !a.Equal(b) {
		t.Fatalf("identical MapAccess should be Equal")
	}
}

func TestMapAccess_Equal_Negative_Map(t *testing.T) {
	t.Parallel()
	a := &chplan.MapAccess{
		Map: &chplan.ColumnRef{Name: "Attributes"},
		Key: &chplan.LitString{V: "k"},
	}
	b := &chplan.MapAccess{
		Map: &chplan.ColumnRef{Name: "Other"},
		Key: &chplan.LitString{V: "k"},
	}
	if a.Equal(b) {
		t.Errorf("different Map should not be Equal")
	}
}

func TestMapWithoutKeys_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := &chplan.MapWithoutKeys{
		Map:  &chplan.ColumnRef{Name: "Attributes"},
		Keys: []string{"instance", "pod"},
	}
	b := &chplan.MapWithoutKeys{
		Map:  &chplan.ColumnRef{Name: "Attributes"},
		Keys: []string{"instance", "pod"},
	}
	if !a.Equal(b) {
		t.Fatalf("identical MapWithoutKeys should be Equal")
	}
}

func TestMapWithoutKeys_Equal_Negative_Map(t *testing.T) {
	t.Parallel()
	a := &chplan.MapWithoutKeys{
		Map:  &chplan.ColumnRef{Name: "Attributes"},
		Keys: []string{"k"},
	}
	b := &chplan.MapWithoutKeys{
		Map:  &chplan.ColumnRef{Name: "Other"},
		Keys: []string{"k"},
	}
	if a.Equal(b) {
		t.Errorf("different Map should not be Equal")
	}
}

func TestMapWithoutKeys_Equal_Negative_KeysLen(t *testing.T) {
	t.Parallel()
	a := &chplan.MapWithoutKeys{
		Map:  &chplan.ColumnRef{Name: "Attributes"},
		Keys: []string{"k"},
	}
	b := &chplan.MapWithoutKeys{
		Map:  &chplan.ColumnRef{Name: "Attributes"},
		Keys: []string{"k", "x"},
	}
	if a.Equal(b) {
		t.Errorf("different Keys length should not be Equal")
	}
}

func TestLineContent_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := &chplan.LineContent{
		Source:  &chplan.ColumnRef{Name: "Body"},
		Pattern: "ERROR",
		IsRegex: false,
		Negated: false,
	}
	b := &chplan.LineContent{
		Source:  &chplan.ColumnRef{Name: "Body"},
		Pattern: "ERROR",
		IsRegex: false,
		Negated: false,
	}
	if !a.Equal(b) {
		t.Fatalf("identical LineContent should be Equal")
	}
}

func TestLineContent_Equal_Negative_Source(t *testing.T) {
	t.Parallel()
	a := &chplan.LineContent{Source: &chplan.ColumnRef{Name: "Body"}, Pattern: "x"}
	b := &chplan.LineContent{Source: &chplan.ColumnRef{Name: "Message"}, Pattern: "x"}
	if a.Equal(b) {
		t.Errorf("different Source should not be Equal")
	}
}

func TestNestedArrayExists_Equal_Positive(t *testing.T) {
	t.Parallel()
	build := func() *chplan.NestedArrayExists {
		return &chplan.NestedArrayExists{
			Column:   "Events",
			SubField: "Attributes",
			Key:      "exception.type",
			Op:       chplan.OpEq,
			Value:    &chplan.LitString{V: "panic"},
		}
	}
	if !build().Equal(build()) {
		t.Fatalf("identical NestedArrayExists should be Equal")
	}
}

func TestNestedArrayExists_Equal_Negative_Column(t *testing.T) {
	t.Parallel()
	a := &chplan.NestedArrayExists{
		Column: "Events", SubField: "Attributes", Key: "k",
		Op: chplan.OpEq, Value: &chplan.LitString{V: "v"},
	}
	b := &chplan.NestedArrayExists{
		Column: "Links", SubField: "Attributes", Key: "k",
		Op: chplan.OpEq, Value: &chplan.LitString{V: "v"},
	}
	if a.Equal(b) {
		t.Errorf("different Column should not be Equal")
	}
}

func TestNestedArrayExists_Equal_Negative_Op(t *testing.T) {
	t.Parallel()
	a := &chplan.NestedArrayExists{
		Column: "Events", SubField: "Attributes", Key: "k",
		Op: chplan.OpEq, Value: &chplan.LitString{V: "v"},
	}
	b := &chplan.NestedArrayExists{
		Column: "Events", SubField: "Attributes", Key: "k",
		Op: chplan.OpNe, Value: &chplan.LitString{V: "v"},
	}
	if a.Equal(b) {
		t.Errorf("different Op should not be Equal")
	}
}

func TestNestedArrayExists_Equal_Negative_SubField(t *testing.T) {
	t.Parallel()
	a := &chplan.NestedArrayExists{
		Column: "Events", SubField: "Attributes", Key: "k",
		Op: chplan.OpEq, Value: &chplan.LitString{V: "v"},
	}
	b := &chplan.NestedArrayExists{
		Column: "Events", SubField: "Name", Key: "k",
		Op: chplan.OpEq, Value: &chplan.LitString{V: "v"},
	}
	if a.Equal(b) {
		t.Errorf("different SubField should not be Equal")
	}
}

func TestNestedArrayExists_Equal_Negative_Presence(t *testing.T) {
	t.Parallel()
	a := &chplan.NestedArrayExists{
		Column: "Events", SubField: "Attributes", Key: "k",
		Presence: chplan.PresenceHasKey,
	}
	b := &chplan.NestedArrayExists{
		Column: "Events", SubField: "Attributes", Key: "k",
		Presence: chplan.PresenceLacksKey,
	}
	if a.Equal(b) {
		t.Errorf("different Presence should not be Equal")
	}
}

func TestNestedArrayExists_Equal_Negative_Value(t *testing.T) {
	t.Parallel()
	a := &chplan.NestedArrayExists{
		Column: "Events", SubField: "Attributes", Key: "k",
		Op: chplan.OpEq, Value: &chplan.LitString{V: "a"},
	}
	b := &chplan.NestedArrayExists{
		Column: "Events", SubField: "Attributes", Key: "k",
		Op: chplan.OpEq, Value: &chplan.LitString{V: "b"},
	}
	if a.Equal(b) {
		t.Errorf("different Value should not be Equal")
	}
}

func TestNestedArrayExists_Equal_NilValue(t *testing.T) {
	t.Parallel()
	a := &chplan.NestedArrayExists{
		Column: "Events", SubField: "Attributes", Key: "k", Op: chplan.OpEq,
	}
	b := &chplan.NestedArrayExists{
		Column: "Events", SubField: "Attributes", Key: "k", Op: chplan.OpEq,
	}
	if !a.Equal(b) {
		t.Errorf("two NestedArrayExists with nil Value should be Equal")
	}
	c := &chplan.NestedArrayExists{
		Column: "Events", SubField: "Attributes", Key: "k", Op: chplan.OpEq,
		Value: &chplan.LitString{V: "x"},
	}
	if a.Equal(c) {
		t.Errorf("nil Value vs non-nil Value should not be Equal")
	}
}

func TestColumnRef_Equal_Empty(t *testing.T) {
	t.Parallel()
	a := &chplan.ColumnRef{}
	b := &chplan.ColumnRef{}
	if !a.Equal(b) {
		t.Errorf("zero-value ColumnRefs should be Equal")
	}
}

// -----------------------------------------------------------------------
// Cross-cutting positive cases: nested expressions inside Filter / Project /
// Aggregate must compare Equal end-to-end. These guard against an Equal()
// short-circuit that compares the top-level fields and forgets to recurse.
// -----------------------------------------------------------------------

func TestFilter_Equal_Positive_DeepNesting(t *testing.T) {
	t.Parallel()
	build := func() *chplan.Filter {
		return &chplan.Filter{
			Input: &chplan.Project{
				Input: &chplan.Scan{Table: "t"},
				Projections: []chplan.Projection{
					{Expr: &chplan.ColumnRef{Name: "A"}},
					{Expr: &chplan.ColumnRef{Name: "B"}},
				},
			},
			Predicate: &chplan.Binary{
				Op:   chplan.OpAnd,
				Left: &chplan.Binary{Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: "X"}, Right: &chplan.LitString{V: "v"}},
				Right: &chplan.Binary{
					Op:    chplan.OpGt,
					Left:  &chplan.ColumnRef{Name: "Y"},
					Right: &chplan.LitInt{V: 100},
				},
			},
		}
	}
	if !build().Equal(build()) {
		t.Errorf("deeply nested identical Filter trees should be Equal")
	}
}

func TestAggregate_Equal_Positive_WithParameterisedAggFunc(t *testing.T) {
	t.Parallel()
	build := func() *chplan.Aggregate {
		return &chplan.Aggregate{
			Input: &chplan.Scan{Table: "t"},
			AggFuncs: []chplan.AggFunc{
				{
					Fn:     chplan.FnQuantile,
					Params: []chplan.Expr{&chplan.LitFloat{V: 0.95}},
					Args:   []chplan.Expr{&chplan.ColumnRef{Name: "Value"}},
					Alias:  "Value",
				},
			},
		}
	}
	if !build().Equal(build()) {
		t.Errorf("identical parameterised AggFunc inside Aggregate should be Equal")
	}
}

// -----------------------------------------------------------------------
// Mutation-coverage tests — these pin field-by-field branches of the
// chained `||` and `==`-nil checks in Equal so gremlins INVERT_LOGICAL /
// CONDITIONALS_NEGATION mutants on a single operand cannot survive.
//
// The shape: each chained `if A != ... || B != ... || ...` block needs
// at least one negative case per inner operand. Without per-operand
// coverage, a mutant flipping `||` to `&&` (or negating one operand)
// stays alive whenever a coarser test still observes inequality via a
// neighbouring operand.
// -----------------------------------------------------------------------

func TestAbsentOverTime_Equal_Negative_End(t *testing.T) {
	t.Parallel()
	mk := func(end time.Time) *chplan.AbsentOverTime {
		return &chplan.AbsentOverTime{
			Input: &chplan.Scan{Table: "t"},
			Start: time.Unix(0, 0).UTC(),
			End:   end,
		}
	}
	a := mk(time.Unix(100, 0).UTC())
	b := mk(time.Unix(200, 0).UTC())
	if a.Equal(b) {
		t.Errorf("different End should not be Equal")
	}
}

func TestAbsentOverTime_Equal_Negative_TimestampColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.AbsentOverTime{Input: &chplan.Scan{Table: "t"}, TimestampColumn: "TimeUnix"}
	b := &chplan.AbsentOverTime{Input: &chplan.Scan{Table: "t"}, TimestampColumn: "Timestamp"}
	if a.Equal(b) {
		t.Errorf("different TimestampColumn should not be Equal")
	}
}

func TestAbsentOverTime_Equal_Negative_ValueColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.AbsentOverTime{Input: &chplan.Scan{Table: "t"}, ValueColumn: "Value"}
	b := &chplan.AbsentOverTime{Input: &chplan.Scan{Table: "t"}, ValueColumn: "V"}
	if a.Equal(b) {
		t.Errorf("different ValueColumn should not be Equal")
	}
}

func TestAbsentOverTime_Equal_Negative_MetricNameColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.AbsentOverTime{Input: &chplan.Scan{Table: "t"}, MetricNameColumn: "MetricName"}
	b := &chplan.AbsentOverTime{Input: &chplan.Scan{Table: "t"}, MetricNameColumn: "Name"}
	if a.Equal(b) {
		t.Errorf("different MetricNameColumn should not be Equal")
	}
}

func TestAbsentOverTime_Equal_Negative_AttributesColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.AbsentOverTime{Input: &chplan.Scan{Table: "t"}, AttributesColumn: "Attributes"}
	b := &chplan.AbsentOverTime{Input: &chplan.Scan{Table: "t"}, AttributesColumn: "Attrs"}
	if a.Equal(b) {
		t.Errorf("different AttributesColumn should not be Equal")
	}
}

func TestVectorJoin_Equal_Negative_MetricNameColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.VectorJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.OpAdd, MetricNameColumn: "MetricName",
	}
	b := &chplan.VectorJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.OpAdd, MetricNameColumn: "Name",
	}
	if a.Equal(b) {
		t.Errorf("different MetricNameColumn should not be Equal")
	}
}

func TestVectorJoin_Equal_Negative_AttributesColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.VectorJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.OpAdd, AttributesColumn: "Attributes",
	}
	b := &chplan.VectorJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.OpAdd, AttributesColumn: "Attrs",
	}
	if a.Equal(b) {
		t.Errorf("different AttributesColumn should not be Equal")
	}
}

func TestVectorJoin_Equal_Negative_TimestampColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.VectorJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.OpAdd, TimestampColumn: "TimeUnix",
	}
	b := &chplan.VectorJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.OpAdd, TimestampColumn: "Timestamp",
	}
	if a.Equal(b) {
		t.Errorf("different TimestampColumn should not be Equal")
	}
}

// TestVectorJoin_Equal_Negative_RightOnly exercises the `Left.Equal &&
// Right.Equal` tail: Left children match, Right children differ. A
// mutant flipping `&&` to `||` would falsely report Equal here because
// `Left.Equal(Left)` is true.
func TestVectorJoin_Equal_Negative_RightOnly(t *testing.T) {
	t.Parallel()
	a := &chplan.VectorJoin{
		Left: &chplan.Scan{Table: "shared"}, Right: &chplan.Scan{Table: "a"},
		Op: chplan.OpAdd,
	}
	b := &chplan.VectorJoin{
		Left: &chplan.Scan{Table: "shared"}, Right: &chplan.Scan{Table: "b"},
		Op: chplan.OpAdd,
	}
	if a.Equal(b) {
		t.Errorf("different Right child (Left equal) should not be Equal")
	}
}

func TestVectorJoin_Equal_Negative_LeftOnly(t *testing.T) {
	t.Parallel()
	a := &chplan.VectorJoin{
		Left: &chplan.Scan{Table: "a"}, Right: &chplan.Scan{Table: "shared"},
		Op: chplan.OpAdd,
	}
	b := &chplan.VectorJoin{
		Left: &chplan.Scan{Table: "b"}, Right: &chplan.Scan{Table: "shared"},
		Op: chplan.OpAdd,
	}
	if a.Equal(b) {
		t.Errorf("different Left child (Right equal) should not be Equal")
	}
}

func TestVectorSetOp_Equal_Negative_MetricNameColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.VectorSetOp{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.VectorSetAnd, MetricNameColumn: "MetricName",
	}
	b := &chplan.VectorSetOp{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.VectorSetAnd, MetricNameColumn: "Name",
	}
	if a.Equal(b) {
		t.Errorf("different MetricNameColumn should not be Equal")
	}
}

func TestVectorSetOp_Equal_Negative_AttributesColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.VectorSetOp{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.VectorSetAnd, AttributesColumn: "Attributes",
	}
	b := &chplan.VectorSetOp{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.VectorSetAnd, AttributesColumn: "Attrs",
	}
	if a.Equal(b) {
		t.Errorf("different AttributesColumn should not be Equal")
	}
}

func TestVectorSetOp_Equal_Negative_TimestampColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.VectorSetOp{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.VectorSetAnd, TimestampColumn: "TimeUnix",
	}
	b := &chplan.VectorSetOp{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.VectorSetAnd, TimestampColumn: "Timestamp",
	}
	if a.Equal(b) {
		t.Errorf("different TimestampColumn should not be Equal")
	}
}

func TestStructuralJoin_Equal_Negative_SpanIDColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.StructuralJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.StructuralChild, TraceIDColumn: "TraceId", SpanIDColumn: "SpanId",
	}
	b := &chplan.StructuralJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op: chplan.StructuralChild, TraceIDColumn: "TraceId", SpanIDColumn: "Span_Id",
	}
	if a.Equal(b) {
		t.Errorf("different SpanIDColumn should not be Equal")
	}
}

// TestStructuralJoin_Equal_Negative_RightOnly exercises the
// structural_join.go:`return j.Left.Equal(o.Left) && j.Right.Equal(o.Right)`
// tail. Left children match, Right children differ — a mutant flipping `&&`
// to `||` would falsely report Equal here.
func TestStructuralJoin_Equal_Negative_RightOnly(t *testing.T) {
	t.Parallel()
	a := &chplan.StructuralJoin{
		Left: &chplan.Scan{Table: "shared"}, Right: &chplan.Scan{Table: "a"},
		Op: chplan.StructuralChild,
	}
	b := &chplan.StructuralJoin{
		Left: &chplan.Scan{Table: "shared"}, Right: &chplan.Scan{Table: "b"},
		Op: chplan.StructuralChild,
	}
	if a.Equal(b) {
		t.Errorf("different Right child (Left equal) should not be Equal")
	}
}

func TestStructuralJoin_Equal_Negative_LeftOnly(t *testing.T) {
	t.Parallel()
	a := &chplan.StructuralJoin{
		Left: &chplan.Scan{Table: "a"}, Right: &chplan.Scan{Table: "shared"},
		Op: chplan.StructuralChild,
	}
	b := &chplan.StructuralJoin{
		Left: &chplan.Scan{Table: "b"}, Right: &chplan.Scan{Table: "shared"},
		Op: chplan.StructuralChild,
	}
	if a.Equal(b) {
		t.Errorf("different Left child (Right equal) should not be Equal")
	}
}

// TestStructuralJoin_Equal_Negative_ExtraProjectionColumns pins the
// element-wise compare of ExtraProjectionColumns in Equal. Mutants that
// drop the loop (or replace the index compare with a no-op) get caught
// here. Two trees that differ only in their extra-projection column
// lists must not compare Equal.
func TestStructuralJoin_Equal_Negative_ExtraProjectionColumns(t *testing.T) {
	t.Parallel()
	a := &chplan.StructuralJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op:                     chplan.StructuralChild,
		ExtraProjectionColumns: []string{"SpanName"},
	}
	b := &chplan.StructuralJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op:                     chplan.StructuralChild,
		ExtraProjectionColumns: []string{"Duration"},
	}
	if a.Equal(b) {
		t.Errorf("different ExtraProjectionColumns content should not be Equal")
	}
	c := &chplan.StructuralJoin{
		Left: &chplan.Scan{Table: "t"}, Right: &chplan.Scan{Table: "t"},
		Op:                     chplan.StructuralChild,
		ExtraProjectionColumns: []string{"SpanName", "Duration"},
	}
	if a.Equal(c) {
		t.Errorf("different ExtraProjectionColumns length should not be Equal")
	}
}

// TestTopK_Equal_SortExprNilAsymmetric pins the
// `t.SortExpr == nil || o.SortExpr == nil` branch. Original returns
// false via the inner `t.SortExpr != o.SortExpr` pointer compare; a
// mutant flipping `||` to `&&` falls into `t.SortExpr.Equal(o.SortExpr)`
// which dereferences the nil receiver.
func TestTopK_Equal_SortExprNilAsymmetric(t *testing.T) {
	t.Parallel()
	a := &chplan.TopK{Input: &chplan.Scan{Table: "t"}, K: 3}
	b := &chplan.TopK{
		Input:    &chplan.Scan{Table: "t"},
		K:        3,
		SortExpr: &chplan.ColumnRef{Name: "Value"},
	}
	if a.Equal(b) {
		t.Errorf("nil vs non-nil SortExpr should not be Equal")
	}
	if b.Equal(a) {
		t.Errorf("nil vs non-nil SortExpr should not be Equal (reverse)")
	}
}

func TestTopK_Equal_SortExprNilBoth(t *testing.T) {
	t.Parallel()
	a := &chplan.TopK{Input: &chplan.Scan{Table: "t"}, K: 3}
	b := &chplan.TopK{Input: &chplan.Scan{Table: "t"}, K: 3}
	if !a.Equal(b) {
		t.Errorf("both SortExpr nil with equal sibling fields should be Equal")
	}
}

// TestTopK_Equal_KExprNilAsymmetric pins
// topk.go:`if t.KExpr == nil || o.KExpr == nil {` and the per-operand `==`
// checks. All three positions on that guard are exercised:
//
//   - `||` flipped to `&&`: one side nil, other non-nil →
//     mutant falls into `t.KExpr.Equal(o.KExpr)` and dereferences nil.
//   - `t.KExpr == nil` negated: a-side nil, b-side nil →
//     original takes the `return false` (via inner pointer compare) /
//     fall-through; mutant flips the branch direction.
//   - `o.KExpr == nil` negated: mirror image.
func TestTopK_Equal_KExprNilAsymmetric(t *testing.T) {
	t.Parallel()
	a := &chplan.TopK{
		Input:    &chplan.Scan{Table: "t"},
		K:        3,
		SortExpr: &chplan.ColumnRef{Name: "Value"},
	}
	b := &chplan.TopK{
		Input:    &chplan.Scan{Table: "t"},
		K:        3,
		SortExpr: &chplan.ColumnRef{Name: "Value"},
		KExpr:    &chplan.Scan{Table: "k"},
	}
	if a.Equal(b) {
		t.Errorf("nil vs non-nil KExpr should not be Equal")
	}
	if b.Equal(a) {
		t.Errorf("nil vs non-nil KExpr should not be Equal (reverse)")
	}
}

func TestTopK_Equal_KExprNilBothEqualByValue(t *testing.T) {
	t.Parallel()
	// Both KExpr nil; everything else identical → must be Equal. A
	// CONDITIONALS_NEGATION mutant on `t.KExpr == nil` flips it to
	// `!= nil`; under that, the branch is bypassed and the code falls
	// through to `t.KExpr.Equal(o.KExpr)` which panics on nil receiver.
	a := &chplan.TopK{
		Input:    &chplan.Scan{Table: "t"},
		K:        3,
		SortExpr: &chplan.ColumnRef{Name: "Value"},
	}
	b := &chplan.TopK{
		Input:    &chplan.Scan{Table: "t"},
		K:        3,
		SortExpr: &chplan.ColumnRef{Name: "Value"},
	}
	if !a.Equal(b) {
		t.Errorf("both KExpr nil with equal sibling fields should be Equal")
	}
}

func TestTopK_Equal_KExprBothNonNil(t *testing.T) {
	t.Parallel()
	a := &chplan.TopK{
		Input:    &chplan.Scan{Table: "t"},
		K:        3,
		SortExpr: &chplan.ColumnRef{Name: "Value"},
		KExpr:    &chplan.Scan{Table: "k1"},
	}
	b := &chplan.TopK{
		Input:    &chplan.Scan{Table: "t"},
		K:        3,
		SortExpr: &chplan.ColumnRef{Name: "Value"},
		KExpr:    &chplan.Scan{Table: "k2"},
	}
	if a.Equal(b) {
		t.Errorf("different non-nil KExpr should not be Equal")
	}
}

// TestTopK_Equal_KExprStructurallyEqualDifferentInstances pins the
// `o.KExpr == nil` operand of
// topk.go:`if t.KExpr == nil || o.KExpr == nil {`. Original sees both non-nil,
// skips the outer block, and calls `t.KExpr.Equal(o.KExpr)` which
// performs a structural comparison and returns true. A
// CONDITIONALS_NEGATION mutant flipping `o.KExpr == nil` to
// `o.KExpr != nil` makes the outer condition true (because both are
// non-nil), enters the block, and pointer-compares `t.KExpr !=
// o.KExpr` — which is true for two distinct allocations of
// structurally-equal Scans, so the mutant returns false where the
// original returns true.
func TestTopK_Equal_KExprStructurallyEqualDifferentInstances(t *testing.T) {
	t.Parallel()
	a := &chplan.TopK{
		Input:    &chplan.Scan{Table: "t"},
		K:        3,
		SortExpr: &chplan.ColumnRef{Name: "Value"},
		KExpr:    &chplan.Scan{Table: "k"},
	}
	b := &chplan.TopK{
		Input:    &chplan.Scan{Table: "t"},
		K:        3,
		SortExpr: &chplan.ColumnRef{Name: "Value"},
		KExpr:    &chplan.Scan{Table: "k"}, // distinct allocation, same shape
	}
	if !a.Equal(b) {
		t.Errorf("structurally-equal KExpr (different instances) should be Equal")
	}
}

// TestHistogramQuantileNative_Equal_InputNilAsymmetric pins the
// `h.Input == nil || o.Input == nil` branch. Mutating `||` to `&&`
// makes the original-side dereference `h.Input.Equal(o.Input)` on a
// nil receiver when only one side has a nil Input.
func TestHistogramQuantileNative_Equal_InputNilAsymmetric(t *testing.T) {
	t.Parallel()
	a := &chplan.HistogramQuantileNative{Phi: 0.5}
	b := &chplan.HistogramQuantileNative{Phi: 0.5, Input: &chplan.Scan{Table: "t"}}
	if a.Equal(b) {
		t.Errorf("nil vs non-nil Input should not be Equal")
	}
	if b.Equal(a) {
		t.Errorf("nil vs non-nil Input should not be Equal (reverse)")
	}
}

func TestHistogramQuantileNative_Equal_InputNilBoth(t *testing.T) {
	t.Parallel()
	a := &chplan.HistogramQuantileNative{Phi: 0.5}
	b := &chplan.HistogramQuantileNative{Phi: 0.5}
	if !a.Equal(b) {
		t.Errorf("both Input nil with equal sibling fields should be Equal")
	}
}

// TestMetricsHistogramOverTime_Equal_InnerNilBoth pins the `return true`
// under metrics_histogram_over_time.go:`if m.Inner == nil {`. A
// CONDITIONALS_NEGATION mutant flips `==` to `!=`; with both Inner
// nil, the mutant skips the `return true` and falls through to
// `m.Inner.Equal(o.Inner)` which dereferences a nil receiver.
func TestMetricsHistogramOverTime_Equal_InnerNilBoth(t *testing.T) {
	t.Parallel()
	a := &chplan.MetricsHistogramOverTime{
		Attr:        &chplan.ColumnRef{Name: "Duration"},
		BucketAlias: "__bucket",
	}
	b := &chplan.MetricsHistogramOverTime{
		Attr:        &chplan.ColumnRef{Name: "Duration"},
		BucketAlias: "__bucket",
	}
	if !a.Equal(b) {
		t.Errorf("both Inner nil with equal sibling fields should be Equal")
	}
}

func TestUnionAll_Equal_Positive(t *testing.T) {
	t.Parallel()
	build := func() *chplan.UnionAll {
		return &chplan.UnionAll{
			Inputs: []chplan.Node{
				&chplan.Scan{Table: "otel_metrics_histogram"},
				&chplan.Scan{Table: "otel_metrics_sum"},
			},
		}
	}
	if !build().Equal(build()) {
		t.Fatalf("identical UnionAll trees should be Equal")
	}
}

func TestUnionAll_Equal_Negative_InputsLen(t *testing.T) {
	t.Parallel()
	a := &chplan.UnionAll{
		Inputs: []chplan.Node{
			&chplan.Scan{Table: "a"},
			&chplan.Scan{Table: "b"},
		},
	}
	b := &chplan.UnionAll{
		Inputs: []chplan.Node{&chplan.Scan{Table: "a"}},
	}
	if a.Equal(b) {
		t.Errorf("different Inputs length should not be Equal")
	}
}

func TestUnionAll_Equal_Negative_InputContent(t *testing.T) {
	t.Parallel()
	a := &chplan.UnionAll{
		Inputs: []chplan.Node{
			&chplan.Scan{Table: "x"},
			&chplan.Scan{Table: "y"},
		},
	}
	b := &chplan.UnionAll{
		Inputs: []chplan.Node{
			&chplan.Scan{Table: "x"},
			&chplan.Scan{Table: "z"},
		},
	}
	if a.Equal(b) {
		t.Errorf("differing per-arm subtree should not be Equal")
	}
}

func TestUnionAll_Equal_Negative_InputOrder(t *testing.T) {
	t.Parallel()
	a := &chplan.UnionAll{
		Inputs: []chplan.Node{
			&chplan.Scan{Table: "a"},
			&chplan.Scan{Table: "b"},
		},
	}
	b := &chplan.UnionAll{
		Inputs: []chplan.Node{
			&chplan.Scan{Table: "b"},
			&chplan.Scan{Table: "a"},
		},
	}
	// Equal is positional — the emitted SQL byte-stream is
	// order-sensitive even though UNION ALL is set-multiset
	// commutative, so the Equal contract reflects the emit order.
	if a.Equal(b) {
		t.Errorf("differing per-arm order should not be Equal under positional semantics")
	}
}

func TestUnionAll_Equal_Negative_OtherType(t *testing.T) {
	t.Parallel()
	u := &chplan.UnionAll{Inputs: []chplan.Node{&chplan.Scan{Table: "a"}}}
	other := &chplan.Scan{Table: "a"}
	if u.Equal(other) {
		t.Errorf("UnionAll.Equal must reject non-UnionAll node types")
	}
}

func TestUnionAll_Children_ReturnsCopy(t *testing.T) {
	t.Parallel()
	inner := &chplan.Scan{Table: "a"}
	u := &chplan.UnionAll{Inputs: []chplan.Node{inner, &chplan.Scan{Table: "b"}}}
	children := u.Children()
	if len(children) != 2 {
		t.Fatalf("Children() len = %d; want 2", len(children))
	}
	if children[0] != inner {
		t.Errorf("Children()[0] should preserve the underlying node identity")
	}
	// Mutating the returned slice must not bleed back into the
	// UnionAll's Inputs.
	children[0] = &chplan.Scan{Table: "tampered"}
	if u.Inputs[0] != inner {
		t.Errorf("Children() must return a copy, not the underlying slice")
	}
}

// -----------------------------------------------------------------------
// ScalarSubquery Equal tests (Expr embedding a plan subtree).
// -----------------------------------------------------------------------

func TestScalarSubquery_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := &chplan.ScalarSubquery{Input: &chplan.Scan{Table: "otel_metrics_gauge"}}
	b := &chplan.ScalarSubquery{Input: &chplan.Scan{Table: "otel_metrics_gauge"}}
	if !a.Equal(b) || !b.Equal(a) {
		t.Fatalf("identical ScalarSubquery values should be Equal (symmetric)")
	}
}

func TestScalarSubquery_Equal_Negative_Input(t *testing.T) {
	t.Parallel()
	a := &chplan.ScalarSubquery{Input: &chplan.Scan{Table: "otel_metrics_gauge"}}
	b := &chplan.ScalarSubquery{Input: &chplan.Scan{Table: "otel_metrics_sum"}}
	if a.Equal(b) {
		t.Errorf("different Input should not be Equal")
	}
}

func TestScalarSubquery_Equal_Negative_NilInput(t *testing.T) {
	t.Parallel()
	a := &chplan.ScalarSubquery{Input: &chplan.Scan{Table: "otel_metrics_gauge"}}
	b := &chplan.ScalarSubquery{}
	if a.Equal(b) || b.Equal(a) {
		t.Errorf("nil vs non-nil Input should not be Equal")
	}
}

func TestScalarSubquery_Equal_Negative_OtherType(t *testing.T) {
	t.Parallel()
	a := &chplan.ScalarSubquery{Input: &chplan.Scan{Table: "otel_metrics_gauge"}}
	if a.Equal(&chplan.LitFloat{V: 1}) {
		t.Errorf("ScalarSubquery should not equal a different Expr type")
	}
}

// -----------------------------------------------------------------------
// WindowExpr Equal tests (windowed-aggregate pre-pass Expr).
// -----------------------------------------------------------------------

func TestWindowExpr_Equal_Positive(t *testing.T) {
	t.Parallel()
	mk := func() *chplan.WindowExpr {
		return &chplan.WindowExpr{
			Fn:          chplan.FnMin,
			Args:        []chplan.Expr{&chplan.ColumnRef{Name: "Scale"}},
			PartitionBy: []chplan.Expr{&chplan.ColumnRef{Name: "route"}},
		}
	}
	if !mk().Equal(mk()) {
		t.Fatalf("identical WindowExpr should be Equal")
	}
}

func TestWindowExpr_Equal_Positive_EmptyPartitionBy(t *testing.T) {
	t.Parallel()
	mk := func() *chplan.WindowExpr {
		return &chplan.WindowExpr{Fn: chplan.FnMin, Args: []chplan.Expr{&chplan.ColumnRef{Name: "Scale"}}}
	}
	if !mk().Equal(mk()) {
		t.Fatalf("identical WindowExpr with empty PartitionBy should be Equal")
	}
}

func TestWindowExpr_Equal_Negative_Fn(t *testing.T) {
	t.Parallel()
	a := &chplan.WindowExpr{Fn: chplan.FnMin, Args: []chplan.Expr{&chplan.ColumnRef{Name: "Scale"}}}
	b := &chplan.WindowExpr{Fn: chplan.FnMax, Args: []chplan.Expr{&chplan.ColumnRef{Name: "Scale"}}}
	if a.Equal(b) {
		t.Errorf("different Fn should not be Equal")
	}
}

func TestWindowExpr_Equal_Negative_Args(t *testing.T) {
	t.Parallel()
	a := &chplan.WindowExpr{Fn: chplan.FnMin, Args: []chplan.Expr{&chplan.ColumnRef{Name: "Scale"}}}
	b := &chplan.WindowExpr{Fn: chplan.FnMin, Args: []chplan.Expr{&chplan.ColumnRef{Name: "Other"}}}
	if a.Equal(b) {
		t.Errorf("different Args should not be Equal")
	}
}

func TestWindowExpr_Equal_Negative_ArgsLength(t *testing.T) {
	t.Parallel()
	a := &chplan.WindowExpr{Fn: chplan.FnMin, Args: []chplan.Expr{&chplan.ColumnRef{Name: "Scale"}}}
	b := &chplan.WindowExpr{Fn: chplan.FnMin, Args: []chplan.Expr{&chplan.ColumnRef{Name: "Scale"}, &chplan.ColumnRef{Name: "Other"}}}
	if a.Equal(b) || b.Equal(a) {
		t.Errorf("different Args length should not be Equal")
	}
}

func TestWindowExpr_Equal_Negative_PartitionBy(t *testing.T) {
	t.Parallel()
	a := &chplan.WindowExpr{
		Fn:          chplan.FnMin,
		Args:        []chplan.Expr{&chplan.ColumnRef{Name: "Scale"}},
		PartitionBy: []chplan.Expr{&chplan.ColumnRef{Name: "route"}},
	}
	b := &chplan.WindowExpr{
		Fn:          chplan.FnMin,
		Args:        []chplan.Expr{&chplan.ColumnRef{Name: "Scale"}},
		PartitionBy: []chplan.Expr{&chplan.ColumnRef{Name: "other"}},
	}
	if a.Equal(b) {
		t.Errorf("different PartitionBy should not be Equal")
	}
}

func TestWindowExpr_Equal_Negative_PartitionByLength(t *testing.T) {
	t.Parallel()
	a := &chplan.WindowExpr{Fn: chplan.FnMin, Args: []chplan.Expr{&chplan.ColumnRef{Name: "Scale"}}}
	b := &chplan.WindowExpr{
		Fn:          chplan.FnMin,
		Args:        []chplan.Expr{&chplan.ColumnRef{Name: "Scale"}},
		PartitionBy: []chplan.Expr{&chplan.ColumnRef{Name: "route"}},
	}
	if a.Equal(b) || b.Equal(a) {
		t.Errorf("empty vs non-empty PartitionBy should not be Equal")
	}
}

func TestWindowExpr_Equal_Negative_OtherType(t *testing.T) {
	t.Parallel()
	a := &chplan.WindowExpr{Fn: chplan.FnMin, Args: []chplan.Expr{&chplan.ColumnRef{Name: "Scale"}}}
	if a.Equal(&chplan.LitFloat{V: 1}) {
		t.Errorf("WindowExpr should not equal a different Expr type")
	}
}

// -----------------------------------------------------------------------
// RangeWindow.ScalarExprs Equal coverage.
// -----------------------------------------------------------------------

func TestRangeWindow_Equal_Negative_ScalarExprs(t *testing.T) {
	t.Parallel()
	mk := func(v float64) *chplan.RangeWindow {
		return &chplan.RangeWindow{
			Input:       &chplan.Scan{Table: "otel_metrics_gauge"},
			Func:        "quantile_over_time",
			Range:       5 * time.Minute,
			ScalarExprs: []chplan.Expr{&chplan.LitFloat{V: v}},
		}
	}
	if !mk(0.5).Equal(mk(0.5)) {
		t.Fatalf("identical ScalarExprs should be Equal")
	}
	if mk(0.5).Equal(mk(0.9)) {
		t.Errorf("different ScalarExprs values should not be Equal")
	}
	withNone := &chplan.RangeWindow{
		Input: &chplan.Scan{Table: "otel_metrics_gauge"},
		Func:  "quantile_over_time",
		Range: 5 * time.Minute,
	}
	if mk(0.5).Equal(withNone) {
		t.Errorf("ScalarExprs vs none should not be Equal")
	}
}

func TestRangeWindow_Equal_Negative_PredictLinearPairsColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.RangeWindow{PredictLinearPairsColumn: "predict_pairs"}
	b := &chplan.RangeWindow{PredictLinearPairsColumn: "other_pairs"}
	if a.Equal(b) || b.Equal(a) {
		t.Error("different PredictLinearPairsColumn values should not be Equal")
	}
}

func TestRangeWindow_Equal_Negative_PredictLinearInterceptShift(t *testing.T) {
	t.Parallel()
	const shiftMillis, otherShiftMillis = 39500, 30000
	mk := func(shift chplan.Expr) *chplan.RangeWindow {
		return &chplan.RangeWindow{Input: &chplan.Scan{Table: "t"}, PredictLinearInterceptShift: shift}
	}
	a, b, none := mk(&chplan.LitInt{V: shiftMillis}), mk(&chplan.LitInt{V: otherShiftMillis}), mk(nil)
	if a.Equal(b) || b.Equal(a) {
		t.Error("different PredictLinearInterceptShift values should not be Equal")
	}
	if a.Equal(none) || none.Equal(a) {
		t.Error("a PredictLinearInterceptShift and none should not be Equal")
	}
	if !a.Equal(mk(&chplan.LitInt{V: shiftMillis})) {
		t.Error("equal PredictLinearInterceptShift values should be Equal")
	}
}

// -----------------------------------------------------------------------
// HistogramQuantile{,Native}.PhiExpr Equal coverage.
// -----------------------------------------------------------------------

func TestHistogramQuantile_Equal_Negative_PhiExpr(t *testing.T) {
	t.Parallel()
	mk := func(e chplan.Expr) *chplan.HistogramQuantile {
		return &chplan.HistogramQuantile{
			Input:                &chplan.Scan{Table: "otel_metrics_histogram"},
			PhiExpr:              e,
			BucketCountsColumn:   "BucketCounts",
			ExplicitBoundsColumn: "ExplicitBounds",
		}
	}
	if !mk(&chplan.LitFloat{V: 0.5}).Equal(mk(&chplan.LitFloat{V: 0.5})) {
		t.Fatalf("identical PhiExpr should be Equal")
	}
	if mk(&chplan.LitFloat{V: 0.5}).Equal(mk(&chplan.LitFloat{V: 0.9})) {
		t.Errorf("different PhiExpr should not be Equal")
	}
	if mk(&chplan.LitFloat{V: 0.5}).Equal(mk(nil)) || mk(nil).Equal(mk(&chplan.LitFloat{V: 0.5})) {
		t.Errorf("PhiExpr nil vs non-nil should not be Equal")
	}
}

func TestHistogramQuantileNative_Equal_Negative_PhiExpr(t *testing.T) {
	t.Parallel()
	mk := func(e chplan.Expr) *chplan.HistogramQuantileNative {
		return &chplan.HistogramQuantileNative{
			Input:                      &chplan.Scan{Table: "otel_metrics_exponential_histogram"},
			PhiExpr:                    e,
			ScaleColumn:                "Scale",
			ZeroCountColumn:            "ZeroCount",
			PositiveOffsetColumn:       "PositiveOffset",
			PositiveBucketCountsColumn: "PositiveBucketCounts",
			NegativeOffsetColumn:       "NegativeOffset",
			NegativeBucketCountsColumn: "NegativeBucketCounts",
		}
	}
	if !mk(&chplan.LitFloat{V: 0.5}).Equal(mk(&chplan.LitFloat{V: 0.5})) {
		t.Fatalf("identical PhiExpr should be Equal")
	}
	if mk(&chplan.LitFloat{V: 0.5}).Equal(mk(&chplan.LitFloat{V: 0.9})) {
		t.Errorf("different PhiExpr should not be Equal")
	}
	if mk(&chplan.LitFloat{V: 0.5}).Equal(mk(nil)) || mk(nil).Equal(mk(&chplan.LitFloat{V: 0.5})) {
		t.Errorf("PhiExpr nil vs non-nil should not be Equal")
	}
}

// -----------------------------------------------------------------------
// SearchTraceLimit Equal tests — one positive + one negative per
// load-bearing field. The comparator backs the IR-equality checks the
// optimizer-rule rewrite tests and Walk invariants rely on, so every
// field that changes the emitted top-N subquery must split Equal apart.
// -----------------------------------------------------------------------

func TestSearchTraceLimit_Equal_Positive(t *testing.T) {
	t.Parallel()
	build := func() *chplan.SearchTraceLimit {
		return &chplan.SearchTraceLimit{
			Input:      &chplan.Scan{Table: "otel_traces"},
			TraceLimit: 20,
		}
	}
	if !build().Equal(build()) {
		t.Fatalf("identical SearchTraceLimit trees should be Equal")
	}
	if !build().Equal(build()) {
		t.Fatalf("Equal must be symmetric")
	}
}

func TestSearchTraceLimit_Equal_Negative_TraceLimit(t *testing.T) {
	t.Parallel()
	a := &chplan.SearchTraceLimit{Input: &chplan.Scan{Table: "t"}, TraceLimit: 20}
	b := &chplan.SearchTraceLimit{Input: &chplan.Scan{Table: "t"}, TraceLimit: 200}
	if a.Equal(b) {
		t.Errorf("different TraceLimit should not be Equal")
	}
}

func TestSearchTraceLimit_Equal_Negative_Input(t *testing.T) {
	t.Parallel()
	a := &chplan.SearchTraceLimit{Input: &chplan.Scan{Table: "a"}, TraceLimit: 5}
	b := &chplan.SearchTraceLimit{Input: &chplan.Scan{Table: "b"}, TraceLimit: 5}
	if a.Equal(b) {
		t.Errorf("different Input should not be Equal")
	}
}

func TestSearchTraceLimit_Equal_Rank(t *testing.T) {
	t.Parallel()
	build := func(rank chplan.Node) *chplan.SearchTraceLimit {
		return &chplan.SearchTraceLimit{Input: &chplan.Scan{Table: "drain"}, Rank: rank, TraceLimit: 5}
	}
	if !build(&chplan.Scan{Table: "rank"}).Equal(build(&chplan.Scan{Table: "rank"})) {
		t.Errorf("identical Rank should be Equal")
	}
	for _, tc := range []struct {
		name string
		a, b chplan.Node
	}{
		{"Rank set vs unset", &chplan.Scan{Table: "rank"}, nil},
		{"Rank unset vs set", nil, &chplan.Scan{Table: "rank"}},
		{"different Rank", &chplan.Scan{Table: "rank"}, &chplan.Scan{Table: "other"}},
	} {
		if build(tc.a).Equal(build(tc.b)) {
			t.Errorf("%s should not be Equal", tc.name)
		}
	}
}

func TestSearchTraceLimit_Equal_Negative_OtherType(t *testing.T) {
	t.Parallel()
	a := &chplan.SearchTraceLimit{Input: &chplan.Scan{Table: "t"}, TraceLimit: 5}
	b := &chplan.Scan{Table: "t"}
	if a.Equal(b) {
		t.Errorf("SearchTraceLimit should not Equal a bare Scan")
	}
}

func TestHistogramProjection_Equal_Positive(t *testing.T) {
	t.Parallel()
	build := func() *chplan.HistogramProjection {
		return &chplan.HistogramProjection{
			Input:                      &chplan.Scan{Table: "otel_metrics_exponential_histogram"},
			CountColumn:                "Count",
			SumColumn:                  "Sum",
			ScaleColumn:                "Scale",
			ZeroCountColumn:            "ZeroCount",
			ZeroThresholdColumn:        "ZeroThreshold",
			PositiveOffsetColumn:       "PositiveOffset",
			PositiveBucketCountsColumn: "PositiveBucketCounts",
			NegativeOffsetColumn:       "NegativeOffset",
			NegativeBucketCountsColumn: "NegativeBucketCounts",
			GroupBy:                    []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}},
			GroupByAliases:             []string{"attrs"},
			MetricNameColumn:           "MetricName",
			AttributesColumn:           "Attributes",
			TimestampColumn:            "TimeUnix",
			ValueColumn:                "Value",
		}
	}
	if !build().Equal(build()) {
		t.Fatalf("identical HistogramProjection trees should be Equal")
	}
}

func TestHistogramProjection_Equal_Negative_CountColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.HistogramProjection{Input: &chplan.Scan{Table: "t"}, CountColumn: "Count"}
	b := &chplan.HistogramProjection{Input: &chplan.Scan{Table: "t"}, CountColumn: "Other"}
	if a.Equal(b) {
		t.Errorf("different CountColumn should not be Equal")
	}
}

func TestHistogramProjection_Equal_Negative_ValueColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.HistogramProjection{Input: &chplan.Scan{Table: "t"}, ValueColumn: "Value"}
	b := &chplan.HistogramProjection{Input: &chplan.Scan{Table: "t"}, ValueColumn: "Other"}
	if a.Equal(b) {
		t.Errorf("different ValueColumn should not be Equal")
	}
}

func TestHistogramProjection_Equal_Negative_NegativeBucketCountsColumn(t *testing.T) {
	t.Parallel()
	a := &chplan.HistogramProjection{
		Input: &chplan.Scan{Table: "t"}, NegativeBucketCountsColumn: "A",
	}
	b := &chplan.HistogramProjection{
		Input: &chplan.Scan{Table: "t"}, NegativeBucketCountsColumn: "B",
	}
	if a.Equal(b) {
		t.Errorf("different NegativeBucketCountsColumn should not be Equal")
	}
}

func TestHistogramProjection_Equal_Negative_OtherType(t *testing.T) {
	t.Parallel()
	a := &chplan.HistogramProjection{Input: &chplan.Scan{Table: "t"}, CountColumn: "Count"}
	b := &chplan.Scan{Table: "t"}
	if a.Equal(b) {
		t.Errorf("HistogramProjection should not Equal a bare Scan")
	}
}

// TestHistogramProjection_Equal_InputNilAsymmetric pins the
// `h.Input == nil || o.Input == nil` branch. Mutating `||` to `&&`
// makes the original-side dereference `h.Input.Equal(o.Input)` on a
// nil receiver when only one side has a nil Input.
func TestHistogramProjection_Equal_InputNilAsymmetric(t *testing.T) {
	t.Parallel()
	a := &chplan.HistogramProjection{CountColumn: "Count"}
	b := &chplan.HistogramProjection{CountColumn: "Count", Input: &chplan.Scan{Table: "t"}}
	if a.Equal(b) {
		t.Errorf("nil vs non-nil Input should not be Equal")
	}
	if b.Equal(a) {
		t.Errorf("nil vs non-nil Input should not be Equal (reverse)")
	}
}

func TestHistogramProjection_Equal_InputNilBoth(t *testing.T) {
	t.Parallel()
	a := &chplan.HistogramProjection{CountColumn: "Count"}
	b := &chplan.HistogramProjection{CountColumn: "Count"}
	if !a.Equal(b) {
		t.Errorf("both Input nil with equal sibling fields should be Equal")
	}
}

// -----------------------------------------------------------------------
// Lambda / BareIdent / Subscript / LabelJoin — the higher-order-function
// Expr kinds. This file's header claims exhaustive Equal coverage of the
// IR; these four kinds were added after it was written and were never
// enrolled, so their Equal methods reached cerberus issue #2991 with the
// nil-handling branches below entirely unexercised.
//
// Equal is what the optimizer's fixpoint driver uses to decide a rewrite
// changed nothing and it may stop. An Equal that reports two structurally
// different trees as equal therefore does not fail — it silently drops the
// rewrite, and the query is emitted from the pre-rewrite plan.
// -----------------------------------------------------------------------

func TestLambda_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := &chplan.Lambda{Params: []string{"k", "v"}, Body: &chplan.BareIdent{Name: "v"}}
	b := &chplan.Lambda{Params: []string{"k", "v"}, Body: &chplan.BareIdent{Name: "v"}}
	if !a.Equal(b) {
		t.Fatalf("identical Lambda trees should be Equal")
	}
	if !b.Equal(a) {
		t.Fatalf("Equal must be symmetric")
	}
}

func TestLambda_Equal_Negative(t *testing.T) {
	t.Parallel()
	base := func() *chplan.Lambda {
		return &chplan.Lambda{Params: []string{"k", "v"}, Body: &chplan.BareIdent{Name: "v"}}
	}
	cases := []struct {
		name  string
		other chplan.Expr
	}{
		{"different param count", &chplan.Lambda{Params: []string{"k"}, Body: &chplan.BareIdent{Name: "v"}}},
		{"different param name", &chplan.Lambda{Params: []string{"k", "w"}, Body: &chplan.BareIdent{Name: "v"}}},
		// Param ORDER is load-bearing: `(k, v) -> v` and `(v, k) -> v`
		// bind the lambda's argument to different columns.
		{"swapped param order", &chplan.Lambda{Params: []string{"v", "k"}, Body: &chplan.BareIdent{Name: "v"}}},
		{"different body", &chplan.Lambda{Params: []string{"k", "v"}, Body: &chplan.BareIdent{Name: "k"}}},
		{"other kind entirely", &chplan.BareIdent{Name: "v"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if base().Equal(tc.other) {
				t.Errorf("%s should not be Equal", tc.name)
			}
			if tc.other.Equal(base()) {
				t.Errorf("%s should not be Equal (reverse)", tc.name)
			}
		})
	}
}

// TestLambda_Equal_BodyNil pins the `l.Body == nil || o.Body == nil`
// branch. Mutating `||` to `&&` makes the one-sided case fall through to
// `l.Body.Equal(o.Body)` and dereference a nil Expr.
func TestLambda_Equal_BodyNil(t *testing.T) {
	t.Parallel()
	nilBody := &chplan.Lambda{Params: []string{"v"}}
	withBody := &chplan.Lambda{Params: []string{"v"}, Body: &chplan.BareIdent{Name: "v"}}
	if nilBody.Equal(withBody) {
		t.Errorf("nil vs non-nil Body should not be Equal")
	}
	if withBody.Equal(nilBody) {
		t.Errorf("nil vs non-nil Body should not be Equal (reverse)")
	}
	if !nilBody.Equal(&chplan.Lambda{Params: []string{"v"}}) {
		t.Errorf("both Body nil with equal Params should be Equal")
	}
}

func TestBareIdent_Equal(t *testing.T) {
	t.Parallel()
	a := &chplan.BareIdent{Name: "v"}
	if !a.Equal(&chplan.BareIdent{Name: "v"}) {
		t.Errorf("identical BareIdent should be Equal")
	}
	if a.Equal(&chplan.BareIdent{Name: "k"}) {
		t.Errorf("different Name should not be Equal")
	}
	// A BareIdent renders unquoted while a ColumnRef renders backticked, so
	// the two are different SQL even for the same spelling — that
	// distinction is the whole reason BareIdent exists (see its doc
	// comment), and Equal must not conflate them.
	if a.Equal(&chplan.ColumnRef{Name: "v"}) {
		t.Errorf("BareIdent should not Equal a ColumnRef with the same Name")
	}
}

func TestSubscript_Equal_Positive(t *testing.T) {
	t.Parallel()
	a := &chplan.Subscript{Container: &chplan.BareIdent{Name: "arr"}, Key: &chplan.BareIdent{Name: "i"}}
	b := &chplan.Subscript{Container: &chplan.BareIdent{Name: "arr"}, Key: &chplan.BareIdent{Name: "i"}}
	if !a.Equal(b) {
		t.Fatalf("identical Subscript trees should be Equal")
	}
	if !b.Equal(a) {
		t.Fatalf("Equal must be symmetric")
	}
}

func TestSubscript_Equal_Negative(t *testing.T) {
	t.Parallel()
	base := func() *chplan.Subscript {
		return &chplan.Subscript{Container: &chplan.BareIdent{Name: "arr"}, Key: &chplan.BareIdent{Name: "i"}}
	}
	cases := []struct {
		name  string
		other chplan.Expr
	}{
		{"different Container", &chplan.Subscript{Container: &chplan.BareIdent{Name: "other"}, Key: &chplan.BareIdent{Name: "i"}}},
		{"different Key", &chplan.Subscript{Container: &chplan.BareIdent{Name: "arr"}, Key: &chplan.BareIdent{Name: "j"}}},
		// Container and Key are both arbitrary Exprs, so a comparison that
		// checked the pair as an unordered set would call these equal —
		// `arr[i]` and `i[arr]` are not the same read.
		{"Container and Key swapped", &chplan.Subscript{Container: &chplan.BareIdent{Name: "i"}, Key: &chplan.BareIdent{Name: "arr"}}},
		{"other kind entirely", &chplan.BareIdent{Name: "arr"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if base().Equal(tc.other) {
				t.Errorf("%s should not be Equal", tc.name)
			}
			if tc.other.Equal(base()) {
				t.Errorf("%s should not be Equal (reverse)", tc.name)
			}
		})
	}
}

// TestSubscript_Equal_NilBranches pins both nil guards independently.
// Subscript carries TWO optional child Exprs, so each guard has its own
// one-sided-nil and both-nil case, and the Key guard is only reachable
// once the Container comparison has passed.
func TestSubscript_Equal_NilBranches(t *testing.T) {
	t.Parallel()
	container := &chplan.BareIdent{Name: "arr"}
	key := &chplan.BareIdent{Name: "i"}

	t.Run("one-sided nil Container", func(t *testing.T) {
		t.Parallel()
		a := &chplan.Subscript{Key: key}
		b := &chplan.Subscript{Container: container, Key: key}
		if a.Equal(b) || b.Equal(a) {
			t.Errorf("nil vs non-nil Container should not be Equal")
		}
	})
	t.Run("both Containers nil compares the Keys", func(t *testing.T) {
		t.Parallel()
		if !(&chplan.Subscript{Key: key}).Equal(&chplan.Subscript{Key: &chplan.BareIdent{Name: "i"}}) {
			t.Errorf("both Container nil with equal Keys should be Equal")
		}
		if (&chplan.Subscript{Key: key}).Equal(&chplan.Subscript{Key: &chplan.BareIdent{Name: "j"}}) {
			t.Errorf("both Container nil with DIFFERENT Keys should not be Equal — the nil guard must not short-circuit past the Key check")
		}
	})
	t.Run("one-sided nil Key", func(t *testing.T) {
		t.Parallel()
		a := &chplan.Subscript{Container: container}
		b := &chplan.Subscript{Container: container, Key: key}
		if a.Equal(b) || b.Equal(a) {
			t.Errorf("nil vs non-nil Key should not be Equal")
		}
	})
	t.Run("both Keys nil", func(t *testing.T) {
		t.Parallel()
		if !(&chplan.Subscript{Container: container}).Equal(&chplan.Subscript{Container: &chplan.BareIdent{Name: "arr"}}) {
			t.Errorf("both Key nil with equal Containers should be Equal")
		}
	})
}

func TestLabelJoin_Equal_Positive(t *testing.T) {
	t.Parallel()
	mk := func() *chplan.LabelJoin {
		return &chplan.LabelJoin{
			Map:       &chplan.ColumnRef{Name: "Attributes"},
			Dst:       "dst",
			Separator: "-",
			Srcs:      []string{"a", "b"},
		}
	}
	if !mk().Equal(mk()) {
		t.Fatalf("identical LabelJoin trees should be Equal")
	}
}

func TestLabelJoin_Equal_Negative(t *testing.T) {
	t.Parallel()
	base := func() *chplan.LabelJoin {
		return &chplan.LabelJoin{
			Map:       &chplan.ColumnRef{Name: "Attributes"},
			Dst:       "dst",
			Separator: "-",
			Srcs:      []string{"a", "b"},
		}
	}
	cases := []struct {
		name  string
		other chplan.Expr
	}{
		{"different Dst", &chplan.LabelJoin{Map: &chplan.ColumnRef{Name: "Attributes"}, Dst: "other", Separator: "-", Srcs: []string{"a", "b"}}},
		{"different Separator", &chplan.LabelJoin{Map: &chplan.ColumnRef{Name: "Attributes"}, Dst: "dst", Separator: "_", Srcs: []string{"a", "b"}}},
		{"different Srcs length", &chplan.LabelJoin{Map: &chplan.ColumnRef{Name: "Attributes"}, Dst: "dst", Separator: "-", Srcs: []string{"a"}}},
		{"different Srcs content", &chplan.LabelJoin{Map: &chplan.ColumnRef{Name: "Attributes"}, Dst: "dst", Separator: "-", Srcs: []string{"a", "c"}}},
		// label_join concatenates src values IN ORDER, so reordering Srcs
		// produces a different joined value for the same input series.
		{"reordered Srcs", &chplan.LabelJoin{Map: &chplan.ColumnRef{Name: "Attributes"}, Dst: "dst", Separator: "-", Srcs: []string{"b", "a"}}},
		{"different Map", &chplan.LabelJoin{Map: &chplan.ColumnRef{Name: "ResourceAttributes"}, Dst: "dst", Separator: "-", Srcs: []string{"a", "b"}}},
		{"other kind entirely", &chplan.ColumnRef{Name: "Attributes"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if base().Equal(tc.other) {
				t.Errorf("%s should not be Equal", tc.name)
			}
			if tc.other.Equal(base()) {
				t.Errorf("%s should not be Equal (reverse)", tc.name)
			}
		})
	}
}
