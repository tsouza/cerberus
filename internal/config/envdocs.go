package config

import (
	"fmt"
	"os"
	"time"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
)

const envDocGroupOTLP = "Self-telemetry (OTLP export)"

// EnvDoc is one row of the generated configuration reference. Key is the
// literal CERBERUS_* environment-variable name (identical to the viper key);
// Type and Desc are the hand-authored, code-reviewed documentation prose;
// Group names the section the key is rendered under. The Default column is
// NOT stored here on purpose - it is read LIVE from the viper loader by
// DocDefault so the documented default can never disagree with the runtime
// one. Key/Type/Desc/Group are reviewed once in code; that is what keeps the
// generated docs/configuration.md readable while its structure and defaults
// stay generated.
type EnvDoc struct {
	// Key is the CERBERUS_* env-var name (and viper key - they are the same
	// string by design).
	Key string
	// Type is the human-facing value type shown in the docs table
	// (string, bool, int, int64, duration, enum, int | bool, ...). It is the
	// documentation type, not the Go type, so it can carry the same nuance the
	// hand-written table did (e.g. an admit cap that accepts an int or a bool).
	Type string
	// Group is the section heading the key renders under. Keys sharing a Group
	// are emitted as one markdown table, in envDocs order.
	Group string
	// Desc is the one-cell description. It is plain markdown (inline code, bold)
	// and must stay single-line so the generated table row is well-formed.
	Desc string
}

// envDocGroup is a section of the generated reference: a Group name (matched
// against EnvDoc.Group) plus an optional Intro paragraph rendered above the
// table. The order of envDocGroups is the order sections appear in the
// generated document. Every EnvDoc.Group MUST appear here exactly once, and
// every group here MUST own at least one EnvDoc - TestEnvDocsCoverAllKeys and
// the generator both enforce that, so a new key with an unknown group fails
// before the doc gate.
type envDocGroup struct {
	Name  string
	Intro string
}

// The most-repeated Group names and Type tags below (each an EnvDoc field
// value typed dozens of times across the individual key rows further down
// this file) are named constants so a typo in one row fails to compile
// instead of silently creating an ungrouped key TestEnvDocsCoverAllKeys
// would otherwise have to catch at test time rather than build time.
const (
	groupHTTPServer         = "HTTP server"
	groupHTTPTLS            = "HTTP server mTLS"
	groupClickHouseConn     = "ClickHouse connection"
	groupConnectionPool     = "Connection pool"
	groupQueryLimitsAndMem  = "Query limits and memory"
	groupSchemaProvisioning = "Schema provisioning"
	groupClickHouseOptimize = "ClickHouse optimizations"
	docTypeDuration         = "duration"
)

