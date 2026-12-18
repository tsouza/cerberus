// Package config loads cerberus runtime configuration. The value source
// is a github.com/spf13/viper instance (per-loader, not the global
// singleton) wired with the CERBERUS_ env prefix; an optional
// `cerberus.yaml` config file may supply values, but environment
// variables always win over the file and explicit defaults sit beneath
// both. The CERBERUS_* environment-variable contract — names, Go types,
// defaults, and fail-fast validation — is unchanged from the prior
// hand-rolled env parser; viper is a mechanism swap, not a redesign.
package config

import (
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/common/model"
	"github.com/spf13/viper"
	otellog "go.opentelemetry.io/otel/log"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/telemetry"
)

// Config is the cerberus runtime configuration.
type Config struct {
	HTTPAddr   string
	HTTPServer HTTPServerConfig
	ClickHouse chclient.Config
	Schema     schema.Metrics

	// Settings resolves the CERBERUS_* settings the typed registry above
	// does not own — the resource-bound ceilings internal/promql and
	// internal/engine parse, the solver and query-actuals tuning surfaces —
	// from the same two sources, in the same order, as every field here: the
	// environment variable first, then the cerberus.yaml FromEnv loaded. The
	// boot path hands Settings.String to each owner's From(get) constructor so
	// a file value reaches those parsers exactly as an exported variable
	// would. Nil-safe: a Config built by hand resolves from the environment
	// alone, which is what a missing file means too.
	Settings *Lookup

	// ClusterTopology carries chopt.ClusterTopology.DataShardCount — the
	// number of ClickHouse DATA shards behind this deployment's
	// `Distributed` tables (CERBERUS_CH_DATA_SHARDS, default 1 — cerberus
	// issue #3081, epic #3074). cmd/cerberus's buildSolver copies
	// ClusterTopology.DataShardCount into solver.Config.DataShardCount once,
	// at solver construction, rather than internal/solver importing chopt
	// itself to read it directly (see solver.Config.DataShardCount's own
	// doc for why). See chopt.ClusterTopology's own doc for the three-way
	// "shard" disambiguation this repo needs.
	ClusterTopology chopt.ClusterTopology

	// DebugPProf, when true, mounts the net/http/pprof debug handlers
	// (/debug/pprof/…) on the main HTTP listener. Default false — the
	// profiling surface stays OFF in production so it is never reachable
	// unless an operator explicitly opts in via CERBERUS_DEBUG_PPROF=true.
	// It exists so a live heap/CPU profile can be captured from a pod that
	// is mid-incident (the rc.5 e2e OOM investigation needed exactly this:
	// a `wget /debug/pprof/heap` against the running cerberus container
	// before teardown). Gated, not always-on, because the endpoints expose
	// process internals + add an attack surface no production deploy wants
	// open by default.
	DebugPProf bool

	// TempoStructuralTwoPhase enables the Tempo structural search two-phase
	// split (CERBERUS_TEMPO_STRUCTURAL_TWO_PHASE, default true). False falls back
	// to the traditional single wide query.
	TempoStructuralTwoPhase bool

	// LokiTailWriteTimeout bounds a single /tail WebSocket write before a
	// slow / dead client is torn down. Promoted from the hardcoded 10s in
	// internal/api/loki/tail.go via CERBERUS_LOKI_TAIL_WRITE_TIMEOUT.
	LokiTailWriteTimeout time.Duration

	// LokiPatternsMinVolume is the minimum total sample count a
	// /loki/api/v1/patterns cluster must reach before it is returned,
	// mirroring upstream Loki's minClusterSize (verified against
	// `pkg/pattern/ingester_querier.go` in cerberus issue #2081). Promoted
	// from the hardcoded 30 in internal/api/loki/patterns.go via
	// CERBERUS_LOKI_PATTERNS_MIN_VOLUME so an operator whose log streams
	// don't clear the upstream-matching default can lower it; `0` is a
	// valid, explicit choice that disables the floor entirely (every
	// detected template is returned, the pre-#2205 behaviour).
	LokiPatternsMinVolume int

	// PromMetadataLookback is how far back a WINDOWLESS Prom
	// metadata-discovery request (/api/v1/labels,
	// /api/v1/label/<l>/values, /api/v1/series with no start/end)
	// scans, via CERBERUS_PROM_METADATA_LOOKBACK. It is the ONLY way to
	// tell cerberus the deployment's real retention: no other config
	// value proves what ClickHouse physically holds. SchemaProvisioning's
	// TTL knobs look like they would, but they are a no-op unless
	// AutoCreateSchema is on, and even then the DDL is CREATE TABLE IF
	// NOT EXISTS — so a table the OTel collector already created keeps
	// whatever retention it was created with. Deriving the bound from
	// them would under-scan and silently drop metrics that went quiet
	// inside real retention. `0` (the default) leaves the Prom handler on
	// its own fallback horizon; setting this above the real retention
	// only widens the scan, never drops results.
	PromMetadataLookback time.Duration

	// DeltaPrefixLookback bounds, via CERBERUS_DELTA_PREFIX_LOOKBACK, how far
	// before a rate()/increase() window's start a DELTA-temporality OTel Sum
	// counter's prefix-reconstruction scan is allowed to read. Reconstructing
	// Prometheus's "cumulative counter level immediately before the window"
	// for a DELTA-temporality series (a RoleTemporality range-window input)
	// has no natural stopping point short of the series' own first-ever
	// sample, so the unbounded form reads a metric's ENTIRE retention on
	// every rate()/increase() query against ANY Sum-typed counter whose table
	// carries an AggregationTemporality column — Cumulative-temporality
	// series (the overwhelming majority; empirically 99.99%+ of real OTel Sum
	// data) included, even though the reconstructed value is provably unused
	// for them (see internal/chsql's deltaFirstValFrag). At real production
	// retention (weeks) this reads tens of millions of rows and times out —
	// the incident this default fixes.
	//
	// This value ONLY bounds that reconstruction; it never touches the
	// rate()/increase() VALUE itself (counter_delta), which is always
	// computed purely from in-window samples. What it CAN affect, for a
	// genuine DELTA-temporality series whose true accumulation predates the
	// bound, is Prometheus's counter-reset / extrapolation-BOUNDARY
	// correction (functions.go's durationToStart clamp) — the reconstructed
	// "first_val" is approximated from only the last DeltaPrefixLookback of
	// history instead of the series' full lifetime. This is a real,
	// fleet-wide semantic approximation, not a free bug fix: an operator who
	// needs exact boundary correction for long-lived DELTA counters should
	// raise it (or disable it with `0`, restoring the pre-fix unbounded
	// scan) rather than assume the default is always precise.
	//
	// `0` (an explicit setting, not the resolved default) disables the bound
	// entirely, restoring the exact pre-fix unbounded scan. Unset resolves
	// to defaultDeltaPrefixLookback (24h): OTel collectors accumulating DELTA
	// sums typically reset on restart/redeploy, so a day's lookback captures
	// the overwhelming majority of genuine resets while keeping the scan
	// retention-independent.
	//
	// ROLE AS OF #2389's read-path: this value bounds the FALLBACK
	// mechanism only. A deployment that has provisioned the DELTA-prefix
	// aggregate table (CERBERUS_SCHEMA_DELTA_PREFIX_ENABLED), completed and
	// verified its one-time backfill, and set DeltaPrefixReadEnabled=true
	// gets the fully precise, retention-independent reconstruction instead
	// (internal/chsql's deltaPrefixAggregateSource) — this knob is not
	// consulted at all for such a deployment. Every OTHER deployment
	// (read-enable off, the default) keeps exactly this
	// lookback-approximation, unchanged, as its only mechanism — this field
	// is never a dead knob, only a superseded PRIMARY one where the operator
	// has explicitly opted into the exact alternative.
	DeltaPrefixLookback time.Duration

	// DeltaPrefixReadEnabled (CERBERUS_DELTA_PREFIX_READ_ENABLED) is the
	// query-path consumption gate for the exact, retention-independent
	// DELTA-temporality prefix-reconstruction mechanism (cerberus issue
	// #2389): when true, a rate()/increase() query against a genuinely
	// DELTA-temporality Sum/Histogram counter reconstructs its pre-window
	// cumulative level by reading the operator-provisioned DELTA-prefix
	// aggregate table (schema.Metrics.DeltaPrefixTable) instead of the
	// DeltaPrefixLookback-bounded approximation above.
	//
	// Deliberately a SEPARATE knob from
	// SchemaProvisioning.DeltaPrefixEnabled / CERBERUS_SCHEMA_DELTA_PREFIX_ENABLED
	// rather than a reuse of it, and deliberately top-level like
	// DeltaPrefixLookback rather than nested under SchemaProvisioning (it
	// governs QUERY behaviour, not DDL). The schema-provisioning flag only
	// says "the table + materialized view exist" — it says nothing about
	// whether their one-time historical backfill (the
	// `cerberus schema delta-prefix-backfill` CLI, see docs/operations.md)
	// has run and been verified. A deployment can turn the provisioning
	// flag on, let CERBERUS_AUTO_CREATE_SCHEMA create the table, and start
	// backfilling — all while this flag stays false and every query keeps
	// using the safe DeltaPrefixLookback approximation. Reusing one flag
	// for both would make the read path go live the INSTANT the table
	// exists, mid-backfill, silently UNDER-counting every long-lived DELTA
	// counter's boundary correction relative to even the old approximation
	// — precisely the bug class this mechanism exists to fix, reintroduced
	// by the fix itself.
	//
	// Default false: a deployment that upgrades cerberus without touching
	// either DELTA-prefix flag emits byte-identical SQL to before this
	// field existed. Only set this to true after completing AND verifying
	// the backfill (docs/operations.md's DELTA-prefix runbook, including
	// its verification query) — this is an operator-declared fact about
	// deployment state, never inferred by probing ClickHouse, matching this
	// codebase's established convention (see e.g. PromMetadataLookback's
	// doc for the same reasoning).
	DeltaPrefixReadEnabled bool

	// RangeBucketGridNativeMaxRows (CERBERUS_RANGE_BUCKET_GRID_NATIVE_MAX_ROWS)
	// overrides axis1 of internal/chsql's RangeBucketGridNative resource
	// bound (maxRangeBucketGridNativeRows) — the groups-times-anchors
	// ceiling protecting the ClickHouse-native classic-histogram rate
	// grid. 0 (unset) leaves chsql on its own real-ClickHouse-calibrated
	// default (see internal/chsql/range_bucket_grid_native_bound.go's own
	// doc for the calibration this default is grounded in, and its
	// "Operator override" section for the full tradeoff of raising this
	// above the shipped default without equivalent real-ClickHouse
	// evidence). Threaded onto the emit context via
	// chsql.WithRangeBucketGridNativeMaxRows, mirroring
	// DeltaPrefixLookback's own ctx-threading shape above for the
	// identical ".go-arch-lint.yml: chsql may not import internal/config"
	// reason.
	//
	// Exists because this exact resource bound has already needed a real
	// production deployment's traffic to force a mid-release recalibration
	// TWICE (issue #2651/#2653 for this axis, issue #2665 for axis2 below)
	// — each time requiring a full code change + PR + release cycle before
	// the affected deployment's own traffic could be unblocked. This knob
	// lets an operator raise (or lower) the bound immediately while a
	// proper recalibration, if warranted, follows through the normal PR
	// process.
	RangeBucketGridNativeMaxRows int64

	// RangeBucketGridNativeMaxDensityUnits
	// (CERBERUS_RANGE_BUCKET_GRID_NATIVE_MAX_DENSITY_UNITS) is
	// RangeBucketGridNativeMaxRows's own twin for axis2
	// (maxRangeBucketGridNativeDensityUnits, the density-weighted
	// `(groups x anchors) + (rawRows x width^2)` bound) — same override
	// mechanism, same rationale, same real-ClickHouse-evidence tradeoff
	// documented in range_bucket_grid_native_bound.go's own "Operator
	// override" section. Issue #2665 is the incident that motivated both
	// this field and its sibling above.
	RangeBucketGridNativeMaxDensityUnits int64

	// Logs is the OTel logs schema (table + columns the Loki API reads).
	// Defaults to schema.DefaultOTelLogs() with any CERBERUS_SCHEMA_LOGS_*
	// env overrides applied.
	Logs schema.Logs
	// Traces is the OTel traces schema (table + columns the Tempo API
	// reads). Defaults to schema.DefaultOTelTraces() with any
	// CERBERUS_SCHEMA_TRACES_* env overrides applied, and MaxTraceDuration
	// resolved from CERBERUS_TEMPO_MAX_TRACE_DURATION.
	Traces schema.Traces

	// AutoCreateSchema, when true, instructs cerberus to run the OTel
	// ClickHouse Exporter DDL (via internal/schema/ddl) against the
	// configured ClickHouse connection at startup, before HTTP serving
	// begins. Default is false — production deploys stay explicit and
	// keep the operator-runs-DDL contract. The DDL itself is idempotent
	// (every statement carries CREATE TABLE IF NOT EXISTS) so enabling
	// the flag on an already-populated ClickHouse is a no-op.
	AutoCreateSchema bool

	// AutoCreateDatabase controls whether the auto-create hook also creates
	// the configured database (CREATE DATABASE IF NOT EXISTS), in addition to
	// the tables. It defaults to AutoCreateSchema's value: enabling schema
	// auto-create creates the database too. Set CERBERUS_AUTO_CREATE_DATABASE
	// explicitly to false when the database is provisioned externally — e.g. a
	// Replicated database created by cluster tooling with specific Keeper
	// paths — so cerberus creates only the tables inside it. Because the
	// configured database may not exist yet when cerberus connects (the
	// session's default database), the CREATE DATABASE is issued over a
	// bootstrap connection bound to ClickHouse's always-present `default`
	// database; the fully-qualified table creates work from there too.
	AutoCreateDatabase bool

	// SchemaProvisioning carries the DDL knobs the auto-create hook
	// (CERBERUS_AUTO_CREATE_SCHEMA) uses when it creates the OTel schema.
	// Every field is a no-op unless AutoCreateSchema is true. The zero value
	// is cerberus's single-node shape: an Atomic database, MergeTree tables,
	// no ON CLUSTER, no TTL. The table names are NOT here — auto-create
	// reuses the same Schema / Logs / Traces table names the query heads
	// read, so a CERBERUS_SCHEMA_*_TABLE override creates and reads the same
	// table.
	SchemaProvisioning SchemaProvisioning

	// RequirementsCheck, when true (the default), runs the boot-time
	// requirements check after the schema-create step: it inspects the
	// connected ClickHouse server version against the config-derived
	// minimum (CH 24.8 base, raised to max(base, native-rate floor) when
	// CERBERUS_EXPERIMENTAL_TS_GRID_RANGE is enabled) AND validates the
	// deployed schema shape (the configured tables' essential columns and
	// the attribute-map column types) via system.columns. A FATAL finding —
	// a too-old/unreadable server or a table that EXISTS but is wrong-shape —
	// exits the process non-zero with an aggregated message, instead of
	// letting it surface as an opaque query-time error later. A schema that is
	// ENTIRELY ABSENT (not yet provisioned — the cerberus + collector startup
	// race) is NOT fatal: cerberus boots, reports NOT READY on /readyz, and
	// re-probes until an external writer creates the schema (no restart).
	// Setting CERBERUS_REQUIREMENTS_CHECK=false skips both gates.
	RequirementsCheck bool

	// ExperimentalTSGridRange, when true, makes the PromQL lowering emit
	// ClickHouse-native `timeSeriesRateToGrid` for eligible
	// `rate(<counter>[<range>])` query_range expressions instead of the
	// default arrayJoin fan-out. The native operator is a compiled C++
	// aggregate that computes the per-grid-point rate directly, closing
	// the execution-layer gap the SQL array machinery leaves at high
	// cardinality.
	//
	// Default is false — and MUST stay false out of the box. The family
	// was introduced in ClickHouse v25.6.0 but used a CLOSED membership
	// window until v25.9 (PR #86588 made it left-open / right-closed to
	// match PromQL), so the auto floor is 25.9; the compose / e2e /
	// compatibility lanes and the chDB test substrate now run ClickHouse
	// 26.5 (versions.yaml chdb_substrate, chdb-core v26.5.0 = 26.5.1.1),
	// ABOVE that floor, so the native path is genuinely exercised there —
	// but the path stays experimental even on 25.9+ because it
	// depends on the experimental setting
	// `allow_experimental_time_series_aggregate_functions=1`, sent only
	// on the queries that actually use the native node (see
	// internal/engine), so unrelated queries are never touched. This legacy
	// alias only ever resolves ts_grid_range (rate); increase() has its own
	// auto-selected ts_grid_increase feature (reusing timeSeriesRateToGrid,
	// multiplied back by the window seconds — see
	// docs/clickhouse-optimizations.md), reachable only via
	// CERBERUS_CH_OPTIMIZATIONS / auto, not this flag. delta() likewise has
	// its own auto-selected ts_grid_delta feature (timeSeriesDeltaToGrid,
	// proven by a chDB differential sweep to apply no counter-reset
	// correction — see chopt.FeatureTSGridDelta), reachable the same way.
	ExperimentalTSGridRange bool

	// LogCommentShape, when true, lets the engine stamp ClickHouse
	// `log_comment` with a COMPACT, literal-free cerberus shape id
	// (emit-root plan node kind + key modifiers, never any literal values)
	// so operators with query_log enabled can cluster system.query_log rows
	// by normalized_query_hash + log_comment. log_comment is a free-form
	// annotation ignored by execution, so stamping it is result-neutral and
	// version-safe.
	//
	// Default false: it ships DARK behind CERBERUS_LOG_COMMENT_SHAPE.
	LogCommentShape bool

	// ResultCacheIngestLag is CERBERUS_RESULT_CACHE_INGEST_LAG: how far behind
	// wall-clock now the deployment's ingest pipeline may still be writing
	// rows for. The chopt result_cache feature (chopt.FeatureResultCache)
	// stamps use_query_cache=1 ONLY on a query whose evaluated window END is
	// strictly before now minus this horizon — see
	// engine.eligibleForResultCache. A window that reaches inside the horizon
	// is a LIVE-EDGE window: rows for it may still be arriving, so caching its
	// answer would serve a stale tail forever once the true value changes.
	//
	// Default 5 minutes: a conservative OTel-collector-batching + network +
	// processing margin. Raise it for a deployment whose ingest pipeline lags
	// further behind wall clock; lower it (never to 0 unless the pipeline is
	// genuinely synchronous) for a tighter one. 0 disables the margin
	// entirely — only "now" itself is excluded from eligibility, which is
	// unsafe for almost every real ingest pipeline and should be set only
	// after verifying the deployment's actual lag is zero.
	ResultCacheIngestLag time.Duration

	// ResultCacheTTL is CERBERUS_RESULT_CACHE_TTL: the query_cache_ttl
	// (seconds) stamped alongside use_query_cache=1 on an eligible query — how
	// long ClickHouse keeps the cached result before a later identical query
	// recomputes it. Eligible windows are already fully closed (see
	// ResultCacheIngestLag), so a LONGER ttl only earns more dashboard-refresh
	// cache hits, never staler data than the eligibility gate already
	// accepted; the residual correctness caveat — late/out-of-order ingest
	// arriving after the window closed — is what ResultCacheIngestLag
	// mitigates, not this TTL. Default 5 minutes, well above ClickHouse's own
	// built-in default of 60s, so a dashboard on a typical 30s-5m refresh
	// cadence hits the cache on most re-issues of a closed panel.
	ResultCacheTTL time.Duration

	// CHOptimizations is the raw CERBERUS_CH_OPTIMIZATIONS value ("auto" |
	// "off" | comma-separated feature ids). It is the auto-picker's selection;
	// the actual EnabledSet is resolved ONCE in cmd/cerberus AFTER the runtime
	// version probe (the probe needs a live connection, which FromEnv does not
	// have), so FromEnv carries only the raw string here.
	CHOptimizations string

	// CHOptimizationsMode is the parsed CERBERUS_CH_OPTIMIZATIONS_MODE
	// (enforcing | permissive, default enforcing). It governs how the resolver
	// treats an explicitly-requested feature the connected server is too old
	// for: FATAL (enforcing, default) vs WARN + skip (permissive). Ignored
	// under auto/off.
	CHOptimizationsMode chopt.Mode

	// CHQueryWorkload is CERBERUS_CH_QUERY_WORKLOAD: the ClickHouse WORKLOAD
	// name to stamp as the `workload` setting on every outgoing query when
	// non-empty (default empty — no setting stamped, byte-identical to
	// before this knob existed). It names a workload the OPERATOR has
	// already created server-side (`CREATE RESOURCE` / `CREATE WORKLOAD`,
	// see docs/operations.md#workload-scheduling-server-side-isolation-between-query-and-ingest); cerberus never creates or
	// alters WORKLOAD/RESOURCE objects itself — that DDL runs against a
	// cluster cerberus does not own in the common (bring-your-own-ClickHouse)
	// deployment. cmd/cerberus probes at boot (ProbeQueryWorkloadCapability)
	// whether the connected server accepts the `workload` setting at all;
	// on a server that refuses it (too old, or a hardened profile that pins
	// the setting) the probe verdict — combined with CHOptimizationsMode —
	// decides whether boot is FATAL (enforcing) or the knob is silently
	// dropped with a WARN (permissive/auto), the same enforcing/permissive
	// contract CHOptimizationsMode already gives the chopt registry
	// features, applied here directly since this is an operator-supplied
	// policy value rather than an auto-selectable SQL-emission optimization.
	CHQueryWorkload string

	// LegacyTSGridFlag carries the tri-state deprecated
	// CERBERUS_EXPERIMENTAL_TS_GRID_RANGE alias (unset vs explicit true/false).
	// cmd/cerberus passes it into chopt.Resolve so the legacy flag is re-routed
	// through the resolver rather than read directly by the lowering/engine.
	LegacyTSGridFlag chopt.LegacyFlag

	// SchemaMapBucketedSerialization is the resolved chopt
	// map_bucketed_serialization verdict (cerberus issue #2774), back-filled
	// the same way resolveCHOptimizations back-fills ExperimentalTSGridRange:
	// FromEnv leaves it false (no live connection to resolve a version-gated
	// feature against), cmd/cerberus's boot resolver sets it from the
	// EnabledSet right after the runtime version probe, and the offline
	// `migrate schema` preview sets it from chopt.ExplicitlyRequested against
	// the raw CHOptimizations string (best-effort — the feature is
	// AutoSelect=false, so the only way it is ever on is an explicit listing,
	// and the preview has no server to check the version floor against).
	// internal/schemaboot.DDLConfig is the only reader: true adds
	// `map_serialization_version='with_buckets'` to the logs and traces
	// tables' CREATE TABLE SETTINGS tail (never the metrics tables — see the
	// feature's registry doc comment for why they're excluded).
	SchemaMapBucketedSerialization bool

	// SchemaColumnStatistics is the resolved chopt column_statistics verdict
	// (cerberus issue #2766), back-filled the SAME way as
	// SchemaMapBucketedSerialization immediately above — including the
	// offline `migrate schema` preview's chopt.ExplicitlyRequested fallback,
	// since column_statistics is also AutoSelect=false.
	// internal/schemaboot.DDLConfig is the only reader: true adds the curated
	// `ADD STATISTICS IF NOT EXISTS` ALTER registry to the metrics/logs/
	// traces tables (see internal/schema/ddl.Config.ColumnStatisticsEnabled).
	SchemaColumnStatistics bool

	// SchemaTraceIDProjection is the resolved chopt trace_id_projection
	// verdict (cerberus issue #2767), back-filled the SAME way as
	// SchemaColumnStatistics immediately above — including the offline
	// `migrate schema` preview's chopt.ExplicitlyRequested fallback, since
	// trace_id_projection is also AutoSelect=false. internal/schemaboot.
	// DDLConfig is the only reader: true adds the curated `ADD PROJECTION IF
	// NOT EXISTS proj_trace_id` ALTER to the traces and logs tables (see
	// internal/schema/ddl.Config.TraceIDProjectionEnabled).
	SchemaTraceIDProjection bool

	// SchemaFullTextIndex is the resolved chopt full_text_index verdict
	// (cerberus issue #2773), back-filled the SAME way as
	// SchemaTraceIDProjection immediately above — including the offline
	// `migrate schema` preview's chopt.ExplicitlyRequested fallback, since
	// full_text_index is also AutoSelect=false. internal/schemaboot.
	// DDLConfig is the only reader: true swaps the logs table's
	// idx_lower_body CREATE-time index to TYPE text(...) and adds the
	// additive idx_body_text ALTER for existing tables (see
	// internal/schema/ddl.Config.TextIndexEnabled).
	SchemaFullTextIndex bool

	// SchemaLokiCatalogMV is the resolved chopt loki_catalog_mv verdict
	// (cerberus issue #2770), back-filled the SAME way as
	// SchemaTraceIDProjection immediately above — including the offline
	// `migrate schema` preview's chopt.ExplicitlyRequested fallback, since
	// loki_catalog_mv is also AutoSelect=false. internal/schemaboot.
	// DDLConfig is the only reader: true adds the curated `CREATE
	// MATERIALIZED VIEW ... REFRESH EVERY 5 MINUTE` label-cardinality
	// catalog to the logs table (see
	// internal/schema/ddl.Config.LokiLabelCatalogEnabled).
	SchemaLokiCatalogMV bool

	// SchemaTempoTagCatalogMV is the resolved chopt tempo_tag_catalog_mv
	// verdict (cerberus issue #2771), back-filled the SAME way as
	// SchemaTraceIDProjection above — including the offline `migrate
	// schema` preview's chopt.ExplicitlyRequested fallback, since
	// tempo_tag_catalog_mv is also AutoSelect=false. internal/schemaboot.
	// DDLConfig is the only reader: true adds the curated `CREATE
	// MATERIALIZED VIEW ... REFRESH EVERY 5 MINUTE` tag catalog to the
	// traces table (see
	// internal/schema/ddl.Config.TempoTagCatalogEnabled).
	SchemaTempoTagCatalogMV bool

	// SchemaDownsampleTier is the resolved chopt downsample_tier verdict
	// (cerberus issue #2751), back-filled the SAME way as
	// SchemaTraceIDProjection above — including the offline `migrate
	// schema` preview's chopt.ExplicitlyRequested fallback, since
	// downsample_tier is also AutoSelect=false. internal/schemaboot.
	// DDLConfig is the only reader: true adds the curated
	// `CREATE TABLE otel_metrics_sum_downsample_tier` + its materialized
	// view (see internal/schema/ddl.Config.DownsampleTierEnabled and
	// schema.DownsampleTierTable's doc for why this single verdict gates
	// both provisioning and query routing, unlike DeltaPrefixEnabled's
	// separate later DeltaPrefixReadEnabled).
	SchemaDownsampleTier bool

	// CHOptCorpus configures the async system.query_log performance-corpus
	// reconciler (disabled by default; production-only — chDB has no
	// query_log).
	CHOptCorpus CHOptCorpusConfig

	// Log configures cerberus's own structured logging (stdlib log/slog).
	// See LogConfig for the env-var contract.
	Log LogConfig

	// OTLP is the OpenTelemetry exporter configuration. When
	// OTLP.Endpoint is empty cerberus installs no-op trace and meter
	// providers (zero-collector-dependency binary). When set, cerberus
	// builds gRPC OTLP exporters that ship spans + self-metrics to that
	// endpoint. Standard OTEL_EXPORTER_OTLP_* env vars also work — the
	// OTel Go SDK reads them by default and they merge with whatever
	// these cerberus-specific values resolve to.
	OTLP OTLPConfig

	// Admit configures per-handler admission control. When Admit.Disabled
	// is true cerberus skips the admission middleware entirely and every
	// request is admitted. Otherwise each per-head toggle (Admit.Prom /
	// Loki / Tempo) enables a counted semaphore for that API head at its
	// conservative default cap — requests above the cap are rejected with
	// HTTP 503 + Retry-After: 1 so well-behaved clients back off and CH
	// stays out of overload. A falsy per-head toggle leaves that head
	// unlimited.
	Admit AdmitConfig

	// EnabledHeads is the set of query heads (prom / loki / tempo) this
	// process serves, parsed from the comma-separated CERBERUS_ENABLED_HEADS.
	// Default is all three (full backward compatibility — an unset value
	// behaves exactly as a process that serves every head). A subset lets a
	// deployment run a single head in its own process/cgroup so one head
	// OOMing can no longer sever the others (the feasibility gate for
	// splitting cerberus into per-head Kubernetes deployments). The /healthz
	// + /readyz probes are unconditional regardless of this set. Consult it
	// through HeadEnabled, never by reaching into the map directly.
	EnabledHeads EnabledHeads
}

