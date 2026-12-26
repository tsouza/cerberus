package main

import (
	"bytes"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/config"
	"github.com/tsouza/cerberus/internal/xcerb"
)

// TestKernelRefusalLog_OncePerServerAndReason: the canary repeats on every
// probe pass, and a server's reason is logged when it is new.
func TestKernelRefusalLog_OncePerServerAndReason(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	refused := kernelRefusalLog(slog.New(slog.NewTextHandler(&out, nil)), "feature", "function")
	a, b := chclient.FleetNode{ID: "a"}, chclient.FleetNode{ID: "b"}
	absent, wrong := errors.New("absent"), errors.New("wrong")
	for range 2 {
		refused(a, absent)
		refused(b, absent)
		refused(a, wrong)
		refused(chclient.FleetNode{}, wrong)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("logged %d lines; want 4:\n%s", len(lines), out.String())
	}
	for i, want := range []string{"reason=absent server=a", "reason=absent server=b", "reason=wrong server=a", "reason=wrong"} {
		if !strings.Contains(lines[i], want) {
			t.Errorf("line %d = %q; want it to say %q", i, lines[i], want)
		}
	}
	if strings.Contains(lines[3], "server=") {
		t.Errorf("last line = %q; want no server, the error named none", lines[3])
	}
}

// TestFleetResolveConfig_NativeKernels: the resolver gets a verdict for the
// kernels the selection names and for no other.
func TestFleetResolveConfig_NativeKernels(t *testing.T) {
	t.Parallel()
	fleet := chclient.NewFleetMemory().Observe(chclient.FleetPass{Complete: true, Nodes: []chclient.FleetNode{{
		ID:       "a",
		Version:  chopt.Version{Major: 26, Minor: 8, Patch: 36, Build: 3},
		Verdicts: map[string]chopt.Capability{chopt.FeatureXCerbHistogramQuantile: chopt.CapabilityAvailable},
	}}})
	requested := config.Config{CHOptimizations: chopt.FeatureXCerbHistogramQuantile}
	if got := fleetResolveConfig(requested, fleet).NativeKernels[chopt.FeatureXCerbHistogramQuantile]; got != chopt.CapabilityAvailable {
		t.Errorf("requested: verdict = %s; want %s", got, chopt.CapabilityAvailable)
	}
	if got := fleetResolveConfig(config.Config{CHOptimizations: chopt.SelectionAuto}, fleet).NativeKernels; len(got) != 0 {
		t.Errorf("not requested: verdicts = %v; want none", got)
	}
}

// TestKernels_CoverTheRegistry: every feature that calls a kernel has
// one to check, and no other feature does.
func TestKernels_CoverTheRegistry(t *testing.T) {
	t.Parallel()
	var gated, kernels []string
	for _, f := range chopt.Registry() {
		if f.RequiresNativeKernel {
			gated = append(gated, f.ID)
		}
	}
	for _, k := range xcerb.Kernels() {
		kernels = append(kernels, k.Feature())
	}
	slices.Sort(gated)
	slices.Sort(kernels)
	if !slices.Equal(gated, kernels) {
		t.Errorf("features that require a kernel = %v; kernels gate %v", gated, kernels)
	}
}
