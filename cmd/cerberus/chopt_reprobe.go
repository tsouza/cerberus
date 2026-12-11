package main

import (
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tsouza/cerberus/internal/api/health"
	"github.com/tsouza/cerberus/internal/api/info"
	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/choptwire"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/config"
	"github.com/tsouza/cerberus/internal/engine"
)

// chOptLive is the process-wide holder of the ClickHouse capability resolution
// currently in force. Every consumer that reports or acts on the resolution
// reads it from here, so there is exactly one answer to "what can this server
// do" at any instant and no consumer can be left holding a copy the re-probe
// has already superseded.
//
// The resolution is stored behind an atomic pointer because it is read from
// request goroutines (/info) while the re-probe goroutine replaces it: a whole
// new chOptResolution is published in one store, so a reader sees the version,
// the fallback flag, and the feature set of ONE resolution, never a mixture of
// two.
type chOptLive struct {
	res atomic.Pointer[chOptResolution]
	// probeFleet is the fleet prober boot resolved over, set once before
	// the re-probe loop starts. The loop probes with it, so the servers boot
	// reached stay in its fleet memory.
	probeFleet fleetProber
}

// newCHOptLive seeds the holder with the boot resolution.
func newCHOptLive(res chOptResolution) *chOptLive {
	l := &chOptLive{}
	l.res.Store(&res)
	return l
}

// fleet returns the fleet of the resolution in force right now.
func (l *chOptLive) fleet() chopt.Fleet {
	return l.get().fleet()
}

// get returns the resolution in force right now.
func (l *chOptLive) get() chOptResolution {
	return *l.res.Load()
}

// queryLogUnion reports whether query_log_union is in force right now. The
// actuals reconciler calls it on every poll, so a re-probe that gains or loses
// the union table moves the reconciler's source without a restart.
func (l *chOptLive) queryLogUnion() bool {
	return l.get().Set.Has(chopt.FeatureQueryLogUnion)
}

// store publishes res as the resolution in force from now on.
func (l *chOptLive) store(res chOptResolution) {
	l.res.Store(&res)
}

// infoState renders the current resolution for the /info fingerprint. It is the
// closure infoOptions hands the info handler, so a scrape taken seconds after a
// rolling ClickHouse upgrade reports the capabilities cerberus is ACTUALLY
// emitting against rather than the ones it booted with.
func (l *chOptLive) infoState() info.OptState {
	res := l.get()
	source := info.ServerVersionSourceProbe
	if res.VersionFallback {
		source = info.ServerVersionSourceFallback
	}
	return info.OptState{
		ServerVersion:           res.ResolvedVersion.String(),
		ServerVersionSource:     source,
		Enabled:                 res.Set.IDs(),
		QueryWorkload:           res.QueryWorkload,
		MinimumSupportedVersion: chopt.MinSupportedVersion().String(),
		UnsupportedNodes:        res.UnsupportedNodes,
	}
}

// chOptConsumers are the query-path surfaces a resolved capability set decides,
// collected so a re-resolution can swap all of them in one pass. Both are
// derived values, not copies of the set: the engines take the per-query
// SettingsRules the set gates, and the prom handler takes the native-lowering
// dispatch table the set selects.
//
// The only set-gated client decision, the columnar matrix decode, is off the
// version axis entirely (columnar_result_decode is AlwaysAvailable and opt-in
// only), so no server upgrade can move it and it stays a boot-time swap. The
// client-wide query-condition-cache override is not set-gated at all: every
// re-probe pass refreshes it from the fleet (refreshConditionCacheOverride),
// whatever the resolution did.
type chOptConsumers struct {
	// client is the shared data-plane client, or nil in a harness that serves
	// no queries. Its ForHead views share the override it carries.
	client *chclient.Client
	// engines are the built heads' engines, in mount order. A disabled head has
	// no engine here, so the swap touches exactly what this process serves.
	engines []*engine.Engine
	// prom is the PromQL handler, or nil when the prom head is disabled. It is
	// the only head with a native-lowering dispatch table.
	prom *prom.Handler
	// strategies is the SchemaStrategies cell every head renders under, or
	// nil in a harness that serves no queries. The set decides its server
	// facts (choptwire.SetServerStrategies).
	strategies *chsql.SchemaStrategiesCell
}