// Head identifies one of cerberus's three query heads. The string values
// are the tokens CERBERUS_ENABLED_HEADS accepts (case-insensitive) and the
// labels other config / log surfaces already use for these heads.
type Head string

const (
	HeadProm  Head = "prom"
	HeadLoki  Head = "loki"
	HeadTempo Head = "tempo"
)

// defaultEnabledHeads is the CERBERUS_ENABLED_HEADS default: all three heads.
// An unset value therefore serves prom + loki + tempo exactly as cerberus
// always has.
const defaultEnabledHeads = "prom,loki,tempo"

// EnabledHeads is the resolved set of heads a process serves. The zero value
// is an empty set (no heads) — FromEnv always populates it, defaulting to all
// three, so an empty set only ever arises from an explicit, validated
// CERBERUS_ENABLED_HEADS that listed nothing, which FromEnv rejects.
type EnabledHeads map[Head]struct{}

// HeadEnabled reports whether this process serves head. cmd/cerberus gates
// each head's handler/client/limiter build + route Mount (and the Tempo gRPC
// service) on it, and scopes the /readyz per-head breaker report to it so a
// head this process does not serve can never hold the pod out of its Service.
func (c Config) HeadEnabled(head Head) bool {
	_, ok := c.EnabledHeads[head]
	return ok
}

// headFromToken maps a single CERBERUS_ENABLED_HEADS token to its Head,
// case-insensitively and whitespace-trimmed. An unknown token is rejected so
// a typo (e.g. "promql", "traces") fails startup loudly instead of silently
// disabling a head.
func headFromToken(tok string) (Head, bool) {
	switch Head(strings.ToLower(strings.TrimSpace(tok))) {
	case HeadProm:
		return HeadProm, true
	case HeadLoki:
		return HeadLoki, true
	case HeadTempo:
		return HeadTempo, true
	default:
		return "", false
	}
}

// enabledHeadsFromEnv parses the comma-separated CERBERUS_ENABLED_HEADS into
// a validated set. The default (all three heads) preserves full backward
// compatibility. Each token must name a known head (prom / loki / tempo,
// case-insensitive); an unknown token or an effectively-empty list (after
// trimming) is rejected fail-fast so a misconfiguration trips startup rather
// than silently serving no heads.
func enabledHeadsFromEnv(v *viper.Viper) (EnabledHeads, error) {
	raw := getString(v, envEnabledHeads)
	if raw == "" {
		raw = defaultEnabledHeads
	}
	set := EnabledHeads{}
	for tok := range strings.SplitSeq(raw, ",") {
		if strings.TrimSpace(tok) == "" {
			continue
		}
		head, ok := headFromToken(tok)
		if !ok {
			return nil, fmt.Errorf("%s: unknown head %q: want a comma-separated subset of prom,loki,tempo", envEnabledHeads, strings.TrimSpace(tok))
		}
		set[head] = struct{}{}
	}
	if len(set) == 0 {
		return nil, fmt.Errorf("%s: no heads enabled: want a comma-separated subset of prom,loki,tempo", envEnabledHeads)
	}
	return set, nil
}

// CHOptCorpusConfig configures the async system.query_log performance-corpus
// reconciler (internal/optcorpus). The reconciler keeps a bounded ring of
// recently-dispatched cerberus query_ids, periodically joins them back to
// system.query_log for their server-side cost, and appends the
// (shape-id, enabled-opts, timings) tuples to a durable JSONL sink. It is
// disabled by default and production-only: chDB (the parity test substrate)
// has no system.query_log, so the reconciler is never started there.
type CHOptCorpusConfig struct {
	// Enabled gates the whole reconciler (CERBERUS_CH_OPT_CORPUS_ENABLED).
	Enabled bool
	// Interval is how often the reconciler reconciles recent query_ids against
	// system.query_log (CERBERUS_CH_OPT_CORPUS_INTERVAL, default 60s).
	Interval time.Duration
	// SinkPath is the JSONL sink path (CERBERUS_CH_OPT_CORPUS_SINK_PATH). Empty
	// disables the file sink.
	SinkPath string
	// RingCapacity bounds the in-memory ring of recently-dispatched QUERIES the
	// reconciler tracks (CERBERUS_CH_OPT_CORPUS_RING, default 4096); the ring
	// drops the oldest record when full. A routed (route-B) query occupies one
	// slot and holds one query_id per shard, so the reconciler's memory and each
	// per-interval IN(...) are bounded by this value times the largest fan-out
	// the solver dispatches, not by this value alone. A non-positive value falls
	// back to the optcorpus default.
	RingCapacity int
	// SinkMode selects the durable sink (CERBERUS_CH_OPT_CORPUS_SINK_MODE):
	// "jsonl" (default) appends rows to the SinkPath file; "chtable" writes them
	// to the cerberus_router_corpus table the operator queries with the
	// go/no-go analysis SQL (its MergeTree-family engine follows the deployment
	// — see optcorpus.CorpusTableTopology). The CH-table sink needs no SinkPath. Any
	// unrecognised value falls back to the JSONL sink.
	SinkMode string
}

// SchemaProvisioning carries the DDL-shaping knobs the auto-create hook
// applies when CERBERUS_AUTO_CREATE_SCHEMA=true. They mirror the typed
// internal/schema/ddl Config surface; the zero value is the single-node
// shape cerberus ships by default (Atomic database, MergeTree tables, no
// cluster, no TTL).
type SchemaProvisioning struct {
	// Cluster (CERBERUS_SCHEMA_CLUSTER) renders an ON CLUSTER clause into
	// every CREATE statement — the classic distributed-DDL model. With
	// DatabaseReplicated it fans out the CREATE DATABASE statement alone:
	// a Replicated database replicates DDL only to the hosts that have
	// attached it, so that one statement has to run on every host of the
	// cluster, while the table DDL is replicated by the database itself and
	// carries no ON CLUSTER (ClickHouse rejects it there). Leave it empty
	// for a single-node deployment.
	Cluster string

	// TableEngine (CERBERUS_SCHEMA_TABLE_ENGINE) overrides the SIGNAL tables'
	// engine. Empty renders the upstream default `MergeTree()` — or, when
	// DatabaseReplicated is set, the bare `ReplicatedMergeTree` (no args): a
	// Replicated database does NOT auto-convert MergeTree, so the tables need a
	// replicated engine to replicate their DATA, and inside a Replicated
	// database the engine's path/replica are supplied automatically (explicit
	// args are rejected, code 36). Set this only to pin a non-default engine —
	// e.g. a classic ON CLUSTER cluster needing an explicit
	// `ReplicatedMergeTree('/path', '{replica}')`.
	//
	// It has one further, read-only effect. A value naming a Replicated* engine
	// is how a classic ON CLUSTER deployment DECLARES that it replicates, so
	// the router-calibration corpus table (which internal/schema/ddl does not
	// provision) is created with a replicating engine of its own rather than
	// accumulating per replica. Only that yes/no is read: this expression is
	// never spliced into the corpus DDL, whose Keeper path and engine family
	// must be the corpus's own — see optcorpus.CorpusTableTopology.
	TableEngine string

	// TTL (CERBERUS_SCHEMA_TTL) is the DEFAULT retention applied to every
	// signal's tables (e.g. `2160h` = 90 days). Zero (the default) leaves
	// retention to the operator — no TTL clause is emitted. The per-signal
	// overrides below take precedence when set.
	TTL time.Duration

	// TTLMetrics / TTLLogs / TTLTraces (CERBERUS_SCHEMA_TTL_METRICS / _LOGS /
	// _TRACES) override TTL for a single signal. Observability retention is
	// conventionally per-signal — logs are voluminous and short-lived,
	// metrics long-lived — so each signal can diverge from the global
	// default. A zero value inherits TTL; a non-zero value overrides it.
	TTLMetrics time.Duration
	TTLLogs    time.Duration
	TTLTraces  time.Duration

	// LogsBodyTTL (CERBERUS_SCHEMA_LOGS_BODY_TTL) opts into a COLUMN-level
	// TTL on the logs table's Body column alone (cerberus issue #2769,
	// same posture as DeltaPrefixEnabled — new, opt-in, off by default).
	// Zero (the default) emits no column TTL — the row-level TTLLogs
	// retention above is the only lifecycle Body is subject to, today's
	// behavior. A non-zero value must be strictly shorter than the
	// effective logs row TTL (TTLLogs, or TTL when TTLLogs is unset) —
	// internal/schema/ddl.Config.Validate rejects a column TTL that could
	// never fire before the row itself is deleted. Body is chosen as the
	// sole target because it is the dominant column by size in virtually
	// every real logs corpus, and it is the column LogQL line filters
	// (`|=`) and line_format read — see the loki query-range handler's
	// Warning-header mitigation for the resulting query-parity tradeoff
	// when a query window crosses this TTL boundary.
	LogsBodyTTL time.Duration

	// TracesEventsLinksTTL (CERBERUS_SCHEMA_TRACES_EVENTS_LINKS_TTL) is
	// LogsBodyTTL's traces-signal sibling: it opts into a COLUMN-level TTL
	// on the traces spans table's Events.Attributes AND Links.Attributes
	// Nested subcolumns (cerberus issue #2769) — the two Nested blocks'
	// own unbounded-width Map payload, analogous to Body on the logs
	// table. Zero (the default) emits no column TTL. A non-zero value
	// must be strictly shorter than the effective traces row TTL
	// (TTLTraces, or TTL when TTLTraces is unset), the same
	// Config.Validate guard LogsBodyTTL gets. A non-zero value requires a
	// ClickHouse build with the Nested column TTL fix on every server the
	// fleet probe reaches (chopt.NestedColumnTTLFixedVersions). Unless that
	// probe read every server and each carries the fix, the schema apply
	// removes the column TTL from an existing traces table whatever this
	// value is and refuses a non-zero one; startup refuses it too when a
	// reached server lacks the fix.
	TracesEventsLinksTTL time.Duration

	// DatabaseReplicated (CERBERUS_SCHEMA_DATABASE_REPLICATED) creates the
	// database with `ENGINE = Replicated(...)`. A Replicated database
	// auto-replicates all DDL across the replicas that have attached it, so
	// the table DDL needs no ON CLUSTER clause; the CREATE DATABASE itself
	// reaches every replica only when Cluster names the cluster to run it
	// on. It does NOT auto-convert MergeTree tables to ReplicatedMergeTree,
	// so cerberus emits a bare `ReplicatedMergeTree` table engine (no args —
	// the database supplies the Keeper coordinates) to replicate the DATA.
	// Requires DatabaseReplicatedPath.
	DatabaseReplicated bool

	// DatabaseReplicatedPath (CERBERUS_SCHEMA_DATABASE_REPLICATED_PATH) is
	// the ZooKeeper/Keeper path the Replicated engine coordinates on, e.g.
	// `/clickhouse/databases/otel`. Required when DatabaseReplicated is true.
	DatabaseReplicatedPath string

	// DatabaseReplicatedShard / DatabaseReplicatedReplica
	// (CERBERUS_SCHEMA_DATABASE_REPLICATED_SHARD / _REPLICA) name the shard
	// and replica the engine identifies this node by. Empty falls back to
	// the ClickHouse server macros `{shard}` / `{replica}` (the conventional
	// cluster setup), resolved in internal/schema/ddl.
	DatabaseReplicatedShard   string
	DatabaseReplicatedReplica string

	// StoragePolicy (CERBERUS_SCHEMA_STORAGE_POLICY) is the typed shorthand
	// for the MergeTree `storage_policy` setting on every auto-created table —
	// the common S3 / tiered-storage knob. Empty (the default) appends no
	// storage_policy. When set it is folded into the SETTINGS tail PINNED
	// FIRST (before Settings) so the emitted DDL is deterministic. Setting it
	// AND also putting a `storage_policy` key in Settings is rejected at
	// startup (one way to set it).
	StoragePolicy string

	// TierVolume (CERBERUS_SCHEMA_TIER_VOLUME) names the storage-policy
	// VOLUME aged parts move to — the destination half of the
	// `TTL <age> TO VOLUME '<name>'` rule that makes a multi-volume
	// (hot/cold) StoragePolicy actually tier. A storage policy on its own
	// only declares which volumes a table MAY use: without this rule every
	// part stays on the first (hot, fast, expensive) volume until retention
	// deletes it. Empty (the default) emits no move rule. Requires at least
	// one non-zero TierAfter* age, and the volume must belong to the
	// configured StoragePolicy (or the server's `default` policy when none is
	// set) — the boot preflight verifies that against the live server.
	TierVolume string

	// TierAfter (CERBERUS_SCHEMA_TIER_AFTER) is the DEFAULT age at which a
	// part moves to TierVolume, for every signal (e.g. `168h` = 7 days).
	// Zero (the default) means no signal tiers unless a per-signal override
	// below sets one. Must be shorter than the matching retention TTL, or the
	// part is deleted before it ever moves.
	TierAfter time.Duration

	// TierAfterMetrics / TierAfterLogs / TierAfterTraces
	// (CERBERUS_SCHEMA_TIER_AFTER_METRICS / _LOGS / _TRACES) override
	// TierAfter for a single signal, mirroring the per-signal retention
	// overrides: logs age off the hot volume in days where metrics stay for
	// weeks. A zero value inherits TierAfter; a non-zero value overrides it.
	TierAfterMetrics time.Duration
	TierAfterLogs    time.Duration
	TierAfterTraces  time.Duration

	// Settings (CERBERUS_SCHEMA_SETTINGS, `k=v,k2=v2`) is the generic
	// MergeTree-SETTINGS escape hatch: an ORDERED list of extra settings
	// appended to every auto-created table's SETTINGS tail (e.g.
	// `min_bytes_for_wide_part=0`). Order is preserved for deterministic DDL.
	// Empty (the default) appends nothing — strict backward compatibility.
	Settings []schema.KV

	// DeltaPrefixEnabled (CERBERUS_SCHEMA_DELTA_PREFIX_ENABLED) opts into
	// provisioning the DELTA-temporality prefix-reconstruction aggregate
	// table + its materialized view (schema.Metrics.DeltaPrefixTable, see
	// internal/schema/ddl; cerberus issue #2389). Like every other knob on
	// this struct it is a no-op unless AutoCreateSchema is ALSO true — the
	// two gates are independent because this is new, unproven machinery: an
	// operator who has auto-create on for the five upstream tables does not
	// get this one for free. Default false. Provisioning the table is only
	// half the story — its materialized view captures new rows from its
	// creation moment onward, so pre-existing history still needs the
	// one-time `cerberus schema delta-prefix-backfill` pass (see
	// docs/operations.md). This flag ONLY provisions the table + MV — it
	// does not, by itself, change query answering: that is the separate,
	// LATER Config.DeltaPrefixReadEnabled (CERBERUS_DELTA_PREFIX_READ_ENABLED)
	// opt-in, which an operator sets only after completing and verifying
	// the backfill. See DeltaPrefixReadEnabled's doc for why the two are
	// deliberately independent knobs rather than one.
	DeltaPrefixEnabled bool

	// MetricsTimestampPrecision (CERBERUS_SCHEMA_METRICS_TIMESTAMP_PRECISION)
	// is the type the auto-created metrics tables give their timestamp
	// columns (TimeUnix, StartTimeUnix, Exemplars.TimeUnix):
	// schema.MetricsTimestampNanos (`nanos`, the default) creates
	// DateTime64(9), schema.MetricsTimestampSeconds (`seconds`) creates
	// DateTime, which truncates every sample timestamp to its second. The
	// read path renders for the precision the boot requirements check
	// detects on the deployed tables, and for this one when the check is
	// disabled (cmd/cerberus's configuredStrategies).
	MetricsTimestampPrecision schema.MetricsTimestampPrecision

	// TraceMaterializedAttrsEnabled (CERBERUS_SCHEMA_TRACES_MATERIALIZED_ATTRS_ENABLED)
	// opts into provisioning the curated default set of materialized
	// span/resource attribute columns on the traces spans table
	// (schema.Traces.MaterializedSpanAttributeColumns /
	// MaterializedResourceAttributeColumns; cerberus issue #2776). Like
	// every other knob on this struct it is a no-op unless
	// AutoCreateSchema is ALSO true.
	//
	// UNLIKE DeltaPrefixEnabled, this SAME flag ALSO gates query routing
	// (internal/schema/env.go's identical-named resolution populates the
	// read-side maps from the same env var) — ONE verdict for both halves,
	// not two independent ones. This mirrors SchemaDownsampleTier's
	// reasoning, not DeltaPrefixEnabled's: DeltaPrefixEnabled needs a
	// SEPARATE, LATER DeltaPrefixReadEnabled declaration because its
	// materialized view only captures rows from its own creation moment
	// onward, so reading it before the one-time historical backfill
	// completes returns a silently WRONG (under-counted) answer for older
	// windows. A materialized attribute column has no equivalent failure
	// mode: it is a plain `DEFAULT <map>[<key>]` column (not MATERIALIZED),
	// so ClickHouse computes it LAZILY, at read time, for any row whose
	// part predates the ALTER — confirmed against a real ClickHouse 26.6
	// server (cerberus issue #2776's PR body) to read byte-identical to
	// the map on every existing row immediately, with zero divergence
	// before, during, or after the optional MATERIALIZE COLUMN backfill.
	// An un-backfilled column can only be slower to read, never wrong, so
	// there is no "backfill verified" state for an operator to declare.
	TraceMaterializedAttrsEnabled bool
}