// envDocGroups defines the section order and per-section prose for the
// generated configuration reference. The Intro text is migrated verbatim from
// the previously hand-written docs/configuration.md so nothing readable is
// lost; the per-key tables below it are generated.
var envDocGroups = []envDocGroup{
	{
		Name: groupHTTPServer,
		Intro: "A single listener serves all three upstream APIs plus the health probes; there\n" +
			"is no separate admin port. See [`operations.md`](operations.md#port-binding)\n" +
			"for the port-binding contract (including h2c + gRPC on the same socket).\n\n" +
			"The timeout knobs map 1:1 to `http.Server` fields. `ReadTimeout` and\n" +
			"`WriteTimeout` default to `0` (unlimited) deliberately: the Loki `/tail`\n" +
			"WebSocket and long `query_range` matrix responses stream for an unbounded\n" +
			"duration and a non-zero server-side write deadline would sever them\n" +
			"mid-response. `ReadHeaderTimeout` (the promoted 5s) still bounds slow-header\n" +
			"attacks; `IdleTimeout` reclaims idle keep-alive connections.",
	},
	{
		Name:  groupHTTPTLS,
		Intro: "Set `CERBERUS_HTTP_TLS_ENABLED=true` and supply all three PEM files. See [client certificates](operations.md#client-certificates) for the listener and probe configuration.",
	},
	{
		Name: groupClickHouseConn,
		Intro: "ClickHouse is the only mandatory backing service, reached exclusively through\n" +
			"these connection inputs. `CERBERUS_CH_ADDR` accepts a comma-separated list of\n" +
			"hosts for a replicated / sharded cluster; with more than one host the driver\n" +
			"selects per `CERBERUS_CH_CONN_OPEN_STRATEGY`. The protocol defaults to the\n" +
			"native binary protocol (port 9000); set `CERBERUS_CH_PROTOCOL=http` for the\n" +
			"HTTP protocol (port 8123) when only 8123 is reachable. Every knob below is\n" +
			"unset-by-default to the exact connection cerberus has always opened - setting\n" +
			"none of them is byte-identical to the pre-knob behaviour.",
	},
	{
		Name: "ClickHouse TLS / mTLS",
		Intro: "Set `CERBERUS_CH_TLS_ENABLED=true` to dial ClickHouse over TLS. The TLS\n" +
			"sub-knobs are inert (and **rejected at startup**) unless TLS is enabled - a\n" +
			"silently-ignored TLS config is a security footgun. For mutual TLS supply both\n" +
			"`_TLS_CERT_FILE` and `_TLS_KEY_FILE` (a lone one is rejected). `_TLS_CA_FILE`\n" +
			"pins a custom CA bundle; `_TLS_SERVER_NAME` overrides the verified hostname\n" +
			"(SNI). `_TLS_INSECURE_SKIP_VERIFY=true` disables certificate verification\n" +
			"entirely and is **rejected in combination with** `_TLS_CA_FILE` or\n" +
			"`_TLS_SERVER_NAME` (skip-verify ignores both - the combo is incoherent).",
	},
	{
		Name: "ClickHouse HTTP-protocol knobs",
		Intro: "Consulted only under `CERBERUS_CH_PROTOCOL=http`; setting any of them under\n" +
			"`native` is **rejected at startup** (they would be silently ignored).\n\n" +
			"HTTP redirects are not followed: a redirect response fails the query. Set\n" +
			"`CERBERUS_CH_ADDR` and `CERBERUS_CH_HTTP_URL_PATH` to the final endpoint.",
	},
	{
		Name: groupConnectionPool,
		Intro: "The connection-count defaults reproduce clickhouse-go/v2's previously-implicit\n" +
			"pool sizing verbatim, made explicit so the sharded-pushdown solver can raise the\n" +
			"ceiling for fan-out rather than inherit a hidden driver default. The\n" +
			"connection-lifetime default departs deliberately (see the row below) so a stale\n" +
			"conn to a restarted ClickHouse backend is recycled fast. When the pool is\n" +
			"exhausted an acquire blocks up to `CERBERUS_CH_DIAL_TIMEOUT` and then fails with\n" +
			"a breaker-neutral acquire-timeout (a local pool-sizing signal, not a\n" +
			"ClickHouse-health failure).\n\n" +
			"TCP keepalive (`CERBERUS_CH_KEEPALIVE_*`, on by default) is the primary\n" +
			"recovery mechanism after a ClickHouse restart: the kernel probes idle sockets\n" +
			"and tears down a connection to a force-killed pod within roughly\n" +
			"`IDLE + INTERVAL x COUNT` (~25s at the defaults), so the next query fails fast\n" +
			"with a broken-conn error that is retried and evicted instead of blocking on a\n" +
			"half-open socket. Probes fire only on idle connections, so long streaming\n" +
			"queries are never interrupted. `CERBERUS_CH_CONN_MAX_LIFETIME` is the\n" +
			"age-eviction backstop if keepalive is disabled.",
	},
	{
		Name:  groupQueryLimitsAndMem,
		Intro: "Per-query wall-clock, memory, and sample budgets. A query crossing any cap gets a breaker-neutral typed rejection rather than holding an admit slot and pooled connection unbounded.",
	},
	{
		Name: "Circuit breaker",
		Intro: "Every ClickHouse-touching call is guarded by a per-`Client` circuit breaker.\n" +
			"The defaults reproduce the pre-tunable hardcoded values exactly, so\n" +
			"out-of-the-box behaviour is unchanged. Pool-acquire timeouts,\n" +
			"`MEMORY_LIMIT_EXCEEDED` rejections, and client-cancelled requests are treated\n" +
			"as breaker-neutral and never advance the failure count. Set\n" +
			"`CERBERUS_CH_BREAKER_ENABLED=false` to disable the breaker entirely. See\n" +
			"[`operations.md`](operations.md#clickhouse-circuit-breaker) for the full state\n" +
			"machine.",
	},
	{
		Name: "Admission control",
		Intro: "Each of the three API heads can be fronted by a counted semaphore that caps\n" +
			"simultaneous in-flight requests. Requests above the cap are rejected with HTTP\n" +
			"503 + `Retry-After: 1` so well-behaved clients back off and ClickHouse stays out\n" +
			"of overload. Tempo's cap is half of Prom / Loki because trace queries are\n" +
			"typically the heaviest per-call.\n\n" +
			"The Loki head's `/tail` WebSocket draws on its OWN budget,\n" +
			"`CERBERUS_ADMIT_TAIL`, because it bounds a different quantity: an ordinary\n" +
			"request holds its slot for milliseconds, whereas a tail holds one from the\n" +
			"WebSocket upgrade until the client disconnects. Sharing one semaphore would\n" +
			"let idle Live-tail panels ratchet the Loki head to zero free slots and 503\n" +
			"every query on the replica, so the two budgets are sized and exhausted\n" +
			"independently.\n\n" +
			"`CERBERUS_ADMIT_{PROM,LOKI,TEMPO,TAIL}` each accept **either** a non-negative\n" +
			"integer cap **or** a boolean alias: `true` enables that budget at its\n" +
			"conservative default cap, `false` (or `0`) leaves it unlimited, and a positive\n" +
			"integer pins an exact cap. A negative or unparseable value is rejected at\n" +
			"startup. `CERBERUS_ADMIT_DISABLED` is a separate master switch that turns every\n" +
			"budget off at once.",
	},
	{
		Name:  "Logging",
		Intro: "Cerberus's own structured logging (stdlib `log/slog`). The same records that print to stderr also bridge to OTLP when self-telemetry is enabled (see below).",
	},
	{
		Name: envDocGroupOTLP,
		Intro: "The OpenTelemetry exporter configuration. When `CERBERUS_OTLP_ENDPOINT` is empty\n" +
			"cerberus keeps direct export dormant while the always-on Prometheus `/metrics`\n" +
			"endpoint remains available. Standard `OTEL_EXPORTER_OTLP_*` env vars are\n" +
			"also honored by the OTel Go SDK and merge with these. See\n" +
			"[`observability.md`](observability.md) for the full self-observability contract.",
	},
	{
		Name: groupSchemaProvisioning,
		Intro: "The auto-create hook (off by default) runs the idempotent OTel-CH exporter DDL\n" +
			"at startup before HTTP serving begins. Every knob below shapes that DDL and is\n" +
			"a no-op unless `CERBERUS_AUTO_CREATE_SCHEMA=true`. `CERBERUS_REQUIREMENTS_CHECK`\n" +
			"gates the boot-time version + schema-shape preflight that runs after the\n" +
			"auto-create step. The schema-shape table-name overrides\n" +
			"(`CERBERUS_SCHEMA_*_TABLE`, config file `schema.metrics.*Table` /\n" +
			"`schema.logs.table` / `schema.traces.table`) and the Prometheus resource-label\n" +
			"allowlist (`CERBERUS_PROM_RESOURCE_LABELS`, config file\n" +
			"`prom.resourceLabels`) take their defaults from `internal/schema` rather than\n" +
			"from this loader, and are documented in\n" +
			"[`observability.md`](observability.md#schema-shape-overrides).",
	},
	{
		Name: groupClickHouseOptimize,
		Intro: "The ClickHouse-optimization suite: an auto-picker that enables the\n" +
			"server-supported, auto-eligible optimizations for the connected ClickHouse\n" +
			"version (including the native `timeSeries*ToGrid` aggregates on a capable\n" +
			"server — their maturity stays \"experimental\", but auto-eligibility is a\n" +
			"separate axis), an\n" +
			"enforcing/permissive policy for explicitly-requested features, a per-query\n" +
			"instrumentation layer, and an async performance-corpus reconciler. The\n" +
			"canonical spec lives in\n" +
			"[`clickhouse-optimizations.md`](clickhouse-optimizations.md); this section is\n" +
			"the env-var reference. Individual optimizations (e.g. `aggregation_in_order`,\n" +
			"`condition_cache`, `columnar_result_decode`) have no standalone env var - they\n" +
			"are reached only through the `CERBERUS_CH_OPTIMIZATIONS` list.",
	},
	{
		Name: "Experimental flags",
		Intro: "`CERBERUS_EXPERIMENTAL_TS_GRID_RANGE` is soft-deprecated in favour of\n" +
			"`CERBERUS_CH_OPTIMIZATIONS` (list `ts_grid_range`). It is re-routed through the\n" +
			"optimization resolver and remains honoured for backward compatibility:\n" +
			"explicit `true` force-enables `ts_grid_range` (subject to version + mode),\n" +
			"explicit `false` force-disables it, unset has no effect. It **requires\n" +
			"ClickHouse >= 25.9** (the left-open window fix, PR #86588). See\n" +
			"[`clickhouse-optimizations.md`](clickhouse-optimizations.md#legacy-alias-cerberus_experimental_ts_grid_range).",
	},
	{
		Name:  "Loki streaming",
		Intro: "",
	},
	{
		Name:  "Loki metadata",
		Intro: "",
	},
}

