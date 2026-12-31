package chclient

import (
	"context"

	"github.com/tsouza/cerberus/internal/chopt"
)

// The result_cache canary's body is capabilityCanarySQL — see its own doc for
// why it is a trivial constant SELECT rather than a real query-cache round
// trip: the canary only needs to learn whether the server's SETTINGS POLICY
// accepts the settings WithResultCacheSetting stamps on an eligible query, which ClickHouse decides (constraint / readonly enforcement)
// when it applies the per-query settings map, so a trivial body isolates the
// FORBIDDEN signal with zero dependence on any real query shape.
//
// What this canary therefore CANNOT see, and was once wrongly documented as
// covering: the query cache's BODY-dependent refusals, which ClickHouse
// raises after analysing the statement — error 704 for a non-deterministic
// function and 719 for a system table. A trivial constant SELECT triggers
// neither by construction, so no choice of canary body short of every real
// emitted shape could gate them. Those refusals are handled where they
// belong instead — at the stamp, by co-sending
// SettingQueryCacheNondeterministicFunctionHandling and
// SettingQueryCacheSystemTableHandling so a refusal costs a cache miss rather than the query (see result_cache.go and cerberus issue
// #2895). The probe keeps exactly the one job it can actually do.

// resultCacheProbeTTLSeconds is the query_cache_ttl the boot canary stamps
// alongside use_query_cache=1. Its value is otherwise irrelevant — the
// canary body never runs long enough to populate or expire a cache entry —
// but ClickHouse validates the setting's TYPE (a non-negative integer) when
// it applies the per-query settings map, so the probe must send something
// well-formed rather than an arbitrary sentinel that could itself trip a
// spurious rejection unrelated to use_query_cache.
const resultCacheProbeTTLSeconds = 1

// ProbeResultCacheCapability runs the boot-time capability canary once and
// classifies whether the connected ClickHouse server will accept the
// query-result-cache settings (WithResultCacheSetting) cerberus
// stamps on an eligible read path. It mirrors ProbeTSGridCapability exactly
// — the same tri-state classification (canaryErrAnswer), the
// same "never returns an error" contract — but probes a DIFFERENT setting:
// the result-cache family is long-stable (unlike the ts-grid experimental
// gate, no ClickHouse version floor above cerberus's minimum supported version is at
// stake), so what this canary catches is not "too old" but a
// hardened/constrained deployment profile that pins or forbids
// use_query_cache, or a server whose query cache is disabled entirely
// (query_cache_max_size_in_bytes=0) — either of which answers with a typed
// rejection rather than silently ignoring the stamped settings. It is the
// result_cache canary (ResultCacheCanary) run on its own; cmd/cerberus runs
// ResultCacheCanary through ProbeFleet alongside TSGridCanary and hands the
// fleet's verdict to chopt.Resolve as Config.ResultCacheCapability.
//
// Because the canary stamps the SAME use_query_cache=1 setting a real
// eligible query does, queryContext's generic resultCacheStamped detection
// also wires the ProfileEvents observer onto this probe's own trivial
// SELECT, so ResultCacheStats picks up a near-zero amount of probe traffic
// (one dispatch at boot, then one per chOptReprobeInterval tick) alongside
// real dashboard queries. Negligible next to real query volume and not worth
// a second, probe-suppressing code path.
func (c *Client) ProbeResultCacheCapability(ctx context.Context) chopt.Capability {
	return ResultCacheCanary().probe(ctx, c).verdict
}