// AdmitConfig holds the per-handler admission-control concurrency caps.
//
// CERBERUS_ADMIT_{PROM,LOKI,TEMPO} set the per-head in-flight concurrency
// cap and CERBERUS_ADMIT_TAIL sets the Loki head's separate long-lived
// `/tail` budget. Each accepts EITHER an explicit non-negative integer cap
// OR a boolean spelling, so one knob serves both an operator pinning an
// exact cap and the Helm chart rendering a plain YAML bool:
//
//   - a positive integer N -> cap at N concurrent occupants
//   - "true"  / "t"        -> enable at the conservative default cap
//     (DefaultAdmitProm / Loki / Tempo / Tail)
//   - "false" / "f" / "0"  -> no limiter there (unlimited)
//   - a negative or otherwise unparseable value -> rejected (fail fast)
//
// "1"/"0" are read as the integer caps 1 and 0 (and 0 == unlimited), so
// the four canonical booleans 1/0/true/false all behave intuitively while
// an exact cap like 2 is still honoured. Tempo's default cap is half of
// Prom/Loki because trace queries are typically the heaviest per-call
// (full trace span fetches + tag-value scans across wide column sets).
//
// CERBERUS_ADMIT_DISABLED is a separate plain-bool master switch that
// removes admission control on every head at once, independent of the
// per-head caps below.
type AdmitConfig struct {
	// Disabled, when true, removes admission control entirely. Handy
	// for local development where artificial caps mask real
	// concurrency bugs. Default false (admission control enabled).
	Disabled bool

	// Prom caps simultaneous in-flight Prom API requests. 0 leaves the
	// head unlimited. Default DefaultAdmitProm (CERBERUS_ADMIT_PROM
	// unset or "true").
	Prom int

	// Loki caps simultaneous in-flight Loki API requests. 0 leaves the
	// head unlimited. Default DefaultAdmitLoki (CERBERUS_ADMIT_LOKI
	// unset or "true").
	Loki int

	// Tempo caps simultaneous in-flight Tempo API requests. 0 leaves the
	// head unlimited. Default DefaultAdmitTempo (CERBERUS_ADMIT_TEMPO
	// unset or "true").
	Tempo int

	// Tail caps simultaneous Loki `/tail` WebSocket sessions, on a
	// semaphore SEPARATE from Loki. 0 leaves tailing unlimited. Default
	// DefaultAdmitTail (CERBERUS_ADMIT_TAIL unset or "true").
	//
	// It is its own knob because it bounds a different quantity than the
	// others do. Loki / Prom / Tempo bound requests that occupy a slot for
	// milliseconds; a `/tail` session holds its slot from the WebSocket
	// upgrade until the client disconnects, which is why
	// CERBERUS_HTTP_WRITE_TIMEOUT defaults to unlimited. Drawn from one
	// pool, tail occupancy ratchets one way and eventually starves every
	// ordinary Loki route on the replica — issue #1482.
	Tail int
}

// HTTPServerConfig holds the cerberus HTTP server's listener settings
// (cmd/cerberus's http.Server). TLS settings apply only to incoming requests.
//
// Defaults preserve today's behaviour: ReadHeaderTimeout is the promoted 5s
// that was previously hardcoded; ReadTimeout and WriteTimeout default to 0
// (unlimited) so the Loki /tail WebSocket and long query_range matrix streams
// are never severed mid-response by a server-side deadline; IdleTimeout bounds
// an otherwise-leaked keep-alive connection; MaxHeaderBytes 0 leaves Go's
// 1 MiB default.
type HTTPServerConfig struct {
	// TLS is nil for the default HTTP/h2c listener.
	TLS *tls.Config

	// ReadTimeout caps the time to read the ENTIRE request including the body
	// (http.Server.ReadTimeout). 0 = unlimited. A streaming-safe default.
	ReadTimeout time.Duration

	// ReadHeaderTimeout caps the time to read request HEADERS
	// (http.Server.ReadHeaderTimeout). Default 5s (the promoted hardcoded
	// value). Must be <= ReadTimeout when ReadTimeout > 0.
	ReadHeaderTimeout time.Duration

	// WriteTimeout caps the time to write the response
	// (http.Server.WriteTimeout). 0 = unlimited — required so the /tail
	// WebSocket and long matrix responses are not cut mid-stream.
	WriteTimeout time.Duration

	// IdleTimeout caps how long an idle keep-alive connection is held open
	// (http.Server.IdleTimeout). Default 120s.
	IdleTimeout time.Duration

	// MaxHeaderBytes caps request header size (http.Server.MaxHeaderBytes).
	// 0 leaves Go's 1 MiB default.
	MaxHeaderBytes int

	// MaxBodyBytes caps an inbound HTTP request body (applied via
	// http.MaxBytesReader in cmd/cerberus's HTTP dispatcher). Default 4 MiB;
	// 0 disables the cap. The gRPC path is unaffected.
	MaxBodyBytes int64
}

// LogConfig controls the slog setup applied at startup.
//
//   - Format is the slog handler kind. "text" produces a human-readable
//     stream suited to local development; "json" produces newline-delimited
//     JSON suited to log aggregators (Loki / ECS / GCP).
//   - Level is the minimum level recorded; lower-severity records are
//     dropped at the handler. Supported: "debug", "info" (default),
//     "warn", "error".
type LogConfig struct {
	Format string
	Level  slog.Level
}

// OTLPConfig holds OTLP gRPC exporter settings shared by the trace and
// metric exporters. An empty Endpoint disables exporters entirely.
type OTLPConfig struct {
	// Endpoint is the gRPC target, e.g. "otel-collector.observability.svc:4317".
	// Empty disables the exporters (noop providers installed).
	Endpoint string

	// Insecure, when true, dials the endpoint without TLS (handy for
	// local dev / k3d where the collector listens on plain gRPC).
	Insecure bool

	// Headers are passed to every OTLP request as gRPC metadata
	// (typically used for auth bearer tokens).
	Headers map[string]string

	// Timeout caps a single OTLP request roundtrip. Applies to both
	// the trace and metric exporters.
	Timeout time.Duration

	// ExportInterval is how often the SDK PeriodicReader flushes
	// accumulated metric points to the OTLP endpoint. The OTel SDK
	// default is 60s, which is fine for steady-state production but
	// adds ~minute of latency before fresh data appears in dashboards
	// after a stack restart. Cerberus's default (10s) trades a small
	// amount of collector load for a noticeably tighter
	// time-to-visibility on the Docker Compose quickstart. Operators
	// running at scale should raise it via CERBERUS_OTLP_EXPORT_INTERVAL.
	ExportInterval time.Duration

	// Per-signal direct OTLP export switches. All default true. Endpoint still
	// names the destination; MetricsEnabled does not control the always-on
	// Prometheus /metrics endpoint.
	MetricsEnabled bool
	LogsEnabled    bool
	TracesEnabled  bool
}

// Environment-variable keys. Centralised so the viper SetDefault /
// BindEnv wiring and the per-field reads reference the exact same
// strings — the CERBERUS_* contract is load-bearing (docs + surface
// tests pin these names).
const (
	envHTTPAddr     = "CERBERUS_HTTP_ADDR"
	envCHAddr       = "CERBERUS_CH_ADDR"
	envCHDataShards = "CERBERUS_CH_DATA_SHARDS"
	// envCHDataShardFanoutCapOverride overrides chclient's data-shard
	// fan-out admission gate's resolved cap (cerberus issues #3081, #3128).
	// The historical name (CERBERUS_SOLVER_*) is kept unchanged even though
	// the mechanism itself moved from internal/solver to internal/chclient
	// (issue #3128) — an operator who already set it must not have it
	// silently stop applying on an upgrade that only relocated the
	// enforcement point.
	envCHDataShardFanoutCapOverride = "CERBERUS_SOLVER_DATA_SHARD_FANOUT_CAP"
	envCHDatabase                   = "CERBERUS_CH_DATABASE"
	envCHUsername                   = "CERBERUS_CH_USERNAME"
	envCHPassword                   = "CERBERUS_CH_PASSWORD"
	envCHDialTimeout                = "CERBERUS_CH_DIAL_TIMEOUT"
	envCHMaxOpenConns               = "CERBERUS_CH_MAX_OPEN_CONNS"
	envCHMaxIdleConns               = "CERBERUS_CH_MAX_IDLE_CONNS"
	envCHConnMaxLifetime            = "CERBERUS_CH_CONN_MAX_LIFETIME"
	envCHKeepAliveEnabled           = "CERBERUS_CH_KEEPALIVE_ENABLED"
	envCHKeepAliveIdle              = "CERBERUS_CH_KEEPALIVE_IDLE"
	envCHKeepAliveInterval          = "CERBERUS_CH_KEEPALIVE_INTERVAL"
	envCHKeepAliveCount             = "CERBERUS_CH_KEEPALIVE_COUNT"
	envQueryMaxSamples              = "CERBERUS_QUERY_MAX_SAMPLES"
	envQueryTimeout                 = "CERBERUS_QUERY_TIMEOUT"
	envCHQueryMaxMemory             = "CERBERUS_CH_QUERY_MAX_MEMORY"
	envCHBreakerEnabled             = "CERBERUS_CH_BREAKER_ENABLED"
	envCHBreakerThreshold           = "CERBERUS_CH_BREAKER_THRESHOLD"
	envCHBreakerWindow              = "CERBERUS_CH_BREAKER_WINDOW"
	envCHBreakerOpenIntrvl          = "CERBERUS_CH_BREAKER_OPEN_INTERVAL"
	envCHProtocol                   = "CERBERUS_CH_PROTOCOL"
	envCHConnOpenStrategy           = "CERBERUS_CH_CONN_OPEN_STRATEGY"
	envCHReadTimeout                = "CERBERUS_CH_READ_TIMEOUT"
	envCHCompression                = "CERBERUS_CH_COMPRESSION"
	envCHCompressionLevel           = "CERBERUS_CH_COMPRESSION_LEVEL"
	envCHBlockBufferSize            = "CERBERUS_CH_BLOCK_BUFFER_SIZE"
	envCHMaxComprBuffer             = "CERBERUS_CH_MAX_COMPRESSION_BUFFER"
	envCHFreeBufOnRelease           = "CERBERUS_CH_FREE_BUF_ON_CONN_RELEASE"
	envCHDebug                      = "CERBERUS_CH_DEBUG"
	envCHTLSEnabled                 = "CERBERUS_CH_TLS_ENABLED"
	envCHTLSCAFile                  = "CERBERUS_CH_TLS_CA_FILE"
	envCHTLSCertFile                = "CERBERUS_CH_TLS_CERT_FILE"
	envCHTLSKeyFile                 = "CERBERUS_CH_TLS_KEY_FILE"
	envCHTLSServerName              = "CERBERUS_CH_TLS_SERVER_NAME"
	envCHTLSSkipVerify              = "CERBERUS_CH_TLS_INSECURE_SKIP_VERIFY"
	envCHHTTPHeaders                = "CERBERUS_CH_HTTP_HEADERS"
	envCHHTTPURLPath                = "CERBERUS_CH_HTTP_URL_PATH"
	envCHHTTPMaxConns               = "CERBERUS_CH_HTTP_MAX_CONNS_PER_HOST"
	envCHHTTPProxyURL               = "CERBERUS_CH_HTTP_PROXY_URL"
	envHTTPReadTimeout              = "CERBERUS_HTTP_READ_TIMEOUT"
	envHTTPReadHdrTimeout           = "CERBERUS_HTTP_READ_HEADER_TIMEOUT"
	envHTTPWriteTimeout             = "CERBERUS_HTTP_WRITE_TIMEOUT" //nolint:gosec // env-var name, not a credential
	envHTTPIdleTimeout              = "CERBERUS_HTTP_IDLE_TIMEOUT"
	envHTTPMaxHeaderBytes           = "CERBERUS_HTTP_MAX_HEADER_BYTES"
	envHTTPTLSEnabled               = "CERBERUS_HTTP_TLS_ENABLED"
	envHTTPTLSCertFile              = "CERBERUS_HTTP_TLS_CERT_FILE"
	envHTTPTLSKeyFile               = "CERBERUS_HTTP_TLS_KEY_FILE"
	envHTTPTLSClientCAFile          = "CERBERUS_HTTP_TLS_CLIENT_CA_FILE"
	envHTTPMaxBodyBytes             = "CERBERUS_HTTP_MAX_BODY_BYTES"
	envLokiTailWriteTO              = "CERBERUS_LOKI_TAIL_WRITE_TIMEOUT"
	envLokiPatternsMinVolume        = "CERBERUS_LOKI_PATTERNS_MIN_VOLUME"
	envPromMetadataLookback         = "CERBERUS_PROM_METADATA_LOOKBACK"
	envDeltaPrefixLookback          = "CERBERUS_DELTA_PREFIX_LOOKBACK"
	envDeltaPrefixReadEnabled       = "CERBERUS_DELTA_PREFIX_READ_ENABLED"
	envRBGNMaxRows                  = "CERBERUS_RANGE_BUCKET_GRID_NATIVE_MAX_ROWS"
	envRBGNMaxDensityUnits          = "CERBERUS_RANGE_BUCKET_GRID_NATIVE_MAX_DENSITY_UNITS"
	envDebugPProf                   = "CERBERUS_DEBUG_PPROF"
	envTempoStructuralTwoPhase      = "CERBERUS_TEMPO_STRUCTURAL_TWO_PHASE"
	envTempoMaxTraceDuration        = "CERBERUS_TEMPO_MAX_TRACE_DURATION"
	envTempoMaxQueryExprSize        = "CERBERUS_TEMPO_MAX_QUERY_EXPRESSION_SIZE_BYTES"
	envAutoCreateSchema             = "CERBERUS_AUTO_CREATE_SCHEMA"
	envAutoCreateDatabase           = "CERBERUS_AUTO_CREATE_DATABASE"
	envSchemaCluster                = "CERBERUS_SCHEMA_CLUSTER"
	envSchemaTableEngine            = "CERBERUS_SCHEMA_TABLE_ENGINE"
	envSchemaTTL                    = "CERBERUS_SCHEMA_TTL"
	envSchemaTTLMetrics             = "CERBERUS_SCHEMA_TTL_METRICS"
	envSchemaTTLLogs                = "CERBERUS_SCHEMA_TTL_LOGS"
	envSchemaTTLTraces              = "CERBERUS_SCHEMA_TTL_TRACES"
	envSchemaLogsBodyTTL            = "CERBERUS_SCHEMA_LOGS_BODY_TTL"
	envSchemaTracesEvLinksTTL       = "CERBERUS_SCHEMA_TRACES_EVENTS_LINKS_TTL"
	envSchemaDBReplicated           = "CERBERUS_SCHEMA_DATABASE_REPLICATED"
	envSchemaDBReplPath             = "CERBERUS_SCHEMA_DATABASE_REPLICATED_PATH"
	envSchemaDBReplShard            = "CERBERUS_SCHEMA_DATABASE_REPLICATED_SHARD"
	envSchemaDBReplReplica          = "CERBERUS_SCHEMA_DATABASE_REPLICATED_REPLICA"
	envSchemaStoragePolicy          = "CERBERUS_SCHEMA_STORAGE_POLICY"
	envSchemaTierVolume             = "CERBERUS_SCHEMA_TIER_VOLUME"
	envSchemaTierAfter              = "CERBERUS_SCHEMA_TIER_AFTER"
	envSchemaTierAfterMetrics       = "CERBERUS_SCHEMA_TIER_AFTER_METRICS"
	envSchemaTierAfterLogs          = "CERBERUS_SCHEMA_TIER_AFTER_LOGS"
	envSchemaTierAfterTraces        = "CERBERUS_SCHEMA_TIER_AFTER_TRACES"
	envSchemaSettings               = "CERBERUS_SCHEMA_SETTINGS"
	envSchemaDeltaPrefixEnabled     = "CERBERUS_SCHEMA_DELTA_PREFIX_ENABLED"
	envSchemaMetricsTimestampPrec   = "CERBERUS_SCHEMA_METRICS_TIMESTAMP_PRECISION"
	// envSchemaTraceMaterializedAttrsEnabled is the SAME literal name
	// schema.EnvTracesMaterializedAttrsEnabled uses — see that constant's
	// doc for why internal/config reads it independently rather than
	// importing internal/schema/env's Getenv-scoped helper.
	envSchemaTraceMaterializedAttrsEnabled = "CERBERUS_SCHEMA_TRACES_MATERIALIZED_ATTRS_ENABLED"
	envRequirementsCheck                   = "CERBERUS_REQUIREMENTS_CHECK"
	envExperimentalTSGrid                  = "CERBERUS_EXPERIMENTAL_TS_GRID_RANGE"
	envExperimentalDistributedMode         = "CERBERUS_EXPERIMENTAL_DISTRIBUTED_MODE"
	envLogCommentShape                     = "CERBERUS_LOG_COMMENT_SHAPE"
	envResultCacheIngestLag                = "CERBERUS_RESULT_CACHE_INGEST_LAG"
	envResultCacheTTL                      = "CERBERUS_RESULT_CACHE_TTL"
	envCHOptimizations                     = "CERBERUS_CH_OPTIMIZATIONS"
	envCHOptimizationsMode                 = "CERBERUS_CH_OPTIMIZATIONS_MODE"
	envCHOptCorpusEnabled                  = "CERBERUS_CH_OPT_CORPUS_ENABLED"
	envCHOptCorpusInterval                 = "CERBERUS_CH_OPT_CORPUS_INTERVAL"
	envCHOptCorpusSinkPath                 = "CERBERUS_CH_OPT_CORPUS_SINK_PATH"
	envCHOptCorpusRing                     = "CERBERUS_CH_OPT_CORPUS_RING"
	envCHOptCorpusSinkMode                 = "CERBERUS_CH_OPT_CORPUS_SINK_MODE"
	envCHQueryWorkload                     = "CERBERUS_CH_QUERY_WORKLOAD"
	envLogFormat                           = "CERBERUS_LOG_FORMAT"
	envLogLevel                            = "CERBERUS_LOG_LEVEL"
	envOTLPEndpoint                        = "CERBERUS_OTLP_ENDPOINT"
	envOTLPInsecure                        = "CERBERUS_OTLP_INSECURE"
	envOTLPHeaders                         = "CERBERUS_OTLP_HEADERS"
	envOTLPTimeout                         = "CERBERUS_OTLP_TIMEOUT"
	envOTLPExportInterval                  = "CERBERUS_OTLP_EXPORT_INTERVAL"
	envOTLPMetricsEnabled                  = "CERBERUS_OTLP_METRICS_ENABLED"
	envOTLPLogsEnabled                     = "CERBERUS_OTLP_LOGS_ENABLED"
	envOTLPTracesEnabled                   = "CERBERUS_OTLP_TRACES_ENABLED"
	envAdmitDisabled                       = "CERBERUS_ADMIT_DISABLED"
	envAdmitProm                           = "CERBERUS_ADMIT_PROM"
	envAdmitLoki                           = "CERBERUS_ADMIT_LOKI"
	envAdmitTempo                          = "CERBERUS_ADMIT_TEMPO"
	envAdmitTail                           = "CERBERUS_ADMIT_TAIL"
	envEnabledHeads                        = "CERBERUS_ENABLED_HEADS"
)

// configFileBaseName is the base name (without extension) viper looks
// for when probing for an optional config file: cerberus.yaml.
const configFileBaseName = "cerberus"

