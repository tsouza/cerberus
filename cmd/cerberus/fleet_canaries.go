package main

import (
	"log/slog"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/config"
	"github.com/tsouza/cerberus/internal/xcerb"
)

// kernelRefusalLog logs why a server's kernel is not used, once for each
// server and reason: every probe pass repeats the check. Passes run one at a
// time (rememberingFleetProber), so what was logged needs no lock.
func kernelRefusalLog(logger *slog.Logger, feature, function string) func(chclient.FleetNode, error) {
	type refusal struct{ server, reason string }
	logged := map[refusal]bool{}
	return func(node chclient.FleetNode, reason error) {
		seen := refusal{node.ID, reason.Error()}
		if logged[seen] {
			return
		}
		logged[seen] = true
		attrs := []any{"feature", feature, "function", function, "reason", reason}
		if node.ID != "" {
			attrs = append(attrs, "server", node.ID, "server_version", node.Version.String())
		}
		logger.Warn("native kernel not usable; the generated SQL answers instead", attrs...)
	}
}

// fleetCanaries is the capability canaries the fleet probe runs on every
// server it reads through a configured address, given the configured
// selection and the operator-configured CERBERUS_CH_QUERY_WORKLOAD:
//
//   - the experimental ts_grid setting (chclient.TSGridCanary) and the query
//     result cache settings (chclient.ResultCacheCanary), always;
//   - the query-log union table (chclient.QueryLogUnionCanary) only when
//     selection names query_log_union explicitly: the feature is never
//     auto-selected, so an unrequested verdict decides nothing, and the canary
//     reaches every member of a cluster-wide union table;
//   - each native kernel (xcerb.Kernel.Canary), likewise only when selection names
//     its feature explicitly;
//   - the `workload` setting with workload itself
//     (chclient.QueryWorkloadCanary) only when workload is set.
//
// Running them inside the fleet probe ties each verdict to the server that
// gave it, so the fleet memory keeps every remembered server's verdict and
// the fleet's verdict is the most conservative across them
// (chclient.FleetVersions.Capability).
func fleetCanaries(logger *slog.Logger, selection, workload string) []chclient.FleetCanary {
	canaries := []chclient.FleetCanary{chclient.TSGridCanary(), chclient.ResultCacheCanary()}
	if chopt.ExplicitlyRequested(selection, chopt.FeatureQueryLogUnion) {
		canaries = append(canaries, chclient.QueryLogUnionCanary())
	}
	for _, k := range xcerb.Kernels() {
		if chopt.ExplicitlyRequested(selection, k.Feature()) {
			canaries = append(canaries, k.Canary(kernelRefusalLog(logger, k.Feature(), k.Function())))
		}
	}
	if workload != "" {
		canaries = append(canaries, chclient.QueryWorkloadCanary(workload))
	}
	return canaries
}

// fleetResolveConfig is the resolver configuration for cfg's selection
// against fleet: the configured selection, mode and legacy flag, and the
// fleet's verdict on each capability canary. The query-log union verdict and
// each native kernel's are CapabilityUnknown when the selection does not name
// the feature, because fleetCanaries does not run that canary then.
func fleetResolveConfig(cfg config.Config, fleet chclient.FleetVersions) chopt.Config {
	queryLogUnion := chopt.CapabilityUnknown
	if chopt.ExplicitlyRequested(cfg.CHOptimizations, chopt.FeatureQueryLogUnion) {
		queryLogUnion = fleet.Capability(chclient.CanaryQueryLogUnion)
	}
	kernels := map[string]chopt.Capability{}
	for _, k := range xcerb.Kernels() {
		if feature := k.Feature(); chopt.ExplicitlyRequested(cfg.CHOptimizations, feature) {
			kernels[feature] = fleet.Capability(feature)
		}
	}
	return chopt.Config{
		Optimizations:           cfg.CHOptimizations,
		Mode:                    cfg.CHOptimizationsMode,
		LegacyTSGrid:            cfg.LegacyTSGridFlag,
		Capability:              fleet.Capability(chclient.CanaryTSGrid),
		ResultCacheCapability:   fleet.Capability(chclient.CanaryResultCache),
		QueryLogUnionCapability: queryLogUnion,
		NativeKernels:           kernels,
	}
}