// envDocs is the hand-authored metadata for every CERBERUS_* key the viper
// loader resolves. There is exactly one entry per allEnvKeys member (enforced
// by TestEnvDocsCoverAllKeys). The Type/Group/Desc are hand-authored so the
// generated document reads well; the Default column and the table structure
// are generated, so the documented default can never drift from the runtime
// default.
var envDocs = []EnvDoc{
	// --- HTTP server ---
	{envHTTPAddr, "string", groupHTTPServer, "HTTP listen address for the Prom / Loki / Tempo APIs and the `/healthz` / `/readyz` probes."},
	{envHTTPTLSEnabled, "bool", groupHTTPTLS, "Enable TLS 1.3 and require trusted client certificates on all routes except GET and HEAD /healthz and /readyz."},
	{envHTTPTLSCertFile, "string", groupHTTPTLS, "PEM server certificate chain, leaf first."},
	{envHTTPTLSKeyFile, "string", groupHTTPTLS, "PEM private key matching the server certificate."},
	{envHTTPTLSClientCAFile, "string", groupHTTPTLS, "PEM trust bundle for incoming client certificates. Independent of ClickHouse TLS."},
	{envHTTPReadTimeout, docTypeDuration, groupHTTPServer, "Whole-request read deadline (headers + body). `0` = unlimited (streaming-safe)."},
	{envHTTPReadHdrTimeout, docTypeDuration, groupHTTPServer, "Request-header read deadline. Must be `<=` `CERBERUS_HTTP_READ_TIMEOUT` when that is `> 0`. `0` falls back to `CERBERUS_HTTP_READ_TIMEOUT`, and is unlimited when that is `0` too."},
	{envHTTPWriteTimeout, docTypeDuration, groupHTTPServer, "Response write deadline. `0` = unlimited - required so `/tail` + long matrices stream uninterrupted."},
	{envHTTPIdleTimeout, docTypeDuration, groupHTTPServer, "Idle keep-alive connection lifetime. `0` falls back to `CERBERUS_HTTP_READ_TIMEOUT`, and holds an idle connection open indefinitely when that is `0` too."},
	{envHTTPMaxHeaderBytes, "size", groupHTTPServer, "Max request header size in bytes. Accepts a raw byte integer (e.g. `1048576`) **or** a humanized size (`1Mi`, `512Ki`, `1M`); the raw-integer form is unchanged for backward compatibility. `0` leaves Go's 1 MiB default."},
	{envHTTPMaxBodyBytes, "size", groupHTTPServer, "Max inbound HTTP request body size, applied via `http.MaxBytesReader` on the Prom / Loki / Tempo HTTP paths (the gRPC path is unaffected). Accepts a raw byte integer **or** a humanized size (`4Mi`, `1M`). Default `4Mi`; `0` disables the cap."},
	{envDebugPProf, "bool", groupHTTPServer, "Mount the `net/http/pprof` debug endpoints (`/debug/pprof/*`) on the HTTP listener. **Off by default** - opt-in only, so the profiling surface never ships open in production."},
	{envEnabledHeads, "string", groupHTTPServer, "Comma-separated subset of query heads this process serves: `prom`, `loki`, `tempo` (case-insensitive). Default (all three) preserves full backward compatibility. A subset skips building **and** mounting the disabled heads' handler/client/limiter (and the Tempo gRPC service) so one head can run isolated in its own process/cgroup; `/healthz` + `/readyz` stay served in every mode. An unknown head or an empty list fails startup."},

	// --- ClickHouse connection ---
	{envCHAddr, "string", groupClickHouseConn, "ClickHouse endpoint(s). Comma-separated for multiple hosts (each trimmed; at least one required)."},
	{envCHDataShards, "int", groupClickHouseConn, "**EXPERIMENTAL.** Number of ClickHouse DATA shards behind this deployment's `Distributed` tables (`chopt.ClusterTopology.DataShardCount`). `1` (default) means a single logical dataset. Any value `> 1` requires `CERBERUS_EXPERIMENTAL_DISTRIBUTED_MODE=true` or startup fails — multi-shard routing is experimental and off by default (epic #3074). When enabled, the ClickHouse client's own data-shard fan-out admission gate bounds aggregate ClickHouse-side fan-out from this value for every dispatch it makes (both the ordinary query path and the sharded-pushdown solver's own split dispatches), and apportions `CERBERUS_CH_QUERY_MAX_MEMORY` by this same value for every query the solver does not split. Must be `>= 1`, and the gate's effective cap (`CERBERUS_SOLVER_DATA_SHARD_FANOUT_CAP`, else `CERBERUS_CH_MAX_OPEN_CONNS`) must be `>=` this value or startup fails — a narrower cap would serialise every dispatch at full-cap weight and bound nothing."},
	{envExperimentalDistributedMode, "bool", groupClickHouseConn, "**EXPERIMENTAL — off by default.** Explicit opt-in for ClickHouse `Distributed`-table multi-shard routing (epic #3074): `CERBERUS_CH_DATA_SHARDS > 1` refuses to start unless this is `true`. The multi-shard path is not production-supported — its admission-control ceiling (`DataShardFanoutCap`) is enforced per cerberus process, so at more than one cerberus replica the real cluster-wide ceiling is `replicas x cap` unless the chart's `clickhouse.bundled.dataShards.fanoutCap` budget is set, which the chart apportions across the effective replica count into this per-process cap; the `datashard` e2e lane is informational only. Leave `false` unless evaluating the feature; the default single-data-shard path and the replication path (`clickhouse.bundled.replicas`) are unaffected either way."},
	{envCHDataShardFanoutCapOverride, "int", groupClickHouseConn, "Overrides the ClickHouse client's data-shard fan-out admission gate's resolved cap (default: this client's own `CERBERUS_CH_MAX_OPEN_CONNS`). Inert whenever `CERBERUS_CH_DATA_SHARDS <= 1`. Must be `> 0` when set, and the effective cap (this value, else `CERBERUS_CH_MAX_OPEN_CONNS`) must be `>= CERBERUS_CH_DATA_SHARDS` or startup fails."},
	{envCHDatabase, "string", groupClickHouseConn, "ClickHouse database name. Matches the upstream OTel ClickHouse exporter default; `AUTO_CREATE_SCHEMA` creates it (idempotently) if absent."},
	{envCHUsername, "string", groupClickHouseConn, "ClickHouse user."},
	{envCHPassword, "string", groupClickHouseConn, "ClickHouse password. Source from a secret, never commit."},
	{envCHDialTimeout, docTypeDuration, groupClickHouseConn, "ClickHouse dial timeout. `0` leaves the clickhouse-go driver's own 30s default in place."},
	{envCHProtocol, "enum", groupClickHouseConn, "Wire protocol: `native` (port 9000) or `http` (port 8123). The HTTP-only knobs below require `http`."},
	{envCHConnOpenStrategy, "enum", groupClickHouseConn, "Multi-host selection: `in_order` (try hosts in order) or `round_robin` (rotate). Pointless but benign with a single host."},
	{envCHReadTimeout, docTypeDuration, groupClickHouseConn, fmt.Sprintf("Socket read ceiling. Unset - or `0` - derives it from `CERBERUS_QUERY_TIMEOUT`. When set `> 0` it must be `>=` `CERBERUS_QUERY_TIMEOUT`. Either way it is no earlier than the query budget's context backstop, `%s` past `CERBERUS_QUERY_TIMEOUT`, so a query ClickHouse cannot interrupt fails as a timeout, not a socket error. clickhouse-go has no write-timeout knob.", chclient.BackstopTimeout(0))},
	{envCHCompression, "enum", groupClickHouseConn, "Wire compression: `none`, `lz4`, or `zstd`."},
	{envCHCompressionLevel, "int", groupClickHouseConn, "Compression level. `0` = method default. Requires a method. lz4: `0..12`; zstd: `1..22`."},
	{envCHBlockBufferSize, "int", groupClickHouseConn, "Per-connection block buffer count (`0` -> driver default 2; valid `1..255`)."},
	{envCHMaxComprBuffer, "size", groupClickHouseConn, "Compression buffer cap in bytes. Accepts a raw byte integer **or** a humanized size (`16Mi`, `10M`); the raw-integer form is unchanged for backward compatibility. `0` -> driver default 10 MiB; otherwise `> 0`."},
	{envCHFreeBufOnRelease, "bool", groupClickHouseConn, "Drop the preserved memory buffer after each query (lower steady-state memory, less buffer reuse)."},
	{envCHDebug, "bool", groupClickHouseConn, "clickhouse-go legacy stdout debug logging. Noisy; local diagnosis only."},

	// --- ClickHouse TLS / mTLS ---
	{envCHTLSEnabled, "bool", "ClickHouse TLS / mTLS", "Dial ClickHouse over TLS. Required for any other TLS sub-knob."},
	{envCHTLSCAFile, "string", "ClickHouse TLS / mTLS", "PEM CA bundle path. A set-but-unreadable path fails fast."},
	{envCHTLSCertFile, "string", "ClickHouse TLS / mTLS", "Client certificate (mTLS). Must be set together with the key file."},
	{envCHTLSKeyFile, "string", "ClickHouse TLS / mTLS", "Client private key (mTLS). Must be set together with the cert file."},
	{envCHTLSServerName, "string", "ClickHouse TLS / mTLS", "Verified server hostname / SNI override."},
	{envCHTLSSkipVerify, "bool", "ClickHouse TLS / mTLS", "Skip certificate verification. Incompatible with CA / server-name knobs."},

	// --- ClickHouse HTTP-protocol knobs ---
	{envCHHTTPHeaders, "string", "ClickHouse HTTP-protocol knobs", "Extra HTTP request headers, `k=v,k2=v2` (e.g. multi-tenant IDs)."},
	{envCHHTTPURLPath, "string", "ClickHouse HTTP-protocol knobs", "Extra URL path prefix for HTTP requests."},
	{envCHHTTPMaxConns, "int", "ClickHouse HTTP-protocol knobs", "`http.Transport` per-host connection cap (`0` -> driver default)."},
	{envCHHTTPProxyURL, "string", "ClickHouse HTTP-protocol knobs", "HTTP proxy URL (absolute, with scheme + host)."},

	// --- Connection pool ---
	{envCHMaxOpenConns, "int", groupConnectionPool, "Total pooled ClickHouse connections (busy + idle). Must be > 0."},
	{envCHMaxIdleConns, "int", groupConnectionPool, "Idle ClickHouse connections kept warm for reuse. Must be > 0."},
	{envCHConnMaxLifetime, docTypeDuration, groupConnectionPool, "Max age of a pooled connection before it is recycled. Age-eviction backstop for a stale conn to a restarted backend (keepalive is the primary mechanism). Must be > 0."},
	{envCHKeepAliveEnabled, "bool", groupConnectionPool, "Enable TCP keepalive on ClickHouse connection sockets so the kernel detects a dead peer after a restart."},
	{envCHKeepAliveIdle, docTypeDuration, groupConnectionPool, "Idle time before the first keepalive probe. Must be > 0 when keepalive is enabled."},
	{envCHKeepAliveInterval, docTypeDuration, groupConnectionPool, "Gap between successive keepalive probes. Must be > 0 when keepalive is enabled."},
	{envCHKeepAliveCount, "int", groupConnectionPool, "Unanswered keepalive probes before the socket is declared dead. Must be > 0 when keepalive is enabled."},

	// --- Query limits and memory ---
	{envCHQueryMaxMemory, "size", groupQueryLimitsAndMem, "Per-query ClickHouse memory cap (`max_memory_usage` on every data-plane query; DDL exempt). Accepts a raw byte integer (e.g. `1073741824`) **or** a humanized size (`2Gi`, `512Mi`, `1G`); the raw-integer form is unchanged for backward compatibility. 1 GiB default. `0` leaves it unset. A query over the cap gets a breaker-neutral resource-exhausted rejection (Prom 422 / Loki 400 / Tempo 422)."},
	{envQueryMaxSamples, "int64", groupQueryLimitsAndMem, "Per-query sample budget, mirroring Prometheus `--query.max-samples`. Enforced three ways: it aborts a result-set drain that crosses the budget; it derives the per-request Go-heap byte ceiling a PromQL sample drain runs under (the row count is a poor proxy for bytes on a native-histogram result, whose every row owns two bucket ladders); **and** it rejects a PromQL subquery whose anchor grid (`OuterRange/Step`) alone would exceed it — before any SQL runs, with the same `too many samples` 422 (the drain sees ~1 row/series for an instant reducer, so it can't catch the subquery-intermediate blowup). It is the only bound on cerberus-process heap (unlike `max_memory_usage`, which ClickHouse enforces server-side), so `0` does **not** disable it — `0` is coerced back to the default and logs a startup warning. Disabling requires an explicit `-1`, which logs a loud startup warning that the process-OOM backstop is off."},
	{envQueryTimeout, docTypeDuration, groupQueryLimitsAndMem, "Per-query wall-clock cap, stamped as ClickHouse `max_execution_time` (with `timeout_overflow_mode=throw`) on every data-plane query; DDL exempt. Mirrors Prometheus `--query.timeout`. The `?timeout=` query param min's against this per request. Also derives the driver-level socket `ReadTimeout`. `0` disables both."},
	{envTempoStructuralTwoPhase, "bool", groupQueryLimitsAndMem, "Split eligible TraceQL structural searches (`A >> B`, `A << B`, `A !>> B`, and a `select(...)` pipe over them) into a narrow top-N search phase then a wide hydrate restricted to those traces, bounding the wide span projection that OOMs on a dense descendant side. **On by default**; `false` runs those searches (a recursive relation at the top of the query, alone or under a `select(...)`) as the traditional single wide query, which returns only their matching spans inside the request window (see `CERBERUS_TEMPO_MAX_TRACE_DURATION`); every other search shape is unaffected."},
	{envTempoMaxTraceDuration, docTypeDuration, groupQueryLimitsAndMem, "The longest trace the TraceQL head assumes. Everything a trace is evaluated against — every per-trace value (`rootName`, `rootServiceName`, `traceDuration`, and the per-trace cohort of a spanset aggregate used as an operand of a spanset operation), the partner spans, root walk and closure of a structural relation, and the nested-set numbering, on `/api/search` and on the metrics endpoints — is read from the trace's spans inside the query window widened by this duration on both sides, so a trace no longer than it resolves its root identity, duration, structure and numbering from the whole trace even when its root span starts before the window or the trace ends after it. A trace longer than this is clipped at the widened edges: a root span earlier than `start - <this>` reads as absent (`rootName` and `rootServiceName` read `\"\"`), and `traceDuration` covers only the part inside the widened window. A windowed `/api/search` chooses its traces from their matching spans inside the window, then returns every matching span of each chosen trace inside the widened window. The spans a metrics query counts, and the spans a spanset aggregate at the top of the query counts, still come from the window itself. Raising it widens every per-trace scan by twice the increase; `0` reads per-trace values and search spans from the window alone. See [`operations.md`](operations.md#maximum-trace-duration)."},
	{envTempoMaxQueryExprSize, "size", groupQueryLimitsAndMem, "The longest TraceQL expression, in bytes, `/api/search`, `/api/metrics/query_range`, `/api/metrics/query`, their gRPC streaming RPCs and the `migrate` explain preview accept, mirroring Tempo's query-frontend `max_query_expression_size_bytes`. A longer query (`q` over HTTP, `Query` over gRPC) is refused before it is parsed, with 400 (gRPC `InvalidArgument`) and Tempo's message `TraceQL expression exceeds the configured maximum size of <n> bytes, reduce the query expression size or contact your system administrator`. Accepts a raw byte integer **or** a humanized size (`128Ki`, `1Mi`). Default `131072` (128 KiB), Tempo's default; must be `> 0`."},
	{envPromMetadataLookback, docTypeDuration, groupQueryLimitsAndMem, "How far back a **windowless** Prom metadata-discovery request (`/api/v1/labels`, `/api/v1/label/<l>/values`, `/api/v1/series` with no `start`/`end` — the Grafana variable-refresh shape) scans. Requests that supply either bound are honored verbatim and ignore this. Write it as your retention: `90d` and `2160h` are the same value. `0` (the default) uses a conservative 14d fallback. This is the ONLY way to tell cerberus your real retention — the schema-provisioning TTL knobs are not evidence of it (they are a no-op unless auto-create is on, and their `CREATE TABLE IF NOT EXISTS` never touches a table your collector already created). Set it to your real retention when that exceeds the fallback, or discovery silently omits metrics quiet for longer than the fallback. The cost runs the other way: raising it never drops results but does widen the scan — the resource-label arm reads the fact table over the whole window."},
	// Why the 24h default, and why the bound exists at all: unbounded, the
	// prefix reconstruction scanned a metric's ENTIRE retention on every
	// rate()/increase() query against any Sum-typed counter whose table
	// carries an AggregationTemporality column, Cumulative-temporality series
	// included (the reconstructed value is provably unused for them) — the
	// incident this default fixed. OTel collectors accumulating DELTA sums
	// typically reset on restart/redeploy, so a day's lookback captures the
	// overwhelming majority of genuine resets while keeping the scan
	// retention-independent. The approximation is near-irrelevant where
	// DELTA-temporality Sum data is rare (well under 1% of rows in a real
	// production otel_metrics_sum table) but is a real, fleet-wide semantic
	// approximation wherever DELTA temporality genuinely appears — which is
	// what the exact mechanism behind CERBERUS_DELTA_PREFIX_READ_ENABLED
	// (issue #2389) exists for.
	{envDeltaPrefixLookback, docTypeDuration, groupQueryLimitsAndMem, "How far before a `rate()`/`increase()` window's start cerberus reconstructs a DELTA-temporality OTel Sum counter's pre-window cumulative level, needed only for Prometheus's counter-reset/extrapolation-**boundary** correction — never for the `rate()`/`increase()` value itself, which always comes from in-window samples alone. Raising it improves boundary-correction precision for long-lived DELTA counters at the cost of scan size; `0` removes the bound and scans the metric's entire retention. This is the FALLBACK mechanism: a deployment that has opted into the exact read path (`CERBERUS_DELTA_PREFIX_READ_ENABLED=true`) does not consult this knob at all; every other deployment uses this approximation."},
	// Why this is a separate flag from CERBERUS_SCHEMA_DELTA_PREFIX_ENABLED:
	// that flag only says the table + materialized view exist, not that their
	// one-time historical backfill has run and been verified. Reusing one
	// flag for both would flip the read path live mid-backfill and silently
	// UNDER-count long-lived DELTA counters — the exact bug class the
	// mechanism (issue #2389) exists to fix.
	{envDeltaPrefixReadEnabled, "bool", groupQueryLimitsAndMem, "Query-path consumption gate for the exact, retention-independent DELTA-temporality prefix-reconstruction mechanism: `true` reconstructs a DELTA counter's pre-window cumulative level by reading the operator-provisioned DELTA-prefix aggregate table (`schema.Metrics.DeltaPrefixTable`) instead of the `CERBERUS_DELTA_PREFIX_LOOKBACK`-bounded approximation. Separate from `CERBERUS_SCHEMA_DELTA_PREFIX_ENABLED`, which only provisions the table + materialized view. `false` (the default) keeps the lookback approximation. Set `true` only after completing AND verifying the one-time `cerberus schema delta-prefix-backfill` pass (see docs/operations.md's DELTA-prefix runbook)."},
	// Why an operator override exists for this bound: it has already needed
	// a real production deployment's traffic to force a mid-release
	// recalibration (issues #2651/#2653), and raising it in config unblocks
	// traffic immediately. The shipped default is the real-ClickHouse
	// calibration in internal/chsql/range_bucket_grid_native_bound.go
	// (issues #2486/#2522/#2651). `0` coerces to the default rather than
	// disabling, mirroring CERBERUS_QUERY_MAX_SAMPLES: a zero row-count
	// ceiling would reject every query outright.
	{envRBGNMaxRows, "int64", groupQueryLimitsAndMem, "Overrides axis1 of internal/chsql's RangeBucketGridNative resource bound (`maxRangeBucketGridNativeRows`) — the groups-times-anchors ceiling protecting the ClickHouse-native classic-histogram rate grid `histogram_quantile` lowers to. The default is the shipped, real-ClickHouse-calibrated value (`internal/chsql/range_bucket_grid_native_bound.go`). `0` does **not** disable the bound — it coerces back to the default with a startup warning. Raising it forfeits the shipped default's measured safety margin: verify the deployment's own ClickHouse can sustain the new ceiling (with spill settings in force), or a query past it dies on ClickHouse's own `MEMORY_LIMIT_EXCEEDED` instead of the clean 422 this guard converts it into."},
	// Why the ceiling is derived from the memory cap instead of fixed: a
	// real-ClickHouse 26.6 measurement (issue #2681) put the true cliff near
	// 11.7M units at a 1 GiB cap and 103M at 6 GiB — an order of magnitude
	// apart — so the earlier fixed 400000000 was several times too permissive
	// at every cap and let oversized queries past the guard to die on
	// ClickHouse's own memory limit. Route B's per-shard bound is this value
	// divided by the shard count (issue #2705); `groups` does not shrink
	// under time-based sharding the way `anchors` does, which is why a
	// groups-dominated query's verdict is invariant to the split (issue
	// #3165).
	{envRBGNMaxDensityUnits, "int64", groupQueryLimitsAndMem, "`CERBERUS_RANGE_BUCKET_GRID_NATIVE_MAX_ROWS`'s own twin for axis2 (`maxRangeBucketGridNativeDensityUnits`) — the density-weighted `(groups x anchors) + (rawRows x width^2)` bound layered on top of axis1. Unlike axis1 this has **no fixed default**: `0` (the default) DERIVES the ceiling from `CERBERUS_CH_QUERY_MAX_MEMORY`, because the cost units it counts are a proxy for BYTES and the byte budget is itself configurable. A positive value pins the ceiling and opts out of the derivation, with the same verify-before-raising tradeoff as `CERBERUS_RANGE_BUCKET_GRID_NATIVE_MAX_ROWS`. A rejection here is evidence the failure-driven route memo acts on, so an over-tight bound routes the query to a sharded execution rather than failing it outright — **except** for a `groups`-dominated query (a wide-bucket classic histogram at high series cardinality), whose pass/fail verdict is invariant to how many shards it is split into: for that shape the override has to be sized for the metric's real, un-apportioned cost."},

	// --- Circuit breaker ---
	{envCHBreakerEnabled, "bool", "Circuit breaker", "Master switch. `false` makes the breaker a no-op (always-allow, never trips); a dead CH then surfaces as ordinary errors."},
	{envCHBreakerThreshold, "int", "Circuit breaker", "Consecutive CH-health failures within the window that trip the breaker CLOSED -> OPEN. Must be >= 1."},
	{envCHBreakerWindow, docTypeDuration, "Circuit breaker", "Rolling window over which the threshold failures must occur. Must be > 0."},
	{envCHBreakerOpenIntrvl, docTypeDuration, "Circuit breaker", "OPEN-state backoff before the breaker admits a single HALF-OPEN probe, and the `Retry-After` a breaker-open 503 advertises. Must be > 0."},

	// --- Admission control ---
	{envAdmitDisabled, "bool", "Admission control", "Disable admission control entirely, on every budget at once (handy for local development)."},
	{envAdmitProm, "int | bool", "Admission control", "Prom API in-flight cap. Integer caps the head; `true` = default cap 64; `false`/`0` = unlimited."},
	{envAdmitLoki, "int | bool", "Admission control", "Loki API in-flight cap, covering every route EXCEPT `/tail` (see `CERBERUS_ADMIT_TAIL`). Integer caps the head; `true` = default cap 64; `false`/`0` = unlimited."},
	{envAdmitTempo, "int | bool", "Admission control", "Tempo API in-flight cap. Integer caps the head; `true` = default cap 32; `false`/`0` = unlimited."},
	{envAdmitTail, "int | bool", "Admission control", "Concurrent Loki `/tail` WebSocket sessions, on a budget SEPARATE from `CERBERUS_ADMIT_LOKI`. Integer caps it; `true` = default cap 16; `false`/`0` = unlimited."},

	// --- Logging ---
	{envLogFormat, "string", "Logging", "slog handler kind: `text` (human-readable) or `json` (aggregators)."},
	{envLogLevel, "string", "Logging", "Minimum slog level: `debug`, `info`, `warn`, or `error`."},

	// --- Self-telemetry (OTLP export) ---
	{envOTLPEndpoint, "string", envDocGroupOTLP, "gRPC OTLP target for self-telemetry (e.g. `otel-collector.observability.svc:4317`). Empty disables the exporters."},
	{envOTLPInsecure, "bool", envDocGroupOTLP, "Dial the OTLP endpoint without TLS (handy for local dev / k3d)."},
	{envOTLPHeaders, "string", envDocGroupOTLP, "Comma-separated `key=value` gRPC metadata sent on every OTLP request (typically auth bearer tokens)."},
	{envOTLPTimeout, docTypeDuration, envDocGroupOTLP, "Per-request OTLP roundtrip timeout (applies to both the trace and metric exporters). `0` leaves each exporter's own default in place."},
	{envOTLPExportInterval, docTypeDuration, envDocGroupOTLP, "Metric `PeriodicReader` flush interval. The quickstart default is tuned for time-to-first-panel; deployments at scale should raise it (e.g. `60s`) to cut collector load. `0` leaves the `PeriodicReader`'s own default in place."},
	{envOTLPMetricsEnabled, "bool", envDocGroupOTLP, "Enable direct OTLP metric export. Defaults true. Does not control the always-on Prometheus `/metrics` endpoint."},
	{envOTLPLogsEnabled, "bool", envDocGroupOTLP, "Enable direct OTLP log export. Defaults true; false keeps stderr logging."},
	{envOTLPTracesEnabled, "bool", envDocGroupOTLP, "Enable direct OTLP trace export. Defaults true."},

	// --- Schema provisioning ---
	{envAutoCreateSchema, "bool", groupSchemaProvisioning, "When `true`, run the idempotent OTel-CH exporter DDL at startup before HTTP serving begins. The knobs below shape that DDL - all are no-ops unless this is `true`."},
	{envAutoCreateDatabase, "bool", groupSchemaProvisioning, "Whether the hook also creates the database (`CREATE DATABASE IF NOT EXISTS`) over a bootstrap connection to the always-present `default` db. Defaults to the value of `CERBERUS_AUTO_CREATE_SCHEMA`. Set `false` to create only the tables when the database is provisioned externally."},
	{envSchemaCluster, "string", groupSchemaProvisioning, "Render an `ON CLUSTER <name>` clause into the auto-create DDL (classic distributed-DDL clusters). With `CERBERUS_SCHEMA_DATABASE_REPLICATED=true` only the `CREATE DATABASE` carries it, so every host of the cluster attaches the Replicated database; the table DDL is replicated by the database itself."},
	{envSchemaTableEngine, "string", groupSchemaProvisioning, "Override the signal tables' engine. Empty renders `MergeTree()` - or, when `CERBERUS_SCHEMA_DATABASE_REPLICATED=true`, the bare `ReplicatedMergeTree` (no args). Set this only to pin some other non-default engine. A `Replicated*` value also tells the router-calibration corpus table that this deployment replicates, so it gets a replicating engine of its own; the expression itself is never reused for that table."},
	{envSchemaTTL, docTypeDuration, groupSchemaProvisioning, "Global default retention for every signal's tables (no TTL clause when `0`). Per-signal overrides below take precedence."},
	{envSchemaTTLMetrics, docTypeDuration, groupSchemaProvisioning, "Retention for the five metrics tables. A non-zero value overrides the global default for metrics; `0` inherits `CERBERUS_SCHEMA_TTL`."},
	{envSchemaTTLLogs, docTypeDuration, groupSchemaProvisioning, "Retention for the logs table; `0` inherits `CERBERUS_SCHEMA_TTL`."},
	{envSchemaTTLTraces, docTypeDuration, groupSchemaProvisioning, "Retention for the spans + `trace_id_ts` tables; `0` inherits `CERBERUS_SCHEMA_TTL`."},
	{envSchemaLogsBodyTTL, docTypeDuration, groupSchemaProvisioning, "Operator-opt-in COLUMN-level TTL on the logs table's `Body` column alone; `0` (the default) applies no column TTL. Must be strictly shorter than the effective logs row TTL (`CERBERUS_SCHEMA_TTL_LOGS`, or `CERBERUS_SCHEMA_TTL`). The row (severity, attributes, materialized k8s columns, trace correlation) keeps the full row TTL while `Body` empties earlier; `/query` and `/query_range` stamp `X-Cerberus-Body-TTL-Window` when a request's window crosses this boundary, since LogQL line filters / `line_format` read empty `Body` past it."},
	{envSchemaTracesEvLinksTTL, docTypeDuration, groupSchemaProvisioning, "Operator-opt-in COLUMN-level TTL on the traces spans table's `Events.Attributes` AND `Links.Attributes` Nested subcolumns (the traces sibling of `CERBERUS_SCHEMA_LOGS_BODY_TTL`); `0` (the default) applies no column TTL. Must be strictly shorter than the effective traces row TTL (`CERBERUS_SCHEMA_TTL_TRACES`, or `CERBERUS_SCHEMA_TTL`). A non-zero value requires every ClickHouse server to carry the Nested column TTL fix (" + chopt.NestedColumnTTLDefect + "): " + chopt.NestedColumnTTLFixedVersions() + ". When a server the ClickHouse fleet probe reaches lacks it, or the probe has not read every server yet, the schema apply removes the column TTL from an existing traces table whatever this value is and refuses a non-zero value, skipping the traces schema; startup fails when a reached server lacks the fix. For a Replicated database with no `CERBERUS_SCHEMA_CLUSTER`, the check also reads the database's own replicas with `clusterAllReplicas`, which needs `GRANT REMOTE ON *.* TO <cerberus user>` and, on ClickHouse 26.3 and later, `GRANT SHOW COLUMNS ON system.one TO <cerberus user>`; without them their builds count as not read. On such a server the TTL wipes or shifts the spans' other `Events.*` / `Links.*` subcolumns or leaves a part unreadable; removing it recovers neither (advisory #4550)."},
	{envSchemaDBReplicated, "bool", groupSchemaProvisioning, "Create the database with `ENGINE = Replicated(...)` so table DDL auto-replicates across the replicas that attached it (set `CERBERUS_SCHEMA_CLUSTER` so every host does). Emits a bare `ReplicatedMergeTree` table engine to replicate the data."},
	{envSchemaDBReplPath, "string", groupSchemaProvisioning, "ZooKeeper/Keeper path the Replicated engine coordinates on (e.g. `/clickhouse/databases/otel`). **Required** when `CERBERUS_SCHEMA_DATABASE_REPLICATED=true`."},
	{envSchemaDBReplShard, "string", groupSchemaProvisioning, "Shard name for the Replicated engine - defaults to the ClickHouse server `{shard}` macro."},
	{envSchemaDBReplReplica, "string", groupSchemaProvisioning, "Replica name for the Replicated engine - defaults to the ClickHouse server `{replica}` macro."},
	{envSchemaStoragePolicy, "string", groupSchemaProvisioning, "Typed shorthand for the MergeTree `storage_policy` setting on every auto-created table (the S3 / tiered-storage knob). Appended FIRST to the SETTINGS tail. Empty appends nothing. Mutually exclusive with a `storage_policy` key in `CERBERUS_SCHEMA_SETTINGS` (set it in exactly one)."},
	{envSchemaTierVolume, "string", groupSchemaProvisioning, "Storage-policy VOLUME aged parts move to — emits `TTL <age> TO VOLUME '<name>'` on every auto-created table. A multi-volume (hot/cold) `CERBERUS_SCHEMA_STORAGE_POLICY` does nothing without this: parts stay on the first (hot) volume until retention deletes them. Requires a non-zero `CERBERUS_SCHEMA_TIER_AFTER*`; the volume must belong to the table's storage policy."},
	{envSchemaTierAfter, docTypeDuration, groupSchemaProvisioning, "Global default age at which a part moves to `CERBERUS_SCHEMA_TIER_VOLUME` (no move rule when `0`). Must be shorter than the matching retention TTL. Per-signal overrides below take precedence."},
	{envSchemaTierAfterMetrics, docTypeDuration, groupSchemaProvisioning, "Tiering age for the five metrics tables; `0` inherits `CERBERUS_SCHEMA_TIER_AFTER`."},
	{envSchemaTierAfterLogs, docTypeDuration, groupSchemaProvisioning, "Tiering age for the logs table; `0` inherits `CERBERUS_SCHEMA_TIER_AFTER`."},
	{envSchemaTierAfterTraces, docTypeDuration, groupSchemaProvisioning, "Tiering age for the spans + `trace_id_ts` tables; `0` inherits `CERBERUS_SCHEMA_TIER_AFTER`."},
	{envSchemaSettings, "string", groupSchemaProvisioning, "Generic MergeTree-SETTINGS escape hatch: an ordered `k=v,k2=v2` list appended to every auto-created table's SETTINGS tail (e.g. `min_bytes_for_wide_part=0`). Numeric / boolean values render bare, others single-quoted. Empty appends nothing (byte-identical default DDL)."},
	{envSchemaDeltaPrefixEnabled, "bool", groupSchemaProvisioning, "Provision the DELTA-temporality prefix-reconstruction aggregate table + materialized view (`schema.Metrics.DeltaPrefixTable`) — a no-op unless `CERBERUS_AUTO_CREATE_SCHEMA` is ALSO `true`; auto-creating the five upstream tables does not provision this one. The MV only captures rows inserted from its own creation moment onward, so pre-existing history needs the one-time `cerberus schema delta-prefix-backfill` pass. This flag ONLY provisions the table; query answering switches over with the separate `CERBERUS_DELTA_PREFIX_READ_ENABLED` opt-in, after the backfill is verified."},
	{envSchemaMetricsTimestampPrec, "enum", groupSchemaProvisioning, "Type of the auto-created metrics tables' timestamp columns (`TimeUnix`, `StartTimeUnix`, `Exemplars.TimeUnix`): `nanos` creates `DateTime64(9)`; `seconds` creates `DateTime`, the column type the OTel-CH exporter's own metrics templates use from v0.157. `seconds` is lossy: every sample timestamp is truncated to its second on insert. With `CERBERUS_REQUIREMENTS_CHECK` on, queries render for the timestamp precision the check detects on the deployed tables; with it off, for this setting's."},
	{envSchemaTraceMaterializedAttrsEnabled, "bool", groupSchemaProvisioning, "Provision AND route to the curated default set of materialized span/resource attribute columns on the traces spans table (`http.status_code`, `rpc.method`, `k8s.namespace.name`) — a no-op unless `CERBERUS_AUTO_CREATE_SCHEMA` is ALSO `true`. Each column is `LowCardinality(String) DEFAULT <map>['<key>']`, except `http.status_code`, which is `Nullable(Int32) DEFAULT toInt32OrNull(<map>['<key>'])`; both are computed lazily at read time for any row whose part predates the ALTER, so this ONE flag gates both provisioning and query routing — there is no backfill-dependent window, unlike `CERBERUS_SCHEMA_DELTA_PREFIX_ENABLED`."},
	{envRequirementsCheck, "bool", groupSchemaProvisioning, "Run the boot-time requirements check (version + schema-shape gate) after the schema-create step. Fails startup on a fatal finding; an absent (not-yet-provisioned) schema instead boots NOT READY and re-probes."},

	// --- ClickHouse optimizations ---
	{envCHOptimizations, "string", groupClickHouseOptimize, "`auto` (enable every **auto-eligible** feature the probed server supports — including the experimental-maturity native `timeSeries*ToGrid` aggregates; `columnar_result_decode` is the lone opt-in-only feature `auto` skips), `off` (enable nothing), or a comma-separated list of feature ids. `auto` may itself appear in the list to add the opt-in feature on top of the auto-selected set, e.g. `auto,columnar_result_decode`. `off` is absolute and cannot be combined."},
	{envCHOptimizationsMode, "string", groupClickHouseOptimize, "`enforcing` (an explicitly-requested but unsupported feature is a FATAL startup error) or `permissive` (it is skipped with a `WARN`). Ignored under `auto`/`off`."},
	{envLogCommentShape, "bool", groupClickHouseOptimize, "Stamp ClickHouse `log_comment` with a compact, literal-free cerberus shape id (`cerb:<root>[;mod...]`) so `system.query_log` rows cluster by `normalized_query_hash`."},
	{envCHOptCorpusEnabled, "bool", groupClickHouseOptimize, "Enable the async `system.query_log` performance-corpus reconciler (needs `system.query_log` access; production-only - chDB has none)."},
	{envCHOptCorpusInterval, docTypeDuration, groupClickHouseOptimize, "How often the reconciler joins recently-dispatched query_ids back to `system.query_log`. `0` is rejected when `CERBERUS_CH_OPT_CORPUS_ENABLED` is set (it would leave the reconciler enabled but inert); it is inert either way when the corpus is off."},
	{envCHOptCorpusSinkPath, "string", groupClickHouseOptimize, "JSONL sink path for the `(shape-id, opts, timings)` corpus. Empty disables the file sink."},
	{envCHOptCorpusRing, "int", groupClickHouseOptimize, "Ring capacity for tracked queries; a routed query holds one query_id per shard in one slot, so memory + the per-interval `IN(...)` scale with ring x fan-out."},
	{envCHOptCorpusSinkMode, "string", groupClickHouseOptimize, "Corpus sink: `jsonl` (default, writes the sink-path file) or `chtable` (writes the `cerberus_router_corpus` MergeTree for the route A/B go/no-go analysis)."},
	{envResultCacheIngestLag, docTypeDuration, groupClickHouseOptimize, "How far behind wall-clock now the deployment's ingest pipeline may still be writing rows for. The `result_cache` feature only stamps `use_query_cache=1` on a query whose evaluated window END is strictly before now minus this horizon, so a live-edge window is never cached. The default covers collector batching + network + processing; raise it for a slower ingest pipeline. `0` disables the margin entirely and should only be set after verifying the deployment's actual lag is zero."},
	{envResultCacheTTL, docTypeDuration, groupClickHouseOptimize, "`query_cache_ttl` stamped alongside `use_query_cache=1` on a `result_cache`-eligible query — how long ClickHouse keeps the cached result before a later identical query recomputes it. `5m` default, above ClickHouse's own 60s built-in default, so a dashboard on a typical refresh cadence hits the cache on most re-issues of a closed panel. Eligible windows are already fully closed (see `CERBERUS_RESULT_CACHE_INGEST_LAG`), so raising this only earns more cache hits, never staler data. `0` stamps `query_cache_ttl=0`, which ClickHouse treats as immediately stale — every query still writes an entry but none is ever served back, defeating the feature's purpose; not recommended outside testing the eligibility gate itself."},
	{envCHQueryWorkload, "string", groupClickHouseOptimize, "ClickHouse `WORKLOAD` name to stamp as the `workload` setting on every outgoing query (empty default: no setting stamped). Names a `CREATE WORKLOAD` the operator has already created server-side (see `docs/operations.md#workload-scheduling-server-side-isolation-between-query-and-ingest`) to bound cerberus's own read traffic's CPU/IO share against ingest/merge traffic sharing the same ClickHouse node — cerberus never creates or alters `WORKLOAD`/`RESOURCE` objects itself. Boot-probed: on a server that refuses the `workload` setting (too old, or a hardened profile pinning it), `CERBERUS_CH_OPTIMIZATIONS_MODE=enforcing` (default) makes an explicitly-configured-but-unsupported value a FATAL startup error, `permissive` skips it with a `WARN`."},

	// --- Experimental flags ---
	{envExperimentalTSGrid, "bool", "Experimental flags", "Soft-deprecated alias for `CERBERUS_CH_OPTIMIZATIONS=ts_grid_range`. Emit ClickHouse-native `timeSeriesRateToGrid` for eligible `rate(<counter>[range])` query_range instead of the default arrayJoin fan-out. Requires ClickHouse >= 25.9."},

	// --- Loki streaming ---
	{envLokiTailWriteTO, docTypeDuration, "Loki streaming", "Bound on a single `/loki/api/v1/tail` WebSocket write before a slow / dead client is torn down. `> 0`."},
	{envLokiPatternsMinVolume, "int", "Loki metadata", "Minimum total sample count a `/loki/api/v1/patterns` cluster must reach before it is returned, mirroring upstream Loki's `minClusterSize` (`pkg/pattern/ingester_querier.go`). `0` is a valid, explicit choice that disables the floor entirely — every detected template is returned."},
}

