package choptwire_test

import (
	"testing"

	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/choptwire"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/xcerb"
)

// TestRangeLowerers_HistogramKernelFollowsTheSelfCheck: classic quantiles are
// lowered to the kernel exactly when the selection names it and the kernel
// answered its self-check on a build that can run it. In every other state the
// strategy is the one the set without the feature resolves to, which is also
// the one the kernel's strategy wraps.
func TestRangeLowerers_HistogramKernelFollowsTheSelfCheck(t *testing.T) {
	t.Parallel()
	latest := chopt.Version{Major: 26, Minor: 8, Patch: 48}
	const selected = chopt.SelectionAuto + "," + chopt.FeatureXCerbHistogramQuantile
	for _, tc := range []struct {
		name      string
		selection string
		server    chopt.Version
		verdict   chopt.Capability
		kernel    bool
	}{
		{"proven", selected, latest, chopt.CapabilityAvailable, true},
		{"proven on the oldest build that runs it", selected, chopt.Version{Major: 26, Minor: 6, Patch: 4}, chopt.CapabilityAvailable, true},
		{"beside the native aggregate", selected + "," + chopt.FeatureQuantilePromHistogram, latest, chopt.CapabilityAvailable, true},
		{"not selected", chopt.SelectionAuto, latest, chopt.CapabilityAvailable, false},
		{"self-check failed", selected, latest, chopt.CapabilityForbidden, false},
		{"no verdict", selected, latest, chopt.CapabilityUnknown, false},
		{"unreachable", selected, latest, chopt.CapabilityUnreachable, false},
		{"build that aborts on an empty block", selected, chopt.Version{Major: 26, Minor: 7, Patch: 1}, chopt.CapabilityAvailable, false},
		{"below the version floor", selected, chopt.Version{Major: 26, Minor: 3, Patch: 17}, chopt.CapabilityAvailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resolve := func(verdict chopt.Capability) promql.QuantileRankWalkLowerer {
				set, _, err := chopt.Resolve(chopt.Config{
					Optimizations: tc.selection,
					Capability:    chopt.CapabilityAvailable,
					NativeKernels: map[string]chopt.Capability{chopt.FeatureXCerbHistogramQuantile: verdict},
				}, tc.server)
				if err != nil {
					t.Fatalf("chopt.Resolve(%q) on %s: %v", tc.selection, tc.server, err)
				}
				return choptwire.RangeLowerers(set).QuantileRankWalk
			}
			want := resolve(chopt.CapabilityForbidden)
			if _, isKernel := want.(promql.KernelQuantileRankWalkLowerer); isKernel {
				t.Fatal("a refused kernel is wired")
			}
			if tc.kernel {
				want = promql.KernelQuantileRankWalkLowerer{
					Function: xcerb.HistogramQuantile.Function(), Fallback: promql.FanoutQuantileRankWalkLowerer{},
				}
			}
			if got := resolve(tc.verdict); got != want {
				t.Errorf("strategy = %#v; want %#v", got, want)
			}
		})
	}
}