// apply installs the decisions res implies on every consumer. The swaps
// are independent stores, so a query dispatched between them lowers
// with one table and executes with the other's settings — both of which are
// individually valid for the same server, since a capability the set dropped
// only ever DISABLES a native path and a capability it gained only ever
// enables one, and either PREWHERE split returns the same rows.
//
// cfg.CHQueryWorkload is overridden from res.QueryWorkload (rather than left
// at whatever boot resolved) so a live reprobe's freshly re-probed verdict —
// not the boot-time snapshot the caller's cfg copy was taken from — is what
// actually reaches settingsRules; see resolveQueryWorkload's own doc for why
// this value can change across a live server capability change.
func (c chOptConsumers) apply(cfg config.Config, res chOptResolution) {
	cfg.CHQueryWorkload = res.QueryWorkload
	rules := settingsRules(cfg, res.Set)
	for _, e := range c.engines {
		e.SetSettings(rules)
	}
	if c.prom != nil {
		c.prom.SetLowerers(nativeRangeLowerers(res.Set))
	}
	if c.strategies != nil {
		choptwire.SetServerStrategies(c.strategies, res.Set)
	}
}

// logCancellationGaps warns once per gap the probed build carries: a
// function cerberus emits whose single call the server does not interrupt, so
// a timed-out or cancelled query answers the client on time while the server
// finishes that call. It is the operator-facing half of the supported-version
// policy for bounded server-side cancellation (chopt.CancellationGaps).
func logCancellationGaps(logger *slog.Logger, server chopt.Version) {
	for _, g := range chopt.CancellationGaps(server) {
		logger.Warn(
			"clickhouse build does not interrupt a running call of functions cerberus emits; "+
				"a timed-out or cancelled query keeps using server CPU until that call finishes",
			"server_version", server.String(),
			"functions", strings.Join(g.Functions, ","),
			"upstream_fix", g.Defect,
			"fixed_in", g.Fixed.String(),
		)
	}
}

// chOptReprobeInterval is the cadence at which cerberus re-reads the connected
// ClickHouse server's capabilities. It is a compromise between two costs that
// pull in opposite directions: a shorter interval spends the fleet probe — one
// short-lived connection per configured address, its identity read, one
// trivial statement per capability canary and, over the native protocol, an
// identity re-read after each canary the server does not accept — more often
// against servers whose answer almost never changes, and a longer one leaves a
// pod emitting the fallback shape for longer after an upgrade has already made
// the native shape available. Five minutes bounds the post-upgrade blind window to well under
// the time a rolling ClickHouse upgrade itself takes, at a probe rate that is
// invisible next to query traffic.
const chOptReprobeInterval = 5 * time.Minute

// chOptFloorRetryInterval is the cadence used INSTEAD while the resolution in
// force is a floor fallback — i.e. the probe that produced it could not reach
// the server at all.
//
// The two states are not symmetric, and pacing them the same way was a bug.
// The steady-state interval above is priced against a server whose answer
// "almost never changes", which is true of a healthy deployment and false of a
// pod that lost the startup race with its own ClickHouse: that pod is pinned to
// the probe fallback floor, every native path is silently unavailable, and the
// answer is expected to change the moment the server finishes coming up. Five
// minutes of that is not a blind window on an upgrade, it is five minutes of
// emitting the slow shape for no reason — long enough that a deployment can
// serve its first traffic, and a whole e2e suite can run, entirely on the
// fallback lowerers (#2696).
//
// Ten seconds is chosen against the same cost model: the probe is a handful
// of trivial statements per configured address, and it only runs at this
// rate while the process is in a state it wants to leave. As soon as a probe
// answers, the loop returns to the steady cadence.
//
// A pass that reached only part of the fleet is the same kind of state: the
// version and the defect gates hold the posture a missed node may need
// (fleetResolutionVersion, gatesInForce) until a pass reaches every node, so
// the loop runs at this cadence until one does.
//
// So is a fleet holding a build no server the pass reached runs, or a canary
// verdict in force that no server the pass ran a canary on holds and the pass
// did not read unattributed (FleetHeld): a replica behind a load balancer that
// a pass reached earlier and the fleet memory still holds, whose build may be
// holding the version down or a defect gate on, or whose verdict may be
// keeping a capability off, or a verdict an earlier pass read over HTTP
// without naming its server. Each pass that lands on it refreshes its entry
// and is the pass that sees it roll forward or change its verdict, and the
// memory forgets a server or an unattributed verdict after a count of passes
// that miss it (chclient.FleetMemory), so this cadence keeps the roll-forward,
// the changed verdict and the forgetting of a replica that left within the
// time the memory's retention is priced at.
const chOptFloorRetryInterval = 10 * time.Second