// EnvDocs returns the documentation metadata for every CERBERUS_* key the
// viper loader resolves, in document order. The returned slice is a copy so
// callers (the cmd/cerberus generator, tests) cannot mutate the package
// state.
func EnvDocs() []EnvDoc {
	out := make([]EnvDoc, len(envDocs))
	copy(out, envDocs)
	return out
}

// EnvDocGroup mirrors envDocGroup for external (generator/test) consumers.
type EnvDocGroup struct {
	Name  string
	Intro string
}

// EnvDocGroups returns the ordered sections (name + intro prose) the generated
// document renders, as a copy.
func EnvDocGroups() []EnvDocGroup {
	out := make([]EnvDocGroup, len(envDocGroups))
	for i, g := range envDocGroups {
		out[i] = EnvDocGroup(g)
	}
	return out
}

// AllEnvKeys returns the literal CERBERUS_* keys the viper loader resolves, in
// loader order. It is the authoritative key set the documentation must cover
// 1:1; TestEnvDocsCoverAllKeys asserts envDocs matches it exactly.
func AllEnvKeys() []string {
	out := make([]string, len(allEnvKeys))
	copy(out, allEnvKeys)
	return out
}

// DocDefaults returns the rendered default value for every CERBERUS_* key,
// read LIVE from a freshly-built viper loader with no CERBERUS_* environment
// variable set. Reading the default from the same loader the running binary
// uses is what makes the generated docs/configuration.md unable to disagree
// with the runtime default. The returned strings are presentation-ready (the
// same `(empty)` / duration / inherits forms the hand-written doc used).
func DocDefaults() map[string]string {
	// Snapshot and clear every CERBERUS_* env var so an ambient value in the
	// generator's environment cannot leak into the documented default, then
	// restore the environment before returning. The loader reads BindEnv'd
	// values ahead of SetDefault, so an un-cleared CERBERUS_CH_ADDR would make
	// the doc claim that operator's host as "the default".
	saved := make(map[string]*string, len(allEnvKeys))
	for _, key := range allEnvKeys {
		if v, ok := os.LookupEnv(key); ok {
			val := v
			saved[key] = &val
		} else {
			saved[key] = nil
		}
		_ = os.Unsetenv(key)
	}
	defer func() {
		for key, v := range saved {
			if v == nil {
				_ = os.Unsetenv(key)
			} else {
				_ = os.Setenv(key, *v)
			}
		}
	}()

	v := newDefaults()
	out := make(map[string]string, len(allEnvKeys))
	for _, key := range allEnvKeys {
		out[key] = renderDefault(key, v.Get(key))
	}
	return out
}

