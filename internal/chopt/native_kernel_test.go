package chopt

import (
	"slices"
	"strings"
	"testing"
)

// kernelVerdict is a resolver configuration that explicitly requests
// xcerb_histogram_quantile, whose canary gave verdict.
func kernelVerdict(mode Mode, verdict Capability) Config {
	return Config{
		Optimizations: SelectionAuto + "," + FeatureXCerbHistogramQuantile,
		Mode:          mode,
		NativeKernels: map[string]Capability{FeatureXCerbHistogramQuantile: verdict},
	}
}

func TestResolve_NativeKernel_VerifiedIsEnabled(t *testing.T) {
	t.Parallel()
	set, warns, err := Resolve(kernelVerdict(Enforcing, CapabilityAvailable), v(26, 8))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !set.Has(FeatureXCerbHistogramQuantile) || slices.Contains(warnedFeatures(warns), FeatureXCerbHistogramQuantile) {
		t.Errorf("enabled = %v, warns = %v; want the kernel enabled with no warning", set.IDs(), warns)
	}
}

// TestResolve_NativeKernel_NeverAutoSelected: a verified kernel stays off
// unless the selection names it.
func TestResolve_NativeKernel_NeverAutoSelected(t *testing.T) {
	t.Parallel()
	cfg := kernelVerdict(Enforcing, CapabilityAvailable)
	cfg.Optimizations = SelectionAuto
	set, _, err := Resolve(cfg, v(26, 8))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if set.Has(FeatureXCerbHistogramQuantile) {
		t.Error("auto enabled a native kernel; it is opt-in only")
	}
}

// TestResolve_NativeKernel_BlockAlwaysDegrades: whatever keeps a requested
// kernel off — the version floor and a crashing build included — cerberus
// starts, warns why, and uses the generated SQL, in both modes.
func TestResolve_NativeKernel_BlockAlwaysDegrades(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		server  string
		verdict Capability
		want    string
	}{
		"below the floor":       {"26.3.77.6", CapabilityAvailable, "needs ClickHouse >=26.6"},
		"crashing 26.6 build":   {"26.6.3.62", CapabilityAvailable, "ClickHouse#112182"},
		"crashing 26.7 build":   {"26.7.3.10", CapabilityAvailable, "ClickHouse#112182"},
		"vendor 26.6 build":     {"26.6.8.7.altinitystable", CapabilityAvailable, "ClickHouse#112182"},
		"failed the self-check": {"26.8.36.3", CapabilityForbidden, "failed its self-check"},
		"no server answered":    {"26.8.36.3", CapabilityUnreachable, "inconclusive"},
	} {
		server, ok := ParseVersion(tc.server)
		if !ok {
			t.Fatalf("ParseVersion(%q) failed", tc.server)
		}
		for _, mode := range []Mode{Enforcing, Permissive} {
			set, warns, err := Resolve(kernelVerdict(mode, tc.verdict), server)
			if err != nil {
				t.Errorf("%s, %s: %v; want a warning", name, mode, err)
				continue
			}
			if set.Has(FeatureXCerbHistogramQuantile) {
				t.Errorf("%s, %s: the kernel is enabled", name, mode)
			}
			if !slices.ContainsFunc(warns, func(w string) bool {
				return strings.Contains(w, FeatureXCerbHistogramQuantile) && strings.Contains(w, tc.want)
			}) {
				t.Errorf("%s, %s: warns = %v; want one naming the feature and %q", name, mode, warns, tc.want)
			}
		}
	}
}

// TestBuildRuns_NativeKernelBoundaries pins the builds that carry the fix for
// ClickHouse#112182: 26.6.4 and 26.7.4 first, and no older line.
func TestBuildRuns_NativeKernelBoundaries(t *testing.T) {
	t.Parallel()
	for build, want := range map[string]bool{
		"26.3.77.6":   false,
		"26.6.1.1193": false,
		"26.6.3.62":   false,
		"26.6.4.55":   true,
		"26.6.8.7":    true,
		"26.7.1.1315": false,
		"26.7.13.12":  true,
		"26.8.10.6":   true,
		"26.10.2.103": true,
	} {
		server, _ := ParseVersion(build)
		if got := BuildRuns(FeatureXCerbHistogramQuantile, server); got != want {
			t.Errorf("BuildRuns(%s) = %v; want %v", build, got, want)
		}
	}
	if BuildRuns("no_such_feature", v(26, 8)) {
		t.Error("BuildRuns reports an unknown feature runnable")
	}
}