// FromEnv reads configuration via a per-call viper loader. Values are
// resolved with viper's standard precedence — environment variable >
// config file > built-in default — so the CERBERUS_* environment
// contract always wins. An optional `cerberus.yaml` in the working
// directory (or /etc/cerberus) supplies file-level defaults; its
// absence is not an error.
//
//	CERBERUS_HTTP_ADDR             default ":8080"
//	CERBERUS_CH_ADDR               default "localhost:9000"
//	CERBERUS_CH_DATABASE           default "default"
//	CERBERUS_CH_USERNAME           default "default"
//	CERBERUS_CH_PASSWORD           default ""
//	CERBERUS_CH_DIAL_TIMEOUT       default "5s"
//	CERBERUS_CH_MAX_OPEN_CONNS     default 10 (total pooled conns, busy + idle)
//	CERBERUS_CH_MAX_IDLE_CONNS     default 5  (idle conns kept warm for reuse)
//	CERBERUS_CH_CONN_MAX_LIFETIME  default "30s" (max age before a pooled conn is recycled)
//	CERBERUS_CH_KEEPALIVE_ENABLED  default "true" (TCP keepalive on CH sockets; bounds dead-peer detection after a restart)
//	CERBERUS_CH_KEEPALIVE_IDLE     default "10s"  (idle before the first keepalive probe)
//	CERBERUS_CH_KEEPALIVE_INTERVAL default "5s"   (gap between keepalive probes)
//	CERBERUS_CH_KEEPALIVE_COUNT    default 3      (unanswered probes before the socket is declared dead)
//	CERBERUS_QUERY_MAX_SAMPLES     default 5000000 (0 coerces to default; -1 disables, loudly)
//	CERBERUS_QUERY_TIMEOUT         default "2m" — per-query wall-clock cap stamped
//	    as ClickHouse max_execution_time (timeout_overflow_mode=throw); the
//	    standard Prometheus ?timeout= param min's with it per request; 0 disables
//	CERBERUS_CH_QUERY_MAX_MEMORY   default 1073741824 bytes = 1GiB (0 = don't set)
//	CERBERUS_CH_BREAKER_ENABLED       default "true"  (false → breaker never trips)
//	CERBERUS_CH_BREAKER_THRESHOLD     default 5   (consecutive failures to trip OPEN)
//	CERBERUS_CH_BREAKER_WINDOW        default "10s" (rolling failure window)
//	CERBERUS_CH_BREAKER_OPEN_INTERVAL default "5s"  (OPEN-state backoff before a
//	    probe; also the Retry-After a breaker-open 503 advertises)
//	CERBERUS_CH_PROTOCOL           default "native" ("native" | "http")
//	CERBERUS_CH_CONN_OPEN_STRATEGY default "in_order" ("in_order" | "round_robin")
//	CERBERUS_CH_READ_TIMEOUT       default "" (empty → derived from CERBERUS_QUERY_TIMEOUT;
//	    when set must be >= CERBERUS_QUERY_TIMEOUT; clickhouse-go has NO write-timeout knob)
//	CERBERUS_CH_COMPRESSION        default "none" ("none" | "lz4" | "zstd")
//	CERBERUS_CH_COMPRESSION_LEVEL  default 0 (unset; lz4 0..12, zstd 1..22; requires a method)
//	CERBERUS_CH_BLOCK_BUFFER_SIZE  default 0 (unset → driver 2; valid 1..255)
//	CERBERUS_CH_MAX_COMPRESSION_BUFFER default 0 (unset → driver 10 MiB; bytes, > 0)
//	CERBERUS_CH_FREE_BUF_ON_CONN_RELEASE default "false"
//	CERBERUS_CH_DEBUG              default "false" (clickhouse-go legacy stdout debug)
//	CERBERUS_CH_TLS_ENABLED        default "false" (dial CH over TLS; sub-knobs require this)
//	CERBERUS_CH_TLS_CA_FILE        default "" (PEM CA bundle path)
//	CERBERUS_CH_TLS_CERT_FILE      default "" (client cert for mTLS; pairs with KEY_FILE)
//	CERBERUS_CH_TLS_KEY_FILE       default "" (client key for mTLS; pairs with CERT_FILE)
//	CERBERUS_CH_TLS_SERVER_NAME    default "" (SNI / cert-verify hostname override)
//	CERBERUS_CH_TLS_INSECURE_SKIP_VERIFY default "false" (skip cert verify; incompatible with CA/SERVER_NAME)
//	CERBERUS_CH_HTTP_HEADERS       default "" (HTTP-protocol only; "k=v,k2=v2")
//	CERBERUS_CH_HTTP_URL_PATH      default "" (HTTP-protocol only)
//	CERBERUS_CH_HTTP_MAX_CONNS_PER_HOST default 0 (HTTP-protocol only; unset → driver default)
//	CERBERUS_CH_HTTP_PROXY_URL     default "" (HTTP-protocol only; absolute URL)
//	CERBERUS_HTTP_READ_TIMEOUT     default "0s" (whole-request read; 0 = unlimited / streaming-safe)
//	CERBERUS_HTTP_READ_HEADER_TIMEOUT default "5s" (header read; <= READ_TIMEOUT when that is > 0)
//	CERBERUS_HTTP_WRITE_TIMEOUT    default "0s" (response write; 0 = unlimited / streaming-safe)
//	CERBERUS_HTTP_IDLE_TIMEOUT     default "120s" (idle keep-alive connection)
//	CERBERUS_HTTP_MAX_HEADER_BYTES default 0 (0 → Go's 1 MiB default)
//	CERBERUS_LOKI_TAIL_WRITE_TIMEOUT default "10s" (single /tail WebSocket write bound; > 0)
//	CERBERUS_AUTO_CREATE_SCHEMA    default "false"
//	CERBERUS_AUTO_CREATE_DATABASE  default = CERBERUS_AUTO_CREATE_SCHEMA — also
//	    create the database (over a bootstrap connection to the always-present
//	    `default` db). Set false to create only the tables (externally-managed db).
//	CERBERUS_SCHEMA_CLUSTER        default "" — ON CLUSTER clause for auto-create
//	    DDL (classic distributed-DDL clusters); with
//	    CERBERUS_SCHEMA_DATABASE_REPLICATED=true it fans out the CREATE DATABASE
//	    alone, so every host of the cluster attaches the Replicated database.
//	CERBERUS_SCHEMA_TABLE_ENGINE   default "" → MergeTree(), or the bare
//	    ReplicatedMergeTree (no args) when CERBERUS_SCHEMA_DATABASE_REPLICATED=true
//	    (a Replicated database does NOT auto-convert MergeTree, and explicit
//	    engine args are rejected there); set only to pin some other non-default
//	    engine — e.g. a classic ON CLUSTER ReplicatedMergeTree('/path','{replica}')
//	CERBERUS_SCHEMA_TTL            default "0s" — global default retention for all
//	    signals (no TTL clause when 0; e.g. "2160h" = 90d)
//	CERBERUS_SCHEMA_TTL_METRICS   default inherits CERBERUS_SCHEMA_TTL; per-signal override
//	CERBERUS_SCHEMA_TTL_LOGS      default inherits CERBERUS_SCHEMA_TTL; per-signal override
//	CERBERUS_SCHEMA_TTL_TRACES    default inherits CERBERUS_SCHEMA_TTL; per-signal override
//	CERBERUS_SCHEMA_DATABASE_REPLICATED default "false" — create the database with
//	    ENGINE = Replicated(...) so table DDL auto-replicates across the replicas
//	    that attached it (set CERBERUS_SCHEMA_CLUSTER so they all do); cerberus
//	    emits bare ReplicatedMergeTree tables to replicate the DATA (a Replicated
//	    database does NOT auto-convert MergeTree)
//	CERBERUS_SCHEMA_DATABASE_REPLICATED_PATH default "" — Keeper path, required when
//	    CERBERUS_SCHEMA_DATABASE_REPLICATED=true (e.g. "/clickhouse/databases/otel")
//	CERBERUS_SCHEMA_DATABASE_REPLICATED_SHARD   default "{shard}" server macro
//	CERBERUS_SCHEMA_DATABASE_REPLICATED_REPLICA default "{replica}" server macro
//	CERBERUS_REQUIREMENTS_CHECK     default "true" — run the boot-time
//	    requirements check (CH server version >= the config-derived minimum
//	    AND deployed schema shape) AFTER the schema-create step; any unmet
//	    requirement fails startup non-zero with an aggregated message.
//	    Set to "false" to skip both gates.
//	CERBERUS_EXPERIMENTAL_TS_GRID_RANGE default "false" — emit ClickHouse-native
//	    timeSeriesRateToGrid for eligible rate query_range; requires ClickHouse
//	    >= 25.9 (the left-open window fix, PR #86588; the 25.6 aggregate used a
//	    closed window that diverges from PromQL on grid-aligned data). compose /
//	    e2e run 26.5, ABOVE this floor, so the native path is genuinely exercised
//	    there; on servers below 25.6 the native query 500s with UNKNOWN_FUNCTION
//	CERBERUS_RANGE_BUCKET_GRID_NATIVE_MAX_ROWS default 25000000 — overrides
//	    internal/chsql's RangeBucketGridNative axis1 resource bound (groups x
//	    anchors). 0 coerces to the default, with a startup warning; raising
//	    this above the default forfeits the real-ClickHouse calibration
//	    backing it — see Config.RangeBucketGridNativeMaxRows's own doc.
//	CERBERUS_RANGE_BUCKET_GRID_NATIVE_MAX_DENSITY_UNITS default 400000000 —
//	    axis2's own twin (the density-weighted `(groups x anchors) + (rawRows
//	    x width^2)` bound); same override contract.
//	CERBERUS_LOG_COMMENT_SHAPE     default "false" — stamp a compact, literal-
//	    free cerberus shape id into ClickHouse log_comment so query_log rows
//	    cluster by normalized_query_hash + log_comment. Result-neutral, safe
//	    on CH 24.8; DARK by default.
//	CERBERUS_LOG_FORMAT            default "text"  ("text" | "json")
//	CERBERUS_LOG_LEVEL             default "info"  ("debug" | "info" | "warn" | "error")
//	CERBERUS_OTLP_ENDPOINT         default ""   (empty → exporters disabled)
//	CERBERUS_OTLP_INSECURE         default "false"
//	CERBERUS_OTLP_HEADERS          default ""   ("k=v,k2=v2" comma-separated)
//	CERBERUS_OTLP_TIMEOUT          default "10s"
//	CERBERUS_OTLP_EXPORT_INTERVAL  default "10s" (metric PeriodicReader flush interval)
//	CERBERUS_ADMIT_DISABLED        default "false" (master off switch, bool)
//	CERBERUS_ADMIT_PROM            default "64"  (Prom cap; int N, or true/false)
//	CERBERUS_ADMIT_LOKI            default "64"  (Loki cap; int N, or true/false)
//	CERBERUS_ADMIT_TEMPO           default "32"  (Tempo cap; int N, or true/false)
//	CERBERUS_ADMIT_TAIL            default "16"  (Loki /tail cap, a budget
//	    SEPARATE from CERBERUS_ADMIT_LOKI; int N, or true/false)
//	CERBERUS_ENABLED_HEADS         default "prom,loki,tempo" — comma-separated
//	    subset of query heads this process serves. Unset = all three (full
//	    backward compatibility). A subset (e.g. "prom") skips building AND
//	    mounting the other heads' handler/client/limiter so one head's process
//	    can be isolated per-deployment; /healthz + /readyz stay served in every
//	    mode. An unknown head or an empty list fails startup.
//
// Standard OTEL_EXPORTER_OTLP_* env vars are also honored by the OTel
// Go SDK and complement these — see docs/observability.md.
//
// Schema-shape overrides (see internal/schema for the full env-var list):
//
//	CERBERUS_SCHEMA_METRICS_GAUGE_TABLE         default "otel_metrics_gauge"
//	CERBERUS_SCHEMA_METRICS_SUM_TABLE           default "otel_metrics_sum"
//	CERBERUS_SCHEMA_METRICS_HISTOGRAM_TABLE     default "otel_metrics_histogram"
//	CERBERUS_SCHEMA_METRICS_EXP_HISTOGRAM_TABLE default "otel_metrics_exponential_histogram"
//	CERBERUS_SCHEMA_METRICS_SUMMARY_TABLE       default "otel_metrics_summary"
//	CERBERUS_SCHEMA_LOGS_TABLE                  default "otel_logs"
//	CERBERUS_SCHEMA_TRACES_TABLE                default "otel_traces"
//	CERBERUS_SCHEMA_TRACES_TS_LOOKUP            default off (opt-in trace_id_ts window prune)
//	CERBERUS_SCHEMA_TRACES_MATERIALIZED_ATTRS_ENABLED default off (opt-in
//	    materialized span/resource attribute columns, cerberus issue #2776;
//	    the SAME name also gates DDL provisioning via
//	    SchemaProvisioning.TraceMaterializedAttrsEnabled below)
//	CERBERUS_PROM_RESOURCE_LABELS              default "" (empty = project ALL OTel
//	                                           ResourceAttributes keys as Prometheus
//	                                           labels) — comma-separated allowlist of
//	                                           resource-attribute keys (dotted OTel form)
//	                                           to surface; sanitized dot->underscore on
//	                                           the wire
func FromEnv() (Config, error) {
	v, file, err := newLoader()
	if err != nil {
		return Config{}, err
	}

	// A negative dial timeout is silently discarded downstream (chclient only
	// honours a positive value and otherwise falls back to its own default),
	// so it would look configured while doing nothing. `0` keeps meaning
	// "leave the driver default alone"; below zero has no meaning at all.
	dial, err := getNonNegativeDuration(v, envCHDialTimeout)
	if err != nil {
		return Config{}, err
	}
	topology, err := clusterTopologyFromEnv(v)
	if err != nil {
		return Config{}, err
	}
	flags, err := bootFlagsFromEnv(v)
	if err != nil {
		return Config{}, err
	}
	schemaProvisioning, err := schemaProvisioningFromEnv(v)
	if err != nil {
		return Config{}, err
	}
	maxOpenConns, err := getPositiveInt(v, envCHMaxOpenConns)
	if err != nil {
		return Config{}, err
	}
	maxIdleConns, err := getPositiveInt(v, envCHMaxIdleConns)
	if err != nil {
		return Config{}, err
	}
	connMaxLifetime, err := connMaxLifetimeFromEnv(v)
	if err != nil {
		return Config{}, err
	}
	keepAlive, err := keepAliveFromEnv(v)
	if err != nil {
		return Config{}, err
	}
	maxSamples, err := queryMaxSamplesFromEnv(v)
	if err != nil {
		return Config{}, err
	}
	heads, err := headKnobsFromEnv(v, file)
	if err != nil {
		return Config{}, err
	}
	deltaPrefixLookback, deltaPrefixReadEnabled, err := deltaPrefixFromEnv(v)
	if err != nil {
		return Config{}, err
	}
	resultCacheIngestLag, resultCacheTTL, err := resultCacheDurationsFromEnv(v)
	if err != nil {
		return Config{}, err
	}
	// CERBERUS_CH_QUERY_MAX_MEMORY is a byte size: it accepts BOTH the
	// historical raw-integer-of-bytes form (exact BWC) AND a humanized
	// Kubernetes-style size like 2Gi / 500Mi / 1G. getByteSize already rejects
	// a negative value, so no extra >= 0 guard is needed here.
	//
	// Resolved BEFORE the RangeBucketGridNative bounds because the density
	// bound's own default is derived from it (rbgnDensityUnitsForMemory): the
	// cost units that bound counts are a proxy for bytes, so the ceiling has
	// to move with the byte budget it defends.
	maxMemory, err := getByteSize(v, envCHQueryMaxMemory)
	if err != nil {
		return Config{}, err
	}
	dataShardFanoutCapOverride, err := dataShardFanoutCapOverrideFromEnv(v, topology.DataShardCount, maxOpenConns)
	if err != nil {
		return Config{}, err
	}
	rbgnMaxRows, rbgnMaxDensityUnits, err := rbgnBoundsFromEnv(v, maxMemory)
	if err != nil {
		return Config{}, err
	}
	queryTimeout, err := queryTimeoutFromEnv(v)
	if err != nil {
		return Config{}, err
	}
	breaker, err := breakerFromEnv(v)
	if err != nil {
		return Config{}, err
	}
	logCfg, err := envLog(v)
	if err != nil {
		return Config{}, err
	}
	otlp, err := otlpFromEnv(v)
	if err != nil {
		return Config{}, err
	}
	admit, err := admitFromEnv(v)
	if err != nil {
		return Config{}, err
	}
	enabledHeads, err := enabledHeadsFromEnv(v)
	if err != nil {
		return Config{}, err
	}
	// Full-surface ClickHouse connection knobs (protocol, multi-host, TLS,
	// compression, buffers, HTTP-only) + the HTTP server timeouts + the Loki
	// tail write timeout, all parsed and cross-validated in one helper so
	// FromEnv stays readable. The CROSS-setting dependency matrix is enforced
	// inside surfaceFromEnv, where the query / pool knobs are threaded in.
	// The idle<=open rule fires only when the operator EXPLICITLY set idle:
	// lowering only MAX_OPEN_CONNS below the default idle of 5 is a common,
	// coherent idiom (clickhouse-go clamps idle to open internally), so a
	// defaulted idle must not be punished. viper.IsSet can't distinguish a
	// SetDefault from a real override, so explicit-set is detected from the
	// value source directly (env var or config-file key present).
	pools := poolKnobs{
		maxOpen:      maxOpenConns,
		maxIdle:      maxIdleConns,
		idleExplicit: explicitlySet(v, envCHMaxIdleConns),
	}
	surface, err := surfaceFromEnv(v, queryTimeout, pools)
	if err != nil {
		return Config{}, err
	}
	chCfg := assembleCHConfig(chConfigInputs{
		database:                   getString(v, envCHDatabase),
		username:                   getString(v, envCHUsername),
		password:                   v.GetString(envCHPassword),
		dial:                       dial,
		maxOpen:                    maxOpenConns,
		maxIdle:                    maxIdleConns,
		connMaxLifetime:            connMaxLifetime,
		keepAlive:                  keepAlive,
		maxSamples:                 maxSamples,
		maxMemory:                  maxMemory,
		dataShardCount:             topology.DataShardCount,
		dataShardFanoutCapOverride: dataShardFanoutCapOverride,
		queryTimeout:               queryTimeout,
		breaker:                    breaker,
		extra:                      surface.ch,
	})
	return Config{
		HTTPAddr:                             getString(v, envHTTPAddr),
		HTTPServer:                           surface.httpServer,
		LokiTailWriteTimeout:                 surface.lokiTailWriteTimeout,
		LokiPatternsMinVolume:                heads.lokiPatternsMinVolume,
		PromMetadataLookback:                 surface.promMetadataLookback,
		DeltaPrefixLookback:                  deltaPrefixLookback,
		DeltaPrefixReadEnabled:               deltaPrefixReadEnabled,
		RangeBucketGridNativeMaxRows:         rbgnMaxRows,
		RangeBucketGridNativeMaxDensityUnits: rbgnMaxDensityUnits,
		ClickHouse:                           chCfg,
		ClusterTopology:                      topology,
		// Resolved through the file-aware lookup rather than os.Getenv so the
		// read-side schema shape obeys a cerberus.yaml exactly as the rest of
		// the surface does — internal/schema owns these defaults, so they never
		// enter the viper registry above.
		Schema:                  schema.DefaultOTelMetricsFrom(file.String),
		Logs:                    schema.DefaultOTelLogsFrom(file.String),
		Traces:                  heads.traces,
		Settings:                file,
		AutoCreateSchema:        flags.AutoCreate,
		AutoCreateDatabase:      flags.AutoCreateDatabase,
		SchemaProvisioning:      schemaProvisioning,
		RequirementsCheck:       flags.RequirementsCheck,
		DebugPProf:              flags.DebugPProf,
		TempoStructuralTwoPhase: flags.TempoStructuralTwoPhase,
		LogCommentShape:         flags.LogCommentShape,
		ResultCacheIngestLag:    resultCacheIngestLag,
		ResultCacheTTL:          resultCacheTTL,
		CHOptimizations:         flags.CHOptimizations,
		CHOptimizationsMode:     flags.CHOptimizationsMode,
		CHQueryWorkload:         flags.CHQueryWorkload,
		LegacyTSGridFlag:        flags.TSGrid,
		CHOptCorpus:             flags.CHOptCorpus,
		Log:                     logCfg,
		OTLP:                    otlp,
		Admit:                   admit,
		EnabledHeads:            enabledHeads,
	}, nil
}

// allEnvKeys is every CERBERUS_* var the loader resolves. Each is both
// the viper key and the literal environment-variable name — they are
// identical by design so the historical CERBERUS_* contract is byte-exact.
var allEnvKeys = []string{
	envHTTPAddr,
	envCHAddr,
	envCHDataShards,
	envCHDataShardFanoutCapOverride,
	envCHDatabase,
	envCHUsername,
	envCHPassword,
	envCHDialTimeout,
	envCHMaxOpenConns,
	envCHMaxIdleConns,
	envCHConnMaxLifetime,
	envCHKeepAliveEnabled,
	envCHKeepAliveIdle,
	envCHKeepAliveInterval,
	envCHKeepAliveCount,
	envQueryMaxSamples,
	envQueryTimeout,
	envCHQueryMaxMemory,
	envCHBreakerEnabled,
	envCHBreakerThreshold,
	envCHBreakerWindow,
	envCHBreakerOpenIntrvl,
	envCHProtocol,
	envCHConnOpenStrategy,
	envCHReadTimeout,
	envCHCompression,
	envCHCompressionLevel,
	envCHBlockBufferSize,
	envCHMaxComprBuffer,
	envCHFreeBufOnRelease,
	envCHDebug,
	envCHTLSEnabled,
	envCHTLSCAFile,
	envCHTLSCertFile,
	envCHTLSKeyFile,
	envCHTLSServerName,
	envCHTLSSkipVerify,
	envCHHTTPHeaders,
	envCHHTTPURLPath,
	envCHHTTPMaxConns,
	envCHHTTPProxyURL,
	envHTTPReadTimeout,
	envHTTPReadHdrTimeout,
	envHTTPWriteTimeout,
	envHTTPIdleTimeout,
	envHTTPMaxHeaderBytes,
	envHTTPTLSEnabled,
	envHTTPTLSCertFile,
	envHTTPTLSKeyFile,
	envHTTPTLSClientCAFile,
	envHTTPMaxBodyBytes,
	envLokiTailWriteTO,
	envLokiPatternsMinVolume,
	envPromMetadataLookback,
	envDeltaPrefixLookback,
	envDeltaPrefixReadEnabled,
	envRBGNMaxRows,
	envRBGNMaxDensityUnits,
	envDebugPProf,
	envTempoStructuralTwoPhase,
	envTempoMaxTraceDuration,
	envTempoMaxQueryExprSize,
	envAutoCreateSchema,
	envAutoCreateDatabase,
	envSchemaCluster,
	envSchemaTableEngine,
	envSchemaTTL,
	envSchemaTTLMetrics,
	envSchemaTTLLogs,
	envSchemaTTLTraces,
	envSchemaLogsBodyTTL,
	envSchemaTracesEvLinksTTL,
	envSchemaDBReplicated,
	envSchemaDBReplPath,
	envSchemaDBReplShard,
	envSchemaDBReplReplica,
	envSchemaStoragePolicy,
	envSchemaTierVolume,
	envSchemaTierAfter,
	envSchemaTierAfterMetrics,
	envSchemaTierAfterLogs,
	envSchemaTierAfterTraces,
	envSchemaSettings,
	envSchemaDeltaPrefixEnabled,
	envSchemaMetricsTimestampPrec,
	envSchemaTraceMaterializedAttrsEnabled,
	envRequirementsCheck,
	envExperimentalTSGrid,
	envExperimentalDistributedMode,
	envLogCommentShape,
	envResultCacheIngestLag,
	envResultCacheTTL,
	envCHOptimizations,
	envCHOptimizationsMode,
	envCHOptCorpusEnabled,
	envCHOptCorpusInterval,
	envCHOptCorpusSinkPath,
	envCHOptCorpusRing,
	envCHOptCorpusSinkMode,
	envCHQueryWorkload,
	envLogFormat,
	envLogLevel,
	envOTLPEndpoint,
	envOTLPInsecure,
	envOTLPHeaders,
	envOTLPTimeout,
	envOTLPExportInterval,
	envOTLPMetricsEnabled,
	envOTLPLogsEnabled,
	envOTLPTracesEnabled,
	envAdmitDisabled,
	envAdmitProm,
	envAdmitLoki,
	envAdmitTempo,
	envAdmitTail,
	envEnabledHeads,
}