// nextReprobeDelay is how long to wait before the next resolution attempt,
// given the one currently in force: chOptFloorRetryInterval while it is a
// floor fallback, came from a pass that could not reach every node, or rests on
// a build or a canary verdict in force no server the pass ran a canary on
// holds; the steady cadence otherwise.
func nextReprobeDelay(res chOptResolution, steady time.Duration) time.Duration {
	if res.VersionFallback || res.FleetIncomplete || res.FleetHeld {
		floor := chOptFloorRetryInterval
		// Never wait LONGER than the steady cadence just because a caller
		// configured an interval shorter than the fast-retry constant.
		if steady < floor {
			return steady
		}
		return floor
	}
	return steady
}

// chOptEarlyReprobeSpacing is the least time between two capability probes
// when a query rejection asks for one before the cadence above is due.
//
// A ClickHouse node that does not know a setting or function cerberus sent is
// evidence that the fleet holds a node older than the set in force was
// resolved against, and the probe is what moves the set; waiting out the
// steady interval leaves every such query to the retry (a droppable setting)
// or to failure (anything else) for up to five minutes. But a rejection can
// recur on every query while the probe cannot see the node behind it — a
// replica reached only through a load balancer — and a probe per rejection
// would then run back to back. Ten seconds keeps that worst case at the floor
// fallback's own retry rate (chOptFloorRetryInterval), the rate this loop is
// already priced to run at while it wants to leave a state, and puts the
// first early probe within one dashboard refresh of the rollback.
const chOptEarlyReprobeSpacing = 10 * time.Second

// reprobeTiming is when reprobeCHOptimizations probes: every steady interval
// (chOptReprobeInterval, or chOptFloorRetryInterval on the floor), and early
// on request, never closer than earlySpacing to the previous probe.
type reprobeTiming struct {
	steady       time.Duration
	earlySpacing time.Duration
}

// productionReprobeTiming is the timing the serving process runs.
var productionReprobeTiming = reprobeTiming{steady: chOptReprobeInterval, earlySpacing: chOptEarlyReprobeSpacing}

// reprobeTrigger carries requests for an early capability probe from the
// query path to reprobeCHOptimizations. It holds at most one pending request:
// a burst of rejections while one is pending adds nothing, so the burst asks
// for one probe.
type reprobeTrigger chan chclient.UnknownNameRejection

// newReprobeTrigger returns an empty trigger.
func newReprobeTrigger() reprobeTrigger {
	return make(reprobeTrigger, 1)
}

// request asks for an early probe on behalf of rej, without blocking: it is
// the chclient unknown-name hook, and runs on the rejected query's goroutine.
func (t reprobeTrigger) request(rej chclient.UnknownNameRejection) {
	select {
	case t <- rej:
	default:
	}
}

