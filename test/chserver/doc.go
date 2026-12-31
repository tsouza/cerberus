// Package chserver holds the real-ClickHouse evidence for server-side
// mechanisms cerberus relies on but cannot implement itself: the query
// condition cache's result equivalence, the server's cancellation of
// CPU-bound expressions cerberus emits, the read-back of an aggregation
// that spills its GROUP BY over cerberus's canonical series key, the
// query-analyzer posture native-histogram queries run under on each release
// line, the first release accepting each defect gate's setting, the first
// release knowing each droppable setting, the settings of the engine's
// floor-known stamp class on every release cerberus starts against, and the client's
// answer to a node too old for a setting or function it sends, the external
// DISTINCT a structural TraceQL query spills through once the distinct_spill
// threshold is stamped, and the classic-histogram quantile's answers and
// refusals against the 1 GiB query memory cap: its per-series window ceiling
// and the cap's own refusal of a window stage or bucket merge too large for
// it, and the native kernels' detection and self-check, on a server without the
// module, with another one and with this build's, and the answers they give
// against the generated SQL's, and the rows the joins of a chained vector
// binary make on a server that reorders joins. Every test boots pinned
// clickhouse/clickhouse-server builds — the boot floor (24.8, below the minimum supported version, which cerberus
// still starts against), the minimum supported line, builds a known upstream
// defect affects, and builds
// carrying its fix — under container CPU and memory limits, drives
// cerberus-emitted shapes through the production handlers and client, and
// checks the observed server behaviour against the version policy
// internal/chopt records for that build.
//
// Two tests measure cerberus's own statement cost rather than a server
// mechanism. A LogQL label filter behind several pipeline stages must plan in
// time linear in the stages. The Loki compatibility lane's unwrap query, sent as many at once
// as the lane's driver sends, must answer within the driver's request timeout
// on a server bounded to a fraction of one CPU.
//
// The real-server tests carry the `integration` build tag (Docker required)
// and run in the ch-server-safety job of strict-scan.yml through
// `just ch-server-safety-integration`. The cancellation probes' judging logic
// — where a request deadline lands and the separation verdict — is untagged,
// and its tests run in the unit lane against a modelled query.
package chserver