// newLoader builds the per-call viper instance: a fresh viper.New()
// (never the package-global singleton, so the loader is testable and
// embeddable), with every CERBERUS_* key explicitly bound to its
// identically-named environment variable via BindEnv(key, key) and seeded
// with the exact historical default. Per-key BindEnv (rather than
// SetEnvPrefix + AutomaticEnv) is deliberate: our viper keys are already
// the full CERBERUS_<NAME> strings, and AutomaticEnv would re-apply the
// prefix and look up CERBERUS_CERBERUS_<NAME>, breaking the contract.
// An optional `cerberus.yaml` config file is merged in beneath env vars;
// its absence is silently tolerated, while a file that cannot be parsed or
// carries an unknown key is a hard error. Precedence is viper's native
// ordering — env var > config file > default — so a CERBERUS_* env var
// always wins over a file value.
//
// The returned Lookup serves the same two sources to the settings this
// registry does not own: the `cerberus migrate` verbs, and the read-side
// schema shape that `internal/schema` resolves for itself.
func newLoader() (*viper.Viper, *Lookup, error) {
	v := newDefaults()

	// Optional config file: cerberus.yaml in the working directory or
	// /etc/cerberus, translated from the chart's nested shape into the flat
	// settings this registry knows. Env vars always win (viper precedence:
	// explicit Set > env > config file > default), so the file supplies
	// defaults and never overrides an operator's environment.
	//
	// A missing file is not an error — the environment configures cerberus
	// completely on its own. A file that exists and cannot be understood IS
	// one: it was written to configure something, and starting with it
	// silently ignored is how a gateway ends up serving on defaults nobody
	// chose.
	file, path, err := loadConfigFile()
	if err != nil {
		return nil, nil, err
	}
	if len(file) > 0 {
		merged := make(map[string]any, len(file))
		for k, val := range file {
			merged[k] = val
		}
		if err := v.MergeConfigMap(merged); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	return v, &Lookup{settings: file}, nil
}

// newDefaults builds the loader's env-bound registry seeded with the built-in
// defaults and nothing else. It is separate from newLoader because the
// generated docs must report what cerberus ships with: reading them through a
// loader that had merged a cerberus.yaml would document whichever directory the
// generator happened to run in.
func newDefaults() *viper.Viper {
	v := viper.New()
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	for _, key := range allEnvKeys {
		// Two-arg BindEnv binds the viper key to the literal env-var
		// name with no prefix munging — key and env var are the same
		// CERBERUS_<NAME> string. BindEnv only errors on an empty key,
		// which is impossible here.
		_ = v.BindEnv(key, key)
	}

	// Defaults — the exact historical values. Durations/bools are stored
	// as their typed Go values so viper's getters and config-file
	// unmarshalling agree.
	v.SetDefault(envHTTPAddr, defaultHTTPAddr)
	v.SetDefault(envCHAddr, defaultCHAddr)
	v.SetDefault(envCHDataShards, chopt.DefaultClusterTopology().DataShardCount)
	v.SetDefault(envCHDatabase, defaultCHDatabase)
	v.SetDefault(envCHUsername, defaultCHUsername)
	v.SetDefault(envCHPassword, defaultCHPassword)
	v.SetDefault(envCHDialTimeout, defaultCHDialTimeout.String())
	v.SetDefault(envCHMaxOpenConns, defaultCHMaxOpenConns)
	v.SetDefault(envCHMaxIdleConns, defaultCHMaxIdleConns)
	v.SetDefault(envCHConnMaxLifetime, defaultCHConnMaxLifetime.String())
	v.SetDefault(envCHKeepAliveEnabled, defaultCHKeepAliveEnabled)
	v.SetDefault(envCHKeepAliveIdle, defaultCHKeepAliveIdle.String())
	v.SetDefault(envCHKeepAliveInterval, defaultCHKeepAliveInterval.String())
	v.SetDefault(envCHKeepAliveCount, defaultCHKeepAliveCount)
	v.SetDefault(envQueryMaxSamples, defaultQueryMaxSamples)
	v.SetDefault(envQueryTimeout, defaultQueryTimeout.String())
	v.SetDefault(envCHQueryMaxMemory, defaultCHQueryMaxMemory)
	v.SetDefault(envCHBreakerEnabled, defaultCHBreakerEnabled)
	v.SetDefault(envCHBreakerThreshold, defaultCHBreakerThreshold)
	v.SetDefault(envCHBreakerWindow, defaultCHBreakerWindow.String())
	v.SetDefault(envCHBreakerOpenIntrvl, defaultCHBreakerOpenInterval.String())
	v.SetDefault(envCHProtocol, defaultCHProtocol)
	v.SetDefault(envCHConnOpenStrategy, defaultCHConnOpenStrategy)
	v.SetDefault(envCHReadTimeout, defaultCHReadTimeout)
	v.SetDefault(envCHCompression, defaultCHCompression)
	v.SetDefault(envCHCompressionLevel, defaultCHCompressionLevel)
	v.SetDefault(envCHBlockBufferSize, defaultCHBlockBufferSize)
	v.SetDefault(envCHMaxComprBuffer, defaultCHMaxCompressionBuffer)
	v.SetDefault(envCHFreeBufOnRelease, defaultCHFreeBufOnConnRelease)
	v.SetDefault(envCHDebug, defaultCHDebug)
	v.SetDefault(envCHTLSEnabled, defaultCHTLSEnabled)
	v.SetDefault(envCHTLSCAFile, "")
	v.SetDefault(envCHTLSCertFile, "")
	v.SetDefault(envCHTLSKeyFile, "")
	v.SetDefault(envCHTLSServerName, "")
	v.SetDefault(envCHTLSSkipVerify, defaultCHTLSSkipVerify)
	v.SetDefault(envCHHTTPHeaders, "")
	v.SetDefault(envCHHTTPURLPath, "")
	v.SetDefault(envCHHTTPMaxConns, defaultCHHTTPMaxConns)
	v.SetDefault(envCHHTTPProxyURL, "")
	v.SetDefault(envHTTPReadTimeout, defaultHTTPReadTimeout.String())
	v.SetDefault(envHTTPReadHdrTimeout, defaultHTTPReadHeaderTimeout.String())
	v.SetDefault(envHTTPWriteTimeout, defaultHTTPWriteTimeout.String())
	v.SetDefault(envHTTPIdleTimeout, defaultHTTPIdleTimeout.String())
	v.SetDefault(envHTTPMaxHeaderBytes, defaultHTTPMaxHeaderBytes)
	setHTTPTLSDefaults(v)
	v.SetDefault(envHTTPMaxBodyBytes, defaultHTTPMaxBodyBytes)
	// Grouped into one call — see setLokiDefaults's own doc — purely to keep
	// this function under golangci-lint's funlen cap.
	setLokiDefaults(v)
	v.SetDefault(envPromMetadataLookback, defaultPromMetadataLookback.String())
	// Grouped into one call — see setDeltaPrefixAndRBGNDefaults's own doc —
	// purely to keep this function under golangci-lint's funlen cap; the
	// four defaults have no relationship to each other beyond being set at
	// this point in newDefaults's own sequence.
	setDeltaPrefixAndRBGNDefaults(v)
	// pprof is OFF by default — the profiling surface is opt-in only.
	v.SetDefault(envDebugPProf, false)
	v.SetDefault(envTempoStructuralTwoPhase, true)
	// internal/schema owns the default (DefaultOTelTraces carries it to every
	// caller that builds a traces schema without this loader).
	v.SetDefault(envTempoMaxTraceDuration, schema.DefaultMaxTraceDuration.String())
	v.SetDefault(envTempoMaxQueryExprSize, schema.DefaultMaxQueryExpressionSizeBytes)
	v.SetDefault(envAutoCreateSchema, defaultAutoCreateSchema)
	// Schema-provisioning bool + duration knobs need a non-empty default so
	// the getBool / getDuration parsers don't reject an unset value. The
	// string knobs (cluster, table engine, database replicated
	// path/shard/replica) resolve "" via getString and need none —
	// internal/schema/ddl supplies the {shard}/{replica} macro fallbacks and
	// the bare ReplicatedMergeTree engine when the database is Replicated.
	v.SetDefault(envSchemaDBReplicated, defaultSchemaDBReplicated)
	setSchemaTTLDefaults(v)
	v.SetDefault(envSchemaTierAfter, defaultSchemaTierAfter)
	v.SetDefault(envSchemaTierAfterMetrics, defaultSchemaTierAfter)
	v.SetDefault(envSchemaTierAfterLogs, defaultSchemaTierAfter)
	v.SetDefault(envSchemaTierAfterTraces, defaultSchemaTierAfter)
	v.SetDefault(envSchemaDeltaPrefixEnabled, defaultSchemaDeltaPrefixEnabled)
	v.SetDefault(envSchemaMetricsTimestampPrec, schema.MetricsTimestampNanos.String())
	v.SetDefault(envSchemaTraceMaterializedAttrsEnabled, defaultSchemaTraceMaterializedAttrsEnabled)
	v.SetDefault(envRequirementsCheck, defaultRequirementsCheck)
	v.SetDefault(envExperimentalTSGrid, defaultExperimentalTSGrid)
	v.SetDefault(envExperimentalDistributedMode, defaultExperimentalDistributedMode)
	v.SetDefault(envLogCommentShape, defaultLogCommentShape)
	// Grouped for the same reason setDeltaPrefixAndRBGNDefaults is: keeping
	// newDefaults under golangci-lint's funlen cap. The two result-cache
	// defaults have no relationship to each other beyond being set here.
	setResultCacheDefaults(v)
	setCHOptDefaults(v)
	v.SetDefault(envLogFormat, defaultLogFormat)
	v.SetDefault(envLogLevel, defaultLogLevel)
	setOTLPDefaults(v)
	setAdmitDefaults(v)
	v.SetDefault(envEnabledHeads, defaultEnabledHeads)
	return v
}

// setOTLPDefaults groups the direct-export destination and per-signal defaults
// to keep newDefaults below golangci-lint's statement limit.
func setOTLPDefaults(v *viper.Viper) {
	v.SetDefault(envOTLPEndpoint, defaultOTLPEndpoint)
	v.SetDefault(envOTLPInsecure, defaultOTLPInsecure)
	v.SetDefault(envOTLPHeaders, defaultOTLPHeaders)
	v.SetDefault(envOTLPTimeout, defaultOTLPTimeout.String())
	v.SetDefault(envOTLPExportInterval, defaultOTLPExportInterval.String())
	v.SetDefault(envOTLPMetricsEnabled, defaultOTLPSignalEnabled)
	v.SetDefault(envOTLPLogsEnabled, defaultOTLPSignalEnabled)
	v.SetDefault(envOTLPTracesEnabled, defaultOTLPSignalEnabled)
}

// setLokiDefaults seeds the Loki-head knob defaults together. Extracted
// from newDefaults purely to keep that function under golangci-lint's
// funlen cap (mirrors setDeltaPrefixAndRBGNDefaults's / setAdmitDefaults's
// own established precedent just below) — the two defaults are otherwise
// unrelated beyond both being Loki-specific.
func setLokiDefaults(v *viper.Viper) {
	v.SetDefault(envLokiTailWriteTO, defaultLokiTailWriteTimeout.String())
	v.SetDefault(envLokiPatternsMinVolume, defaultLokiPatternsMinVolume)
}

// setDeltaPrefixAndRBGNDefaults seeds the DELTA-prefix reconstruction
// defaults and the RangeBucketGridNative resource-bound override defaults
// together. Extracted from newDefaults purely to keep that function under
// golangci-lint's funlen cap (mirrors setCHOptDefaults's / setAdmitDefaults's
// own established precedent just below) — the four defaults are otherwise
// unrelated, grouped only by having been added to newDefaults at
// consecutive points in its history.
func setDeltaPrefixAndRBGNDefaults(v *viper.Viper) {
	v.SetDefault(envDeltaPrefixLookback, defaultDeltaPrefixLookback.String())
	// The query-path DELTA-prefix aggregate mechanism is OFF by default —
	// see Config.DeltaPrefixReadEnabled's doc for why this must stay a
	// separate, later, operator-verified opt-in from schema provisioning.
	v.SetDefault(envDeltaPrefixReadEnabled, defaultDeltaPrefixReadEnabled)
	v.SetDefault(envRBGNMaxRows, defaultRBGNMaxRows)
	// 0 is the SENTINEL for "derive from CERBERUS_CH_QUERY_MAX_MEMORY" — see
	// rbgnDensityUnitsForMemory for why this bound cannot be a fixed constant.
	v.SetDefault(envRBGNMaxDensityUnits, 0)
}

// setSchemaTTLDefaults seeds every row- and column-level TTL default —
// CERBERUS_SCHEMA_TTL{,_METRICS,_LOGS,_TRACES} and, for the column-level
// pair (cerberus issue #2769), CERBERUS_SCHEMA_LOGS_BODY_TTL /
// CERBERUS_SCHEMA_TRACES_EVENTS_LINKS_TTL — all to defaultSchemaTTL's "0s"
// literal. The column-level pair's zero carries a genuinely different
// meaning from the row-level fields' zero (no column TTL at all, rather
// than "inherit the global TTL"), but the same literal, since both are
// simply "no duration configured". Extracted purely to keep newDefaults
// under golangci-lint's funlen cap, mirroring setDeltaPrefixAndRBGNDefaults
// above.
func setSchemaTTLDefaults(v *viper.Viper) {
	v.SetDefault(envSchemaTTL, defaultSchemaTTL)
	v.SetDefault(envSchemaTTLMetrics, defaultSchemaTTL)
	v.SetDefault(envSchemaTTLLogs, defaultSchemaTTL)
	v.SetDefault(envSchemaTTLTraces, defaultSchemaTTL)
	v.SetDefault(envSchemaLogsBodyTTL, defaultSchemaTTL)
	v.SetDefault(envSchemaTracesEvLinksTTL, defaultSchemaTTL)
}

// setResultCacheDefaults seeds CERBERUS_RESULT_CACHE_INGEST_LAG /
// CERBERUS_RESULT_CACHE_TTL. Extracted purely to keep newDefaults under
// golangci-lint's funlen cap, mirroring setDeltaPrefixAndRBGNDefaults above.
func setResultCacheDefaults(v *viper.Viper) {
	v.SetDefault(envResultCacheIngestLag, defaultResultCacheIngestLag.String())
	v.SetDefault(envResultCacheTTL, defaultResultCacheTTL.String())
}

// setCHOptDefaults seeds the CERBERUS_CH_OPTIMIZATIONS* and
// CERBERUS_CH_OPT_CORPUS_* defaults. Extracted from newLoader so the
// auto-picker + corpus knobs do not inflate newLoader's statement count; the
// defaults are the exact values documented in docs/clickhouse-optimizations.md.
func setCHOptDefaults(v *viper.Viper) {
	v.SetDefault(envCHOptimizations, defaultCHOptimizations)
	v.SetDefault(envCHOptimizationsMode, defaultCHOptimizationsMode)
	v.SetDefault(envCHOptCorpusEnabled, defaultCHOptCorpusEnabled)
	v.SetDefault(envCHOptCorpusInterval, defaultCHOptCorpusInterval.String())
	v.SetDefault(envCHOptCorpusSinkPath, defaultCHOptCorpusSinkPath)
	v.SetDefault(envCHOptCorpusRing, defaultCHOptCorpusRing)
	v.SetDefault(envCHOptCorpusSinkMode, defaultCHOptCorpusSinkMode)
	v.SetDefault(envCHQueryWorkload, defaultCHQueryWorkload)
}

// setAdmitDefaults seeds the CERBERUS_ADMIT_* defaults: the master
// off-switch plus the four admission budgets. Extracted from newDefaults
// for the same reason setCHOptDefaults was — the budgets are one
// coherent family (three per-head request caps and the Loki /tail cap
// that bounds occupancy rather than throughput), and grouping them keeps
// newDefaults a flat list of unrelated knobs instead of growing a
// sub-block every time the family does.
func setAdmitDefaults(v *viper.Viper) {
	v.SetDefault(envAdmitDisabled, defaultAdmitDisabled)
	v.SetDefault(envAdmitProm, DefaultAdmitProm)
	v.SetDefault(envAdmitLoki, DefaultAdmitLoki)
	v.SetDefault(envAdmitTempo, DefaultAdmitTempo)
	v.SetDefault(envAdmitTail, DefaultAdmitTail)
}

// Built-in defaults, kept as named constants so newLoader's SetDefault
// calls and the doc comment can't drift. String/bool defaults that have
// no other natural home live here; the int / duration budget defaults
// keep their original homes below (they carry longer rationale comments).
const (
	defaultHTTPAddr                 = ":8080"
	defaultCHAddr                   = "localhost:9000"
	defaultCHDatabase               = "default"
	defaultCHUsername               = "default"
	defaultCHPassword               = ""
	defaultAutoCreateSchema         = false
	defaultSchemaDBReplicated       = false
	defaultSchemaTTL                = "0s"
	defaultSchemaTierAfter          = "0s"
	defaultSchemaDeltaPrefixEnabled = false
	// defaultSchemaTraceMaterializedAttrsEnabled keeps materialized
	// attribute column provisioning + routing OFF until an operator opts
	// in — see SchemaProvisioning.TraceMaterializedAttrsEnabled's doc.
	defaultSchemaTraceMaterializedAttrsEnabled = false
	// defaultDeltaPrefixReadEnabled keeps the exact DELTA-prefix aggregate
	// query path OFF until an operator explicitly declares backfill
	// complete AND verified — see Config.DeltaPrefixReadEnabled's doc.
	defaultDeltaPrefixReadEnabled = false
	defaultRequirementsCheck      = true
	defaultExperimentalTSGrid     = false
	// defaultExperimentalDistributedMode keeps ClickHouse Distributed-table
	// multi-shard routing OFF: an experimental path must be opted into
	// explicitly, never reached by setting the shard count alone — see
	// clusterTopologyFromEnv.
	defaultExperimentalDistributedMode = false
	defaultLogCommentShape             = false
	// defaultResultCacheIngestLag / defaultResultCacheTTL back
	// Config.ResultCacheIngestLag / Config.ResultCacheTTL — see their own doc
	// comments for the reasoning behind each five-minute default.
	defaultResultCacheIngestLag = 5 * time.Minute
	defaultResultCacheTTL       = 5 * time.Minute
	// defaultCHOptimizations is "auto": enable every auto-eligible feature the
	// connected server supports. Auto-eligibility (Feature.AutoSelect) is a
	// separate axis from maturity (Feature.Stability) — `auto` turns on the
	// 24.8-safe stable wins (aggregation_in_order), newer stable features
	// (condition_cache on >= 25.3), AND the experimental-maturity native
	// timeSeries*ToGrid aggregates on a capable server, while the deliberate
	// perf-tradeoff feature (columnar_result_decode) stays opt-in only.
	defaultCHOptimizations = "auto"
	// defaultCHOptimizationsMode is "enforcing": an explicitly-requested but
	// unsupported feature ABORTS startup (FATAL). `auto`/`off` already cover the
	// graceful paths, so naming an explicit feature list means "I require these".
	// Set CERBERUS_CH_OPTIMIZATIONS_MODE=permissive to WARN-and-skip instead.
	defaultCHOptimizationsMode = "enforcing"
	// defaultCHOptCorpusEnabled is false: the query_log performance-corpus
	// reconciler is opt-in (it needs system.query_log access and is
	// production-only; chDB has no query_log).
	defaultCHOptCorpusEnabled = false
	// defaultCHOptCorpusSinkPath is empty: no JSONL sink unless an operator
	// supplies a path.
	defaultCHOptCorpusSinkPath = ""
	// defaultCHQueryWorkload is empty: no `workload` setting is stamped on
	// any query unless an operator names one — the knob is off by default.
	defaultCHQueryWorkload = ""
	// defaultCHOptCorpusSinkMode is the JSONL file sink; "chtable" selects the
	// cerberus_router_corpus table instead.
	defaultCHOptCorpusSinkMode = "jsonl"
	// defaultCHOptCorpusRing is the reconciler ring capacity when the operator
	// does not override it. It mirrors optcorpus's own internal default; the
	// reconciler clamps a non-positive value to the same floor.
	defaultCHOptCorpusRing    = 4096
	defaultLogFormat          = "text"
	defaultLogLevel           = "info"
	defaultOTLPEndpoint       = ""
	defaultOTLPInsecure       = false
	defaultOTLPHeaders        = ""
	defaultOTLPSignalEnabled  = true
	defaultCHBreakerEnabled   = true
	defaultCHKeepAliveEnabled = true
	defaultAdmitDisabled      = false
	// The per-head ADMIT_{PROM,LOKI,TEMPO} defaults are the numeric caps
	// DefaultAdmitProm / Loki / Tempo (registered directly as the viper
	// defaults): admission control is ON out of the box at each head's
	// conservative cap. An explicit env value (an integer, or true/false)
	// overrides; see getAdmitCap.
)

const (
	defaultCHDialTimeout      time.Duration = 5 * time.Second
	defaultOTLPTimeout        time.Duration = 10 * time.Second
	defaultOTLPExportInterval time.Duration = 10 * time.Second
)

// ClickHouse protocol / strategy / compression enum vocabularies. The
// defaults reproduce today's behaviour exactly: native protocol, in-order
// host selection, and no wire compression — so an operator who sets none of
// these knobs gets the same connection cerberus has always opened.
const (
	chProtocolNative = "native"
	chProtocolHTTP   = "http"

	chConnOpenInOrder    = "in_order"
	chConnOpenRoundRobin = "round_robin"

	chCompressionNone = "none"
	chCompressionLZ4  = "lz4"
	chCompressionZSTD = "zstd"

	defaultCHProtocol         = chProtocolNative
	defaultCHConnOpenStrategy = chConnOpenInOrder
	defaultCHCompression      = chCompressionNone
	// defaultCHReadTimeout is empty so a socket ReadTimeout is DERIVED from
	// CERBERUS_QUERY_TIMEOUT (the deterministic restart-recovery ceiling, see
	// chclient.buildOptions). A non-empty CERBERUS_CH_READ_TIMEOUT overrides
	// the derivation. Empty (not "0s") keeps the value "unset" so the
	// derivation path stays in effect rather than forcing ReadTimeout to 0.
	defaultCHReadTimeout = ""
	// defaultCHCompressionLevel is 0: "no explicit level". Sending a level
	// while CERBERUS_CH_COMPRESSION=none is rejected (see the dependency
	// matrix); 0 means the driver's per-method default level applies.
	defaultCHCompressionLevel = 0
	// defaultCHBlockBufferSize / defaultCHMaxCompressionBuffer / the HTTP
	// per-host cap are all 0 = "leave the driver default" (2 / 10 MiB / Go's
	// default), so an unset knob is byte-identical to before it existed.
	defaultCHBlockBufferSize      = 0
	defaultCHMaxCompressionBuffer = 0
	defaultCHHTTPMaxConns         = 0
	defaultCHFreeBufOnConnRelease = false
	defaultCHDebug                = false
	defaultCHTLSEnabled           = false
	defaultCHTLSSkipVerify        = false
)

// Compression level bounds. clickhouse-go consumes Compression.Level
// differently per method (lz4hc honours it; the SpeedDefault-pinned zstd
// writer ignores it), but cerberus still validates the level against the
// method's documented range so a typo fails fast at startup instead of
// silently doing nothing. lz4: 0..12 (0 = driver default = LZ4HC level 9;
// 12 = compress.LevelLZ4HCMax). zstd: 1..22, the conventional ZSTD range
// that ClickHouse's server-side network_zstd_compression_level accepts.
const (
	chCompressionLZ4MinLevel  = 0
	chCompressionLZ4MaxLevel  = 12
	chCompressionZSTDMinLevel = 1
	chCompressionZSTDMaxLevel = 22
)

// chBlockBufferMax is the inclusive upper bound on CERBERUS_CH_BLOCK_BUFFER_SIZE
// — the driver field is a uint8, so 255 is the hard ceiling. The lower bound
// is 1 (0 means "unset / driver default 2", handled before this check).
const chBlockBufferMax = 255

// HTTP server timeout defaults (cmd/cerberus's http.Server). The header
// timeout is the promoted 5s that was previously hardcoded; read / write
// default to 0 (unlimited) so streaming responses (Loki /tail WebSocket,
// long query_range matrices) are never cut mid-stream; idle bounds an
// otherwise-leaked keep-alive connection. MaxHeaderBytes 0 = Go's 1 MiB
// default.
const (
	defaultHTTPReadTimeout       time.Duration = 0
	defaultHTTPReadHeaderTimeout time.Duration = 5 * time.Second
	defaultHTTPWriteTimeout      time.Duration = 0
	defaultHTTPIdleTimeout       time.Duration = 120 * time.Second
	defaultHTTPMaxHeaderBytes                  = 0
)

// defaultHTTPMaxBodyBytes caps an inbound HTTP request body (4 MiB). It bounds
// ParseForm/FormValue reads on the Prom/Loki/Tempo HTTP paths so an
// unauthenticated client cannot stream an unbounded body into process memory.
// The gRPC path is unaffected (it has its own framing). 0 disables the cap.
const defaultHTTPMaxBodyBytes int64 = 4 << 20

// defaultLokiTailWriteTimeout promotes the previously-hardcoded
// tailWriteTimeout in internal/api/loki/tail.go: the bound on a single
// /tail WebSocket write before a slow / dead client is torn down.
const defaultLokiTailWriteTimeout time.Duration = 10 * time.Second

// defaultLokiPatternsMinVolume promotes the previously-hardcoded
// minimumPatternVolume in internal/api/loki/patterns.go: the minimum total
// sample count a /patterns cluster must reach before it is returned,
// verified against upstream Loki's minClusterSize (cerberus issue #2081).
const defaultLokiPatternsMinVolume = 30

// defaultPromMetadataLookback is zero on purpose: "no explicit lookback
// configured", which leaves the windowless metadata scan on the Prom
// handler's own conservative fallback horizon. A non-zero default here would
// duplicate that fallback in a second place and drift from it.
const defaultPromMetadataLookback time.Duration = 0

// defaultDeltaPrefixLookback is the default DELTA-temporality
// prefix-reconstruction lookback bound (see Config.DeltaPrefixLookback's doc
// for the full tradeoff). 24h: OTel collectors accumulating DELTA sums
// typically reset their running total on restart/redeploy, so a day's
// lookback captures the overwhelming majority of genuine resets while
// keeping the scan retention-independent rather than O(retention). Unlike
// defaultPromMetadataLookback, non-zero IS the resolved default here — `0`
// is reserved for an operator's EXPLICIT opt-out (see FromEnv's
// deltaPrefixLookback parse for why no separate resolve-to-default step is
// needed).
const defaultDeltaPrefixLookback time.Duration = 24 * time.Hour

// defaultCHOptCorpusInterval is how often the query_log performance-corpus
// reconciler reconciles recently-dispatched query_ids against
// system.query_log. 60s keeps the query_log read rate-limited (one batch per
// interval) while staying fresh enough to capture a recent shape's cost.
const defaultCHOptCorpusInterval time.Duration = 60 * time.Second

// defaultQueryMaxSamples is the default-on per-query sample budget. A
// query whose result-set drain crosses the budget is aborted (all
// three heads map it to HTTP 422 — Prom: errorType=execution with
// Prometheus's exact --query.max-samples wire message) instead of
// materialising an unbounded matrix in process memory. This is the
// backstop for the matrixFromCursor OOM class: prod hit it with the
// budget effectively unset (the old default was Prometheus's
// 50,000,000, which on cerberus's heavier label-carrying rows is no
// real cap on a ~2Gi pod). 5,000,000 is the top of the
// empirically-safe range for a 2Gi heap — it is what the k3d e2e stack
// runs, and is high enough that realistic Grafana query_range fan-outs
// over OTel data stay well under it — while bounding the blast radius
// of a runaway drain. Cerberus DELIBERATELY departs from upstream
// Prometheus's 50M default here: parity on the rejection *contract*
// (the 422 + exact message) is what matters; parity on a default sized
// for 16-byte in-memory samples does not. Set CERBERUS_QUERY_MAX_SAMPLES
// to raise it for big deployments; `0` is coerced back to this default
// (it never disables — see resolveQueryMaxSamples), and only an explicit
// `-1` disables the budget, loudly.
const defaultQueryMaxSamples int64 = 5_000_000

// querySamplesDisableSentinel is the ONLY value that disables the
// per-query sample budget. It is deliberately a negative, never-typed-by-
// accident value: the budget is the process-side OOM backstop for the
// matrixFromCursor drain, so a plain `0` — the env zero-value, and the
// easiest operator typo — must NOT silently turn it off (see
// resolveQueryMaxSamples). Disabling requires opting in to this sentinel
// AND surfaces a loud startup warning.
const querySamplesDisableSentinel int64 = -1

// resolveQueryMaxSamples maps the raw CERBERUS_QUERY_MAX_SAMPLES value to
// the budget the cursor enforces, closing the "0 = unlimited" trap that
// would re-open the matrixFromCursor OOM door the resource-bound audit
// closed. Semantics:
//
//   - n  > 0 : that exact budget.
//   - n == 0 : coerced to the default (the env zero-value can never
//     accidentally disable the backstop); a warning notes the coercion.
//   - n == -1 (querySamplesDisableSentinel): budget DISABLED — a loud
//     warning makes the off state impossible to ship silently.
//   - n  < -1 : rejected.
//
// The unlike-its-siblings asymmetry (CERBERUS_CH_QUERY_MAX_MEMORY /
// CERBERUS_QUERY_TIMEOUT both treat 0 as "unset/disabled") is deliberate:
// those caps are enforced server-side by ClickHouse, while the sample
// budget is the only bound on cerberus-process heap, so losing it
// accidentally is the one that OOMs the pod.
func resolveQueryMaxSamples(n int64) (int64, error) {
	switch {
	case n > 0:
		return n, nil
	case n == 0:
		slog.Default().Warn(
			"CERBERUS_QUERY_MAX_SAMPLES=0 does not disable the per-query sample budget; coercing to the default. Set -1 to deliberately disable (not recommended — removes the process-OOM backstop).",
			"env", envQueryMaxSamples,
			"applied", defaultQueryMaxSamples,
		)
		return defaultQueryMaxSamples, nil
	case n == querySamplesDisableSentinel:
		slog.Default().Warn(
			"CERBERUS_QUERY_MAX_SAMPLES=-1: the per-query sample budget is DISABLED. The process-OOM backstop is OFF; a runaway result-set drain can OOM the pod.",
			"env", envQueryMaxSamples,
		)
		return querySamplesDisableSentinel, nil
	default:
		return 0, fmt.Errorf("%s: must be > 0, 0 (use default), or -1 (disable); got %d", envQueryMaxSamples, n)
	}
}

// queryMaxSamplesFromEnv reads CERBERUS_QUERY_MAX_SAMPLES and resolves it via
// resolveQueryMaxSamples. Factored out of FromEnv purely to keep that
// function under golangci-lint's funlen cap; resolveQueryMaxSamples stays a
// standalone function since query_max_samples_test.go exercises it directly
// against raw int64 inputs.
func queryMaxSamplesFromEnv(v *viper.Viper) (int64, error) {
	n, err := getInt64(v, envQueryMaxSamples)
	if err != nil {
		return 0, err
	}
	return resolveQueryMaxSamples(n)
}

// defaultRBGNMaxRows mirrors internal/chsql's own
// maxRangeBucketGridNativeRows (25,000,000) — kept as an independent
// constant, the same duplication defaultDeltaPrefixLookback's own doc
// already establishes the precedent for (chsql may not import
// internal/config; see .go-arch-lint.yml), so
// Config.RangeBucketGridNativeMaxRows resolves to the SAME
// real-ClickHouse-calibrated value chsql itself falls back to when nothing
// threads a ctx override at all. See
// internal/chsql/range_bucket_grid_native_bound.go's own calibration doc
// for the real evidence grounding the number, and its "Operator override"
// section for why raising it above this default forfeits that evidence.
//
// The density axis has NO such mirrored default, deliberately: unlike rows,
// resolveRBGNMaxDensityUnits derives the unset (0) case from
// CERBERUS_CH_QUERY_MAX_MEMORY via rbgnDensityUnitsForMemory rather than
// falling back to a fixed number. A defaultRBGNMaxDensityUnits constant sat
// here claiming to be that fallback until #3188; nothing read it, and the
// value it named (400,000,000) was not what an unset knob resolves to.
const (
	defaultRBGNMaxRows int64 = 25_000_000

	// rbgnDensityUnitsPerGiB is the density bound granted per GiB of
	// CERBERUS_CH_QUERY_MAX_MEMORY, and rbgnDensityUnitsFloor is the bound a
	// sub-GiB cap still gets. Both are fitted to the conservative end of the
	// real-ClickHouse sweep tabulated on rbgnDensityUnitsForMemory, which is
	// also where the reasoning for margining downward rather than upward
	// lives. bytesPerGiB / bytesPerGiB4 are that arithmetic's units (a GiB,
	// and the quarter-GiB step the remainder is credited in).
	rbgnDensityUnitsPerGiB int64 = 9_000_000
	rbgnDensityUnitsFloor  int64 = 2_500_000
	bytesPerGiB            int64 = 1 << 30
	bytesPerGiB4           int64 = bytesPerGiB / 4
)

// resolveRBGNMaxRows / resolveRBGNMaxDensityUnits map the raw
// CERBERUS_RANGE_BUCKET_GRID_NATIVE_MAX_ROWS /
// …MAX_DENSITY_UNITS values to the bound cerberus actually enforces,
// mirroring resolveQueryMaxSamples' own "0 coerces to the default, with a
// warning; negative is rejected" contract — unlike
// CERBERUS_QUERY_MAX_SAMPLES there is no legitimate "disable this guard"
// sentinel here (a resource-safety bound has no meaningful off state: see
// range_bucket_grid_native_bound.go's own "Operator override" doc), so
// this is the simpler two-branch form.
func resolveRBGNMaxRows(n int64) (int64, error) {
	switch {
	case n > 0:
		return n, nil
	case n == 0:
		slog.Default().Warn(
			"CERBERUS_RANGE_BUCKET_GRID_NATIVE_MAX_ROWS=0 does not disable the resource bound; coercing to the default.",
			"env", envRBGNMaxRows,
			"applied", defaultRBGNMaxRows,
		)
		return defaultRBGNMaxRows, nil
	default:
		return 0, fmt.Errorf("%s: must be >= 0 (0 uses the default); got %d", envRBGNMaxRows, n)
	}
}

func resolveRBGNMaxDensityUnits(n, chQueryMaxMemory int64) (int64, error) {
	switch {
	case n > 0:
		return n, nil
	case n == 0:
		// Unset (or an explicit 0, which has never disabled the bound): derive
		// it from the query memory cap this guard exists to defend.
		return rbgnDensityUnitsForMemory(chQueryMaxMemory), nil
	default:
		return 0, fmt.Errorf("%s: must be >= 0 (0 derives the bound from %s); got %d",
			envRBGNMaxDensityUnits, envCHQueryMaxMemory, n)
	}
}

// rbgnDensityUnitsForMemory derives the RangeBucketGridNative density bound
// from the per-query ClickHouse memory cap it defends.
//
// The bound is NOT a fixed number of cost units, because the cost units it
// counts are a proxy for BYTES and the byte ceiling is configurable. Measured
// on real ClickHouse 26.6 (253 series, cerberus's own auto-derived spill
// settings, sweeping the `rawRows x width^2` cost the guard computes until
// ClickHouse answered MEMORY_LIMIT_EXCEEDED):
//
//	cap     width   cost units at the real cliff
//	1 GiB      68   11,698,720
//	1 GiB      34   14,623,400
//	6 GiB      68  102,948,736
//	6 GiB      34  102,071,332
//	6 GiB     136   98,269,248
//
// Two things follow, and the previous fixed 400,000,000 constant got both
// wrong. First, the cliff scales with the cap — roughly an order of magnitude
// between 1 GiB and 6 GiB — so ONE constant cannot fit both: 400M was ~34x
// too permissive at the 1 GiB default and ~4x too permissive at the 6 GiB
// caps real deployments run, which is why production queries sailed past the
// guard and died on ClickHouse's own limit instead (#2677, #2681). Second,
// the `width^2` SHAPE the guard already used is right: at a fixed cap the
// cliff's cost-unit value is flat across a 4x width sweep (98.3M / 102.1M /
// 102.9M), which a linear-in-width model could not produce.
//
// The ratio is deliberately fitted to the CONSERVATIVE end of the measured
// band (the 1 GiB rows, ~11.7M units/GiB) rather than the mean, and then
// margined below it. Rejecting slightly early is the cheap direction: a
// rejection is now evidence the failure-driven route memo acts on
// (internal/engine/route_outcome.go), so an over-tight bound routes the query
// to a sharded execution that succeeds, while an over-loose one hands the
// operator a real OOM that no mechanism recovers from.
func rbgnDensityUnitsForMemory(chQueryMaxMemory int64) int64 {
	if chQueryMaxMemory <= 0 {
		return rbgnDensityUnitsPerGiB
	}
	units := (chQueryMaxMemory / bytesPerGiB) * rbgnDensityUnitsPerGiB
	if rem := chQueryMaxMemory % bytesPerGiB; rem > 0 {
		units += (rem / bytesPerGiB4) * (rbgnDensityUnitsPerGiB / 4)
	}
	if units < rbgnDensityUnitsFloor {
		return rbgnDensityUnitsFloor
	}
	return units
}

// connMaxLifetimeFromEnv reads the ClickHouse connection max-lifetime knob
// and rejects a non-positive value. Factored out of FromEnv purely to keep
// that function under golangci-lint's funlen cap.
func connMaxLifetimeFromEnv(v *viper.Viper) (time.Duration, error) {
	connMaxLifetime, err := getDuration(v, envCHConnMaxLifetime)
	if err != nil {
		return 0, err
	}
	if connMaxLifetime <= 0 {
		return 0, fmt.Errorf("%s: must be > 0, got %s", envCHConnMaxLifetime, connMaxLifetime)
	}
	return connMaxLifetime, nil
}

// queryTimeoutFromEnv reads the query execution timeout knob and rejects a
// negative value (zero means "no timeout"). Factored out of FromEnv purely
// to keep that function under golangci-lint's funlen cap.
func queryTimeoutFromEnv(v *viper.Viper) (time.Duration, error) {
	queryTimeout, err := getDuration(v, envQueryTimeout)
	if err != nil {
		return 0, err
	}
	if queryTimeout < 0 {
		return 0, fmt.Errorf("%s: must be >= 0, got %s", envQueryTimeout, queryTimeout)
	}
	return queryTimeout, nil
}

// headKnobs are the per-head query settings FromEnv reads through
// headKnobsFromEnv: the Loki patterns volume floor and the traces schema the
// Tempo head lowers with, carrying its maximum trace duration and its maximum
// query expression size.
type headKnobs struct {
	lokiPatternsMinVolume int
	traces                schema.Traces
}

// headKnobsFromEnv reads CERBERUS_LOKI_PATTERNS_MIN_VOLUME,
// CERBERUS_TEMPO_MAX_TRACE_DURATION and
// CERBERUS_TEMPO_MAX_QUERY_EXPRESSION_SIZE_BYTES onto the file-overridden
// traces schema. Factored out of FromEnv to keep that function under
// golangci-lint's funlen cap. A negative or malformed maximum trace duration
// is rejected, and so is a maximum query expression size that is not a
// positive byte size: zero would refuse every query.
func headKnobsFromEnv(v *viper.Viper, file *Lookup) (headKnobs, error) {
	minVolume, err := lokiPatternsMinVolumeFromEnv(v)
	if err != nil {
		return headKnobs{}, err
	}
	traces := schema.DefaultOTelTracesFrom(file.String)
	if traces.MaxTraceDuration, err = getNonNegativeDuration(v, envTempoMaxTraceDuration); err != nil {
		return headKnobs{}, err
	}
	traces.MaxQueryExpressionSizeBytes, err = getByteSizeInt(v, envTempoMaxQueryExprSize)
	if err != nil || traces.MaxQueryExpressionSizeBytes == 0 {
		return headKnobs{}, fmt.Errorf("%s: must be a byte size > 0, got %q",
			envTempoMaxQueryExprSize, getString(v, envTempoMaxQueryExprSize))
	}
	return headKnobs{lokiPatternsMinVolume: minVolume, traces: traces}, nil
}

// lokiPatternsMinVolumeFromEnv reads CERBERUS_LOKI_PATTERNS_MIN_VOLUME.
// Factored out of FromEnv purely to keep that function under
// golangci-lint's funlen cap. Unlike queryTimeoutFromEnv above, `0` is not
// coerced back to the default — it is a valid, explicit "disable the
// floor" choice (see Config.LokiPatternsMinVolume's doc comment) — so the
// only rejected value is negative.
func lokiPatternsMinVolumeFromEnv(v *viper.Viper) (int, error) {
	minVolume, err := getInt(v, envLokiPatternsMinVolume)
	if err != nil {
		return 0, err
	}
	if minVolume < 0 {
		return 0, fmt.Errorf("%s: must be >= 0, got %d", envLokiPatternsMinVolume, minVolume)
	}
	return minVolume, nil
}

// dataShardFanoutCapOverrideFromEnv reads CERBERUS_SOLVER_DATA_SHARD_FANOUT_CAP,
// which overrides chclient's data-shard fan-out admission gate's resolved cap
// (cerberus issues #3081, #3128). Optional — unset means "default to this
// Client's own MaxOpenConns", resolved inside chclient.NewDataShardFanoutGate,
// not here. Factored out of FromEnv purely to keep that function under
// golangci-lint's funlen cap.
//
// The EFFECTIVE cap (the override when set, else maxOpenConns — the same
// resolution chclient.NewDataShardFanoutGate performs) must be at least
// dataShardCount whenever dataShardCount > 1: the narrowest possible
// dispatch already charges the gate one full shard width, so a cap below
// that width can only be met by chclient clamping every dispatch's weight
// to the cap and admitting them one at a time — a deployment where the
// admission budget serialises all traffic and bounds nothing. That is a
// misconfiguration, refused here at the one boundary where both numbers are
// known, with an error naming the variable to raise, rather than served
// slowly with nothing in the logs naming the cause.
func dataShardFanoutCapOverrideFromEnv(v *viper.Viper, dataShardCount, maxOpenConns int) (*int64, error) {
	override, err := getOptionalInt64(v, envCHDataShardFanoutCapOverride)
	if err != nil {
		return nil, err
	}
	if override != nil && *override <= 0 {
		return nil, fmt.Errorf("%s: must be > 0 when set, got %d", envCHDataShardFanoutCapOverride, *override)
	}
	if dataShardCount <= 1 {
		return override, nil
	}
	effective, source := int64(maxOpenConns), envCHMaxOpenConns
	if override != nil {
		effective, source = *override, envCHDataShardFanoutCapOverride
	}
	if effective < int64(dataShardCount) {
		return nil, fmt.Errorf("%s=%d is below %s=%d: every ClickHouse dispatch charges the data-shard fan-out gate at least its full shard width, so a cap below the width would admit dispatches one at a time and bound nothing; raise %s to at least %d",
			source, effective, envCHDataShards, dataShardCount, source, dataShardCount)
	}
	return override, nil
}

// rbgnBoundsFromEnv reads + resolves both RangeBucketGridNative override
// env vars together — factored out of FromEnv purely to keep that
// function under golangci-lint's funlen cap; the two values have no
// relationship to each other beyond being read at the same point in
// FromEnv's own sequence.
func rbgnBoundsFromEnv(v *viper.Viper, chQueryMaxMemory int64) (maxRows, maxDensityUnits int64, err error) {
	rowsRaw, err := getInt64(v, envRBGNMaxRows)
	if err != nil {
		return 0, 0, err
	}
	maxRows, err = resolveRBGNMaxRows(rowsRaw)
	if err != nil {
		return 0, 0, err
	}
	densityRaw, err := getInt64(v, envRBGNMaxDensityUnits)
	if err != nil {
		return 0, 0, err
	}
	maxDensityUnits, err = resolveRBGNMaxDensityUnits(densityRaw, chQueryMaxMemory)
	if err != nil {
		return 0, 0, err
	}
	return maxRows, maxDensityUnits, nil
}

// defaultQueryTimeout is the default per-query wall-clock execution cap:
// 2 minutes, mirroring upstream Prometheus's `--query.timeout` default
// so Grafana / Prom clients see the budget they already expect. It is
// stamped on the DEFAULT route-A data-plane path as ClickHouse's
// per-query `max_execution_time` (with timeout_overflow_mode=throw), so
// a pathological query is aborted server-side with TIMEOUT_EXCEEDED
// (code 159) instead of holding a pooled connection + admit slot for an
// unbounded duration. This is deliberately looser than the solver's
// 60s CERBERUS_SOLVER_TIMEOUT (which guards only the dark route-B
// fan-out): route A is the common single-statement path and a 2m
// ceiling matches the wall-clock budget Prom operators tune against,
// while still capping the unbounded hold the gap left open. The
// standard Prometheus ?timeout= query param min's with this default per
// request. 0 disables the cap (ClickHouse server defaults apply).
const defaultQueryTimeout time.Duration = 2 * time.Minute

// defaultCHQueryMaxMemory is the default ClickHouse per-query memory
// cap (the `max_memory_usage` setting chclient stamps on every
// data-plane query): 1 GiB. Chosen so a single over-broad query (the
// 24h/15s matrix tuple from k3d run 27277793810 demanded 2.12 GiB)
// gets a deterministic resource-exhausted rejection instead of racing
// ClickHouse's server-total cap mid-stream and 502-ing. 0 disables the
// setting entirely (ClickHouse server defaults apply).
const defaultCHQueryMaxMemory int64 = DefaultCHQueryMaxMemory

// DefaultCHQueryMaxMemory is defaultCHQueryMaxMemory's exported twin, so a
// package that DERIVES a value from this default can pin itself to it
// rather than restate the number.
//
// internal/engine's no-cap spill threshold is exactly this divided by its
// own denominator, and .go-arch-lint.yml forbids engine importing config —
// but it excludes _test.go, so the derivation is pinned where it belongs,
// in engine's own test, against this constant instead of a local literal
// that a bump to the default would leave behind.
const DefaultCHQueryMaxMemory int64 = bytesPerGiB // 1073741824 bytes

// ClickHouse connection-pool defaults (#81). MaxIdleConns / MaxOpenConns
// reproduce clickhouse-go/v2's previously-implicit defaults verbatim so the
// non-sharded path stays behaviour-compatible (the driver defaulted
// MaxIdleConns to 5, MaxOpenConns to MaxIdleConns+5 = 10). Cerberus sets
// them explicitly here — the ONE place pool sizing is derived — so the
// sharded-pushdown solver can raise the ceiling for fan-out by bumping these
// (or the matching CERBERUS_CH_MAX_OPEN_CONNS / CERBERUS_CH_MAX_IDLE_CONNS /
// CERBERUS_CH_CONN_MAX_LIFETIME env vars) rather than inheriting an implicit
// driver default. When the pool is exhausted an acquire blocks up to
// DialTimeout and then fails with clickhouse.ErrAcquireConnTimeout, which the
// circuit breaker treats neutrally (local pool-sizing signal, not CH-health
// failure).
//
// ConnMaxLifetime departs from the driver's 1h default to 30s: it is the
// age-eviction backstop that bounds recovery after a ClickHouse restart even
// if TCP keepalive (see below) is disabled. CH native conns are stateless and
// cheap to redial, so recycling the idle pool every 30s is negligible churn.
const (
	defaultCHMaxOpenConns                  = 10
	defaultCHMaxIdleConns                  = 5
	defaultCHConnMaxLifetime time.Duration = 30 * time.Second
)

// TCP keepalive defaults — the ROOT-CAUSE fix for slow breaker recovery after
// a ClickHouse restart. clickhouse-go v2.46.0 exposes NO idle-health knob, and
// a force-killed pod's socket can stay ESTABLISHED (no FIN/RST), so the
// driver's per-acquire socket check passes the dead conn through as healthy.
// The next query then blocks on a read until the driver's ReadTimeout (300s)
// or the request's ctx budget — surfacing as context.DeadlineExceeded, which
// is NOT a broken-conn error, so withTransportRetry neither fast-retries nor
// evicts it; the stale conn lingers and re-trips every breaker probe until
// something AGES it out. With keepalive armed, the kernel probes the idle
// socket and, after defaultCHKeepAliveCount unanswered probes, declares the
// peer dead; the blocked read returns ECONNRESET fast, which isBrokenConnError
// classifies → withTransportRetry evicts + redials. Idle(10s) +
// Interval(5s)*Count(3) ≈ 25s worst-case dead-peer detection — well under the
// chaos BREAKER_CLOSE_DEADLINE_MS=300s and under 60s, deterministically and on
// EVERY replica. Probes fire only on IDLE sockets, so a long streaming query
// is never interrupted. ConnMaxLifetime remains the age-eviction backstop if
// keepalive is turned off.
const (
	defaultCHKeepAliveIdle     time.Duration = 10 * time.Second
	defaultCHKeepAliveInterval time.Duration = 5 * time.Second
	defaultCHKeepAliveCount                  = 3
)

// Circuit-breaker defaults (#95). These reproduce the previously-
// hardcoded constants in internal/chclient/breaker.go verbatim
// (threshold 5, window 10s, open-interval 5s, enabled) so out-of-the-box
// breaker behaviour is byte-unchanged when none of the CERBERUS_CH_BREAKER_*
// env vars are set. cmd/cerberus threads these through chclient.Config
// into the per-Client breaker; a zero field there resolves back to the
// matching constant inside the breaker, so the two default sources can
// never drift apart silently.
const (
	defaultCHBreakerThreshold                  = 5
	defaultCHBreakerWindow       time.Duration = 10 * time.Second
	defaultCHBreakerOpenInterval time.Duration = 5 * time.Second
)

// breakerConfig is the parsed CERBERUS_CH_BREAKER_* knob set. It is an
// internal carrier between breakerFromEnv and FromEnv — the fields land
// flat on chclient.Config (the breaker lives in chclient, so there is no
// separate public breaker struct to expose).
type breakerConfig struct {
	Disabled     bool
	Threshold    int
	Window       time.Duration
	OpenInterval time.Duration
}

// breakerFromEnv reads the CERBERUS_CH_BREAKER_* knobs from the viper
// loader. Unset values use the defaults above — the production-safe
// breaker constants — so an unconfigured deployment gets sensible
// behaviour. CERBERUS_CH_BREAKER_ENABLED=false disables the breaker
// entirely (always-allow, never trips); when disabled the threshold /
// window / interval knobs are still validated so a typo doesn't pass
// silently, but they have no runtime effect.
//
// Fail-fast validation: threshold must be >= 1, window > 0, interval > 0.
func breakerFromEnv(v *viper.Viper) (breakerConfig, error) {
	enabled, err := getBool(v, envCHBreakerEnabled)
	if err != nil {
		return breakerConfig{}, err
	}
	threshold, err := getInt(v, envCHBreakerThreshold)
	if err != nil {
		return breakerConfig{}, err
	}
	if threshold < 1 {
		return breakerConfig{}, fmt.Errorf("%s: must be >= 1, got %d", envCHBreakerThreshold, threshold)
	}
	window, err := getDuration(v, envCHBreakerWindow)
	if err != nil {
		return breakerConfig{}, err
	}
	if window <= 0 {
		return breakerConfig{}, fmt.Errorf("%s: must be > 0, got %s", envCHBreakerWindow, window)
	}
	openInterval, err := getDuration(v, envCHBreakerOpenIntrvl)
	if err != nil {
		return breakerConfig{}, err
	}
	if openInterval <= 0 {
		return breakerConfig{}, fmt.Errorf("%s: must be > 0, got %s", envCHBreakerOpenIntrvl, openInterval)
	}
	return breakerConfig{
		Disabled:     !enabled,
		Threshold:    threshold,
		Window:       window,
		OpenInterval: openInterval,
	}, nil
}

// DefaultAdmitProm, DefaultAdmitLoki and DefaultAdmitTempo are the
// per-head concurrency caps applied when CERBERUS_ADMIT_{PROM,LOKI,TEMPO}
// is unset or set to "true"; an explicit integer in that env overrides
// the default. cmd/cerberus reads the resolved cap to size each limiter.
// Tempo gets a smaller cap because trace queries (search + tag-value
// scans + per-trace span fetches) are heavier than Prom/Loki metric
// queries.
const (
	DefaultAdmitProm  = 64
	DefaultAdmitLoki  = 64
	DefaultAdmitTempo = 32
)

// DefaultAdmitTail is the cap for the Loki head's SEPARATE `/tail`
// budget (CERBERUS_ADMIT_TAIL unset or "true"). It is a quarter of
// DefaultAdmitLoki for two reasons that both follow from what a tail
// slot actually costs:
//
//   - Duration. A tail holds its slot from the WebSocket upgrade to the
//     client disconnect, so the cap is a ceiling on CONCURRENT LIVE-TAIL
//     SESSIONS per replica, not on request throughput. Sixteen open
//     Grafana Live-tail panels against one replica is a generous ceiling
//     for an interactive debugging workflow; a fleet that genuinely needs
//     more raises the knob or adds replicas.
//   - Steady load. Each session re-queries ClickHouse on the
//     internal/api/loki tail poll cadence (one second), so the cap is
//     also the steady background query rate tailing imposes — bounded
//     here at 16 q/s per replica, where the Loki request budget's 64
//     would be four times that and never idle.
//
// It is deliberately NOT DefaultAdmitLoki: sizing the two budgets equally
// would restore the "tails can consume a query-sized budget" arithmetic
// this knob exists to break, and it is deliberately not 0, which would
// read as "unlimited" and leave tail occupancy unbounded.
const DefaultAdmitTail = 16

// admitFromEnv reads CERBERUS_ADMIT_* knobs from the viper loader.
// CERBERUS_ADMIT_DISABLED is a plain bool (getBool). The per-head
// CERBERUS_ADMIT_{PROM,LOKI,TEMPO} plus the Loki-tail-specific
// CERBERUS_ADMIT_TAIL are concurrency caps read through getAdmitCap,
// which accepts an explicit non-negative integer OR a boolean spelling:
// "true" -> that budget's default cap, "false"/"0" -> unlimited, a
// positive N -> cap N, negative/garbage -> rejected. This keeps the
// 1/0/true/false ergonomics the Helm chart relies on while still letting
// an operator pin an exact cap (e.g. 2). Unset values fall back to the
// registered defaults (DefaultAdmitProm / Loki / Tempo / Tail).
func admitFromEnv(v *viper.Viper) (AdmitConfig, error) {
	disabled, err := getBool(v, envAdmitDisabled)
	if err != nil {
		return AdmitConfig{}, err
	}
	prom, err := getAdmitCap(v, envAdmitProm, DefaultAdmitProm)
	if err != nil {
		return AdmitConfig{}, err
	}
	loki, err := getAdmitCap(v, envAdmitLoki, DefaultAdmitLoki)
	if err != nil {
		return AdmitConfig{}, err
	}
	tempo, err := getAdmitCap(v, envAdmitTempo, DefaultAdmitTempo)
	if err != nil {
		return AdmitConfig{}, err
	}
	tail, err := getAdmitCap(v, envAdmitTail, DefaultAdmitTail)
	if err != nil {
		return AdmitConfig{}, err
	}
	return AdmitConfig{
		Disabled: disabled,
		Prom:     prom,
		Loki:     loki,
		Tempo:    tempo,
		Tail:     tail,
	}, nil
}

// getAdmitCap resolves a per-head admission cap env var. It accepts both
// an explicit non-negative integer cap and the boolean spellings, so the
// four canonical values 1/0/true/false all behave intuitively AND an
// exact cap like 2 is honoured:
//
//	"true" / "t"   -> defaultCap (enable at the head's default)
//	"false" / "f"  -> 0 (unlimited; no limiter for this head)
//	a non-negative integer N (incl. 0 and 1) -> cap N (0 == unlimited)
//	negative or otherwise unparseable        -> error (fail fast)
//
// The boolean spellings are case-insensitive. A failing value is rejected
// with an error naming the env var, preserving the fail-fast contract a
// misconfiguration must trip at startup rather than silently mis-size.
func getAdmitCap(v *viper.Viper, key string, defaultCap int) (int, error) {
	raw := getString(v, key)
	if raw == "" {
		return 0, fmt.Errorf("%s: missing value", key)
	}
	trimmed := strings.TrimSpace(raw)
	switch strings.ToLower(trimmed) {
	case "true", "t":
		return defaultCap, nil
	case "false", "f":
		return 0, nil
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid admission cap %q: want a non-negative integer or true/false", key, raw)
	}
	if n < 0 {
		return 0, fmt.Errorf("%s: invalid admission cap %q: must be >= 0", key, raw)
	}
	return n, nil
}

// NewLogger builds a *slog.Logger from a LogConfig writing to w. The
// caller is responsible for installing the result as the slog default
// (e.g. via slog.SetDefault) if global propagation is desired. Accepting
// io.Writer keeps the helper trivially testable (a *bytes.Buffer drops
// straight in).
//
// This builds the **stderr-only** logger used during startup, before
// telemetry providers exist. Once `telemetry.New` returns, the caller
// should replace the slog default with `NewTelemetryLogger`, which
// adds the OTLP-log bridge while preserving the same stderr stream
// shape.
func NewLogger(w io.Writer, cfg LogConfig) *slog.Logger {
	return slog.New(newLocalHandler(w, cfg))
}

// NewTelemetryLogger builds the post-startup logger that fans every
// record out to (a) the stderr handler this function would have
// returned via NewLogger (text or json per LogConfig), AND (b) an
// OTel slog bridge backed by `provider`. When `provider` is the no-op
// LoggerProvider (telemetry disabled), the result is functionally
// identical to NewLogger — every record still hits stderr, nothing
// is exported.
//
// The fan-out gives cerberus the third o11y pillar over OTLP: the
// same records that print to `kubectl logs` also land in the
// collector's `otel_logs` table next to its traces and metrics.
//
// The provider parameter takes `any` to avoid an import cycle with
// `internal/telemetry`; the actual value must satisfy
// `go.opentelemetry.io/otel/log.LoggerProvider`. A nil provider
// returns a stderr-only logger.
func NewTelemetryLogger(w io.Writer, cfg LogConfig, provider any) *slog.Logger {
	local := newLocalHandler(w, cfg)
	if provider == nil {
		return slog.New(local)
	}
	lp, ok := provider.(otellog.LoggerProvider)
	if !ok {
		// Defensive: a non-LoggerProvider argument means the
		// caller's import wiring is broken; fall back to stderr.
		return slog.New(local)
	}
	return slog.New(telemetry.NewSlogHandler(local, cfg.Level, lp))
}

func newLocalHandler(w io.Writer, cfg LogConfig) slog.Handler {
	opts := &slog.HandlerOptions{Level: cfg.Level}
	switch cfg.Format {
	case "json":
		return slog.NewJSONHandler(w, opts)
	default:
		return slog.NewTextHandler(w, opts)
	}
}

// otlpFromEnv parses the CERBERUS_OTLP_* knobs from the viper loader.
// Empty endpoint is the documented "disabled" state and not an error —
// the caller installs noop providers in that case.
//
// Both durations are non-negative: internal/telemetry passes each to its OTel
// SDK option only when it is positive, so a negative value would be dropped on
// the floor and the operator would see the SDK default while believing the knob
// took. `0` still means "leave the SDK default in place".
func otlpFromEnv(v *viper.Viper) (OTLPConfig, error) {
	timeout, err := getNonNegativeDuration(v, envOTLPTimeout)
	if err != nil {
		return OTLPConfig{}, err
	}
	insecure, err := getBool(v, envOTLPInsecure)
	if err != nil {
		return OTLPConfig{}, err
	}
	headers, err := parseHeaders(v.GetString(envOTLPHeaders))
	if err != nil {
		return OTLPConfig{}, fmt.Errorf("%s: %w", envOTLPHeaders, err)
	}
	exportInterval, err := getNonNegativeDuration(v, envOTLPExportInterval)
	if err != nil {
		return OTLPConfig{}, err
	}
	metricsEnabled, err := getBool(v, envOTLPMetricsEnabled)
	if err != nil {
		return OTLPConfig{}, err
	}
	logsEnabled, err := getBool(v, envOTLPLogsEnabled)
	if err != nil {
		return OTLPConfig{}, err
	}
	tracesEnabled, err := getBool(v, envOTLPTracesEnabled)
	if err != nil {
		return OTLPConfig{}, err
	}
	return OTLPConfig{
		Endpoint:       strings.TrimSpace(v.GetString(envOTLPEndpoint)),
		Insecure:       insecure,
		Headers:        headers,
		Timeout:        timeout,
		ExportInterval: exportInterval,
		MetricsEnabled: metricsEnabled,
		LogsEnabled:    logsEnabled,
		TracesEnabled:  tracesEnabled,
	}, nil
}

// parseHeaders splits a "k=v,k2=v2" string into a map. Empty input
// returns nil, mirroring the noop default. Whitespace around keys and
// values is trimmed. Entries without "=" are rejected so a typo doesn't
// silently drop an auth header.
func parseHeaders(raw string) (map[string]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	out := map[string]string{}
	for part := range strings.SplitSeq(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		before, after, ok := strings.Cut(part, "=")
		if !ok {
			return nil, fmt.Errorf("entry %q: missing '='", part)
		}
		k := strings.TrimSpace(before)
		val := strings.TrimSpace(after)
		if k == "" {
			return nil, fmt.Errorf("entry %q: empty key", part)
		}
		out[k] = val
	}
	return out, nil
}

// explicitlySet reports whether key was supplied by the operator — via the
// environment OR the optional config file — as opposed to resolving from a
// built-in SetDefault. viper.IsSet conflates a registered default with a real
// override, so it can't answer this; we inspect the two operator-controlled
// sources directly. A present-but-empty env value counts as NOT set (it is the
// same "unset" the rest of the loader treats it as via getString's trim).
func explicitlySet(v *viper.Viper, key string) bool {
	if raw, ok := os.LookupEnv(key); ok && strings.TrimSpace(raw) != "" {
		return true
	}
	return v.InConfig(key)
}

// getString returns the resolved string value for key (env > file >
// default), trimmed of surrounding whitespace so a pasted newline /
// space is treated the same as the historical os.Getenv-based parser.
func getString(v *viper.Viper, key string) string {
	return strings.TrimSpace(v.GetString(key))
}

// getInt resolves key and parses it as a base-10 int, preserving the
// historical fail-fast contract: a non-integer value is rejected with
// an error that names the offending env var. An empty resolved value
// falls back to the parsed default (viper SetDefault guarantees a
// non-empty default exists for every int key).
func getInt(v *viper.Viper, key string) (int, error) {
	raw := getString(v, key)
	if raw == "" {
		return 0, fmt.Errorf("%s: missing value", key)
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid integer %q: %w", key, raw, err)
	}
	return n, nil
}

// getPositiveInt resolves key as an int and additionally rejects a
// non-positive value with an error naming the env var. It folds the repeated
// "parse then require > 0" pattern (the connection-pool size knobs) into one
// fail-fast helper.
func getPositiveInt(v *viper.Viper, key string) (int, error) {
	n, err := getInt(v, key)
	if err != nil {
		return 0, err
	}
	if n <= 0 {
		return 0, fmt.Errorf("%s: must be > 0, got %d", key, n)
	}
	return n, nil
}

// getInt64 resolves key and parses it as a base-10 int64 with the same
// fail-fast, env-var-naming contract as getInt.
func getInt64(v *viper.Viper, key string) (int64, error) {
	raw := getString(v, key)
	if raw == "" {
		return 0, fmt.Errorf("%s: missing value", key)
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid integer %q: %w", key, raw, err)
	}
	return n, nil
}

// getOptionalInt64 resolves an OPTIONAL base-10 int64 knob that carries no
// SetDefault: unset (no env var, no config-file key) returns (nil, nil)
// rather than the "missing value" error getInt64 raises, since for this
// shape "unset" IS the valid default, not a caller mistake. A malformed
// non-empty value still fails fast, naming the offending key.
func getOptionalInt64(v *viper.Viper, key string) (*int64, error) {
	raw := getString(v, key)
	if raw == "" {
		return nil, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%s: invalid integer %q: %w", key, raw, err)
	}
	return &n, nil
}

// parseBool is the single shared boolean parser for every CERBERUS_*
// boolean config knob. It is backed by strconv.ParseBool, so it accepts
// the full vocabulary "1"/"0", "t"/"f"/"T"/"F", "true"/"false"/"TRUE"/
// "FALSE" (case-insensitive) interchangeably. Surrounding whitespace is
// trimmed first so a pasted newline / space parses the same as the bare
// token. A value outside the accepted vocabulary is rejected.
//
// Routing every boolean field through this one function guarantees a
// uniform convention across the whole config surface: AUTO_CREATE_*,
// OTLP_INSECURE, REQUIREMENTS_CHECK, SCHEMA_DATABASE_REPLICATED and the
// ADMIT_* toggles all parse identically. This is what lets the Helm
// chart render a plain YAML bool (`true`) into CERBERUS_ADMIT_PROM
// without the binary crash-looping on `strconv.Atoi("true")`.
func parseBool(s string) (bool, error) {
	return strconv.ParseBool(strings.TrimSpace(s))
}

// getBool resolves key and parses it through the shared parseBool helper
// (the standard strconv.ParseBool vocabulary: "1"/"0", "t"/"f",
// "true"/"false", case-insensitive). A value that fails to parse is
// rejected with an error naming the env var — preserving the historical
// fail-fast-on-misconfiguration contract.
func getBool(v *viper.Viper, key string) (bool, error) {
	raw := getString(v, key)
	if raw == "" {
		return false, fmt.Errorf("%s: missing value", key)
	}
	b, err := parseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s: invalid boolean %q: %w", key, raw, err)
	}
	return b, nil
}

