package chsql_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// kernelQuantile is a classic quantile over classicQuantileTestInput that the
// native kernel answers.
func kernelQuantile() *chplan.HistogramQuantile {
	return &chplan.HistogramQuantile{
		Input:                classicQuantileTestInput(),
		Phi:                  0.9,
		BucketCountsColumn:   "BucketCounts",
		ExplicitBoundsColumn: "ExplicitBounds",
		GroupBy:              []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}},
		GroupByAliases:       []string{"Attributes"},
		AttributesColumn:     "Attributes",
		NativeKernel:         "xCerbHistogramQuantile_test",
	}
}

func emitKernelPlan(t *testing.T, plan chplan.Node) string {
	t.Helper()
	sql, _, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	return sql
}

// kernelGuardSQL refuses a ladder of more than 2,000 rungs, and one that is
// neither empty nor one rung longer than its bounds.
const kernelGuardSQL = "throwIf(length(`BucketCounts`) > 2000 OR length(`BucketCounts`) != 0 AND length(`BucketCounts`) != length(`ExplicitBounds`) + 1, " +
	"'" + chplan.NativeKernelInputMessage + "')"

// TestEmitHistogramQuantile_NativeKernel pins the kernel's statement: one
// SELECT over the input, whose call carries the guard and casts every argument
// to the type the function declares.
func TestEmitHistogramQuantile_NativeKernel(t *testing.T) {
	t.Parallel()
	want := "SELECT `Attributes` AS `Attributes`, xCerbHistogramQuantile_test(CAST([0.9 + " + kernelGuardSQL + "] AS Array(Float64)), " +
		"CAST(`BucketCounts` AS Array(Float64)), CAST(`ExplicitBounds` AS Array(Float64)))[1] AS `Value` FROM "
	got := emitKernelPlan(t, kernelQuantile())
	if !strings.HasPrefix(got, want) {
		t.Errorf("statement:\n%s\nwant it to start:\n%s", got, want)
	}

	aggregate := kernelQuantile()
	aggregate.UseNativeQuantileAggregate = true
	if sql := emitKernelPlan(t, aggregate); sql != got {
		t.Errorf("the kernel does not take precedence over the native aggregate:\n%s", sql)
	}
}

// TestEmitHistogramQuantiles_NativeKernel pins that a plural quantile calls the
// kernel once per input row for every level.
func TestEmitHistogramQuantiles_NativeKernel(t *testing.T) {
	t.Parallel()
	got := emitKernelPlan(t, &chplan.HistogramQuantiles{
		Histogram: kernelQuantile(),
		LabelName: "q",
		Levels:    []chplan.HistogramQuantileLevel{{Phi: 0.5, Label: "0.5"}, {Phi: 2, Label: "2.0"}},
	})
	for _, token := range []string{
		"xCerbHistogramQuantile_test(CAST([0.5 + " + kernelGuardSQL + ", 2] AS Array(Float64)), " +
			"CAST(`BucketCounts` AS Array(Float64)), CAST(`ExplicitBounds` AS Array(Float64))) AS `_cerb_hq_levels`",
		"xCerbHistogramQuantile_test(",
		"arrayZip(['0.5', '2.0'], `_cerb_hq_levels`)",
	} {
		if n := strings.Count(got, token); n != 1 {
			t.Errorf("%s occurs %d time(s), want 1\nSQL: %s", token, n, got)
		}
	}
}

// TestEmitHistogramQuantile_NativeKernel_HiddenArray: an output named like a
// bucket array would hide the array from the kernel's call, so the generated
// SQL answers such a node.
func TestEmitHistogramQuantile_NativeKernel_HiddenArray(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"BucketCounts", "ExplicitBounds"} {
		plan := kernelQuantile()
		plan.GroupByAliases = []string{name}
		got := emitKernelPlan(t, plan)
		if want := emitKernelPlan(t, chplan.WithoutNativeKernels(plan)); got != want {
			t.Errorf("alias %s: statement\n%s\nwant the generated SQL\n%s", name, got, want)
		}
	}
}

// TestEmitHistogramQuantile_NativeKernel_Unsupported: the emitter refuses the
// nodes the kernel does not answer, which the lowering never marks.
func TestEmitHistogramQuantile_NativeKernel_Unsupported(t *testing.T) {
	t.Parallel()
	computed, fraction, empty := kernelQuantile(), kernelQuantile(), kernelQuantile()
	computed.PhiExpr = &chplan.LitFloat{V: 0.5}
	fraction.Fraction = &chplan.HistogramFraction{Lower: &chplan.LitFloat{V: 0}, Upper: &chplan.LitFloat{V: 1}}
	empty.Input = nil
	for name, plan := range map[string]*chplan.HistogramQuantile{"computed phi": computed, "fraction": fraction, "no input": empty} {
		if _, _, err := chsql.Emit(context.Background(), plan); !errors.Is(err, chsql.ErrUnsupported) {
			t.Errorf("%s: err = %v; want ErrUnsupported", name, err)
		}
	}
}