// renderDefault formats a raw viper default into the presentation form used in
// docs/configuration.md. It keeps the few special cases the hand-written doc
// carried (empty strings render as `(empty)`, the two derived/inherited knobs
// keep their explanatory placeholder) so the generated table reads the same.
func renderDefault(key string, raw any) string {
	switch key {
	case envCHReadTimeout:
		// Derived from CERBERUS_QUERY_TIMEOUT when unset; the loader stores "".
		return "(derived)"
	case envAutoCreateDatabase:
		// No SetDefault: resolves to CERBERUS_AUTO_CREATE_SCHEMA at boot.
		return "= `CERBERUS_AUTO_CREATE_SCHEMA`"
	case envSchemaTTLMetrics, envSchemaTTLLogs, envSchemaTTLTraces:
		return "(inherits `CERBERUS_SCHEMA_TTL`)"
	case envSchemaTierAfterMetrics, envSchemaTierAfterLogs, envSchemaTierAfterTraces:
		return "(inherits `CERBERUS_SCHEMA_TIER_AFTER`)"
	}

	switch t := raw.(type) {
	case nil:
		return "(empty)"
	case string:
		if t == "" {
			return "(empty)"
		}
		return fmt.Sprintf("`%s`", t)
	case bool:
		return fmt.Sprintf("`%t`", t)
	case time.Duration:
		return fmt.Sprintf("`%s`", t)
	default:
		return fmt.Sprintf("`%v`", t)
	}
}