// parseDuration is the single shared duration parser for every CERBERUS_*
// duration knob. It accepts the union of two grammars:
//
//   - Go's time.ParseDuration — `300ms`, `1.5h`, `100us`, `30m1h`, signed
//     values, and every sub-second unit.
//   - The Prometheus/Grafana retention units time.ParseDuration has no
//     spelling for — `90d`, `2w`, `1y`, with d/w/y fixed at 24h / 7d / 365d.
//     Calendar months and leap-aware years are intentionally absent: they are
//     variable-length and cannot round-trip through a time.Duration.
//
// Neither grammar contains the other, so both are tried. The units they share
// (ms/s/m/h) mean the same thing in each, so the union is unambiguous — no
// input parses to two different durations.
//
// Routing every duration field through this one function is what makes the
// whole config surface answer to one syntax: an operator never has to ask
// which spelling a particular knob takes, and a retention written `90d` and
// one written `2160h` are the same value everywhere. Whether a parsed value
// is in RANGE — non-negative, strictly positive — is a separate, explicit
// check at the call site (see getNonNegativeDuration), never an accident of
// which grammar happened to reject a sign.
func parseDuration(raw string) (time.Duration, error) {
	if d, err := time.ParseDuration(raw); err == nil {
		return d, nil
	}
	d, err := model.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf(
			"invalid duration %q: want Go duration syntax (300ms, 1.5h, 2160h) or retention units (90d, 2w, 1y)", raw,
		)
	}
	return time.Duration(d), nil
}