// reprobeCHOptimizations re-resolves the ClickHouse capability set on a fixed
// cadence and swaps a changed result into the query path, so a cluster upgraded
// under a running cerberus starts using the newly-available native paths without
// a restart. It runs until ctx is cancelled (SIGTERM / process shutdown).
//
// Each tick repeats exactly the boot resolution — probe the fleet's builds,
// run the capability canaries (the experimental-setting one, the
// result-cache one, and — when query_log_union is listed — the query-log
// union one), and resolve the SAME configured selection against them all —
// so the running process can never reach a state boot could not have
// produced. What it deliberately does NOT repeat is the boot's
// fatal-on-config-fault behaviour: a selection naming an unknown or unsupported
// feature id would have failed startup, and the selection cannot change under a
// running process, so a resolve error here is evidence of something transient
// and is logged and retried rather than taken as grounds to kill a serving pod.
//
// A probe that reaches no node resolves against probeFallbackVersion, exactly
// as boot does. That is what makes the loop symmetric: a pod that booted while
// ClickHouse was down pinned itself to the floor, and this is the path that
// lifts it off the floor once the server answers, with no restart. A probe
// that reaches only part of the fleet never raises the version above the one
// in force (fleetResolutionVersion), keeps the defect gates in force — or,
// after a floor fallback, starts them (gatesInForce) — and is followed by the
// next pass at chOptFloorRetryInterval.
//
// Only a GENUINE transition is logged and swapped. The steady state — the
// overwhelming majority of ticks — compares equal and only records the pass's
// fleet flags on the resolution in force, so the log carries one line per real
// capability change and an operator watching an upgrade sees the transition
// rather than having to find it in a stream of repetitions.
//
// A request on early moves the next probe forward to earlySpacing after the
// previous one (or to now, if that has passed), unless the timer is due
// sooner. A burst of requests therefore yields one probe, and a request that
// queued while a probe ran is discarded once it finishes: it was raised by a
// query planned under the set that probe has just re-decided. Each early
// probe is logged once, with the rejection that asked for it.
//
// rawQueryWorkload is the ORIGINAL operator-configured CERBERUS_CH_QUERY_
// WORKLOAD, captured by the caller BEFORE boot's resolveCHOptimizations
// mutates cfg.CHQueryWorkload down to "" on a rejected/unreachable boot
// probe. Re-probing against cfg.CHQueryWorkload instead would permanently
// wedge a boot-time rejection: once boot zeroes it, every later tick would
// see "" and skip probing forever, even after a ClickHouse upgrade makes
// the setting available. rawQueryWorkload is passed straight through to
// resolveCHOptimizationsOnce untouched, so each tick re-evaluates the
// SAME original request against whatever the server answers right now.
func reprobeCHOptimizations(
	ctx context.Context,
	logger *slog.Logger,
	cfg config.Config,
	live *chOptLive,
	consumers chOptConsumers,
	timing reprobeTiming,
	early reprobeTrigger,
	rawQueryWorkload string,
	probeFleet fleetProber,
) {
	// A timer rather than a ticker: the delay is re-derived from the
	// resolution in force after every attempt, so a pod pinned to the floor
	// retries at chOptFloorRetryInterval and drops back to the steady cadence
	// the moment a probe answers. due mirrors the timer's deadline, so an
	// early request can tell whether it moves the probe forward. Boot has
	// just probed, so the loop starts as if a probe ran now.
	lastProbe := time.Now()
	due := lastProbe.Add(nextReprobeDelay(live.get(), timing.steady))
	timer := time.NewTimer(time.Until(due))
	defer timer.Stop()
	schedule := func(res chOptResolution) {
		lastProbe = time.Now()
		due = lastProbe.Add(nextReprobeDelay(res, timing.steady))
		timer.Reset(time.Until(due))
		select {
		case <-early:
		default:
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case rej := <-early:
			at := lastProbe.Add(timing.earlySpacing)
			if !at.Before(due) {
				continue
			}
			due = at
			timer.Reset(time.Until(due))
			logger.Warn(
				"clickhouse node rejected a "+rej.Kind+" cerberus sent; re-probing the fleet early",
				"name", rej.Name,
				"node_version", rej.NodeVersion,
				"retried_without_droppable_settings", rej.Retried,
				"analyzer_mandatory", rej.AnalyzerMandatory,
				"reprobe_in", time.Until(due).Round(time.Millisecond).String(),
			)
			continue
		case <-timer.C:
		}

		// One fleet probe feeds every decision. The condition-cache override,
		// the shape defects, the analyzer decision and the PREWHERE order
		// fact follow it on every pass,
		// regardless of the resolution: a resolve error, a floor fallback, or
		// an unchanged set must never leave a known-unsafe build serving from
		// its cache, nor keep stamping enable_analyzer=0 once a node runs a
		// build that refuses it.
		fleet := probeFleet(ctx)
		inForce := live.get()
		unsupportedNodes, unsupportedRead := reportUnsupportedFleet(ctx, logger, fleet)
		gates, conditionCacheOff := gatesInForce(fleet, &inForce, consumers.client != nil && consumers.client.QueryConditionCacheDisabled())
		if consumers.client != nil {
			refreshConditionCacheOverride(logger, consumers.client, fleet, conditionCacheOff)
		}
		analyzerMandatory := analyzerMandatoryOnFleet(fleet, inForce.Set.AnalyzerMandatory())
		analyzerFaster := nativeHistogramAnalyzerFasterOnFleet(fleet, inForce.Set.NativeHistogramAnalyzerFaster())
		inWhereOrder := prewhereInWhereOrderOnFleet(fleet, inForce.Set.PrewhereInWhereOrder())
		shapeDefects := shapeDefectsOnFleet(fleet, gates)
		next, ok := resolveCHOptimizationsOnce(logger, cfg, rawQueryWorkload, fleet, &inForce)
		if !ok {
			// The resolution failed, so the resolution in force stays,
			// marked with this pass's fleet: a pass still short of a node,
			// or resting on a build it did not reach, keeps retrying fast
			// like one still on the floor. The analyzer, shape-defect and
			// PREWHERE order decisions below still follow the fleet.
			next = inForce
			next.FleetIncomplete = !fleet.Complete
			next.FleetHeld = fleet.Held
			next.FleetBuilds = fleet.Versions
		}
		next.Set = next.Set.WithAnalyzerMandatory(analyzerMandatory).WithShapeDefects(shapeDefects).
			WithPrewhereInWhereOrder(inWhereOrder).WithNativeHistogramAnalyzerFaster(analyzerFaster)
		next.UnsupportedNodes = inForce.UnsupportedNodes
		if unsupportedRead {
			next.UnsupportedNodes = unsupportedNodes
		}
		prev := live.get()
		schedule(next)
		if next.Set.Equal(prev.Set) && next.ResolvedVersion == prev.ResolvedVersion && next.QueryWorkload == prev.QueryWorkload {
			// No capability moved, so no consumer is swapped and nothing is
			// logged. The pass's own flags still replace the ones in force —
			// whether it fell back to the floor, reached every node, or rests
			// on a build it did not reach — because /readyz,
			// /info and the next pass read them from the live resolution.
			live.store(next)
			continue
		}
		// Publish BEFORE swapping the consumers: /info then never reports a
		// capability set older than the one the query path is already emitting
		// against, which is the direction an operator can act on.
		live.store(next)
		consumers.apply(cfg, next)
		if !next.VersionFallback && next.ResolvedVersion != prev.ResolvedVersion {
			logCancellationGaps(logger, next.ResolvedVersion)
		}
		logger.Info(
			"clickhouse optimizations re-resolved",
			"server_version", next.ResolvedVersion.String(),
			"previous_server_version", prev.ResolvedVersion.String(),
			"enabled", strings.Join(next.Set.IDs(), ","),
			"previous_enabled", strings.Join(prev.Set.IDs(), ","),
			"query_workload", next.QueryWorkload,
			"previous_query_workload", prev.QueryWorkload,
			"analyzer_mandatory", next.Set.AnalyzerMandatory(),
			"previous_analyzer_mandatory", prev.Set.AnalyzerMandatory(),
			"native_histogram_analyzer_faster", next.Set.NativeHistogramAnalyzerFaster(),
			"previous_native_histogram_analyzer_faster", prev.Set.NativeHistogramAnalyzerFaster(),
			"prewhere_in_where_order", next.Set.PrewhereInWhereOrder(),
			"previous_prewhere_in_where_order", prev.Set.PrewhereInWhereOrder(),
			"shape_defects", strings.Join(next.Set.ShapeDefectIDs(), ","),
			"previous_shape_defects", strings.Join(prev.Set.ShapeDefectIDs(), ","),
		)
	}
}

