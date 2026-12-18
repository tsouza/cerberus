package main

import (
	"reflect"
	"testing"

	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/choptwire"
)

// TestNativeRangeLowerers_AreChoptwire pins the boot wiring's range-lowerer
// table to choptwire.RangeLowerers for every resolved set a boot reaches on
// the perf-nightly lines and the supported floor. The perf-nightly harness
// mounts choptwire.RangeLowerers (test/perf/nightly's
// TestHarnessLowerers_AreTheBootWiring, #4031), so a boot table built any
// other way would leave the nightly sentinels measuring a plan production
// never dispatches.
func TestNativeRangeLowerers_AreChoptwire(t *testing.T) {
	servers := []chopt.Version{{Major: 24, Minor: 8}, {Major: 25, Minor: 9}, {Major: 26, Minor: 3}, {Major: 26, Minor: 8}, {Major: 26, Minor: 9}}
	for _, server := range servers {
		for _, capability := range []chopt.Capability{chopt.CapabilityAvailable, chopt.CapabilityForbidden} {
			set, _, err := chopt.Resolve(chopt.Config{Optimizations: "auto", Capability: capability}, server)
			if err != nil {
				t.Fatalf("resolve auto on %v: %v", server, err)
			}
			if got, want := nativeRangeLowerers(set), choptwire.RangeLowerers(set); !reflect.DeepEqual(got, want) {
				t.Errorf("ClickHouse %d.%d, capability %v: the boot wiring's lowerer table\n%+v\nis not choptwire.RangeLowerers'\n%+v",
					server.Major, server.Minor, capability, got, want)
			}
		}
	}
}