// getDuration resolves key and parses it through the shared parseDuration
// grammar, rejecting a malformed value with an error naming the env var.
func getDuration(v *viper.Viper, key string) (time.Duration, error) {
	raw := getString(v, key)
	if raw == "" {
		return 0, fmt.Errorf("%s: missing value", key)
	}
	d, err := parseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return d, nil
}

// getNonNegativeDuration resolves key through getDuration and then rejects a
// negative value. It exists because the shared grammar accepts a sign (Go
// duration syntax always has), so a knob whose semantics have no meaning
// below zero — a retention, a lookback horizon — has to say so itself rather
// than inherit the rejection from whichever parser it happened to use. That
// separation is what keeps the check reachable and the error legible: the
// operator is told the value is out of range, not that it failed to parse.
func getNonNegativeDuration(v *viper.Viper, key string) (time.Duration, error) {
	d, err := getDuration(v, key)
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, fmt.Errorf("%s: must be >= 0, got %s", key, d)
	}
	return d, nil
}

// minRenderableSchemaDuration is the finest interval bucket
// internal/chsql's ttlInterval ever renders (toIntervalSecond's own unit,
// its coarsest-common-denominator fallback) — the floor below which a TTL
// or storage-tiering age silently disappears from the emitted DDL.
const minRenderableSchemaDuration = time.Second

