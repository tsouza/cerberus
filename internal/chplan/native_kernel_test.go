package chplan_test

import (
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

// TestWithoutNativeKernels_ClearsEveryQuantile: a kernel is found and cleared
// wherever a quantile can sit in a plan, a scalar subquery and a plural node
// included, and the plan it was read from is left as it was.
func TestWithoutNativeKernels_ClearsEveryQuantile(t *testing.T) {
	t.Parallel()
	quantile := func(kernel string) *chplan.HistogramQuantile {
		return &chplan.HistogramQuantile{Input: &chplan.Scan{Table: "h"}, Phi: 0.5, NativeKernel: kernel}
	}
	for name, build := range map[string]func(kernel string) chplan.Node{
		"root":  func(k string) chplan.Node { return quantile(k) },
		"below": func(k string) chplan.Node { return &chplan.Limit{Input: quantile(k), Count: 1} },
		"plural": func(k string) chplan.Node {
			return &chplan.HistogramQuantiles{Histogram: quantile(k), Levels: []chplan.HistogramQuantileLevel{{Phi: 0.5}}}
		},
		"scalar subquery": func(k string) chplan.Node {
			return &chplan.Filter{Input: &chplan.Scan{Table: "g"}, Predicate: &chplan.Binary{
				Op: chplan.OpGt, Left: &chplan.ColumnRef{Name: "Value"}, Right: &chplan.ScalarSubquery{Input: quantile(k)},
			}}
		},
		"input of a quantile": func(k string) chplan.Node {
			outer := quantile("")
			outer.Input = quantile(k)
			return outer
		},
	} {
		with, without := build("kernel"), build("")
		if !chplan.HasNativeKernel(with) {
			t.Errorf("%s: HasNativeKernel = false", name)
		}
		cleared := chplan.WithoutNativeKernels(with)
		if chplan.HasNativeKernel(cleared) || !cleared.Equal(without) {
			t.Errorf("%s: a kernel is left, or more than the kernel is gone", name)
		}
		if !with.Equal(build("kernel")) {
			t.Errorf("%s: the plan passed in changed", name)
		}
		if chplan.HasNativeKernel(without) {
			t.Errorf("%s: HasNativeKernel = true on a plan with none", name)
		}
	}
	if !chplan.CallsNativeKernel(quantile("kernel")) || !chplan.CallsNativeKernel(&chplan.HistogramQuantiles{Histogram: quantile("kernel")}) {
		t.Error("CallsNativeKernel = false on a quantile a kernel answers")
	}
	for _, n := range []chplan.Node{quantile(""), &chplan.HistogramQuantiles{}, &chplan.Limit{Input: quantile("kernel"), Count: 1}} {
		if chplan.CallsNativeKernel(n) {
			t.Errorf("CallsNativeKernel(%T) = true on a node no kernel answers", n)
		}
	}
	if chplan.HasNativeKernel(nil) {
		t.Error("HasNativeKernel(nil) = true")
	}
}