// resolveCHOptimizationsOnce resolves one fleet probe pass and reports the
// result, or ok=false when the resolution failed and the caller must keep the
// set already in force. It is the re-probe's half of resolveCHOptimizations:
// the same fleet version decision, the same fleet canary verdicts, and the same
// resolver against the same configured selection — but with none of boot's side effects
// (no config back-fill, no columnar-decode swap, no fatal exit), because those
// are decisions a process makes once and the re-probe must not re-make.
//
// rawQueryWorkload is the ORIGINAL operator-configured
// CERBERUS_CH_QUERY_WORKLOAD — see reprobeCHOptimizations's own doc for why
// this must be the immutable raw value, not a copy of cfg.CHQueryWorkload
// that boot may already have zeroed.
//
// fleet is this pass's fleet probe and inForce the resolution it may replace;
// fleetResolutionVersion derives the version to resolve against from both,
// and fleetResolveConfig reads the canary verdicts off fleet.
func resolveCHOptimizationsOnce(
	logger *slog.Logger,
	cfg config.Config,
	rawQueryWorkload string,
	fleet chclient.FleetVersions,
	inForce *chOptResolution,
) (chOptResolution, bool) {
	resolvedVersion, err := fleetResolutionVersion(fleet, inForce)
	versionFallback := err != nil
	if err != nil {
		resolvedVersion = probeFallbackVersion
	}

	set, _, err := chopt.Resolve(fleetResolveConfig(cfg, fleet), resolvedVersion)
	if err != nil {
		// The selection resolved at boot, but the server it resolved against
		// can change under a running process: under enforcing, an explicit
		// feature is refused once the server drops below its floor or moves
		// into one of its known-defective builds (a rollback, or a load
		// balancer landing on an older replica). A re-probe never kills a
		// serving pod, so the set in force is kept and the refusal logged.
		// The one decision that must not wait on this — the condition-cache
		// override — was already refreshed from the fleet above.
		logger.Warn("clickhouse optimizations re-resolve failed; keeping the set in force", "err", err)
		return chOptResolution{}, false
	}
	// resolveQueryWorkload with fatalOnReject=false: a reprobe never fails a
	// serving pod over a capability regression, mirroring the resolve-error
	// handling immediately above (logged and the previous resolution kept).
	// The error return is always nil here by construction (fatalOnReject
	// false means resolveQueryWorkload's only error branch is unreachable),
	// so it is intentionally discarded rather than threaded into ok.
	queryWorkload, _, _ := resolveQueryWorkload(logger, fleet, rawQueryWorkload, cfg.CHOptimizationsMode, false)
	// The resolver's warnings are boot-time operator guidance (permissive skips,
	// the legacy-alias deprecation) about a selection that has not changed, so
	// re-logging them every tick would say nothing new.
	return chOptResolution{
		Set:             set,
		ResolvedVersion: resolvedVersion,
		VersionFallback: versionFallback,
		FleetIncomplete: !fleet.Complete,
		FleetHeld:       fleet.Held,
		QueryWorkload:   queryWorkload,
		FleetBuilds:     fleet.Versions,
	}, true
}

// capabilitiesResolved is the /readyz condition that holds a pod out of its
// Service while the capability set in force is a floor fallback.
//
// The process is reachable and its schema is present — every other readiness
// condition says ready — but a failed probe means every native lowering is
// off, and a wide panel served on the fan-out fallback runs long enough to
// exceed a dashboard proxy's timeout. Waiting costs seconds, because the
// re-probe runs at chOptFloorRetryInterval while on the floor; admitting
// traffic costs a red panel.
//
// Reads the LIVE resolution, not the boot one, so the condition clears the
// moment a probe answers rather than on the next restart.
func capabilitiesResolved(live *chOptLive) health.CapabilitiesResolvedFunc {
	return func() (bool, string) {
		if !live.get().VersionFallback {
			return true, ""
		}
		return false, "clickhouse version probe has not succeeded; " +
			"optimizations resolved against the probe fallback floor"
	}
}