// getNonNegativeTTLDuration is getNonNegativeDuration's sibling for a knob
// that flows into a ClickHouse TTL age (internal/chsql's ttlAge /
// ttlInterval): a retention (CERBERUS_SCHEMA_TTL*) or a storage-tiering
// move-after (CERBERUS_SCHEMA_TIER_AFTER*). ttlInterval's finest bucket is
// toIntervalSecond, so a duration in (0, 1s) truncates to
// toIntervalSecond(0) — a TTL clause that looks configured but silently
// expires every part at insert time, or a tiering rule that fires
// immediately. Rejecting it here, at config-validation time, turns that
// silent-data-loss footgun into a fail-fast startup error naming the env
// var, instead of a truncation ttlInterval has no way to detect (by the
// time it runs, "the operator meant 500ms" and "the operator meant 0s" are
// indistinguishable — both arrive as a positive time.Duration that divides
// to zero seconds).
func getNonNegativeTTLDuration(v *viper.Viper, key string) (time.Duration, error) {
	d, err := getNonNegativeDuration(v, key)
	if err != nil {
		return 0, err
	}
	if d > 0 && d < minRenderableSchemaDuration {
		return 0, fmt.Errorf("%s: %s is below the %s floor a ClickHouse TTL clause can render — "+
			"it would silently truncate to no retention/tiering at all", key, d, minRenderableSchemaDuration)
	}
	return d, nil
}

// bootFlags groups the boolean boot-time toggles FromEnv resolves: the
// auto-create-schema hook, the auto-create-database sub-toggle, the
// requirements preflight, and the experimental native-rate path. Grouping
// them keeps the per-flag parse + fail-fast error checks out of FromEnv's
// body.
type bootFlags struct {
	AutoCreate         bool
	AutoCreateDatabase bool
	RequirementsCheck  bool
	// TSGrid is the tri-state legacy CERBERUS_EXPERIMENTAL_TS_GRID_RANGE flag
	// (unset vs explicit true/false). It is no longer a plain bool: the alias
	// is re-routed through the chopt resolver in cmd/cerberus, which needs to
	// distinguish "unset" (no effect) from an explicit value (force
	// enable/disable ts_grid_range). Config.ExperimentalTSGridRange is then
	// back-filled from the resolved EnabledSet, not from this flag directly.
	TSGrid                  chopt.LegacyFlag
	DebugPProf              bool
	TempoStructuralTwoPhase bool
	LogCommentShape         bool
	// CHOptimizations / CHOptimizationsMode / CHOptCorpus carry the
	// CERBERUS_CH_OPTIMIZATIONS* + CERBERUS_CH_OPT_CORPUS_* knobs. They live on
	// bootFlags (rather than a separate parse in FromEnv) so all the boot-time
	// toggle parsing — each fail-fast on a malformed value — stays in one
	// place. The raw optimizations string is resolved against the probed server
	// version in cmd/cerberus, not here.
	CHOptimizations     string
	CHOptimizationsMode chopt.Mode
	CHOptCorpus         CHOptCorpusConfig
	// CHQueryWorkload mirrors chOptParsed.QueryWorkload — see that field's
	// own doc.
	CHQueryWorkload string
}

// bootFlagsFromEnv parses the boolean boot toggles, failing fast on a
// malformed value exactly as the inline parses did. AutoCreateDatabase
// defaults to AutoCreate's value when CERBERUS_AUTO_CREATE_DATABASE is not
// explicitly set: enabling schema auto-create also creates the database, but
// an operator whose database is managed externally (e.g. a Replicated
// database provisioned by their cluster tooling) can set it to false to
// create only the tables.
func bootFlagsFromEnv(v *viper.Viper) (bootFlags, error) {
	autoCreate, err := getBool(v, envAutoCreateSchema)
	if err != nil {
		return bootFlags{}, err
	}
	autoCreateDatabase := autoCreate
	if explicitlySet(v, envAutoCreateDatabase) {
		autoCreateDatabase, err = getBool(v, envAutoCreateDatabase)
		if err != nil {
			return bootFlags{}, err
		}
	}
	requirementsCheck, err := getBool(v, envRequirementsCheck)
	if err != nil {
		return bootFlags{}, err
	}
	// Legacy ts-grid alias as a tri-state: Set distinguishes an explicit value
	// (force enable/disable ts_grid_range through the resolver) from unset (no
	// effect). The bool still parses through the same getBool vocabulary, so an
	// explicit malformed value still fails fast. When unset, getBool resolves
	// the seeded default (false), but Set=false makes the value irrelevant.
	tsGridSet := explicitlySet(v, envExperimentalTSGrid)
	tsGridValue, err := getBool(v, envExperimentalTSGrid)
	if err != nil {
		return bootFlags{}, err
	}
	debugPProf, err := getBool(v, envDebugPProf)
	if err != nil {
		return bootFlags{}, err
	}
	tempoStructuralTwoPhase, err := getBool(v, envTempoStructuralTwoPhase)
	if err != nil {
		return bootFlags{}, err
	}
	logCommentShape, err := getBool(v, envLogCommentShape)
	if err != nil {
		return bootFlags{}, err
	}
	chOpt, err := chOptFromEnv(v)
	if err != nil {
		return bootFlags{}, err
	}
	return bootFlags{
		AutoCreate:              autoCreate,
		AutoCreateDatabase:      autoCreateDatabase,
		RequirementsCheck:       requirementsCheck,
		TSGrid:                  chopt.LegacyFlag{Set: tsGridSet, Value: tsGridValue},
		DebugPProf:              debugPProf,
		TempoStructuralTwoPhase: tempoStructuralTwoPhase,
		LogCommentShape:         logCommentShape,
		CHOptimizations:         chOpt.Optimizations,
		CHOptimizationsMode:     chOpt.Mode,
		CHOptCorpus:             chOpt.Corpus,
		CHQueryWorkload:         chOpt.QueryWorkload,
	}, nil
}

// chOptParsed groups the CERBERUS_CH_OPTIMIZATIONS* parse results so FromEnv
// resolves them in a single call (keeping FromEnv's statement count down): the
// raw selection string, the parsed enforcing/permissive mode, and the corpus
// reconciler config.
type chOptParsed struct {
	Optimizations string
	Mode          chopt.Mode
	Corpus        CHOptCorpusConfig
	// QueryWorkload is CERBERUS_CH_QUERY_WORKLOAD, carried verbatim (no
	// validation beyond the string parse — see Config.CHQueryWorkload's own
	// doc for the boot-probe contract). Grouped here, rather than a separate
	// parse in FromEnv, for the same statement-count reason every other
	// field on this struct is.
	QueryWorkload string
}

// chOptFromEnv parses the CERBERUS_CH_OPTIMIZATIONS, CERBERUS_CH_OPTIMIZATIONS_
// MODE, CERBERUS_CH_OPT_CORPUS_*, and CERBERUS_CH_QUERY_WORKLOAD knobs. The
// mode fails fast on an invalid value; the raw optimizations string and the
// query-workload name are carried verbatim (both are resolved/probed against
// the connected server in cmd/cerberus, not here). Extracted from FromEnv so
// the parses live in one place.
func chOptFromEnv(v *viper.Viper) (chOptParsed, error) {
	mode, err := chopt.ParseMode(getString(v, envCHOptimizationsMode))
	if err != nil {
		return chOptParsed{}, fmt.Errorf("%s: %w", envCHOptimizationsMode, err)
	}
	corpus, err := chOptCorpusFromEnv(v)
	if err != nil {
		return chOptParsed{}, err
	}
	return chOptParsed{
		Optimizations: getString(v, envCHOptimizations),
		Mode:          mode,
		Corpus:        corpus,
		QueryWorkload: getString(v, envCHQueryWorkload),
	}, nil
}

// deltaPrefixFromEnv parses CERBERUS_DELTA_PREFIX_LOOKBACK and
// CERBERUS_DELTA_PREFIX_READ_ENABLED. Unlike envQueryMaxSamples, an
// explicit 0 lookback is meaningful (disable — see Config.DeltaPrefixLookback's
// doc), not "use the default" — v.SetDefault elsewhere already resolves an
// UNSET env var to defaultDeltaPrefixLookback, so no separate
// resolve-0-to-default step is needed; getNonNegativeDuration's only job here
// is rejecting a negative value. Extracted from FromEnv so the two related
// parses live in one place and share one error check, the same
// statement-count reason resultCacheDurationsFromEnv above exists.
func deltaPrefixFromEnv(v *viper.Viper) (lookback time.Duration, readEnabled bool, err error) {
	lookback, err = getNonNegativeDuration(v, envDeltaPrefixLookback)
	if err != nil {
		return 0, false, err
	}
	readEnabled, err = getBool(v, envDeltaPrefixReadEnabled)
	if err != nil {
		return 0, false, err
	}
	return lookback, readEnabled, nil
}

// resultCacheDurationsFromEnv parses CERBERUS_RESULT_CACHE_INGEST_LAG and
// CERBERUS_RESULT_CACHE_TTL. Both accept 0 (see their own field doc: 0
// disables the respective margin/ttl rather than meaning "use the default"
// — v.SetDefault elsewhere already resolves an UNSET env var to the
// non-zero default), so getNonNegativeDuration's only job here is rejecting
// a negative value. Extracted from FromEnv so the two parses live in one
// place, the same statement-count reason chOptFromEnv exists.
func resultCacheDurationsFromEnv(v *viper.Viper) (ingestLag, ttl time.Duration, err error) {
	ingestLag, err = getNonNegativeDuration(v, envResultCacheIngestLag)
	if err != nil {
		return 0, 0, err
	}
	ttl, err = getNonNegativeDuration(v, envResultCacheTTL)
	if err != nil {
		return 0, 0, err
	}
	return ingestLag, ttl, nil
}

// clusterTopologyFromEnv parses CERBERUS_CH_DATA_SHARDS (cerberus issue
// #3081, epic #3074) — the number of ClickHouse data shards behind this
// deployment's `Distributed` tables — together with the EXPERIMENTAL opt-in
// that gates it, CERBERUS_EXPERIMENTAL_DISTRIBUTED_MODE. getPositiveInt
// enforces >= 1 — the same floor chopt.ClusterTopology's own doc and
// solver.Config.Validate both apply. A count above 1 without the opt-in is
// refused at boot: multi-shard Distributed-table routing is experimental and
// off by default, so the shard count alone must never be enough to land on
// it. Extracted from FromEnv so the parse does not itself push FromEnv over
// its statement-count budget, the same reason resultCacheDurationsFromEnv
// above is its own function.
func clusterTopologyFromEnv(v *viper.Viper) (chopt.ClusterTopology, error) {
	dataShardCount, err := getPositiveInt(v, envCHDataShards)
	if err != nil {
		return chopt.ClusterTopology{}, err
	}
	experimental, err := getBool(v, envExperimentalDistributedMode)
	if err != nil {
		return chopt.ClusterTopology{}, err
	}
	if dataShardCount > 1 && !experimental {
		return chopt.ClusterTopology{}, fmt.Errorf(
			"%s=%d: ClickHouse Distributed-table multi-shard routing is EXPERIMENTAL and off by default; set %s=true to opt in (cerberus epic #3074; see issue #3128)",
			envCHDataShards, dataShardCount, envExperimentalDistributedMode,
		)
	}
	return chopt.ClusterTopology{DataShardCount: dataShardCount}, nil
}

// chOptCorpusFromEnv parses the CERBERUS_CH_OPT_CORPUS_* knobs into a
// CHOptCorpusConfig. The enable bool, interval duration, and ring capacity each
// fail fast on a malformed value; the sink path resolves via getString (empty is
// valid and simply disables the file sink). Extracted from FromEnv so the parses
// live in one place.
//
// The interval is gated the way the keepalive timings are: never negative, and
// strictly positive once the reconciler is switched on. A non-positive interval
// makes Reconciler.Run park on ctx and reconcile nothing, so an enabled corpus
// would report as enabled while producing no rows at all — an inert feature
// that looks live. When the reconciler is off the value is inert, so `0` is
// left alone there.
func chOptCorpusFromEnv(v *viper.Viper) (CHOptCorpusConfig, error) {
	enabled, err := getBool(v, envCHOptCorpusEnabled)
	if err != nil {
		return CHOptCorpusConfig{}, err
	}
	interval, err := getNonNegativeDuration(v, envCHOptCorpusInterval)
	if err != nil {
		return CHOptCorpusConfig{}, err
	}
	if enabled && interval <= 0 {
		return CHOptCorpusConfig{}, fmt.Errorf("%s: must be > 0 when %s is set, got %s", envCHOptCorpusInterval, envCHOptCorpusEnabled, interval)
	}
	ring, err := getInt(v, envCHOptCorpusRing)
	if err != nil {
		return CHOptCorpusConfig{}, err
	}
	return CHOptCorpusConfig{
		Enabled:      enabled,
		Interval:     interval,
		SinkPath:     getString(v, envCHOptCorpusSinkPath),
		RingCapacity: ring,
		SinkMode:     getString(v, envCHOptCorpusSinkMode),
	}, nil
}

// schemaProvisioningFromEnv parses the CERBERUS_SCHEMA_* auto-create knobs
// into a SchemaProvisioning. Extracted from FromEnv so the boolean +
// duration parses (each fail-fast on a malformed or negative value) live in
// one place rather than inflating FromEnv's branch count. The string knobs
// resolve via getString (empty is valid); internal/schema/ddl supplies the
// {shard}/{replica} macro fallbacks when the database is Replicated.
func schemaProvisioningFromEnv(v *viper.Viper) (SchemaProvisioning, error) {
	replicated, err := getBool(v, envSchemaDBReplicated)
	if err != nil {
		return SchemaProvisioning{}, err
	}
	ttl, err := getNonNegativeTTLDuration(v, envSchemaTTL)
	if err != nil {
		return SchemaProvisioning{}, err
	}
	ttlMetrics, err := getNonNegativeTTLDuration(v, envSchemaTTLMetrics)
	if err != nil {
		return SchemaProvisioning{}, err
	}
	ttlLogs, err := getNonNegativeTTLDuration(v, envSchemaTTLLogs)
	if err != nil {
		return SchemaProvisioning{}, err
	}
	ttlTraces, err := getNonNegativeTTLDuration(v, envSchemaTTLTraces)
	if err != nil {
		return SchemaProvisioning{}, err
	}
	logsBodyTTL, err := getNonNegativeTTLDuration(v, envSchemaLogsBodyTTL)
	if err != nil {
		return SchemaProvisioning{}, err
	}
	tracesEventsLinksTTL, err := getNonNegativeTTLDuration(v, envSchemaTracesEvLinksTTL)
	if err != nil {
		return SchemaProvisioning{}, err
	}
	tierAfter, err := getNonNegativeTTLDuration(v, envSchemaTierAfter)
	if err != nil {
		return SchemaProvisioning{}, err
	}
	tierAfterMetrics, err := getNonNegativeTTLDuration(v, envSchemaTierAfterMetrics)
	if err != nil {
		return SchemaProvisioning{}, err
	}
	tierAfterLogs, err := getNonNegativeTTLDuration(v, envSchemaTierAfterLogs)
	if err != nil {
		return SchemaProvisioning{}, err
	}
	tierAfterTraces, err := getNonNegativeTTLDuration(v, envSchemaTierAfterTraces)
	if err != nil {
		return SchemaProvisioning{}, err
	}
	settings, err := getKVList(v, envSchemaSettings)
	if err != nil {
		return SchemaProvisioning{}, err
	}
	deltaPrefixEnabled, err := getBool(v, envSchemaDeltaPrefixEnabled)
	if err != nil {
		return SchemaProvisioning{}, err
	}
	traceMaterializedAttrsEnabled, err := getBool(v, envSchemaTraceMaterializedAttrsEnabled)
	if err != nil {
		return SchemaProvisioning{}, err
	}
	metricsTimestampPrecision, err := schema.ParseMetricsTimestampPrecision(getString(v, envSchemaMetricsTimestampPrec))
	if err != nil {
		return SchemaProvisioning{}, fmt.Errorf("%s: %w", envSchemaMetricsTimestampPrec, err)
	}
	return SchemaProvisioning{
		Cluster:                       getString(v, envSchemaCluster),
		TableEngine:                   getString(v, envSchemaTableEngine),
		TTL:                           ttl,
		TTLMetrics:                    ttlMetrics,
		TTLLogs:                       ttlLogs,
		TTLTraces:                     ttlTraces,
		LogsBodyTTL:                   logsBodyTTL,
		TracesEventsLinksTTL:          tracesEventsLinksTTL,
		DatabaseReplicated:            replicated,
		DatabaseReplicatedPath:        getString(v, envSchemaDBReplPath),
		DatabaseReplicatedShard:       getString(v, envSchemaDBReplShard),
		DatabaseReplicatedReplica:     getString(v, envSchemaDBReplReplica),
		StoragePolicy:                 getString(v, envSchemaStoragePolicy),
		TierVolume:                    getString(v, envSchemaTierVolume),
		TierAfter:                     tierAfter,
		TierAfterMetrics:              tierAfterMetrics,
		TierAfterLogs:                 tierAfterLogs,
		TierAfterTraces:               tierAfterTraces,
		Settings:                      settings,
		DeltaPrefixEnabled:            deltaPrefixEnabled,
		MetricsTimestampPrecision:     metricsTimestampPrecision,
		TraceMaterializedAttrsEnabled: traceMaterializedAttrsEnabled,
	}, nil
}

// getKVList resolves a `k=v,k2=v2` env var (via viper) into the ordered
// schema.KV slice the schema-provisioning escape hatch consumes. Unset / empty
// returns nil; a token with no `=` is a fail-fast error (a silent drop would
// hide a misconfigured setting). The parse + type inference lives in
// schema.ParseKVList so the env-shape discipline sits next to the other schema
// env helpers.
func getKVList(v *viper.Viper, key string) ([]schema.KV, error) {
	kvs, err := schema.ParseKVList(getString(v, key))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	return kvs, nil
}

// envLog parses CERBERUS_LOG_FORMAT + CERBERUS_LOG_LEVEL from the viper
// loader into a LogConfig. Unset values default to "text" / "info";
// invalid values fail fast at startup so a typo never silently downgrades
// observability.
func envLog(v *viper.Viper) (LogConfig, error) {
	format := strings.ToLower(getString(v, envLogFormat))
	switch format {
	case "text", "json":
	default:
		return LogConfig{}, fmt.Errorf("%s: invalid value %q (want \"text\" or \"json\")", envLogFormat, format)
	}
	levelStr := strings.ToLower(getString(v, envLogLevel))
	var level slog.Level
	switch levelStr {
	case "debug":
		level = slog.LevelDebug
	case "info":
		level = slog.LevelInfo
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		return LogConfig{}, fmt.Errorf("%s: invalid value %q (want \"debug\", \"info\", \"warn\", or \"error\")", envLogLevel, levelStr)
	}
	return LogConfig{Format: format, Level: level}, nil
}
