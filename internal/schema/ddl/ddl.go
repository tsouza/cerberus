// Package ddl applies the upstream OTel ClickHouse Exporter's DDL templates
// against a cerberus ClickHouse connection. Schema source-of-truth lives in
// github.com/open-telemetry/opentelemetry-collector-contrib (via the
// tsouza/opentelemetry-collector-contrib:cerberus-ddl fork wired via go.mod
// replace, see PR #154). Cerberus does NOT maintain a parallel schema; this
// package just executes upstream's `CREATE DATABASE IF NOT EXISTS` followed by
// `CREATE TABLE IF NOT EXISTS` against the configured CH connection.
//
// # The database must be created first
//
// The configured database (CERBERUS_CH_DATABASE) is NOT guaranteed to exist.
// A fresh ClickHouse only ships the built-in `default` database; any other
// target — e.g. the `otel` database the demo and compat stacks pin on both
// the collector and cerberus — must be created. Every table template emits a
// fully-qualified `<database>.<table>` name, so a CREATE TABLE against a
// non-existent database fails with "Database otel does not exist" — which is
// exactly what bit a deployment on a clean cluster. So Apply issues
// `CREATE DATABASE IF NOT EXISTS <database>` BEFORE any table statement
// (matching upstream's exporter, which creates the database in its start()
// path before the tables). The whole sequence is idempotent: the database
// create carries IF NOT EXISTS just like the table creates, so re-running over
// an already-provisioned cluster is a no-op.
//
// The upstream traces + metrics templates are `fmt.Sprintf`-style with `%s`
// placeholders for (database, table, on-cluster clause, engine, TTL
// expression). The logs template moved to `text/template` upstream in
// v0.152.0 ([sqltemplates.LogsCreateTableTmpl] executed against
// [sqltemplates.CreateTableData]) — see [renderLogsTable]. Cerberus renders
// everything via a small [Config] struct that defaults to MergeTree, no
// cluster, no TTL — matching the cerberus single-node ClickHouse deployment.
// The materialized-view template for traces has a wider placeholder shape
// (7 fields) which is handled specially in [renderTracesCreateTsView].
package ddl

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/open-telemetry/opentelemetry-collector-contrib/exporter/clickhouseexporter/sqltemplates"

	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
)

// Config carries the rendering inputs for the upstream DDL templates. The
// zero value renders against the `default` database with `MergeTree()` and
// no TTL — the cerberus single-node default.
type Config struct {
	// Database names the ClickHouse database to create tables in.
	// Defaults to "default" when empty.
	Database string

	// Cluster, when non-empty, renders an ON CLUSTER clause (with the
	// name backtick-quoted, matching upstream's Config.clusterString)
	// into the templates. Cerberus's single-node deployment leaves it
	// empty.
	//
	// Under a Replicated database engine the clause lands on the CREATE
	// DATABASE statement alone — the one statement that must run on every
	// host, because a Replicated database replicates DDL only to the hosts
	// that have attached it — and every table statement stays bare: the
	// database replicates those itself, and ClickHouse rejects a table-level
	// ON CLUSTER inside a Replicated database (code 80). See tableCluster.
	Cluster string

	// Engine overrides the ClickHouse table engine. When empty it defaults to
	// "MergeTree()" (the upstream exporter default) — or, when
	// DatabaseEngine.Replicated is set, to the BARE "ReplicatedMergeTree" (no
	// arguments): a Replicated database does NOT auto-convert MergeTree, so the
	// tables need a replicated engine to replicate their DATA, and inside a
	// Replicated database the engine's Keeper path / replica are supplied
	// automatically — explicit arguments are rejected (code 36). A non-empty
	// Engine wins over both; that's how a classic ON CLUSTER cluster pins an
	// explicit ReplicatedMergeTree('/path', '{replica}').
	Engine string

	// TTL sets per-signal retention on the created tables — a zero duration
	// for a signal emits no TTL clause (operator-managed retention).
	// Retention is conventionally keyed on the signal (logs short, metrics
	// long), not the individual table, so the five metrics tables share
	// TTL.Metrics and the spans + lookup tables share TTL.Traces. See TTL.
	TTL TTL

	// Tiering moves aged parts onto a colder VOLUME of the table's storage
	// policy before TTL deletes them — the `TTL … TO VOLUME '<name>'` action
	// that makes a multi-volume storage_policy do anything at all. The zero
	// value emits no move action, leaving the TTL clause byte-identical to a
	// retention-only deployment. See Tiering.
	Tiering Tiering

	// ColumnTTL sets operator-opt-in COLUMN-level TTLs on individual heavy
	// payload columns — the logs table's Body and the traces spans table's
	// Events.Attributes / Links.Attributes Nested subcolumns (cerberus
	// issue #2769). The zero value emits no column TTL clause anywhere, so
	// an operator on today's schema sees byte-identical DDL. See ColumnTTL.
	ColumnTTL ColumnTTL

	// DatabaseEngine selects the ClickHouse engine for the CREATE DATABASE
	// statement. The zero value emits no ENGINE clause (server default
	// Atomic — the single-node shape); set Replicated to create the
	// database with the Replicated engine for a clustered deployment.
	DatabaseEngine DatabaseEngine

	// SkipDatabaseCreate, when true, omits the CREATE DATABASE statement and
	// creates only the tables (which are fully qualified, so they land in the
	// configured database). Use it when the database is provisioned externally
	// — e.g. a Replicated database managed by cluster tooling. The zero value
	// (false) creates the database, the default cold-cluster bootstrap.
	SkipDatabaseCreate bool

	// Tables overrides the per-signal table names. The zero values fall
	// back to the upstream defaults (otel_logs, otel_traces,
	// otel_metrics_gauge, otel_metrics_sum, otel_metrics_histogram,
	// otel_metrics_exponential_histogram, otel_metrics_summary).
	Tables Tables

	// Settings appends extra MergeTree SETTINGS to every auto-created table,
	// continuing the `SETTINGS index_granularity=..., ttl_only_drop_parts=1`
	// tail the upstream templates already bake — the escape hatch for
	// deployment-specific MergeTree knobs (e.g. an S3 `storage_policy`, or
	// `min_bytes_for_wide_part`). It is an ORDERED slice, not a map, so the
	// emitted DDL is deterministic. The zero value (nil/empty) appends
	// nothing, leaving the DDL byte-identical to the bare template — strict
	// backward compatibility. The continuation is orthogonal to the
	// engine / ON CLUSTER mode: it lands on the SETTINGS tail in both
	// MergeTree and ReplicatedMergeTree shapes. Only the four MergeTree
	// tables carry a SETTINGS tail; the traces materialized view has none, so
	// Settings does not apply to it.
	Settings []schema.KV

	// LogsSettings / TracesSettings append extra SETTINGS to ONLY the logs
	// table / ONLY the traces spans table respectively, continuing the same
	// SETTINGS tail Settings continues but WITHOUT reaching the metrics
	// tables or the traces trace_id_ts lookup table (which carries no Map
	// column at all). This is the per-table application machinery cerberus
	// issue #2774 needed: Settings alone applies uniformly to every
	// auto-created table, so a setting that must land on the two
	// Attributes-bearing signals and nowhere else (chopt's
	// map_bucketed_serialization) cannot be expressed through it. Order is
	// Settings first, then the per-table slice, so a duplicate key across
	// the two is deterministic about which wins the render position (though
	// internal/schemaboot.DDLConfig rejects that duplication outright — see
	// its own guard). The zero value (nil) appends nothing to either table,
	// same backward-compat contract as Settings.
	LogsSettings   []schema.KV
	TracesSettings []schema.KV

	// MetricsTimestampPrecision is the type the metrics tables' timestamp
	// columns are created with: schema.MetricsTimestampNanos (the zero
	// value) renders DateTime64(9), schema.MetricsTimestampSeconds renders
	// DateTime. See metricsCreateTables.
	MetricsTimestampPrecision schema.MetricsTimestampPrecision

	// DeltaPrefixEnabled gates provisioning the DELTA-temporality
	// prefix-reconstruction aggregate table + its materialized view
	// (Tables.MetricsDeltaPrefix; cerberus issue #2389) alongside the five
	// upstream metrics tables. False (the default, matching
	// config.SchemaProvisioning.DeltaPrefixEnabled) renders no DELTA-prefix
	// statements at all — an operator on today's schema sees byte-identical
	// DDL. Unlike the five upstream tables this one is entirely
	// cerberus-authored (see renderDeltaPrefixTable / renderDeltaPrefixView),
	// so it does not need the upstream sqltemplates fork.
	DeltaPrefixEnabled bool

	// DeltaPrefixBucketColumn / DeltaPrefixSumColumn name
	// Tables.MetricsDeltaPrefix's two cerberus-invented columns (the base
	// tables' column names are fixed upstream constants — see
	// metricNameColumn and friends — because auto-create always renders the
	// canonical upstream shape; these two have no upstream template to
	// fix them, so they come from schema.Metrics.DeltaPrefixBucketColumn /
	// DeltaPrefixSumColumn via internal/schemaboot). Empty falls back to
	// "BucketStart" / "PartialSum" (see withDefaults).
	DeltaPrefixBucketColumn string
	DeltaPrefixSumColumn    string

	// ColumnStatisticsEnabled gates the curated `ADD STATISTICS IF NOT
	// EXISTS` ALTER registry (cerberus issue #2766) that installs ClickHouse
	// column statistics on the metrics/logs/traces fact tables' highest-value
	// filter and join columns — real cardinality/selectivity estimates for
	// PREWHERE-pushdown and join-ordering, in place of cerberus's own
	// hand-rolled static heuristic (internal/chsql/prewhere.go). False (the
	// default) renders no statistics statements at all — an operator on
	// today's schema sees byte-identical DDL. The chopt column_statistics
	// feature (version-gated at ClickHouse >= 26.3, the first release with
	// the GA'd statistics optimizer) resolves this bit at boot — see
	// internal/schemaboot.DDLConfig — mirroring how DeltaPrefixEnabled and
	// SchemaMapBucketedSerialization are threaded from their own chopt/config
	// verdicts. Unlike every other statement this package renders, an ADD
	// STATISTICS ALTER can be REFUSED by the connected server — ClickHouse
	// Cloud does not support column statistics at all — so applySignal
	// tolerates that specific refusal instead of failing the whole apply; see
	// isColumnStatisticsUnsupported.
	ColumnStatisticsEnabled bool

	// TraceIDProjectionEnabled gates the curated `ADD PROJECTION IF NOT
	// EXISTS proj_trace_id (SELECT TraceId, _part_offset ORDER BY TraceId)`
	// ALTER (cerberus issue #2767) on the traces spans table and the logs
	// table. False (the default) renders no projection statements at all —
	// an operator on today's schema sees byte-identical DDL. The chopt
	// trace_id_projection feature (version-gated at ClickHouse >= 25.5, the
	// first release accepting `_part_offset` inside a normal projection's
	// SELECT list) resolves this bit at boot — see
	// internal/schemaboot.DDLConfig — mirroring exactly how
	// ColumnStatisticsEnabled is threaded from its own chopt verdict; a
	// deployment below the floor never sees the statement rendered at all,
	// not a statement that is rendered and then refused.
	TraceIDProjectionEnabled bool

	// TextIndexEnabled gates two things (cerberus issue #2773): on the
	// CREATE TABLE branch, it flips the upstream sqltemplates.
	// LogsCreateTableTmpl's HasFullTextSearch flag — see renderLogsTable —
	// which swaps `idx_lower_body` from `tokenbf_v1(32768, 3, 0)` to `TYPE
	// text(tokenizer = 'splitByNonAlpha')`, the SAME index name over the
	// SAME lower(Body) expression, so a brand-new table gets the text index
	// straight away. On an EXISTING table (already carrying the tokenbf
	// branch from an earlier boot), it additionally renders an idempotent
	// `ADD INDEX IF NOT EXISTS idx_body_text lower(Body) TYPE text(...)`
	// ALTER — see renderAddBodyTextIndex's doc comment for why this is a
	// SEPARATELY-named additive index rather than an in-place type swap of
	// idx_lower_body. False (the default) renders byte-identical DDL to
	// today: the tokenbf_v1 branch on CREATE, no additive ALTER. The chopt
	// full_text_index feature (version-gated at ClickHouse >= 26.2, the
	// first release with enable_full_text_index default-on — see the
	// registry entry's doc for the probed-version evidence) resolves this
	// bit at boot — see internal/schemaboot.DDLConfig — mirroring exactly
	// how TraceIDProjectionEnabled is threaded from its own chopt verdict.
	TextIndexEnabled bool

	// LokiLabelCatalogEnabled gates the curated `CREATE TABLE
	// loki_label_catalog` + `CREATE MATERIALIZED VIEW ... REFRESH EVERY 5
	// MINUTE ... TO loki_label_catalog` pair (cerberus issue #2770) that
	// maintains a per-label-key cardinality catalog on top of the logs
	// table, refreshed on a schedule instead of computed per request by
	// `/loki/api/v1/detected_labels` (internal/api/loki/detected_labels.go).
	// False (the default) renders neither statement at all — an operator on
	// today's schema sees byte-identical DDL. The chopt loki_catalog_mv
	// feature (version-gated at ClickHouse >= 24.10, the first release
	// carrying refreshable materialized views GA — upstream PR #70550)
	// resolves this bit at boot — see internal/schemaboot.DDLConfig —
	// mirroring exactly how TraceIDProjectionEnabled is threaded from its
	// own chopt verdict.
	LokiLabelCatalogEnabled bool

	// TempoTagCatalogEnabled gates the curated `CREATE TABLE
	// tempo_tag_catalog` + `CREATE MATERIALIZED VIEW ... REFRESH EVERY 5
	// MINUTE ... TO tempo_tag_catalog` pair (cerberus issue #2771, the
	// Tempo sibling of LokiLabelCatalogEnabled) that maintains a
	// per-(scope, tag-key) top-values catalog on top of the traces table,
	// refreshed on a schedule instead of scanned per request by
	// `/api/v2/search/tags` and `/api/search/tag/{name}/values`
	// (internal/api/tempo/search_tags.go, search_tag_values.go). False
	// (the default) renders neither statement at all — an operator on
	// today's schema sees byte-identical DDL. The chopt
	// tempo_tag_catalog_mv feature (version-gated at ClickHouse >= 24.10,
	// the same refreshable-materialized-view floor LokiLabelCatalogEnabled
	// uses) resolves this bit at boot — see internal/schemaboot.DDLConfig
	// — mirroring exactly how LokiLabelCatalogEnabled is threaded from its
	// own chopt verdict.
	TempoTagCatalogEnabled bool

	// DownsampleTierEnabled gates provisioning the operator opt-in
	// downsampled long-range tier (schema.DownsampleTierTable +
	// its materialized view; cerberus issue #2751) alongside the five
	// upstream metrics tables. False (the default) renders no
	// downsample-tier statements at all — an operator on today's schema
	// sees byte-identical DDL. Like DeltaPrefixEnabled this table is
	// entirely cerberus-authored (see renderDownsampleTierTable /
	// renderDownsampleTierView), so it needs no upstream sqltemplates fork.
	//
	// Unlike DeltaPrefixEnabled, this is threaded DIRECTLY from the resolved
	// chopt.FeatureDownsampleTier boot verdict (internal/schemaboot.
	// DDLConfig, cmd/cerberus's chOptResolution) — mirroring
	// ColumnStatisticsEnabled / TraceIDProjectionEnabled above, not
	// DeltaPrefixEnabled's own dedicated CERBERUS_SCHEMA_*_ENABLED env var —
	// because this feature genuinely has a ClickHouse version floor to
	// probe (timeSeriesLastTwoSamples, floor 25.9) the way those two do,
	// and because a not-yet-backfilled bucket degrades safely (see
	// schema.DownsampleTierTable's doc) rather than needing DeltaPrefix's
	// separate later "backfill verified" declaration.
	DownsampleTierEnabled bool

	// DownsampleTierFlagsColumn names the Flags column the downsample tier's
	// materialized views read to skip OTel NoRecordedValue (stale-marker)
	// rows — see chsql.DownsampleTierRecordedValue. Empty renders views
	// that fold every row. It is set from the same condition the PromQL read
	// path recognises stale markers under (schema.Metrics.
	// StaleMarkerFlagsColumn): every metric table carries the column, or is
	// provisioned by this apply with it — see
	// preflight.StaleMarkerFlagsEstablishable.
	DownsampleTierFlagsColumn string

	// TraceMaterializedAttributesEnabled gates the curated `ADD COLUMN IF
	// NOT EXISTS <col> LowCardinality(String) DEFAULT <map>['<key>']` +
	// `MATERIALIZE COLUMN <col>` ALTER pairs (cerberus issue #2776) that
	// install cerberus's default set of materialized span/resource
	// attribute columns on the traces spans table. False (the default)
	// renders no statements at all — an operator on today's schema sees
	// byte-identical DDL. Unlike every other *Enabled flag above, this one
	// is a no-op unless MaterializedSpanAttributeColumns /
	// MaterializedResourceAttributeColumns (below) also carry at least one
	// entry — see those fields' own doc for why a plain bool gate is
	// enough here, with no ClickHouse version floor to probe (ADD COLUMN /
	// MATERIALIZE COLUMN predate this repo's CH 24.8 floor) and no
	// separate "backfill verified" declaration needed (see
	// schema.Traces.MaterializedSpanAttributeColumns' doc for the
	// real-ClickHouse evidence establishing that reading pre-backfill is
	// always correct, only ever slower).
	TraceMaterializedAttributesEnabled bool

	// MaterializedSpanAttributeColumns / MaterializedResourceAttributeColumns
	// carry the {map-key -> column} tables to provision — threaded from
	// the SAME resolved schema.Traces struct the query heads read
	// (cfg.Traces.MaterializedSpanAttributeColumns /
	// MaterializedResourceAttributeColumns in internal/schemaboot.DDLConfig),
	// mirroring exactly how DeltaPrefixBucketColumn / DeltaPrefixSumColumn
	// are threaded from cfg.Schema rather than duplicated here. nil/empty
	// renders no statements regardless of TraceMaterializedAttributesEnabled.
	MaterializedSpanAttributeColumns     map[string]string
	MaterializedResourceAttributeColumns map[string]string

	// DataShardCount is the number of independent ClickHouse DATA shards this
	// deployment's Distributed-engine tables fan a query out across (cerberus
	// issue #3077, epic #3074's THIRD, unrelated sense of "shard" —
	// see internal/chopt/topology.go's disambiguation comment. This is NEVER
	// internal/solver's own query-time-range "shard", nor the Keeper
	// {shard}/{replica} replication-coordinate macro DatabaseEngine.Replicated
	// already consumes — those coexist unchanged regardless of this field,
	// by ClickHouse's own design).
	//
	// <= 1 (the zero value, matching every zero-means-off field on this
	// struct) renders every BASE table exactly as before this field
	// existed — no local/Distributed split, byte-identical DDL. > 1
	// additively renders, per BASE physical table (the five metrics tables,
	// Logs, and the Traces spans table + its trace_id_ts lookup — the exact
	// set internal/schema's Metrics/Logs/Traces structs name for the read
	// path), a `<table>_local` table PLUS a `Distributed` wrapper table
	// under the table's ORIGINAL configured name (see dataShardLocalConfig /
	// renderDistributedWrapper) — every curated ALTER/projection/index/
	// codec statement in this package continues to target the LOCAL table
	// transparently, which is architecturally correct (they tune the
	// physical storage each shard actually holds; ClickHouse does not
	// propagate them through a Distributed wrapper).
	//
	// Requires Cluster to be set (Validate rejects otherwise — a Distributed
	// engine and ON CLUSTER DDL both need a named cluster). Mutually
	// exclusive with every *CatalogEnabled / DeltaPrefixEnabled /
	// DownsampleTierEnabled opt-in feature below (Validate rejects the
	// combination): those introduce a SEPARATELY-named table the read path
	// also scans by name, and the local+Distributed split is wired for the
	// base signal tables only — the permanent design boundary of the
	// EXPERIMENTAL multi-data-shard mode (docs/helm-clickhouse.md, "What's
	// out of scope"), not a pending extension. A multi-shard deployment
	// that enables one of them fails loudly at boot instead of silently
	// missing that table on every shard but one.
	DataShardCount int

	// DataShardingKey is the Distributed-engine sharding-key expression for
	// the wrapper tables DataShardCount > 1 renders. nil (the default) uses
	// rand() — an unweighted default. This expression governs only an
	// INSERT that goes directly through the Distributed wrapper; cerberus
	// recommends collector-side direct-to-LOCAL-table writes instead (see
	// docs/operations.md's write-path section). On the read side it is
	// correctness-neutral for a plain fan-out scan — every SELECT against
	// the wrapper fans out to and merges ALL shards regardless of the key —
	// but NOT on its own for a query that joins the table against itself
	// across shards (the Tempo structural closures and root-span lookups):
	// under a random key the two sides of such a join land on shards
	// independently, and it is internal/chclient's unconditional
	// distributed_product_mode=global pin
	// (internal/chclient/distributed_query_settings.go) that keeps those
	// correct, by computing the inner side once at the initiator and
	// broadcasting it to every shard. That pin, not this key, is what makes
	// the default read-correct for every shape cerberus emits.
	DataShardingKey chsql.Frag

	// Fleet reports the builds of the ClickHouse servers this schema's DDL
	// lands on. The traces Events/Links column TTL guard calls it only when
	// it has a verdict to reach — TracesEventsLinks is set or the table
	// carries the TTL — so a reading that costs a query costs it only then
	// (guardNestedColumnTTL). nil reads as a fleet whose builds are unknown.
	Fleet func(context.Context) chopt.Fleet
}

// DatabaseEngine selects the ClickHouse database engine for the
// auto-created database. The zero value (Replicated false) emits no
// ENGINE clause, so ClickHouse applies its default (Atomic) — the
// single-node shape cerberus ships by default.
//
// When Replicated is true the database is created with
// `ENGINE = Replicated(<path>, <shard>, <replica>)`. A Replicated database
// auto-replicates all DDL across the hosts that have ATTACHED it, so the
// table statements carry no ON CLUSTER clause — but the CREATE DATABASE
// itself reaches only the host it runs on, so Config.Cluster, when set, fans
// that one statement out (`CREATE DATABASE ... ON CLUSTER <cluster> ENGINE =
// Replicated(...)`) and every host of the cluster attaches the database
// before the first table is created. It does NOT auto-convert MergeTree
// tables to ReplicatedMergeTree, though: replicated DDL gives each replica an
// independent table, but only a ReplicatedMergeTree engine replicates the
// DATA. So withDefaults resolves an empty table Engine to the BARE
// ReplicatedMergeTree under a Replicated database — no explicit (path,
// replica) args, which the database rejects with code 36 (see
// defaultTableEngine).
type DatabaseEngine struct {
	// Replicated turns on the Replicated database engine. When false the
	// other fields are ignored and no ENGINE clause is emitted.
	Replicated bool

	// ReplicatedZooPath is the ZooKeeper/Keeper path the Replicated engine
	// coordinates on, e.g. "/clickhouse/databases/otel". Required when
	// Replicated is true (ApplyWithConfig rejects an empty path).
	ReplicatedZooPath string

	// ReplicatedShard / ReplicatedReplica are the shard and replica names
	// the engine identifies this node by. They default to the ClickHouse
	// server macros "{shard}" / "{replica}", which the server expands —
	// the conventional cluster setup, so most operators leave them unset.
	ReplicatedShard   string
	ReplicatedReplica string
}

// TTL carries per-signal retention durations for the auto-created tables.
// A zero duration leaves that signal's tables with no TTL clause. Retention
// is keyed on the signal rather than the individual table because that is
// how observability retention is actually set — logs are voluminous and
// short-lived, metrics are long-lived — and the tables within a signal
// (the five metrics tables; the traces spans + trace_id_ts lookup) share a
// lifecycle. An operator needing genuinely per-table retention runs the DDL
// themselves instead of via the auto-create hook.
type TTL struct {
	// Metrics applies to the five metrics tables (retention keyed on the
	// TimeUnix column).
	Metrics time.Duration
	// Logs applies to the logs table (keyed on Timestamp).
	Logs time.Duration
	// Traces applies to the spans table (keyed on Timestamp) and the
	// trace_id_ts lookup table (keyed on Start).
	Traces time.Duration
}

// Tiering carries the hot/cold storage-tiering rule applied to the
// auto-created tables: the destination VOLUME and the per-signal age at which
// a part moves there.
//
// A ClickHouse `storage_policy` only declares which volumes a table MAY use;
// on its own it never moves anything. Parts are written to the policy's first
// volume and stay there until retention deletes them, so a multi-volume
// (hot/cold) policy with no move rule is inert — the expensive volume holds
// data that should have aged onto the cheap one. Tiering emits the missing
// half: a `TTL <age> TO VOLUME '<Volume>'` action alongside the delete-TTL.
//
// The age is per-signal for the same reason retention is (see TTL): logs age
// out of the hot volume in days where metrics stay for weeks. A zero age for a
// signal emits no move action for that signal's tables; an empty Volume
// disables tiering entirely. Volume must name a volume of the storage policy
// the tables carry (Settings' `storage_policy`, or the server's `default`
// policy when none is set) — Config.Validate cannot check that without a
// server, so internal/preflight verifies it against system.storage_policies at
// boot.
type Tiering struct {
	// Volume is the storage-policy volume aged parts move TO, e.g. "cold".
	// Empty (the default) emits no move action anywhere.
	Volume string

	// Metrics / Logs / Traces are the per-signal ages at which a part moves
	// to Volume, mirroring TTL's per-signal split table-for-table. Each must
	// be shorter than the same signal's retention, or the part is deleted
	// before it ever moves (Config.Validate rejects that).
	Metrics time.Duration
	Logs    time.Duration
	Traces  time.Duration
}

// configured reports whether any signal carries a move age.
func (t Tiering) configured() bool {
	return t.Metrics > 0 || t.Logs > 0 || t.Traces > 0
}

// ColumnTTL carries operator-opt-in COLUMN-level TTL durations for
// individual heavy payload columns (cerberus issue #2769) — the logs
// table's Body and the traces spans table's Events.Attributes /
// Links.Attributes Nested subcolumns. A zero duration leaves that column
// with no TTL clause, the same zero-means-off convention TTL and Tiering
// already use above — there is deliberately no separate enabled bool.
//
// This is a genuinely different retention shape from TTL: TTL's DELETE
// action drops the WHOLE row once it ages out, so keeping N days of
// queryable log aggregates means storing N days of full Body text (and
// span Events/Links) even though the row's other columns — severity,
// attributes, materialized k8s columns, trace correlation — are a fraction
// of the size. ColumnTTL lets the row survive the signal's own TTL.{Logs,
// Traces} retention while its heaviest column empties earlier, so an
// operator can keep 30d of queryable aggregates while paying full-text
// storage for only the most recent 7d.
//
// Body and Events/Links.Attributes are chosen the same way ColumnStatistics
// chose its columns (cerberus issue #2766): the curated, highest-value
// targets, not a blanket sweep. Body is the logs table's dominant column by
// size in virtually every real corpus (see docs/operations.md's storage
// notes); Events.Attributes / Links.Attributes are the traces table's
// analogous unbounded-width Map columns — Events.Name / Events.Timestamp /
// Links.TraceId / Links.SpanId / Links.TraceState are small, bounded-width
// identifiers a real deployment gets negligible storage benefit from
// TTL-ing, so they are deliberately left at the row's own full retention
// (needed for span-link / event-name aggregation over the whole window).
//
// A column TTL is accepted on a column carrying a data-skipping index
// (idx_lower_body / idx_body_text) and on a Nested subcolumn — both
// verified empirically against a real ClickHouse server; see
// chsql.ModifyColumnTTLBuilder's doc comment for the exact probes. Setting
// a column TTL that never fires before the row's own TTL deletes it first
// is inert and rejected by Config.Validate, mirroring the existing
// Tiering-vs-retention inert-combination check.
//
// The Nested-subcolumn TTL (TracesEventsLinks) is safe only on a ClickHouse
// build carrying the chopt.NestedColumnTTLDefect fix. There an expired
// span's Events.Attributes / Links.Attributes become arrays of empty maps of
// the same length and every sibling subcolumn keeps its values; on an older
// build the expiry empties the Nested block's shared array sizes in a Wide
// part, wiping the expired span's Events.* / Links.* and shifting elements
// into live spans. Unless Config.Fleet shows every server carrying the fix,
// ApplyWithConfig removes any column TTL the table already carries on those
// subcolumns, whatever TracesEventsLinks says, and refuses a non-zero
// TracesEventsLinks (guardNestedColumnTTL).
type ColumnTTL struct {
	// LogsBody is the logs table's Body column TTL, keyed on Timestamp —
	// the same time column TTL.Logs keys the row's own retention on.
	LogsBody time.Duration

	// TracesEventsLinks is the traces spans table's Events.Attributes AND
	// Links.Attributes Nested-subcolumn TTL, keyed on Timestamp — the same
	// time column TTL.Traces keys the row's own retention on. One knob
	// covers both subcolumns: they are each Nested block's own payload
	// column and share a lifecycle the same way the five metrics tables
	// share TTL.Metrics. Requires the Nested column TTL fix on every server
	// of Config.Fleet (see the type's doc comment); ApplyWithConfig refuses
	// it otherwise.
	TracesEventsLinks time.Duration
}

// Tables overrides the per-signal table name used when rendering each
// upstream DDL template. Empty fields fall back to the upstream defaults.
type Tables struct {
	Logs                string
	Traces              string
	MetricsGauge        string
	MetricsSum          string
	MetricsHistogram    string
	MetricsExpHistogram string
	MetricsSummary      string
	// MetricsDeltaPrefix names the DELTA-temporality prefix-reconstruction
	// aggregate table (cerberus issue #2389). Unlike every other field on
	// this struct it has no upstream template — see DeltaPrefixEnabled.
	MetricsDeltaPrefix string
}

// Defaults mirror the upstream OTel ClickHouse Exporter's table names. They
// are also what cerberus's internal/schema package returns from the
// DefaultOTel{Metrics,Logs,Traces} helpers.
const (
	defaultDatabase = "default"
	defaultEngine   = "MergeTree()"

	// defaultReplicatedShard / defaultReplicatedReplica are the ClickHouse
	// server macros a Replicated database engine identifies a node by when
	// the operator doesn't pin explicit values — the conventional cluster
	// setup, where the server config defines {shard} / {replica}.
	defaultReplicatedShard   = "{shard}"
	defaultReplicatedReplica = "{replica}"

	defaultLogsTable                = "otel_logs"
	defaultTracesTable              = "otel_traces"
	defaultMetricsGaugeTable        = "otel_metrics_gauge"
	defaultMetricsSumTable          = "otel_metrics_sum"
	defaultMetricsHistogramTable    = "otel_metrics_histogram"
	defaultMetricsExpHistogramTable = "otel_metrics_exponential_histogram"
	defaultMetricsSummaryTable      = "otel_metrics_summary"

	// defaultMetricsDeltaPrefixTable / defaultDeltaPrefixBucketColumn /
	// defaultDeltaPrefixSumColumn mirror schema.DefaultOTelMetrics()'s
	// DeltaPrefixTable / DeltaPrefixBucketColumn / DeltaPrefixSumColumn
	// defaults (cerberus issue #2389) — kept in lockstep by
	// TestDeltaPrefixDefaultsMatchSchemaPackage.
	defaultMetricsDeltaPrefixTable = "otel_metrics_sum_delta_prefix"
	defaultDeltaPrefixBucketColumn = "BucketStart"
	defaultDeltaPrefixSumColumn    = "PartialSum"

	// DataShardLocalSuffix names the per-DATA-shard LOCAL table DataShardCount
	// > 1 renders underneath a Distributed wrapper (cerberus issue #3077 —
	// see Config.DataShardCount's own doc for the terminology
	// disambiguation). Matches the upstream traces_id_ts_lookup_table.sql
	// template's own hard-coded "_trace_id_ts" suffix convention: a fixed
	// string suffix on the caller-supplied base table name, never a
	// separately-configurable field.
	//
	// Exported (unlike its sibling constants in this block) so that
	// test/e2e/seed/cmd/seed's stale-row DELETEs (issue #3105) can resolve a
	// Distributed wrapper's public table name to its mutable LOCAL table
	// without hand-duplicating this literal — ClickHouse's Distributed
	// engine rejects every mutation, so the seeder must redirect DELETEs at
	// this exact suffix, straight from the one place that defines it.
	DataShardLocalSuffix = "_local"

	// traceIDTsTableSuffix mirrors the upstream
	// traces_id_ts_lookup_table.sql / traces_id_ts_lookup_mv.sql templates'
	// own hard-coded suffix, letting dataShardBaseTables derive the
	// trace_id_ts lookup table's name from cfg.Tables.Traces the same way
	// those templates do (see renderTracesCreateTsTable), instead of
	// duplicating the literal in a second place.
	traceIDTsTableSuffix = "_trace_id_ts"
)

// withDefaults returns a copy of cfg with empty string fields filled in
// from the upstream defaults. This is the single source of "what's empty
// mean" for the package — everything else reads pre-defaulted fields.
func (c Config) withDefaults() Config {
	if c.Database == "" {
		c.Database = defaultDatabase
	}
	if c.Engine == "" {
		c.Engine = defaultTableEngine(c.DatabaseEngine.Replicated)
	}
	if c.Tables.Logs == "" {
		c.Tables.Logs = defaultLogsTable
	}
	if c.Tables.Traces == "" {
		c.Tables.Traces = defaultTracesTable
	}
	if c.Tables.MetricsGauge == "" {
		c.Tables.MetricsGauge = defaultMetricsGaugeTable
	}
	if c.Tables.MetricsSum == "" {
		c.Tables.MetricsSum = defaultMetricsSumTable
	}
	if c.Tables.MetricsHistogram == "" {
		c.Tables.MetricsHistogram = defaultMetricsHistogramTable
	}
	if c.Tables.MetricsExpHistogram == "" {
		c.Tables.MetricsExpHistogram = defaultMetricsExpHistogramTable
	}
	if c.Tables.MetricsSummary == "" {
		c.Tables.MetricsSummary = defaultMetricsSummaryTable
	}
	if c.Tables.MetricsDeltaPrefix == "" {
		c.Tables.MetricsDeltaPrefix = defaultMetricsDeltaPrefixTable
	}
	if c.DeltaPrefixBucketColumn == "" {
		c.DeltaPrefixBucketColumn = defaultDeltaPrefixBucketColumn
	}
	if c.DeltaPrefixSumColumn == "" {
		c.DeltaPrefixSumColumn = defaultDeltaPrefixSumColumn
	}
	if c.DatabaseEngine.Replicated {
		if c.DatabaseEngine.ReplicatedShard == "" {
			c.DatabaseEngine.ReplicatedShard = defaultReplicatedShard
		}
		if c.DatabaseEngine.ReplicatedReplica == "" {
			c.DatabaseEngine.ReplicatedReplica = defaultReplicatedReplica
		}
	}
	return c
}

// defaultTableEngine resolves the table engine to use when Config.Engine is
// empty. With a Replicated database engine the tables must be ReplicatedMergeTree
// to replicate their DATA (a Replicated database does NOT auto-convert
// MergeTree), and inside a Replicated database the engine takes NO arguments —
// the database's Replicated(...) coordinates plus the server default_replica_path
// supply the Keeper path / replica, and explicit args are rejected (code 36). So
// it returns the bare `ReplicatedMergeTree`. Otherwise it returns the single-node
// `MergeTree()` default. Built via the typed chsql constructors — no
// hand-assembled SQL.
func defaultTableEngine(replicated bool) string {
	if !replicated {
		return defaultEngine
	}
	return chsql.RenderDDL(chsql.EngineReplicatedMergeTree())
}

// clusterClause renders the optional ON CLUSTER fragment that upstream
// templates expect as a single slot (`%s` in the Sprintf templates,
// `{{.ClusterString}}` in the logs template). Returns "" when no cluster
// is configured. Built via the typed chsql.OnCluster constructor — the
// name is backtick-quoted (embedded backticks doubled) by the builder, so
// this matches upstream's `Config.clusterString` semantics without any
// hand-rolled fmt.Sprintf / strings.ReplaceAll.
func (c Config) clusterClause() string {
	cluster := c.tableCluster()
	if cluster == "" {
		return ""
	}
	return chsql.RenderDDL(chsql.OnCluster(cluster))
}

// tableCluster returns the cluster every TABLE-level statement (CREATE
// TABLE, ALTER, materialized view, Distributed wrapper) fans out over, or ""
// for none. Inside a Replicated database that is always "": the database
// replicates its own DDL to every host that has attached it, and ClickHouse
// rejects a table-level ON CLUSTER there outright ("ON CLUSTER is not allowed
// for Replicated database", code 80). Config.Cluster then applies to the
// CREATE DATABASE statement alone (renderCreateDatabase), which is the one
// statement that has to reach every host — a host that never ran it has no
// database for the replicated table DDL to land in.
func (c Config) tableCluster() string {
	if c.DatabaseEngine.Replicated {
		return ""
	}
	return c.Cluster
}

// ttlExpr renders the TTL clause upstream templates expect as one slot per
// signal, or "" when the signal has neither retention nor a move rule. column
// is the bare time column the lifecycle keys on — Metrics use TimeUnix, Logs
// and Traces spans use Timestamp, the traces lookup uses Start.
//
// With no tiering configured this is the retention-only
// `TTL toDateTime(<column>) + toIntervalXxx(N)` that reproduces upstream's
// `internal.GenerateTTLExpr` shape byte-for-byte. With a move age and a
// destination volume it renders both actions in the one clause ClickHouse
// allows: `TTL <move-age> TO VOLUME '<volume>', <retention-age> DELETE`.
// Built via the typed chsql.TableTTLTiered constructor — no hand-assembled SQL.
func (c Config) ttlExpr(column string, retention, moveAfter time.Duration) string {
	frag := chsql.TableTTLTiered(column, retention, moveAfter, c.Tiering.Volume)
	if frag == nil {
		return ""
	}
	return chsql.RenderDDL(frag)
}

// settingsClause renders the leading-comma-continued SETTINGS tail
// (`, k = v, k2 = v2`) for cfg.Settings plus any per-table extra entries, or
// "" when none are configured. The fragment continues the
// `SETTINGS index_granularity=..., ttl_only_drop_parts=1` clause the upstream
// templates already bake, rather than opening a second SETTINGS clause. Built
// via the typed chsql.TableSettings constructor — no hand-assembled SQL — so
// the RHS quoting is type-inferred per entry. extra is appended AFTER
// c.Settings — see LogsSettings / TracesSettings.
func (c Config) settingsClause(extra ...schema.KV) string {
	all := c.Settings
	if len(extra) > 0 {
		all = append(append([]schema.KV{}, c.Settings...), extra...)
	}
	frag := chsql.TableSettings(all...)
	if frag == nil {
		return ""
	}
	return chsql.RenderDDL(frag)
}

// appendSettings splices the configured SETTINGS continuation (c.Settings
// plus any per-table extra entries — see LogsSettings / TracesSettings) into
// a rendered CREATE TABLE statement, immediately after the baked SETTINGS
// tail and before any trailing newline the template carried. When no extra
// settings are configured it returns stmt unchanged, so the auto-create DDL
// stays byte-identical to the bare upstream template (the backward-compat
// contract). Splicing before the trailing newline (rather than appending
// after it) keeps the continuation part of the SETTINGS line it extends.
func (c Config) appendSettings(stmt string, extra ...schema.KV) string {
	clause := c.settingsClause(extra...)
	if clause == "" {
		return stmt
	}
	body := strings.TrimRight(stmt, "\n")
	return body + clause + stmt[len(body):]
}

// Apply ensures the configured database exists, then runs CREATE TABLE IF
// NOT EXISTS for each requested signal against conn using the upstream OTel
// exporter's DDL templates. Idempotent: re-running over an existing schema is
// a no-op (the database create and every table template carry `IF NOT
// EXISTS`).
//
// For Metrics, all 5 tables (gauge, sum, histogram, exp_histogram, summary)
// are created in one Apply call — they form the metrics signal as a unit.
// For Traces, the spans table plus the trace_id_ts lookup table and its
// materialized view are created together (matching upstream's
// createTraceTables).
//
// Apply uses Config's zero-value defaults (database=default, engine=
// MergeTree(), no cluster, no TTL, upstream table names). Callers needing
// non-default rendering should use ApplyWithConfig.
func Apply(ctx context.Context, conn driver.Conn, signals []Signal) error {
	return ApplyWithConfig(ctx, conn, Config{}, signals)
}

// replicatedZooPathCarriesMacro reports whether a Replicated-database path
// embeds one of the two macros the engine already takes as its own shard and
// replica arguments. The check is by substring because ClickHouse expands
// `{name}` anywhere in the path string, not only as a whole path segment.
func replicatedZooPathCarriesMacro(path string) bool {
	return strings.Contains(path, "{shard}") || strings.Contains(path, "{replica}")
}

// Validate rejects the config combinations that would render DDL doing
// something other than what the operator asked for. It is pure — it never
// touches a connection — so both the applying path (ApplyWithConfig), the
// offline rendering path (RenderAll) and the config mapping that feeds them
// (internal/schemaboot) run it, and a misconfiguration fails at boot rather
// than at the first CREATE.
//
// The tiering rules all guard the same failure shape: a setting that is
// ACCEPTED but INERT. A move age with no destination volume, or a volume with
// no age, emits no `TO VOLUME` action at all; a move age at or past the
// signal's retention emits one the delete-TTL always beats. Each is silent —
// the tables are created, queries work, and the only symptom is the storage
// bill — so each is rejected here where it is free and certain to detect.
func (c Config) Validate() error {
	if !c.SkipDatabaseCreate && c.DatabaseEngine.Replicated && c.DatabaseEngine.ReplicatedZooPath == "" {
		return fmt.Errorf("ddl: replicated database engine requires a ZooKeeper/Keeper path (DatabaseEngine.ReplicatedZooPath)")
	}
	if c.DatabaseEngine.Replicated && replicatedZooPathCarriesMacro(c.DatabaseEngine.ReplicatedZooPath) {
		return fmt.Errorf(
			"ddl: DatabaseEngine.ReplicatedZooPath %q must not contain {shard} or {replica}: ClickHouse expands macros "+
				"inside the path, so every replica would register its own single-replica database under a distinct "+
				"root and nothing would replicate — the shard and replica names are the engine's separate arguments",
			c.DatabaseEngine.ReplicatedZooPath,
		)
	}
	if c.DataShardCount > 1 {
		if c.Cluster == "" {
			return fmt.Errorf(
				"ddl: DataShardCount %d requires Cluster to be set — a Distributed-engine wrapper table and its "+
					"local table's ON CLUSTER DDL both need a named cluster (cerberus issue #3077)",
				c.DataShardCount,
			)
		}
		// These four opt-in features each introduce a SEPARATELY-named
		// table (plus its own materialized view) that internal/schema's
		// read path also scans by name — the same read-path contract the
		// five metrics tables / Logs / Traces carry, which DataShardCount
		// DOES wire the local+Distributed split for. The split is wired for
		// the base signal tables only — the permanent design boundary of
		// the EXPERIMENTAL multi-data-shard mode (docs/helm-clickhouse.md,
		// "What's out of scope") — so rejecting the combination here keeps
		// a multi-shard deployment from silently missing one of these
		// tables instead of failing loud at boot.
		for _, f := range []struct {
			name    string
			enabled bool
		}{
			{"DeltaPrefixEnabled", c.DeltaPrefixEnabled},
			{"DownsampleTierEnabled", c.DownsampleTierEnabled},
			{"LokiLabelCatalogEnabled", c.LokiLabelCatalogEnabled},
			{"TempoTagCatalogEnabled", c.TempoTagCatalogEnabled},
		} {
			if f.enabled {
				return fmt.Errorf(
					"ddl: DataShardCount %d cannot be combined with %s — that feature's own table + "+
						"materialized view are single-data-shard-only by design (not wired for the "+
						"local/Distributed split); disable it or keep DataShardCount <= 1",
					c.DataShardCount, f.name,
				)
			}
		}
	}
	if c.Tiering.Volume == "" && c.Tiering.configured() {
		return fmt.Errorf(
			"ddl: storage-tiering age configured with no destination volume (Tiering.Volume) — " +
				"no TTL ... TO VOLUME clause would be emitted and nothing would move",
		)
	}
	if c.Tiering.Volume != "" && !c.Tiering.configured() {
		return fmt.Errorf(
			"ddl: storage-tiering volume %q configured with no move age (Tiering.Metrics / .Logs / .Traces) — "+
				"no TTL ... TO VOLUME clause would be emitted and nothing would move",
			c.Tiering.Volume,
		)
	}
	for _, s := range []struct {
		signal    string
		moveAfter time.Duration
		retention time.Duration
	}{
		{"metrics", c.Tiering.Metrics, c.TTL.Metrics},
		{"logs", c.Tiering.Logs, c.TTL.Logs},
		{"traces", c.Tiering.Traces, c.TTL.Traces},
	} {
		if s.moveAfter > 0 && s.retention > 0 && s.moveAfter >= s.retention {
			return fmt.Errorf(
				"ddl: %s storage-tiering age %s is not shorter than its retention TTL %s — "+
					"parts would be deleted before they ever move to volume %q",
				s.signal, s.moveAfter, s.retention, c.Tiering.Volume,
			)
		}
	}
	// A column TTL that never fires before the row's own retention TTL
	// deletes the row first is the same "accepted but inert" shape the
	// tiering checks above reject: the column ALTER applies, but no query
	// ever observes an emptied column before the whole row is gone.
	for _, s := range []struct {
		signal    string
		column    string
		columnTTL time.Duration
		rowTTL    time.Duration
	}{
		{"logs", "Body", c.ColumnTTL.LogsBody, c.TTL.Logs},
		{"traces", "Events.Attributes / Links.Attributes", c.ColumnTTL.TracesEventsLinks, c.TTL.Traces},
	} {
		if s.columnTTL > 0 && s.rowTTL > 0 && s.columnTTL >= s.rowTTL {
			return fmt.Errorf(
				"ddl: %s column TTL %s (%s) is not shorter than the row's own retention TTL %s — "+
					"the row would be deleted before the column ever empties",
				s.signal, s.column, s.columnTTL, s.rowTTL,
			)
		}
	}
	return nil
}

// ApplyWithConfig is the explicit-config form of Apply: it threads a Config
// through the upstream templates so callers can override database, engine,
// cluster, TTL, or table names. See Config for field semantics.
//
// The configured database is created first (CREATE DATABASE IF NOT EXISTS) so
// the fully-qualified `<database>.<table>` CREATE statements that follow never
// fail against a non-existent database — the cold-cluster bootstrap path.
//
// ApplyWithConfig is ApplyWithFollowUp without running its FollowUp. The
// ALTERs that FollowUp holds are added by the next apply that finds no
// MetricName mutation running on their table.
func ApplyWithConfig(ctx context.Context, conn driver.Conn, cfg Config, signals []Signal) error {
	_, err := ApplyWithFollowUp(ctx, conn, cfg, signals)
	return err
}

// ApplyWithFollowUp applies the schema like ApplyWithConfig and returns the
// ALTERs the apply deferred until a MetricName retype's mutation finishes
// (see metric_name_type.go). The apply itself never waits on that mutation;
// the caller runs FollowUp.Run in the background to add them. The FollowUp is
// empty when ApplyWithFollowUp returns an error.
func ApplyWithFollowUp(ctx context.Context, conn driver.Conn, cfg Config, signals []Signal) (FollowUp, error) {
	cfg = cfg.withDefaults()
	// Validate the config eagerly — BEFORE the empty-signals short-circuit —
	// so a misconfiguration is rejected regardless of which signals are
	// requested. Validation is pure (it never touches conn), so it's safe ahead
	// of the nil-conn no-op path below; doing it here means a misconfiguration
	// can't hide behind a zero-signal call.
	if err := cfg.Validate(); err != nil {
		return FollowUp{}, err
	}
	// No signals requested → no tables to create → no database needed. Return
	// before touching conn so an empty-selector caller (and the nil-conn no-op
	// contract its tests pin) never issues a stray CREATE DATABASE.
	if len(signals) == 0 {
		return FollowUp{}, nil
	}
	// Create the database first (unless it's externally managed) so the
	// fully-qualified `<database>.<table>` table creates never fail against a
	// non-existent database.
	if !cfg.SkipDatabaseCreate {
		if err := conn.Exec(ctx, renderCreateDatabase(cfg)); err != nil {
			return FollowUp{}, fmt.Errorf("ddl: create database %s: %w", cfg.Database, err)
		}
	}
	// The Nested column TTL guard runs ahead of the traces DDL. It strips a
	// corrupting column TTL from an existing traces table first, so a refusal
	// leaves that table safe; a refusal, or a guard that could not finish,
	// skips the traces DDL alone and is returned once the other signals'
	// DDL has run, so a traces-only problem never holds back metrics or logs.
	var refused error
	held := FollowUp{cfg: cfg, poll: followUpPollInterval}
	for _, s := range signals {
		if s == Traces {
			if err := guardNestedColumnTTL(ctx, conn, cfg); err != nil {
				refused = err
				continue
			}
		}
		deferred, err := applySignal(ctx, conn, cfg, s)
		if err != nil {
			return FollowUp{}, errors.Join(err, refused)
		}
		held.tables = append(held.tables, deferred...)
		if s == Metrics {
			held.leIndex = leIndexTargets(cfg)
		}
	}
	if refused != nil {
		return FollowUp{}, refused
	}
	return held, nil
}

// RenderAll returns, in execution order, the CREATE statements
// ApplyWithConfig would run for the given signals — WITHOUT a ClickHouse
// connection. It exists so offline tooling (the migration preview) can show
// operators the exact schema cerberus expects before they provision anything.
//
// The statement text, their order, the CREATE DATABASE gating, and the
// Replicated-engine validation are identical to ApplyWithConfig. Three steps
// of ApplyWithConfig read the live tables, so RenderAll, which has no connection,
// cannot show what they do:
//
//   - the logs idx_body_text ALTER is rendered, but ApplyWithConfig skips it
//     when the logs table already carries a text index over lower(Body);
//   - each metrics ADD INDEX idx_attr_le is rendered, but ApplyWithConfig
//     skips it when it cannot read whether the table carries the index, and
//     follows it with a MATERIALIZE INDEX idx_attr_le, which RenderAll does
//     not render, when it added the index;
//   - the metrics MetricName check (metric_name_type.go) renders nothing, but
//     ApplyWithConfig may run a MODIFY COLUMN there, on a merge()-unioned
//     metrics table whose MetricName type differs from the other unioned
//     tables', and defers a ReplicatedMergeTree table's ALTERs while a
//     MetricName mutation rewrites it.
//
// On a server where none of them finds anything to do, the two run the same
// statements but for the idx_attr_le back-fills: TestRenderAll_MatchesApply
// runs ApplyWithConfig against a recording conn reporting such a server and
// asserts the recorded statements, without the back-fills, equal RenderAll's
// output.
func RenderAll(cfg Config, signals []Signal) ([]string, error) {
	cfg = cfg.withDefaults()
	// Validate eagerly — before the empty-signals short-circuit — so a
	// misconfiguration is rejected the same way whether the caller renders or
	// applies (mirrors ApplyWithConfig).
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	// No signals → no tables → no database. Return before emitting a stray
	// CREATE DATABASE, matching ApplyWithConfig's nil-conn no-op contract.
	if len(signals) == 0 {
		return nil, nil
	}
	var stmts []string
	if !cfg.SkipDatabaseCreate {
		stmts = append(stmts, renderCreateDatabase(cfg))
	}
	for _, s := range signals {
		sig, err := renderSignal(cfg, s)
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, sig...)
	}
	return stmts, nil
}

// renderCreateDatabase renders the `CREATE DATABASE IF NOT EXISTS <database>`
// statement via the typed chsql.CreateDatabase builder, mirroring upstream's
// exporter createDatabase. The database name is emitted bare (the upstream
// exporter does not quote it either, and the configured names are simple
// identifiers); IF NOT EXISTS keeps it idempotent. An ON CLUSTER clause is
// added when a cluster is configured, and a `ENGINE = Replicated(...)` clause
// when DatabaseEngine.Replicated is set. The two combine on purpose: a
// Replicated database replicates DDL only to the hosts that have attached
// it, so the CREATE DATABASE is the one statement that must run on every
// host of the cluster, and ON CLUSTER is what runs it there (each host
// expands its own {shard}/{replica} macros). It is also the ONLY statement
// that carries the clause under a Replicated database — see tableCluster.
func renderCreateDatabase(cfg Config) string {
	stmt := chsql.CreateDatabase(cfg.Database).IfNotExists()
	if cfg.Cluster != "" {
		stmt.OnCluster(cfg.Cluster)
	}
	if cfg.DatabaseEngine.Replicated {
		stmt.Engine(chsql.DatabaseEngineReplicated(
			cfg.DatabaseEngine.ReplicatedZooPath,
			cfg.DatabaseEngine.ReplicatedShard,
			cfg.DatabaseEngine.ReplicatedReplica,
		))
	}
	return stmt.SQL()
}

// applySignal renders + executes the DDL statements for one signal, and
// returns the metrics tables whose ALTERs the MetricName check deferred.
// Statement order within a signal matches the upstream exporter — for
// Traces in particular the lookup table must precede the materialized
// view (the MV references it).
func applySignal(ctx context.Context, conn driver.Conn, cfg Config, s Signal) ([]deferredTable, error) {
	plan, err := planSignal(cfg, s)
	if err != nil {
		return nil, err
	}
	var check *metricNameReconcile
	var leIndex leIndexApply
	for i, stmt := range plan.stmts {
		if i == plan.checkAt && plan.metricNameCheck != nil {
			check = plan.metricNameCheck.begin(ctx, conn, cfg)
		}
		if table := plan.altered(i); check.defers(table) {
			check.deferStatement(table, stmt)
			continue
		}
		execCtx := ctx
		if s == Metrics && cfg.DownsampleTierEnabled && isDownsampleTierDDL(cfg, stmt) {
			// AggregateFunction(timeSeriesLastTwoSamples, ...) needs this
			// gate even during CREATE, before any data-plane query runs.
			// Scope it to the opt-in table and its two materialized views;
			// unrelated DDL must still work on older ClickHouse versions.
			execCtx = clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{
				downsampleExperimentalSetting: 1,
			}))
		}
		if s == Logs && cfg.TextIndexEnabled && stmt == renderAddBodyTextIndex(physicalTableConfig(cfg, Logs)) {
			hasTextIndex, probeErr := logsBodyTextIndexExists(ctx, conn, cfg)
			if probeErr != nil {
				return nil, fmt.Errorf("ddl: inspect logs body text index: %w", probeErr)
			}
			if hasTextIndex {
				continue
			}
		}
		if s == Metrics {
			handled, err := leIndex.exec(ctx, conn, physicalTableConfig(cfg, Metrics), plan.altered(i), stmt)
			if err != nil {
				return nil, fmt.Errorf("ddl: exec %s: %w", s, err)
			}
			if handled {
				continue
			}
		}
		if err := tolerateUnsupportedStatistics(s, conn.Exec(execCtx, stmt)); err != nil {
			return nil, fmt.Errorf("ddl: exec %s: %w", s, err)
		}
	}
	if plan.checkAt == len(plan.stmts) && plan.metricNameCheck != nil {
		check = plan.metricNameCheck.begin(ctx, conn, cfg)
	}
	return check.finish(ctx, conn, cfg), nil
}

// tolerateUnsupportedStatistics returns err, or nil, after a warning, when
// err is the server refusing a column-statistics ALTER.
//
// A column-statistics ALTER (issue #2766) can be legitimately REFUSED by the
// connected server — ClickHouse Cloud supports no statistics at all — and
// that refusal must not fail the whole signal's apply (nor, via setupSchema's
// retry loop, wedge /readyz "pending" forever on a Cloud deployment). Every
// other statement of an apply is either a CREATE the boot path genuinely
// cannot proceed without, or an idempotent ALTER ClickHouse Cloud DOES
// support (ADD PROJECTION / ADD INDEX), so this check is scoped tightly
// enough that it can run unconditionally over every exec error rather than
// needing to know in advance which statement produced it.
func tolerateUnsupportedStatistics(s Signal, err error) error {
	if err == nil || !isColumnStatisticsUnsupported(err) {
		return err
	}
	slog.Default().Warn(
		"ddl: column statistics ALTER rejected by server; skipping (unsupported on ClickHouse Cloud — cerberus issue #2766)",
		"signal", s, "err", err,
	)
	return nil
}

const downsampleExperimentalSetting = "allow_experimental_time_series_aggregate_functions"

func isDownsampleTierDDL(cfg Config, stmt string) bool {
	return stmt == renderDownsampleTierTable(cfg) ||
		stmt == renderDownsampleTierView(cfg) ||
		stmt == renderDownsampleTierGaugeView(cfg)
}

// physicalTableConfig returns the config naming signal s's physical
// MergeTree tables: under DataShardCount > 1 the per-shard local tables
// (dataShardLocalConfig), since the public name is only a Distributed
// wrapper there, carrying no index, column TTL or data of its own.
func physicalTableConfig(cfg Config, s Signal) Config {
	if cfg.DataShardCount > 1 {
		localCfg, _ := cfg.dataShardLocalConfig(s)
		return localCfg
	}
	return cfg
}

// logsBodyTextIndexExists reports whether the physical logs table already has
// a ClickHouse text index over lower(Body), regardless of index name. The probe
// runs after CREATE TABLE IF NOT EXISTS: a fresh schema therefore finds the
// CREATE-time idx_lower_body text index and skips the incompatible second text
// index, while a legacy tokenbf_v1 schema finds none and receives the additive
// idx_body_text upgrade.
func logsBodyTextIndexExists(ctx context.Context, conn driver.Conn, cfg Config) (bool, error) {
	target := physicalTableConfig(cfg, Logs)
	query, args := chsql.NewQuery().
		Select(chsql.Call("count")).
		From(chsql.Qual("system", "data_skipping_indices")).
		Where(chsql.And(
			chsql.Eq(chsql.Col("database"), chsql.Lit(target.Database)),
			chsql.Eq(chsql.Col("table"), chsql.Lit(target.Tables.Logs)),
			chsql.Eq(chsql.Col("type"), chsql.Lit("text")),
			chsql.In(
				chsql.Col("expr"),
				chsql.Lit("lower(Body)"),
				chsql.Lit("lower(`Body`)"),
			),
		)).
		Build()
	var count uint64
	if err := conn.QueryRow(ctx, query, args...).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

// dataShardTablePair names one BASE physical table's ORIGINAL (Distributed
// wrapper) name and its per-shard LOCAL name — see Config.DataShardCount.
type dataShardTablePair struct {
	original string
	local    string
}

// dataShardLocalConfig returns a copy of c with signal s's BASE table
// name(s) suffixed DataShardLocalSuffix (and DataShardCount cleared, so a
// recursive renderSignal call against the returned config takes the normal,
// non-sharded switch below instead of recursing into renderDataShardedSignal
// again), plus the (original, local) name pairs renderDataShardedSignal wraps in
// a Distributed table after rendering against the returned config.
//
// Only the table(s) internal/schema's read path scans by name for signal s
// are touched — every other field (engine, TTL, tiering, cluster, every
// curated *Enabled flag) passes through unchanged, so the LOCAL table
// renders with exactly the same shape a non-sharded deployment would give
// the original table. Traces additionally wraps the trace_id_ts lookup
// table: its name is DERIVED from Tables.Traces by the upstream
// traces_id_ts_lookup_table.sql template itself (see
// renderTracesCreateTsTable), so suffixing Tables.Traces here already
// produces the correctly-suffixed lookup-table name with no separate field
// to touch — traceIDTsTableSuffix only lets this method compute the
// ORIGINAL (unsuffixed) name to wrap.
func (c Config) dataShardLocalConfig(s Signal) (Config, []dataShardTablePair) {
	local := func(name string) string { return name + DataShardLocalSuffix }
	var pairs []dataShardTablePair
	switch s {
	case Metrics:
		pairs = []dataShardTablePair{
			{c.Tables.MetricsGauge, local(c.Tables.MetricsGauge)},
			{c.Tables.MetricsSum, local(c.Tables.MetricsSum)},
			{c.Tables.MetricsHistogram, local(c.Tables.MetricsHistogram)},
			{c.Tables.MetricsExpHistogram, local(c.Tables.MetricsExpHistogram)},
			{c.Tables.MetricsSummary, local(c.Tables.MetricsSummary)},
		}
		c.Tables.MetricsGauge = local(c.Tables.MetricsGauge)
		c.Tables.MetricsSum = local(c.Tables.MetricsSum)
		c.Tables.MetricsHistogram = local(c.Tables.MetricsHistogram)
		c.Tables.MetricsExpHistogram = local(c.Tables.MetricsExpHistogram)
		c.Tables.MetricsSummary = local(c.Tables.MetricsSummary)
	case Logs:
		pairs = []dataShardTablePair{{c.Tables.Logs, local(c.Tables.Logs)}}
		c.Tables.Logs = local(c.Tables.Logs)
	case Traces:
		pairs = []dataShardTablePair{
			{c.Tables.Traces, local(c.Tables.Traces)},
			{c.Tables.Traces + traceIDTsTableSuffix, local(c.Tables.Traces) + traceIDTsTableSuffix},
		}
		c.Tables.Traces = local(c.Tables.Traces)
	}
	c.DataShardCount = 0
	return c, pairs
}

// dataShardingKey returns Config.DataShardingKey, defaulting to `rand()`
// when unset — see that field's own doc for why an unweighted default is
// read-correct: neutral for a plain fan-out scan, and covered for
// cross-shard self-joins by chclient's distributed_product_mode=global pin.
func (c Config) dataShardingKey() chsql.Frag {
	if c.DataShardingKey != nil {
		return c.DataShardingKey
	}
	return chsql.Call("rand")
}

// renderDistributedWrapper renders the Distributed-engine `CREATE TABLE
// <table> ON CLUSTER <cluster> AS <db>.<localTable> ENGINE =
// Distributed(...)` statement wrapping localTable under table — the name
// internal/schema's read path expects. The ON CLUSTER clause follows
// tableCluster (absent inside a Replicated database, which replicates the
// wrapper's DDL itself); the Distributed engine's own cluster argument is
// Config.Cluster regardless, since that names the query fan-out topology,
// not the DDL's. Built entirely via the typed chsql.CreateTableBuilder /
// EngineDistributed constructors — no hand-assembled SQL (invariant 10).
func renderDistributedWrapper(cfg Config, table, localTable string) string {
	return chsql.CreateTable(table).
		Database(cfg.Database).
		IfNotExists().
		OnCluster(cfg.tableCluster()).
		As(cfg.Database, localTable).
		Engine(chsql.EngineDistributed(cfg.Cluster, cfg.Database, localTable, cfg.dataShardingKey())).
		SQL()
}

// renderDataShardedSignal renders signal s under DataShardCount > 1: exactly the
// statements renderSignal's own switch would render for a non-sharded
// deployment, but pointed at each BASE table's "_local" name (see
// dataShardLocalConfig), PLUS one additional Distributed wrapper CREATE per
// base table, under its ORIGINAL configured name, appended after that
// signal's other statements (a Distributed wrapper only needs the local
// table to already exist, which the preceding CREATE guarantees; it does
// not care about ALTER ordering).
//
// The metrics MetricName check keeps the local plan's tables and position,
// and also aligns the wrappers with them: see metric_name_type.go.
func planDataShardedSignal(cfg Config, s Signal) (signalPlan, error) {
	localCfg, pairs := cfg.dataShardLocalConfig(s)
	plan, err := planSignal(localCfg, s)
	if err != nil {
		return signalPlan{}, err
	}
	for _, p := range pairs {
		plan.add("", renderDistributedWrapper(cfg, p.original, p.local))
	}
	if plan.metricNameCheck != nil {
		plan.metricNameCheck.wrappers = metricUnionTables(cfg)
	}
	return plan, nil
}

// signalPlan is what applySignal runs for one signal: its statements, in
// order, and, for the metrics signal, the MetricName check, which runs right
// before statement checkAt (checkAt == len(stmts) runs it after the last
// statement). A plan with a nil metricNameCheck ignores checkAt.
type signalPlan struct {
	stmts []string
	// alters names, for each statement of stmts that is an ALTER of a
	// metrics table, the table it alters; the MetricName check defers those
	// ALTERs on a table a MetricName mutation is rewriting. It is nil for a
	// signal without the check.
	alters          []string
	metricNameCheck *metricNameCheck
	checkAt         int
}

// add appends stmt, an ALTER of table, or any other statement when table is
// "".
func (p *signalPlan) add(table, stmt string) {
	p.stmts = append(p.stmts, stmt)
	p.alters = append(p.alters, table)
}

// altered returns the table statement i alters, or "".
func (p signalPlan) altered(i int) string {
	if i < len(p.alters) {
		return p.alters[i]
	}
	return ""
}

// renderSignal returns the ordered list of statements for a signal: its plan's
// statements, without the live-state MetricName check.
func renderSignal(cfg Config, s Signal) ([]string, error) {
	plan, err := planSignal(cfg, s)
	return plan.stmts, err
}

// planSignal returns the plan for a signal.
// Splitting this out from applySignal keeps the rendering logic testable
// without a live ClickHouse connection.
//
// DataShardCount > 1 (cerberus issue #3077) is handled by a thin wrapper,
// renderDataShardedSignal, rather than branching inline here: it renders this
// SAME switch against a shadow Config whose BASE table name(s) are
// suffixed "_local", then appends a Distributed wrapper CREATE per base
// table under the original name — see dataShardLocalConfig /
// renderDistributedWrapper. Every curated ALTER/projection/index/codec
// statement below therefore transparently targets the local table without
// this switch needing to know DataShardCount exists.
func planSignal(cfg Config, s Signal) (signalPlan, error) {
	if cfg.DataShardCount > 1 {
		return planDataShardedSignal(cfg, s)
	}
	switch s {
	case Metrics:
		ttl := cfg.ttlExpr("TimeUnix", cfg.TTL.Metrics, cfg.Tiering.Metrics)
		tmpl := metricsCreateTables(cfg.MetricsTimestampPrecision)
		plan := signalPlan{metricNameCheck: &metricNameCheck{tables: metricUnionTables(cfg)}}
		plan.add("", renderMetricsTable(tmpl.Gauge, cfg, cfg.Tables.MetricsGauge, ttl))
		plan.add("", renderMetricsTable(tmpl.Sum, cfg, cfg.Tables.MetricsSum, ttl))
		plan.add("", renderMetricsTable(tmpl.Histogram, cfg, cfg.Tables.MetricsHistogram, ttl))
		plan.add("", renderMetricsTable(tmpl.ExpHistogram, cfg, cfg.Tables.MetricsExpHistogram, ttl))
		plan.add("", renderMetricsTable(tmpl.Summary, cfg, cfg.Tables.MetricsSummary, ttl))
		// The MetricName check runs right after the CREATEs, before every
		// ALTER below: those ALTERs add the catalog projections, and a
		// projection that reads MetricName blocks the retype.
		plan.checkAt = len(plan.stmts)
		// Each CREATE is immediately followed by the curated registry's
		// idempotent ADD PROJECTION ALTERs on the same table — CREATE precedes
		// ALTER in the slice and applySignal executes sequentially, so an ALTER
		// never races a missing table. The catalog tables
		// (metricCatalogTables) carry the projections.
		for _, table := range metricCatalogTables(cfg) {
			// Only the sum table carries isMonotonicColumn (see its doc
			// comment) — metadataProjection's body widens for it alone.
			hasMonotonic := table == cfg.Tables.MetricsSum
			for _, p := range metricCatalogProjections {
				plan.add(table, renderAddMetricProjection(cfg, table, p, hasMonotonic))
			}
		}
		// The AggregationTemporality skip index applies only to the two
		// tables that carry the column AND that a rate()/increase() range
		// window can route to natively (see
		// internal/promql.rangeVectorCounterTemporalityColumn) — the sum and
		// histogram tables. Gauge never carries AggregationTemporality;
		// exp_histogram carries it but sits outside every temporality-aware
		// native/fan-out routing path today (see #1628's scope note), so
		// indexing it would add write-path cost the read side never spends.
		for _, table := range []string{cfg.Tables.MetricsSum, cfg.Tables.MetricsHistogram} {
			plan.add(table, renderAddTemporalityIndex(cfg, table))
		}
		// The stored-`le` index (le_index.go) goes on every merge()-unioned
		// metrics table. applySignal follows an ADD INDEX that added the
		// index with the MATERIALIZE INDEX that back-fills it.
		for _, table := range leIndexTables(cfg) {
			plan.add(table, renderAddLeIndex(cfg, table))
		}
		// The DELTA-prefix aggregate table + its materialized view (cerberus
		// issue #2389) are entirely opt-in and entirely cerberus-authored — no
		// upstream template backs either statement, unlike every CREATE above.
		// CREATE precedes the MV (which references it in its TO clause) the
		// same way the traces lookup table precedes its own MV.
		if cfg.DeltaPrefixEnabled {
			plan.add("", renderDeltaPrefixTable(cfg))
			plan.add("", renderDeltaPrefixView(cfg))
		}
		// The downsampled long-range tier (cerberus issue #2751) is entirely
		// opt-in and entirely cerberus-authored, the same shape as the
		// DELTA-prefix pair immediately above — CREATE precedes the MV
		// (which references it in its TO clause). The Gauge-sourced MV
		// (cerberus issue #2858) is a SECOND, independent MV into the SAME
		// table, added only when Gauge and Sum are configured as distinct
		// physical tables — see renderDownsampleTierGaugeView's own doc for
		// why an identically-configured pair skips it.
		if cfg.DownsampleTierEnabled {
			plan.add("", renderDownsampleTierTable(cfg))
			plan.add("", renderDownsampleTierView(cfg))
			if cfg.Tables.MetricsGauge != cfg.Tables.MetricsSum {
				plan.add("", renderDownsampleTierGaugeView(cfg))
			}
		}
		// Column statistics (issue #2766) trail every other metrics
		// statement — CREATE, then projections, then the temporality index,
		// then the DELTA-prefix pair — for the same reason the temporality
		// index trails the projections: each ALTER targets a table a
		// preceding statement in this slice already created.
		if cfg.ColumnStatisticsEnabled {
			for _, a := range renderMetricsColumnStatistics(cfg) {
				plan.add(a.table, a.stmt)
			}
		}
		return plan, nil
	case Logs:
		logs, err := renderLogsTable(cfg)
		if err != nil {
			return signalPlan{}, err
		}
		// The curated Body codec ALTER (issue #2768) trails the CREATE the
		// same way every other curated ALTER in this package trails its
		// table's CREATE — see renderLogsCodecs' doc comment.
		stmts := append([]string{logs}, renderLogsCodecs(cfg)...)
		// The curated proj_trace_id projection (issue #2767) trails the CREATE
		// + codec ALTERs the same way every other curated ALTER in this
		// package trails its table's CREATE — see TraceIDProjectionEnabled's
		// doc comment on why the logs table carries it too, not traces alone.
		if cfg.TraceIDProjectionEnabled {
			stmts = append(stmts, renderAddTraceIDProjection(cfg, cfg.Tables.Logs))
		}
		// The additive idx_body_text index (issue #2773) trails every other
		// curated ALTER in this package the same way — see
		// renderAddBodyTextIndex's doc comment for why it targets a
		// separately-named index rather than swapping idx_lower_body in
		// place.
		if cfg.TextIndexEnabled {
			stmts = append(stmts, renderAddBodyTextIndex(cfg))
		}
		if cfg.ColumnStatisticsEnabled {
			stmts = append(stmts, renderLogsColumnStatistics(cfg)...)
		}
		// The curated Body column TTL (issue #2769) trails every other
		// curated ALTER in this package the same way — see ColumnTTL's doc
		// comment. A zero LogsBody duration (the default) renders nothing
		// here, matching every other ColumnTTL/TTL/Tiering zero-means-off
		// field.
		if cfg.ColumnTTL.LogsBody > 0 {
			stmts = append(stmts, renderLogsBodyTTL(cfg))
		}
		// The loki label-cardinality catalog table + its refreshable MV
		// (issue #2770) trail every other logs statement, mirroring the
		// DELTA-prefix pair's CREATE-then-MV order on the metrics
		// signal — the catalog table must exist before the MV's TO clause
		// can reference it.
		if cfg.LokiLabelCatalogEnabled {
			stmts = append(
				stmts,
				renderLokiLabelCatalogTable(cfg),
				renderLokiLabelCatalogView(cfg),
			)
		}
		return signalPlan{stmts: stmts}, nil
	case Traces:
		stmts := []string{
			renderTracesTable(cfg),
			renderTracesCreateTsTable(cfg),
			renderTracesCreateTsView(cfg),
		}
		// The curated Duration codec ALTER (issue #2768) targets the spans
		// table the first statement above just created — see
		// renderTracesCodecs' doc comment.
		stmts = append(stmts, renderTracesCodecs(cfg)...)
		// The curated proj_trace_id projection (issue #2767) targets the
		// spans table too — see TraceIDProjectionEnabled's doc comment.
		if cfg.TraceIDProjectionEnabled {
			stmts = append(stmts, renderAddTraceIDProjection(cfg, cfg.Tables.Traces))
		}
		if cfg.ColumnStatisticsEnabled {
			stmts = append(stmts, renderTracesColumnStatistics(cfg)...)
		}
		// The curated Events.Attributes / Links.Attributes column TTL
		// (issue #2769) trails every other curated ALTER in this package
		// the same way — see ColumnTTL's doc comment. A zero
		// TracesEventsLinks duration (the default) renders nothing here,
		// matching every other ColumnTTL/TTL/Tiering zero-means-off field.
		if cfg.ColumnTTL.TracesEventsLinks > 0 {
			stmts = append(stmts, renderTracesEventsLinksTTL(cfg)...)
		}
		// The Tempo tag catalog table + its refreshable MV (issue #2771)
		// trail every other traces statement, mirroring the loki
		// label-catalog pair's own CREATE-then-MV order on the logs
		// signal — the catalog table must exist before the MV's TO clause
		// can reference it.
		if cfg.TempoTagCatalogEnabled {
			stmts = append(
				stmts,
				renderTempoTagCatalogTable(cfg),
				renderTempoTagCatalogView(cfg),
			)
		}
		// The curated materialized attribute columns (issue #2776) trail
		// every other curated ALTER on the spans table, same ordering
		// convention as the projection / column-statistics / column-TTL
		// ALTERs above. See TraceMaterializedAttributesEnabled's doc
		// comment for why this is a no-op unless the caller ALSO
		// populated at least one of the two key/column maps.
		if cfg.TraceMaterializedAttributesEnabled {
			stmts = append(stmts, renderTraceMaterializedAttrColumns(cfg)...)
		}
		return signalPlan{stmts: stmts}, nil
	default:
		return signalPlan{}, fmt.Errorf("ddl: unknown signal: %d", int(s))
	}
}

// metricsCreateTables returns the metrics CREATE TABLE templates for
// precision, rendered by the collector-contrib fork's sqltemplates
// (MetricsCreateTables): their timestamp columns typed DateTime64(9) and
// sorted by toUnixTimestamp64Nano(TimeUnix) for schema.MetricsTimestampNanos,
// typed DateTime and sorted by toUnixTimestamp(TimeUnix) for
// schema.MetricsTimestampSeconds. Both share the (MetricName, Attributes,
// ServiceName) sorting-key prefix; every other line is the same template.
func metricsCreateTables(precision schema.MetricsTimestampPrecision) sqltemplates.MetricsCreateTableSet {
	return sqltemplates.MetricsCreateTables(precision.SQLTemplatePrecision())
}

// renderMetricsTable formats one of the five metrics table templates. The
// upstream template shape is `(database, table, cluster, engine, ttl)` —
// see metrics_*_table.sql in the fork and internal/metrics/metrics_model.go
// in upstream for the canonical Sprintf call.
func renderMetricsTable(tmpl string, cfg Config, table, ttl string) string {
	return cfg.appendSettings(
		fmt.Sprintf(tmpl, cfg.Database, table, cfg.clusterClause(), cfg.Engine, ttl),
	)
}

const (
	// seriesProjection is the curated aggregating projection over
	// (MetricName, Attributes) carrying max(TimeUnix). It serves every
	// windowless metadata-enumeration shape the catalog tables answer —
	// label_values(<label>), label-names, label_values(__name__), and series
	// cardinality — from a tiny pre-aggregated part instead of full-scanning
	// the metrics fact table (see internal/api/prom/metadata.go). The coarser
	// __name__ enumeration (`GROUP BY MetricName`) is served from this finer
	// (MetricName, Attributes) projection by ClickHouse's max-of-maxes
	// re-aggregation, so it subsumes the narrower per-name projection #1105
	// shipped — one projection covers all four shapes.
	seriesProjection = "proj_series"
	// metadataProjection carries any(MetricDescription)/any(MetricUnit) per
	// MetricName so the windowless /api/v1/metadata listing reads a
	// pre-aggregated part instead of grouping the whole fact table. It also
	// carries max(TimeUnix) so the same windowless HAVING-bounded shape the
	// enumeration emits routes here too.
	metadataProjection = "proj_metric_metadata"
	// The OTel-CH metric-table columns the projections aggregate over; fixed
	// by the upstream exporter schema, not configurable in this package. The
	// histogram tables have no top-level Value column (Value lives only inside
	// the Exemplars Nested block), so the series projection deliberately omits
	// any Value aggregate — none of the routed enumeration shapes read it, and
	// a uniform body keeps one registry entry valid across every catalog table.
	metricNameColumn        = "MetricName"
	metricTimeColumn        = "TimeUnix"
	metricAttributesColumn  = "Attributes"
	metricDescriptionColumn = "MetricDescription"
	metricUnitColumn        = "MetricUnit"
	// aggregationTemporalityColumn is the OTel-CH exporter's fixed
	// AggregationTemporality column on the sum and histogram tables — see
	// renderAddTemporalityIndex.
	aggregationTemporalityColumn = "AggregationTemporality"
	// isMonotonicColumn is the sum table's fixed OTel-CH exporter column
	// distinguishing monotonic Sums (Prom counters) from non-monotonic Sums /
	// UpDownCounters (Prom gauges — see internal/api/prom/metadata.go). It
	// exists ONLY on the sum table, so metadataProjection's body widens for
	// that one table only (see metricCatalogProjections / hasMonotonic).
	isMonotonicColumn = "IsMonotonic"
	// metricResourceAttributesColumn / metricServiceNameColumn /
	// metricValueColumn round out the sum table's identity + value columns
	// the DELTA-prefix table's CREATE + MV reference (renderDeltaPrefixTable
	// / renderDeltaPrefixView) — fixed OTel-CH exporter names, like every
	// other metricXxxColumn constant above.
	metricResourceAttributesColumn = "ResourceAttributes"
	metricServiceNameColumn        = "ServiceName"
	metricValueColumn              = "Value"
)

// metricProjection is one curated aggregating projection the DDL apply path
// installs on each metrics catalog table. body is built fresh per call so each
// rendered ALTER owns its QueryBuilder (no shared mutable state across
// tables). hasMonotonic is true only when rendering against the sum table —
// the only catalog table carrying isMonotonicColumn — so a projection can
// widen its aggregated columns for that one table without breaking on
// gauge/histogram, which have no such column.
type metricProjection struct {
	name string
	body func(hasMonotonic bool) *chsql.QueryBuilder
}

// metricCatalogProjections is the curated registry of aggregating projections
// installed (idempotently, ADD PROJECTION IF NOT EXISTS) on each of the
// gauge/sum/histogram/exponential-histogram catalog tables at boot. Adding a
// projection here adds it to every catalog table; the read-side emitters in
// internal/api/prom and internal/promql decide which shapes route onto which
// projection (ClickHouse picks the projection at plan time). Backfilling existing parts is a separate
// MATERIALIZE PROJECTION runbook (see docs/operations.md), kept out of the hot
// DDL path so boot stays metadata-only.
var metricCatalogProjections = []metricProjection{
	{
		name: seriesProjection,
		body: func(bool) *chsql.QueryBuilder {
			return chsql.NewQuery().
				Select(
					chsql.Col(metricNameColumn),
					chsql.Col(metricAttributesColumn),
					chsql.Call("max", chsql.Col(metricTimeColumn)),
				).
				GroupBy(chsql.Col(metricNameColumn), chsql.Col(metricAttributesColumn))
		},
	},
	{
		name: metadataProjection,
		body: func(hasMonotonic bool) *chsql.QueryBuilder {
			q := chsql.NewQuery().
				Select(
					chsql.Col(metricNameColumn),
					chsql.Call("any", chsql.Col(metricDescriptionColumn)),
					chsql.Call("any", chsql.Col(metricUnitColumn)),
					chsql.Call("max", chsql.Col(metricTimeColumn)),
				)
			if hasMonotonic {
				// any(IsMonotonic) — monotonicity is invariant per metric
				// name in practice (a property of the OTel metric
				// definition, not a per-sample value), the same assumption
				// any(MetricDescription)/any(MetricUnit) already lean on
				// above. Carrying it lets the sum table's counter/gauge
				// split filter via an aggregate HAVING predicate (routes to
				// this projection) instead of a raw WHERE IsMonotonic
				// (which cannot — see internal/api/prom/metadata.go).
				q.Select(chsql.Call("any", chsql.Col(isMonotonicColumn)))
			}
			return q.GroupBy(chsql.Col(metricNameColumn))
		},
	},
}

// metricCatalogTables returns the metrics tables that carry the
// metricCatalogProjections: gauge, sum, classic histogram and exponential
// histogram — every table a PromQL `__name__` selector reads, whose regex
// name resolution groups by MetricName.
func metricCatalogTables(cfg Config) []string {
	return append(metricMergeTables(cfg), cfg.Tables.MetricsExpHistogram)
}

// metricMergeTables returns the metrics tables the read path unions through
// merge() (schema.Metrics.ConfiguredMetricTables): gauge, sum and
// histogram.
func metricMergeTables(cfg Config) []string {
	return []string{cfg.Tables.MetricsGauge, cfg.Tables.MetricsSum, cfg.Tables.MetricsHistogram}
}

// renderAddMetricProjection builds the idempotent ADD PROJECTION ALTER for one
// curated projection on one metrics fact table. ON CLUSTER is threaded so the
// ALTER replicates the same way the CREATE statements do. ADD PROJECTION IF
// NOT EXISTS is metadata-only and idempotent, so the same Apply path covers
// both freshly-created and pre-existing tables.
func renderAddMetricProjection(cfg Config, table string, p metricProjection, hasMonotonic bool) string {
	stmt := chsql.AlterTableAddProjection(cfg.Database, table, p.name, p.body(hasMonotonic))
	if cluster := cfg.tableCluster(); cluster != "" {
		stmt.OnCluster(cluster)
	}
	return stmt.SQL()
}

const (
	// traceIDProjectionName is the ALTER TABLE ADD PROJECTION identifier for
	// the exact-row TraceId lookup projection (cerberus issue #2767) — see
	// TraceIDProjectionEnabled's doc comment.
	traceIDProjectionName = "proj_trace_id"
	// partOffsetColumn is ClickHouse's per-part virtual row-offset column.
	// Selecting it (alongside the sort key) into a projection's body, rather
	// than every column of the base table, is what makes the projection a
	// lightweight secondary index — the merge engine stores only the sort
	// key + this pointer, not a second copy of every row — instead of a full
	// materialized copy of the table under a different sort order. Requires
	// ClickHouse >= 25.5 (upstream PR #78429); see FeatureTraceIDProjection.
	partOffsetColumn = "_part_offset"
)

// traceIDProjectionBody is the ADD PROJECTION body `SELECT TraceId,
// _part_offset ORDER BY TraceId` — no GROUP BY, unlike
// metricCatalogProjections' aggregating projections: this one re-sorts the
// same two columns rather than pre-aggregating them, which is exactly what
// makes it usable as a secondary index (ClickHouse can binary-search the
// projection's own TraceId-ordered part for the seek, then dereference
// _part_offset back into the base part for the matching rows).
func traceIDProjectionBody() *chsql.QueryBuilder {
	return chsql.NewQuery().
		Select(chsql.Col(traceIdColumn), chsql.Col(partOffsetColumn)).
		OrderBy(chsql.Col(traceIdColumn), false)
}

// renderAddTraceIDProjection builds the idempotent ADD PROJECTION ALTER
// installing proj_trace_id on table (otel_traces or otel_logs). ON CLUSTER is
// threaded so the ALTER replicates the same way the CREATE statements do; ADD
// PROJECTION IF NOT EXISTS is metadata-only and idempotent, so the same Apply
// path covers both freshly-created and pre-existing tables — mirroring
// renderAddMetricProjection / renderAddTemporalityIndex. Unlike ADD
// STATISTICS, ADD PROJECTION is supported on ClickHouse Cloud (see
// applySignal's own comment), so this needs no unsupported-server tolerance.
func renderAddTraceIDProjection(cfg Config, table string) string {
	stmt := chsql.AlterTableAddProjection(cfg.Database, table, traceIDProjectionName, traceIDProjectionBody())
	if cluster := cfg.tableCluster(); cluster != "" {
		stmt.OnCluster(cluster)
	}
	return stmt.SQL()
}

const (
	// bodyTextIndexName is the ALTER TABLE ADD INDEX identifier
	// renderAddBodyTextIndex installs on an EXISTING logs table (cerberus
	// issue #2773) — see that function's doc comment for why it is a
	// SEPARATE name from idx_lower_body rather than an in-place type swap.
	bodyTextIndexName = "idx_body_text"
	// bodyTextIndexType is the ClickHouse index type clause: a word-level
	// text index over the tokenizer the upstream template's own
	// HasFullTextSearch=true branch uses for idx_lower_body (sqltemplates'
	// logs_table.sql), so a freshly-created table and an upgraded existing
	// one tokenize identically.
	bodyTextIndexType = "text(tokenizer = 'splitByNonAlpha')"
	// bodyTextIndexGranularity mirrors ClickHouse's OWN implicit default
	// for a `text` index type when no GRANULARITY clause is given —
	// confirmed by omitting the clause against a live ClickHouse 26.6.3.62
	// server and reading back `EXPLAIN indexes=1`, which reports "text
	// GRANULARITY 100000000" — and re-confirmed byte-for-byte identical
	// (same EXPLAIN Description, same pruning) when the clause is stamped
	// explicitly with this value. chsql.AlterTableAddIndex has no
	// omit-GRANULARITY mode (every other index type it renders — minmax,
	// bloom_filter — requires an explicit, meaningful one), so this
	// constant reproduces the upstream template's own implicit choice
	// rather than widening that builder's contract for one index type.
	bodyTextIndexGranularity = 100000000
)

// renderAddBodyTextIndex builds the idempotent ADD INDEX ALTER installing a
// text-type skip index over lower(Body) on an EXISTING logs table (cerberus
// issue #2773, cfg.TextIndexEnabled).
//
// A SEPARATELY-named index (idx_body_text), not an in-place upgrade of
// idx_lower_body: the upstream template's HasFullTextSearch branch reuses
// idx_lower_body's name for BOTH the tokenbf_v1 (false) and text (true)
// index types (sqltemplates' logs_table.sql), which only works because a
// CREATE TABLE ... IF NOT EXISTS never re-runs against a table that already
// exists. An ALTER TABLE ADD INDEX IF NOT EXISTS idx_lower_body against a
// table that already carries idx_lower_body as tokenbf_v1 is a silent
// NO-OP — ClickHouse matches on name, not type — so it could never install
// the text index on an upgraded deployment. Swapping the TYPE of an
// existing index requires DROP INDEX + ADD INDEX, which is destructive
// (existing MATERIALIZE'd granules are discarded, forcing a full backfill).
// Apply probes system.data_skipping_indices before executing this statement:
// an existing text index over lower(Body), under either name, satisfies the
// feature and skips the ALTER; only an existing legacy tokenbf_v1 table gets
// this separately-named additive index. Retiring the now-redundant legacy
// idx_lower_body tokenbf index on
// an upgraded table is DropLegacyBodyTokenBFIndexSQL below, run deliberately
// by an operator through the `cerberus schema retire-idx-lower-body` verb
// (cmd/cerberus/cmd_schema.go) rather than here — dropping an index an
// operator's running queries may still be planning against is a real
// production-cluster risk this render-time DDL apply should not take
// unilaterally.
//
// Adding a skip index is metadata-only for NEW parts; EXISTING parts need
// the one-time `ALTER TABLE ... MATERIALIZE INDEX idx_body_text` backfill
// to benefit retroactively — see docs/operations.md, mirroring
// renderAddTemporalityIndex's own backfill note.
func renderAddBodyTextIndex(cfg Config) string {
	expr := chsql.Call("lower", chsql.Col(bodyColumn))
	stmt := chsql.AlterTableAddIndex(cfg.Database, cfg.Tables.Logs, bodyTextIndexName, expr, bodyTextIndexType, bodyTextIndexGranularity)
	if cluster := cfg.tableCluster(); cluster != "" {
		stmt.OnCluster(cluster)
	}
	return stmt.SQL()
}

// legacyBodyTokenBFIndexName is the upstream OTel-CH exporter template's own
// name (sqltemplates' logs_table.sql) for the pre-#2773 tokenbf_v1(32768, 3,
// 0) skip index over lower(Body) — the SAME name idx_body_text's own doc
// comment above describes the text-index branch as reusing on a FRESH
// table (HasFullTextSearch's mutually-exclusive CREATE-time swap), but the
// name an EXISTING, already-upgraded table's index still carries alongside
// the separately-named idx_body_text. DropLegacyBodyTokenBFIndexSQL below is
// the only caller.
const legacyBodyTokenBFIndexName = "idx_lower_body" //nolint:gosec // G101: an index NAME (tokenbf_v1 skip index), not a credential.

// DropLegacyBodyTokenBFIndexSQL renders the ALTER TABLE DROP INDEX statement
// retiring the legacy idx_lower_body tokenbf_v1 skip index on an EXISTING
// logs table that has already been upgraded to carry idx_body_text
// (cerberus issue #2773) — cerberus issue #2839's retirement follow-up.
//
// Live-measured against ClickHouse 26.6 (2,002,000-row logs-shaped table,
// idx_lower_body tokenbf_v1(32768, 3, 0) GRANULARITY 8 vs idx_body_text
// text(tokenizer = 'splitByNonAlpha'), a `lower(Body) LIKE '%peer%'`
// query — the EXACT conjunct shape internal/chsql's exprLineContent emits
// for chopt text_index_line_filter, cerberus issue #2773): idx_lower_body
// ALONE prunes ZERO parts/granules for this predicate shape — `EXPLAIN
// indexes=1` reports the identical Parts 24/24, Granules 255/255 a table
// with NO index at all reports, and read_rows is identical too (2,002,000
// rows, a full scan, for both) — while idx_body_text ALONE (or the two
// together, which perform identically to idx_body_text alone) prunes to
// Parts 1/24, Granules 1/255, reading only 8,192 rows. A sanity check
// against the SAME tokenbf_v1 index confirms it is not simply
// misconfigured: `hasToken(lower(Body), 'peer')` and `lower(Body) = 'peer'`
// both DO prune via idx_lower_body (Parts 5/24, Granules 35/255) — tokenbf_v1
// works exactly as documented for token-equality-shaped predicates, it is
// specifically the LIKE '%needle%' substring shape cerberus's line-filter
// prefilter emits that it cannot answer. idx_lower_body is confirmed dead
// weight on any deployment that has already upgraded to idx_body_text: it
// costs real write-path bloom-filter-maintenance overhead on every
// insert/merge for zero read-path benefit on the one predicate shape it
// was built to accelerate.
//
// Deliberately NOT wired into Apply / RenderAll / applySignal — the same
// "an operator runs this once, deliberately" posture
// `cerberus schema delta-prefix-backfill` / `downsample-tier-rebuild` follow
// (see cmd/cerberus/cmd_schema.go's `retire-idx-lower-body` verb, the only
// caller): dropping an index a running deployment's queries might still be
// planning against is a real production-cluster decision no render-time
// boot-time DDL apply should make unilaterally, and this measurement's own
// verdict — idx_lower_body helps nothing on THIS predicate shape — says
// nothing about whether an operator's OWN queries lean on it some other
// way this package cannot see. Run this only once idx_body_text has been
// live and MATERIALIZE'd for a confidence period — see docs/operations.md's
// runbook step.
func DropLegacyBodyTokenBFIndexSQL(cfg Config) string {
	cfg = cfg.withDefaults()
	stmt := chsql.AlterTableDropIndex(cfg.Database, cfg.Tables.Logs, legacyBodyTokenBFIndexName)
	if cluster := cfg.tableCluster(); cluster != "" {
		stmt.OnCluster(cluster)
	}
	return stmt.SQL()
}

const (
	// temporalityIndexName is the ALTER TABLE ADD INDEX identifier for the
	// AggregationTemporality skip index — see renderAddTemporalityIndex.
	temporalityIndexName = "idx_agg_temporality"
	// temporalityIndexGranularity is the number of index-granule marks per
	// skip-index block: GRANULARITY 1 gives the finest possible skip
	// resolution (one mark per table index_granularity, 8192 rows by
	// default), maximising the odds that a granule ClickHouse can prove is
	// single-temporality gets skipped. A coarser granularity would only
	// widen each mark's [min,max] range across more granules, making a
	// skip less likely without saving anything else — minmax marks cost
	// bytes, not read time, so there is no tradeoff pushing the other way.
	temporalityIndexGranularity = 1
)

// renderAddTemporalityIndex builds the idempotent ADD INDEX ALTER installing
// a minmax skip index on the AggregationTemporality column of one metrics
// fact table.
//
// Issue #2458: NativeRateLowerer.LowerRate splits a temporality-bearing
// rate()/increase() range window into a CUMULATIVE arm (the native
// timeSeriesRateToGrid aggregate, fed only non-DELTA rows) and a DELTA arm
// (the fan-out emitter, fed only DELTA rows) — chplan.UnionAll{
// RangeWindowGridNative, RangeWindow}, the exact shape #2114/#2117/#2120's
// solver routing was built to slice and re-anchor. Both arms scan the SAME
// base table with the SAME MetricName/Attributes predicate, differing only
// in a trailing AggregationTemporality conjunct — a column absent from the
// table's ORDER BY, so ClickHouse cannot use the primary key to skip
// granules on it and reads every matching row from BOTH arms (a confirmed,
// reproducible 2.00x read_rows ratio on real production-shaped data). This
// is what a minmax skip index fixes: real OTel deployments set
// AggregationTemporality once per exporter configuration, so a given
// series' samples land in temporality-homogeneous runs almost always
// (confirmed empirically against ClickHouse 25.8 — an all-CUMULATIVE
// table's `AggregationTemporality = <DELTA>` scan skips every one of its
// granules once this index exists). The plan-level split's EXISTENCE is
// deliberately left unchanged (see the issue's own scope note): only the
// redundant physical read shrinks, addressed entirely at the schema layer
// with no chplan/chsql/promql change and hence no risk to the solver
// routing tests that depend on the split's shape.
//
// Adding a skip index is metadata-only for NEW parts — unlike ADD
// PROJECTION it does not store a second physical copy of the table — but
// EXISTING parts need a one-time `ALTER TABLE ... MATERIALIZE INDEX
// idx_agg_temporality` backfill to benefit retroactively; see
// docs/operations.md. ON CLUSTER is threaded so the ALTER replicates the
// same way the CREATE statements do. ADD INDEX IF NOT EXISTS is idempotent,
// so the same Apply path covers both freshly-created and pre-existing
// tables.
func renderAddTemporalityIndex(cfg Config, table string) string {
	stmt := chsql.AlterTableAddIndex(cfg.Database, table, temporalityIndexName,
		chsql.Col(aggregationTemporalityColumn), "minmax", temporalityIndexGranularity)
	if cluster := cfg.tableCluster(); cluster != "" {
		stmt.OnCluster(cluster)
	}
	return stmt.SQL()
}

// cerberusOwnedViewSuffix is appended to a cerberus-owned target table's
// name to name its materialized view — matches the upstream traces lookup
// table's own `<table>_mv` convention (renderTracesCreateTsView), even
// though these MVs are entirely cerberus-authored. Used by the DELTA-prefix
// aggregate view; the loki label-catalog view uses the equivalent
// schema.LabelCatalogViewSuffix instead of this package-local constant
// because, unlike the DELTA-prefix view's name, its exact name is also
// needed OUTSIDE this package (internal/api/info, to query
// system.view_refreshes) — see that constant's own doc comment.
const cerberusOwnedViewSuffix = "_mv"

// renderDeltaPrefixTable renders the CREATE TABLE for the DELTA-temporality
// prefix-reconstruction aggregate table (cerberus issue #2389, plan §4.1,
// ORDER BY revised per the plan's follow-up "Cost 2" measurement: BucketStart
// moves to position 2, immediately after MetricName, so a query bounded to
// one metric + a date range prunes on the primary key instead of scanning
// every bucket of every series for that metric — measured 34% of the table
// read with this order vs 71% with BucketStart last).
//
// SimpleAggregateFunction(sum, Float64) on AggregatingMergeTree is what
// makes a plain `sum(PartialSum)` read correct regardless of how much
// background merging has happened — no FINAL, no staleness window (unlike
// ReplacingMergeTree, which would need one). The engine is ALWAYS
// AggregatingMergeTree / ReplicatedAggregatingMergeTree — never cfg.Engine's
// operator override, which targets the five upstream MergeTree-family
// tables. A SimpleAggregateFunction column requires the Aggregating family
// specifically: swapping engine families here is this table's own
// correctness requirement, not a deployment preference cfg.Engine can
// override.
func renderDeltaPrefixTable(cfg Config) string {
	lcString := chsql.TypeLowCardinality(chsql.TypeRaw("String"))
	mapType := chsql.Call("Map", lcString, chsql.TypeRaw("String"))
	engine := chsql.EngineAggregatingMergeTree()
	if cfg.DatabaseEngine.Replicated {
		engine = chsql.EngineReplicatedAggregatingMergeTree()
	}
	return chsql.CreateTable(cfg.Tables.MetricsDeltaPrefix).
		Database(cfg.Database).
		IfNotExists().
		Columns(
			chsql.ColumnDef{Name: metricNameColumn, Type: lcString},
			chsql.ColumnDef{Name: metricAttributesColumn, Type: mapType},
			chsql.ColumnDef{Name: metricResourceAttributesColumn, Type: mapType},
			chsql.ColumnDef{Name: metricServiceNameColumn, Type: lcString},
			chsql.ColumnDef{Name: cfg.DeltaPrefixBucketColumn, Type: chsql.Call("DateTime64", chsql.InlineLit(int64(9)))},
			chsql.ColumnDef{
				Name: cfg.DeltaPrefixSumColumn,
				Type: chsql.Call("SimpleAggregateFunction", chsql.BareIdent("sum"), chsql.TypeRaw("Float64")),
			},
		).
		Engine(engine).
		OrderBy(metricNameColumn, cfg.DeltaPrefixBucketColumn, metricAttributesColumn, metricResourceAttributesColumn, metricServiceNameColumn).
		TTL(chsql.TableTTLTiered(cfg.DeltaPrefixBucketColumn, cfg.TTL.Metrics, cfg.Tiering.Metrics, cfg.Tiering.Volume)).
		SQL()
}

// renderDeltaPrefixView renders the CREATE MATERIALIZED VIEW feeding
// renderDeltaPrefixTable from the sum table (plan §4.1): every
// DELTA-temporality row, bucketed to its calendar day. It captures only
// rows inserted from the moment this statement runs onward — ClickHouse
// does NOT retroactively process existing rows — so pre-existing history
// needs the separate `cerberus schema delta-prefix-backfill` one-time
// pass (see docs/operations.md and internal/deltaprefix).
func renderDeltaPrefixView(cfg Config) string {
	bucket := chsql.Call("toStartOfDay", chsql.Col(metricTimeColumn))
	body := chsql.NewQuery().
		Select(
			chsql.Col(metricNameColumn),
			chsql.Col(metricAttributesColumn),
			chsql.Col(metricResourceAttributesColumn),
			chsql.Col(metricServiceNameColumn),
			chsql.As(bucket, cfg.DeltaPrefixBucketColumn),
			chsql.As(chsql.Call("sum", chsql.Col(metricValueColumn)), cfg.DeltaPrefixSumColumn),
		).
		From(chsql.Qual(cfg.Database, cfg.Tables.MetricsSum)).
		Where(chsql.Eq(chsql.Col(aggregationTemporalityColumn), chsql.InlineLit(schema.AggregationTemporalityDelta))).
		GroupBy(
			chsql.Col(metricNameColumn),
			chsql.Col(metricAttributesColumn),
			chsql.Col(metricResourceAttributesColumn),
			chsql.Col(metricServiceNameColumn),
			bucket,
		)
	stmt := chsql.CreateMaterializedView(cfg.Tables.MetricsDeltaPrefix+cerberusOwnedViewSuffix).
		Database(cfg.Database).
		IfNotExists().
		To(cfg.Database, cfg.Tables.MetricsDeltaPrefix).
		As(body)
	if cluster := cfg.tableCluster(); cluster != "" {
		stmt.OnCluster(cluster)
	}
	return stmt.SQL()
}

// --- Downsampled long-range tier (cerberus issue #2751) ---

// renderDownsampleTierTable renders the CREATE TABLE for the downsampled
// long-range tier (cerberus issue #2751): one row per (series, bucket),
// carrying an AggregateFunction(timeSeriesLastTwoSamples, ...) state folding
// every raw sample in that bucket down to its two most recent (timestamp,
// value) pairs. AggregatingMergeTree (not SimpleAggregateFunction, unlike
// renderDeltaPrefixTable's PartialSum column) because timeSeriesLastTwoSamples'
// combinator is a genuine two-state merge (re-selecting the top-2 by
// timestamp across states), not an idempotent max/sum — see
// renderLokiLabelCatalogTable's uniqState column for the same distinction.
//
// ORDER BY puts BucketEnd second, immediately after MetricName, for the SAME
// primary-key-pruning reason renderDeltaPrefixTable's own ORDER BY does (a
// query bounded to one metric + a bucket range prunes on the primary key
// instead of scanning every bucket of every series for that metric).
//
// The engine is ALWAYS AggregatingMergeTree / ReplicatedAggregatingMergeTree
// — never cfg.Engine's operator override — mirroring
// renderDeltaPrefixTable's own reasoning: an AggregateFunction column
// requires the Aggregating family specifically, a correctness requirement
// of this table, not a deployment preference.
func renderDownsampleTierTable(cfg Config) string {
	lcString := chsql.TypeLowCardinality(chsql.TypeRaw("String"))
	mapType := chsql.Call("Map", lcString, chsql.TypeRaw("String"))
	dt64ns := chsql.Call("DateTime64", chsql.InlineLit(int64(9)))
	engine := chsql.EngineAggregatingMergeTree()
	if cfg.DatabaseEngine.Replicated {
		engine = chsql.EngineReplicatedAggregatingMergeTree()
	}
	return chsql.CreateTable(schema.DownsampleTierTable).
		Database(cfg.Database).
		IfNotExists().
		Columns(
			chsql.ColumnDef{Name: metricNameColumn, Type: lcString},
			chsql.ColumnDef{Name: metricAttributesColumn, Type: mapType},
			chsql.ColumnDef{Name: metricResourceAttributesColumn, Type: mapType},
			chsql.ColumnDef{Name: metricServiceNameColumn, Type: lcString},
			chsql.ColumnDef{Name: schema.DownsampleTierBucketColumn, Type: dt64ns},
			chsql.ColumnDef{
				Name: schema.DownsampleTierSamplesColumn,
				Type: chsql.Call("AggregateFunction", chsql.BareIdent("timeSeriesLastTwoSamples"), dt64ns, chsql.TypeRaw("Float64")),
			},
			// SimpleAggregateFunction(any, Int32), not a plain Int32:
			// AggregatingMergeTree can hold multiple unmerged parts for the
			// same (series, bucket) key until a background merge runs (see
			// internal/chsql's emitRangeWindowDownsampleTier), and a plain
			// column has no merge semantics at all — a background MERGE
			// would otherwise pick an ARBITRARY row's value for a
			// non-aggregate column instead of the single well-defined
			// any() an OTel series' one-temporality-for-its-lifetime
			// invariant makes exact.
			chsql.ColumnDef{
				Name: schema.DownsampleTierTemporalityColumn,
				Type: chsql.Call("SimpleAggregateFunction", chsql.BareIdent("any"), chsql.TypeRaw("Int32")),
			},
		).
		Engine(engine).
		OrderBy(metricNameColumn, schema.DownsampleTierBucketColumn, metricAttributesColumn, metricResourceAttributesColumn, metricServiceNameColumn).
		TTL(chsql.TableTTLTiered(schema.DownsampleTierBucketColumn, cfg.TTL.Metrics, cfg.Tiering.Metrics, cfg.Tiering.Volume)).
		SQL()
}

// downsampleTierSumViewName / downsampleTierGaugeViewName name the tier's
// two cerberus-owned materialized views (renderDownsampleTierView /
// renderDownsampleTierGaugeView).
const (
	downsampleTierSumViewName   = schema.DownsampleTierTable + cerberusOwnedViewSuffix
	downsampleTierGaugeViewName = schema.DownsampleTierTable + "_gauge" + cerberusOwnedViewSuffix
)

// DownsampleTierReprovisionSQL renders the statements that replace the
// downsample tier's materialized views with their current definitions:
// `DROP VIEW IF EXISTS` for both tier views, then the CREATE for each view
// RenderAll provisions with the tier enabled (the Gauge-sourced view only
// when the Gauge and Sum tables are distinct). A view's CREATE is
// `IF NOT EXISTS`, so a deployed view keeps its original body until it is
// dropped; `cerberus schema downsample-tier-rebuild` runs these statements
// ahead of its TRUNCATE + full re-populate. Dropping a `TO`-target view
// leaves the tier table itself untouched. The statements need the
// allow_experimental_time_series_aggregate_functions setting on the
// executing session, as every tier statement does.
func DownsampleTierReprovisionSQL(cfg Config) ([]string, error) {
	cfg = cfg.withDefaults()
	cfg.DownsampleTierEnabled = true
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	cluster := cfg.tableCluster()
	stmts := []string{
		chsql.DropView(cfg.Database, downsampleTierSumViewName).OnCluster(cluster).SQL(),
		chsql.DropView(cfg.Database, downsampleTierGaugeViewName).OnCluster(cluster).SQL(),
		renderDownsampleTierView(cfg),
	}
	if cfg.Tables.MetricsGauge != cfg.Tables.MetricsSum {
		stmts = append(stmts, renderDownsampleTierGaugeView(cfg))
	}
	return stmts, nil
}

// withDownsampleTierRecordedValueFilter applies the stale-marker exclusion
// to a tier view body when cfg names the Flags column to read.
func withDownsampleTierRecordedValueFilter(body *chsql.QueryBuilder, cfg Config) *chsql.QueryBuilder {
	if cfg.DownsampleTierFlagsColumn == "" {
		return body
	}
	return body.Where(chsql.DownsampleTierRecordedValue(cfg.DownsampleTierFlagsColumn))
}

// renderDownsampleTierView renders the CREATE MATERIALIZED VIEW feeding
// renderDownsampleTierTable from the Sum table (cerberus issue #2751): every
// recorded raw sample (chsql.DownsampleTierRecordedValue), bucketed to its
// chsql.DownsampleTierBucketEnd boundary, folded through
// timeSeriesLastTwoSamplesState. Scoped to the Sum table alone —
// counters, feeding irate()/idelta()/last_over_time() — with
// renderDownsampleTierGaugeView below as its Gauge-sourced sibling (cerberus
// issue #2858), feeding the SAME target table for last_over_time() only (a
// gauge has no counter-reset semantics for irate()/idelta() — see
// internal/promql/lower.go's attachDownsampleTierArm).
//
// any(AggregationTemporality) also rides along, feeding
// schema.DownsampleTierTemporalityColumn — exact per bucket because a
// single OTel series carries ONE temporality for its lifetime (see that
// constant's own doc). Unlike renderDeltaPrefixView this carries NO
// AggregationTemporality WHERE filter: the tier folds every sample
// regardless of temporality, and irate()'s read branches on the carried
// column at query time instead (chsql.CounterOrDeltaPairDelta) — see
// chopt.FeatureDownsampleTier's own doc.
//
// Like every materialized view, this captures only rows inserted from the
// moment it is created onward; pre-existing history needs the separate
// `cerberus schema downsample-tier-backfill` one-time pass (see
// internal/downsampletier and docs/operations.md).
func renderDownsampleTierView(cfg Config) string {
	bucketEnd := chsql.DownsampleTierBucketEnd(metricTimeColumn)
	body := chsql.NewQuery().
		Select(
			chsql.Col(metricNameColumn),
			chsql.Col(metricAttributesColumn),
			chsql.Col(metricResourceAttributesColumn),
			chsql.Col(metricServiceNameColumn),
			chsql.As(bucketEnd, schema.DownsampleTierBucketColumn),
			chsql.As(chsql.Call("timeSeriesLastTwoSamplesState", chsql.DownsampleTierSampleTime(metricTimeColumn), chsql.Col(metricValueColumn)), schema.DownsampleTierSamplesColumn),
			chsql.As(chsql.Call("any", chsql.Col(aggregationTemporalityColumn)), schema.DownsampleTierTemporalityColumn),
		).
		From(chsql.Qual(cfg.Database, cfg.Tables.MetricsSum)).
		GroupBy(
			chsql.Col(metricNameColumn),
			chsql.Col(metricAttributesColumn),
			chsql.Col(metricResourceAttributesColumn),
			chsql.Col(metricServiceNameColumn),
			bucketEnd,
		)
	body = withDownsampleTierRecordedValueFilter(body, cfg)
	stmt := chsql.CreateMaterializedView(downsampleTierSumViewName).
		Database(cfg.Database).
		IfNotExists().
		To(cfg.Database, schema.DownsampleTierTable).
		As(body)
	if cluster := cfg.tableCluster(); cluster != "" {
		stmt.OnCluster(cluster)
	}
	return stmt.SQL()
}

// renderDownsampleTierGaugeView renders the CREATE MATERIALIZED VIEW feeding
// renderDownsampleTierTable from the Gauge table (cerberus issue #2858):
// renderDownsampleTierView's sibling, folding every recorded raw Gauge sample
// through the SAME timeSeriesLastTwoSamplesState bucketing into the SAME physical
// tier table via a SECOND, independent MV — the same "two MVs, one
// AggregatingMergeTree target" shape renderDeltaPrefixView's own doc
// establishes as this codebase's precedent, not a new pattern.
//
// A Gauge series carries no AggregationTemporality column at all — the
// column does not exist on the Gauge table's schema, unlike a merely-empty
// value in a column that does exist. In place of `any(AggregationTemporality)`
// this projects the fixed schema.DownsampleTierGaugeTemporalitySentinel
// literal — see that constant's own doc for why a sentinel outside the
// OTLP-enum range, rather than a second physical tier table, is the correct
// choice here: the read side (internal/chsql's emitRangeWindowDownsampleTier)
// already scans schema.DownsampleTierTable by MetricName + label matchers
// alone, with no notion of "which MV wrote this row" anywhere in its own
// query shape — adding a second physical table would mean TEACHING the read
// side that distinction for the first time, whereas the sentinel keeps it
// exactly as agnostic as it already is for the Sum-only v1 shipped by
// #2751.
//
// Skipped by RenderAll when cfg.Tables.MetricsGauge equals cfg.Tables.MetricsSum
// (a deployment schema is allowed to point both at the same physical table —
// see schema.Metrics.TablesForUnknownName's own doc): in that configuration
// renderDownsampleTierView's Sum-sourced MV above already fires on every row
// this one would otherwise re-read from the identical table, and adding a
// second MV over the same source would double-fold every sample into the
// tier table AND make the merged Temporality column's any() pick
// nondeterministically between a real reading and the sentinel for what is
// actually the same underlying row.
func renderDownsampleTierGaugeView(cfg Config) string {
	bucketEnd := chsql.DownsampleTierBucketEnd(metricTimeColumn)
	body := chsql.NewQuery().
		Select(
			chsql.Col(metricNameColumn),
			chsql.Col(metricAttributesColumn),
			chsql.Col(metricResourceAttributesColumn),
			chsql.Col(metricServiceNameColumn),
			chsql.As(bucketEnd, schema.DownsampleTierBucketColumn),
			chsql.As(chsql.Call("timeSeriesLastTwoSamplesState", chsql.DownsampleTierSampleTime(metricTimeColumn), chsql.Col(metricValueColumn)), schema.DownsampleTierSamplesColumn),
			chsql.As(chsql.InlineLit(schema.DownsampleTierGaugeTemporalitySentinel), schema.DownsampleTierTemporalityColumn),
		).
		From(chsql.Qual(cfg.Database, cfg.Tables.MetricsGauge)).
		GroupBy(
			chsql.Col(metricNameColumn),
			chsql.Col(metricAttributesColumn),
			chsql.Col(metricResourceAttributesColumn),
			chsql.Col(metricServiceNameColumn),
			bucketEnd,
		)
	body = withDownsampleTierRecordedValueFilter(body, cfg)
	stmt := chsql.CreateMaterializedView(downsampleTierGaugeViewName).
		Database(cfg.Database).
		IfNotExists().
		To(cfg.Database, schema.DownsampleTierTable).
		As(body)
	if cluster := cfg.tableCluster(); cluster != "" {
		stmt.OnCluster(cluster)
	}
	return stmt.SQL()
}

// --- Loki label-cardinality catalog (cerberus issue #2770) ---
//
// The catalog table's own two column names (schema.LabelCatalogKeyColumn /
// schema.LabelCatalogCardinalityStateColumn) live in internal/schema, NOT
// here — see that package's doc comment for why: both this package (which
// creates the table) and internal/api/loki (which queries it) need the
// SAME literal, and schema is the one leaf package both already import.
//
// labelValueColumn names the second column the catalog view's ARRAY JOIN
// explodes ResourceAttributes into (see renderLokiLabelCatalogView) — it
// exists only inside this view's own body, so unlike the two schema.*
// columns above it has no read-side consumer and stays local.
//
// logsTimestampColumnName is the logs table's fixed OTel-CH exporter
// timestamp column — the same literal renderLogsTable's own ttlExpr calls
// pass inline; named here (rather than repeated inline) because this
// package's magic-constant convention (invariant 13) applies to a column
// name referenced from typed chsql builder code the same way it applies to
// a numeric literal.
const (
	labelValueColumn        = "LabelValue"
	logsTimestampColumnName = "Timestamp"

	// lokiLabelCatalogRefreshMinutes is the REFRESH EVERY interval for the
	// catalog view — cerberus issue #2770's proposed cadence: frequent
	// enough that a freshly-appearing label surfaces within one Grafana
	// logs-explorer session, infrequent enough that the refresh's own scan
	// cost (bounded by lokiLabelCatalogWindow below) stays a small fraction
	// of a 5-minute period even against a busy logs table.
	lokiLabelCatalogRefreshMinutes = 5

	// lokiLabelCatalogWindowHours bounds the catalog's aggregation window
	// to the most recent N hours (cerberus issue #2770's "keep the refresh
	// itself cheap" requirement) — a full-table scan on every refresh would
	// make the cadence above unaffordable on a retention-sized logs table.
	// 24h mirrors the issue's own proposed window: long enough that a
	// label used anywhere in a typical day's traffic pattern is caught,
	// short enough that the per-refresh scan is bounded by roughly one
	// day's ingest rather than the table's full retention.
	lokiLabelCatalogWindowHours = 24
)

// renderLokiLabelCatalogTable renders the CREATE TABLE for the
// label-cardinality catalog: one row per label key, carrying a uniqState
// sketch of the distinct values observed for that key in the catalog
// view's aggregation window. AggregatingMergeTree (not
// SimpleAggregateFunction, unlike the DELTA-prefix table's PartialSum
// column) because uniq's combinator is a genuine two-state merge, not an
// idempotent max/sum — see chsql's AggregateFunction usage here versus
// SimpleAggregateFunction in renderDeltaPrefixTable. ORDER BY LabelKey
// alone: the refreshable view's own atomic swap (not incremental
// MergeTree merges) is what keeps this table's content current, so the
// sort key only needs to make a per-key uniqMerge query
// (internal/api/loki's catalog read path) efficient, not express any
// retention/uniqueness contract.
func renderLokiLabelCatalogTable(cfg Config) string {
	engine := chsql.EngineAggregatingMergeTree()
	if cfg.DatabaseEngine.Replicated {
		engine = chsql.EngineReplicatedAggregatingMergeTree()
	}
	return chsql.CreateTable(schema.LabelCatalogTable).
		Database(cfg.Database).
		IfNotExists().
		Columns(
			chsql.ColumnDef{Name: schema.LabelCatalogKeyColumn, Type: chsql.TypeRaw("String")},
			chsql.ColumnDef{
				Name: schema.LabelCatalogCardinalityStateColumn,
				Type: chsql.Call("AggregateFunction", chsql.BareIdent("uniq"), chsql.TypeRaw("String")),
			},
		).
		Engine(engine).
		OrderBy(schema.LabelCatalogKeyColumn).
		SQL()
}

// renderLokiLabelCatalogView renders the REFRESH-scheduled CREATE
// MATERIALIZED VIEW feeding renderLokiLabelCatalogTable from the logs
// table: for every (key, value) pair in each row's ResourceAttributes map
// (mirroring buildDetectedLabelsSQL's own label-set shape — see
// internal/api/loki/detected_labels.go), a per-key uniqState of the
// observed values, over the trailing lokiLabelCatalogWindowHours. Empty
// values are excluded — an unset attribute reads as "" off the Map, the
// same convention summariseDetectedLabels applies Go-side on the fallback
// path — so this catalog and that path agree on what counts as "the label
// carries a value" even though their AGGREGATE numbers otherwise diverge
// by design (see FeatureLokiCatalogMV's doc comment).
//
// Unlike renderDeltaPrefixView this uses RefreshEveryMinutes rather than
// the on-insert trigger: the window bound (`now() - INTERVAL <N> HOUR`)
// must be re-evaluated at EACH refresh to stay "the trailing N hours", not
// frozen at the row's insert time the way an on-insert MV would freeze it.
func renderLokiLabelCatalogView(cfg Config) string {
	windowStart := chsql.Sub(chsql.Call("now"), chsql.Call("toIntervalHour", chsql.InlineLit(int64(lokiLabelCatalogWindowHours))))
	body := chsql.NewQuery().
		Select(
			chsql.Col(schema.LabelCatalogKeyColumn),
			chsql.As(chsql.Call("uniqState", chsql.Col(labelValueColumn)), schema.LabelCatalogCardinalityStateColumn),
		).
		From(chsql.Qual(cfg.Database, cfg.Tables.Logs)).
		ArrayJoin(
			chsql.As(chsql.Call("mapKeys", chsql.Col(metricResourceAttributesColumn)), schema.LabelCatalogKeyColumn),
			chsql.As(chsql.Call("mapValues", chsql.Col(metricResourceAttributesColumn)), labelValueColumn),
		).
		Where(chsql.Gte(chsql.Col(logsTimestampColumnName), windowStart)).
		Where(chsql.Neq(chsql.Col(labelValueColumn), chsql.InlineLit(""))).
		GroupBy(chsql.Col(schema.LabelCatalogKeyColumn))
	stmt := chsql.CreateMaterializedView(schema.LabelCatalogTable+schema.LabelCatalogViewSuffix).
		Database(cfg.Database).
		IfNotExists().
		RefreshEveryMinutes(lokiLabelCatalogRefreshMinutes).
		To(cfg.Database, schema.LabelCatalogTable).
		As(body)
	if cluster := cfg.tableCluster(); cluster != "" {
		stmt.OnCluster(cluster)
	}
	return stmt.SQL()
}

// --- Tempo tag catalog (cerberus issue #2771) ---
//
// The Tempo sibling of the Loki label-cardinality catalog above: a
// refreshable MV maintaining, per (Scope, TagKey), a topK sketch of the
// most frequent values observed for that key in the aggregation window.
// The table's four columns live in internal/schema (TagCatalogTable and
// friends), not here — see that package's doc comment for why, mirroring
// LabelCatalogTable's own rationale.
//
// SCOPE COVERAGE: as of cerberus issue #2850, all FOUR dynamic attribute
// scopes feed the catalog — the two flat-Map scopes, resource
// (ResourceAttributes) and span (SpanAttributes), plus the two Nested
// Array(Map(String, String)) scopes, event (Events.Attributes) and link
// (Links.Attributes). Issue #2771 originally excluded event/link,
// reasoning that the extra arrayFlatten(arrayMap(...)) fan-out the
// Array(Map) shape needs (see nestedMapKeysFlatFrag /
// nestedMapValuesFlatFrag in internal/api/tempo/search_tags.go for the
// live-path shape the catalog arm below mirrors) was not "cheap" the way
// #2771 asked the catalog to stay. #2850 measured it instead of guessing:
// on a real ClickHouse (25.9, via testcontainers — not chDB) seeded with
// 2,000,000 synthetic otel_traces rows in the trailing 1h window (the
// SAME corpus and methodology as TestTempoTagCatalog_MeasuredCost, see
// that test's doc comment) and a documented-representative event/link
// population (10% of spans carry >=1 exception-shaped event, 3% carry a
// messaging link — see TestTempoTagCatalog_EventsLinks_MeasuredCost /
// eventsPerSpan / linksPerSpan for the exact assumptions and their
// justification), adding the event+link arms cost only ~1.08x the
// existing resource+span refresh's wall-clock time (923ms vs 857ms),
// despite reading ~2x the rows — because both Nested columns are EMPTY
// for the large majority of rows, so the extra arms decode far fewer
// bytes (66MB + 36MB) than the flat-Map arms do (799MB) even though CH's
// read_rows accounting counts a full base-table scan for each arm. A
// stress-corpus sibling test
// (TestTempoTagCatalog_EventsLinks_StressCorpusMeasuredCost, added for
// cerberus issue #3018 so this claim is CI-pinned rather than prose) reruns
// the SAME comparison against an unrealistically dense corpus (every span
// carries 1-3 events AND 1-2 links, vs the 10%/3% realistic population
// above) on the same 2,000,000-row corpus: 7,825,000 rows / 1.5GB / 3.03s
// widened vs 3,912,500 rows / 782MB / 1.63s baseline (~1.9x). That test
// deliberately does NOT pin the exact ratio or absolute figure — repeat
// local runs of the identical query against the identical corpus size
// measured anywhere from ~1.8s to ~3.3s widened, confirming wall-clock is
// CI-runner-noisy rather than reproducible (the same reasoning
// TestTempoTagCatalog_MeasuredCost's doc comment gives for logging instead
// of asserting a ratio) — it instead asserts a generous absolute ceiling
// (tempoTagCatalogStressWallClockCeilingFraction of the refresh period,
// currently 30s), a regression backstop rather than a tight
// reproducibility claim. Either way it stays a small fraction of the
// 5-minute refresh period (tempoTagCatalogRefreshMinutes). That clears the
// same bar
// #2771's own doc comments use ("the refresh's own scan cost stays a
// small fraction of the period even against a busy traces table" — see
// tempoTagCatalogRefreshMinutes below) by a wide margin, so the "not
// cheap enough" reasoning that excluded event/link no longer holds and
// the honest scope-down from #2771 is superseded here rather than kept
// out of inertia.
//
// Instrumentation-scope attributes (ScopeAttributes) remain excluded,
// for the reason #2771 already gave and #2850 leaves unchanged: the
// upstream traces_table.sql template carries no such column at all
// (schema.Traces.ScopeAttributesColumn defaults to "" — see that field's
// doc comment), so a stock deployment has nothing to catalog there; a
// custom schema that populates it stays on the live path, consistent
// with how attributeTagScopes() already treats an empty
// ScopeAttributesColumn as "no bucket". Because that is the ONE bucket a
// custom (non-default) schema might carry that this catalog still
// cannot answer, internal/api/tempo's tagsCatalogEligible additionally
// keeps `scope=none` OFF the catalog fast path whenever
// ScopeAttributesColumn is configured — see that function's doc — so a
// custom-schema deployment never gets a catalog-served "none" response
// that silently omits the one bucket the catalog cannot cover; every
// default-schema deployment (ScopeAttributesColumn == "", the only
// shape this measurement covers) is unaffected and unconditionally
// eligible.
//
// VALUE SHAPE: topKState/topKMerge (a bounded top-N sketch, N =
// schema.TagCatalogTopValuesLimit) rather than uniqState (a cardinality-only
// sketch, what the Loki catalog stores). The two endpoints this catalog
// serves need actual VALUES back — /search/tags needs the key names,
// /search/tag/{name}/values needs a sample of the key's values — not a
// count, so a cardinality sketch alone would have no read-side consumer.
// topK is approximate (Space-Saving algorithm) and caps at N values per
// key: a key with more than N distinct values in the window returns only
// its N most frequent, not the exhaustive set the live scan would. This
// is the same kind of documented divergence FeatureLokiCatalogMV's own
// doc accepts for its cardinality numbers — exempted from exact parity
// with the live path, not merely undertested against it.
const (
	// tempoTagValueColumn names the second column the catalog view's
	// UNION ALL arms project — the exploded map value each arm's
	// ArrayJoin produces, before it feeds the outer topKState aggregate.
	// Local to this view's body (mirrors labelValueColumn's own scoping).
	tempoTagValueColumn = "TagValue"

	// tracesSpanAttributesColumn names the traces spans table's
	// span-level attribute Map column — fixed by the upstream OTel-CH
	// exporter template, like every other columnName constant in this
	// package. The view's OTHER two map/timestamp columns
	// (ResourceAttributes, Timestamp) reuse metricResourceAttributesColumn
	// / logsTimestampColumnName rather than duplicating the same literal
	// under a third name — the same cross-signal reuse
	// renderLokiLabelCatalogView and the spanNameColumn block's own doc
	// comment already establish for this package.
	tracesSpanAttributesColumn = "SpanAttributes"

	// tracesEventsColumn / tracesLinksColumn name the traces spans
	// table's two Nested attribute families — fixed by the upstream
	// OTel-CH exporter template, like tracesSpanAttributesColumn above.
	// tracesNestedAttributesSubfield is the sub-column each one carries
	// the per-event / per-link attribute map under
	// (Array(Map(String, String))) — mirrors internal/api/tempo's own
	// nestedAttributesSubfield constant (search_tags.go), which this
	// package cannot import (see the import-boundary note on
	// TagCatalogScopeResource in internal/schema).
	tracesEventsColumn             = "Events"
	tracesLinksColumn              = "Links"
	tracesNestedAttributesSubfield = "Attributes"

	// nestedMapLambdaParam names the lambda-bound element
	// tempoTagCatalogNestedScopeArm's arrayMap ranges over — one event /
	// link on the row's Nested attribute array. Mirrors
	// internal/api/tempo's own nestedMapParam constant (this package
	// cannot import that one — see the import-boundary note on
	// TagCatalogScopeResource in internal/schema).
	nestedMapLambdaParam = "m"

	// tempoTagCatalogRefreshMinutes is the REFRESH EVERY interval for the
	// catalog view — the same 5-minute cadence lokiLabelCatalogRefreshMinutes
	// uses, for the same reason: frequent enough that a freshly-appearing
	// tag surfaces within one Grafana Explore session, infrequent enough
	// that the refresh's own scan cost stays a small fraction of the
	// period even against a busy traces table.
	tempoTagCatalogRefreshMinutes = 5

	// tempoTagCatalogWindowHours bounds the catalog's aggregation window to
	// the most recent N hours, keeping each refresh's scan cost bounded
	// the same way lokiLabelCatalogWindowHours does. 1 hour — narrower than
	// the Loki catalog's 24h — is deliberately chosen to match
	// internal/api/tempo.DefaultSearchLookback: the catalog answers exactly
	// the window the LIVE path already defaults a windowless discovery
	// request to (see BoundDiscoveryWindow), so a catalog hit and a
	// catalog-miss-fallback describe the same trailing hour rather than two
	// different windows.
	tempoTagCatalogWindowHours = 1
)

// tempoTagCatalogTopValuesType renders the `topK(N)` column-type
// descriptor `AggregateFunction(topK(N), String)` and the ALTER/CREATE
// column type share — built via the typed chsql.Call constructor (a
// parametric aggregate function name IS a function call in CH's type
// grammar), not a hand-formatted string. N is schema.TagCatalogTopValuesLimit
// — see that constant's doc for why it is the single source of truth
// shared with the read-side topKMerge in internal/api/tempo.
func tempoTagCatalogTopValuesType() chsql.Frag {
	return chsql.Call("topK", chsql.InlineLit(int64(schema.TagCatalogTopValuesLimit)))
}

// tempoTagCatalogTopValuesStateFrag renders `topKState(N)(<col>)` — the
// per-row aggregate state expression the catalog view's SELECT computes.
// ParamAgg is CH's parameterised-aggregate shape
// (`name(params...)(args...)`); Builder.ParamAgg takes plain
// func(*Builder) slices, so the typed chsql.Frag values are adapted via
// paramAggArgs.
func tempoTagCatalogTopValuesStateFrag(col chsql.Frag) chsql.Frag {
	return func(b *chsql.Builder) {
		b.ParamAgg("topKState", paramAggArgs(chsql.InlineLit(int64(schema.TagCatalogTopValuesLimit))), paramAggArgs(col))
	}
}

// paramAggArgs adapts a small fixed list of typed chsql.Frag values to
// the []func(*chsql.Builder) shape Builder.ParamAgg's params/args
// parameters take — Frag's underlying type is already func(*Builder), so
// this is a plain element-wise slice conversion, not a rendering step.
func paramAggArgs(frags ...chsql.Frag) []func(b *chsql.Builder) {
	out := make([]func(b *chsql.Builder), len(frags))
	for i, f := range frags {
		out[i] = f
	}
	return out
}

// renderTempoTagCatalogTable renders the CREATE TABLE for the tag
// catalog: one row per (Scope, TagKey), carrying a topKState sketch of
// the most frequent values observed for that key in the catalog view's
// aggregation window. AggregatingMergeTree for the same reason
// renderLokiLabelCatalogTable uses it: topK's combinator is a genuine
// multi-state merge, not an idempotent max/sum. ORDER BY (Scope, TagKey)
// mirrors renderLokiLabelCatalogTable's ORDER BY LabelKey: the refreshable
// view's atomic swap — not incremental MergeTree merges — keeps this
// table's content current, so the sort key only needs to make the
// per-(scope, key) read path (internal/api/tempo's catalog read) and the
// per-scope key listing efficient.
func renderTempoTagCatalogTable(cfg Config) string {
	engine := chsql.EngineAggregatingMergeTree()
	if cfg.DatabaseEngine.Replicated {
		engine = chsql.EngineReplicatedAggregatingMergeTree()
	}
	return chsql.CreateTable(schema.TagCatalogTable).
		Database(cfg.Database).
		IfNotExists().
		Columns(
			chsql.ColumnDef{Name: schema.TagCatalogScopeColumn, Type: chsql.TypeRaw("String")},
			chsql.ColumnDef{Name: schema.TagCatalogKeyColumn, Type: chsql.TypeRaw("String")},
			chsql.ColumnDef{
				Name: schema.TagCatalogTopValuesStateColumn,
				Type: chsql.Call("AggregateFunction", tempoTagCatalogTopValuesType(), chsql.TypeRaw("String")),
			},
		).
		Engine(engine).
		OrderBy(schema.TagCatalogScopeColumn, schema.TagCatalogKeyColumn).
		SQL()
}

// tempoTagCatalogScopeArm renders one UNION ALL arm of
// renderTempoTagCatalogView's source subquery: every (key, value) pair in
// mapCol across the trailing tempoTagCatalogWindowHours, tagged with the
// literal scope name. scope is baked in as a DDL-time literal
// (chsql.InlineLit), not a bound `?` parameter — the view body is stored
// DDL, not a per-request statement — mirroring how
// renderLokiLabelCatalogView's window bound is itself a literal
// expression re-evaluated at each refresh.
func tempoTagCatalogScopeArm(cfg Config, scope, mapCol string, windowStart chsql.Frag) *chsql.QueryBuilder {
	return chsql.NewQuery().
		Select(
			chsql.As(chsql.InlineLit(scope), schema.TagCatalogScopeColumn),
			chsql.As(chsql.Col("k"), schema.TagCatalogKeyColumn),
			chsql.As(chsql.Col("v"), tempoTagValueColumn),
		).
		From(chsql.Qual(cfg.Database, cfg.Tables.Traces)).
		ArrayJoin(
			chsql.As(chsql.Call("mapKeys", chsql.Col(mapCol)), "k"),
			chsql.As(chsql.Call("mapValues", chsql.Col(mapCol)), "v"),
		).
		Where(chsql.Gte(chsql.Col(logsTimestampColumnName), windowStart)).
		Where(chsql.Neq(chsql.Col("v"), chsql.InlineLit("")))
}

// tempoTagCatalogNestedScopeArm is tempoTagCatalogScopeArm one nesting
// level up (cerberus issue #2850 — see the SCOPE COVERAGE doc above for
// the measured cost that justified adding it): nestedCol names a Nested
// event/link attribute family (tracesEventsColumn / tracesLinksColumn),
// Array(Map(String, String)) rather than mapCol's flat Map, so the
// per-element key/value arrays are flattened across every event/link on
// the row (nestedMapKeysFlatFrag / nestedMapValuesFlatFrag in
// internal/api/tempo/search_tags.go build the identical live-path shape)
// before ArrayJoin zips them into (key, value) pairs. Everything else —
// the literal scope tag, the window bound, the non-empty-value filter —
// mirrors tempoTagCatalogScopeArm exactly.
func tempoTagCatalogNestedScopeArm(cfg Config, scope, nestedCol string, windowStart chsql.Frag) *chsql.QueryBuilder {
	keysFrag := chsql.Call(
		"arrayFlatten",
		chsql.Call(
			"arrayMap",
			chsql.Lambda1(nestedMapLambdaParam, chsql.Call("mapKeys", chsql.BareIdent(nestedMapLambdaParam))),
			chsql.Qual(nestedCol, tracesNestedAttributesSubfield),
		),
	)
	valuesFrag := chsql.Call(
		"arrayFlatten",
		chsql.Call(
			"arrayMap",
			chsql.Lambda1(nestedMapLambdaParam, chsql.Call("mapValues", chsql.BareIdent(nestedMapLambdaParam))),
			chsql.Qual(nestedCol, tracesNestedAttributesSubfield),
		),
	)
	return chsql.NewQuery().
		Select(
			chsql.As(chsql.InlineLit(scope), schema.TagCatalogScopeColumn),
			chsql.As(chsql.Col("k"), schema.TagCatalogKeyColumn),
			chsql.As(chsql.Col("v"), tempoTagValueColumn),
		).
		From(chsql.Qual(cfg.Database, cfg.Tables.Traces)).
		ArrayJoin(
			chsql.As(keysFrag, "k"),
			chsql.As(valuesFrag, "v"),
		).
		Where(chsql.Gte(chsql.Col(logsTimestampColumnName), windowStart)).
		Where(chsql.Neq(chsql.Col("v"), chsql.InlineLit("")))
}

// tempoTagCatalogScopeArmFor dispatches one schema.TagCatalogCoveredScopes
// entry to the arm-builder and source column renderTempoTagCatalogView's
// UNION ALL uses for it: tempoTagCatalogScopeArm against the flat-Map
// resource/span attribute columns, tempoTagCatalogNestedScopeArm against
// the Nested event/link attribute families. Exhaustive over
// schema.TagCatalogCoveredScopes by construction —
// TestTempoTagCatalogScopeArmFor_CoversEveryCatalogScope pins it — so a
// scope added there without a case here panics naming the value instead of
// silently missing an arm from the rendered view (cerberus issue #3021,
// following the panic-default pattern internal/api/tempo's own
// catalogScopesFor established for cerberus issue #3019).
func tempoTagCatalogScopeArmFor(cfg Config, scope string, windowStart chsql.Frag) *chsql.QueryBuilder {
	switch scope {
	case schema.TagCatalogScopeResource:
		return tempoTagCatalogScopeArm(cfg, scope, metricResourceAttributesColumn, windowStart)
	case schema.TagCatalogScopeSpan:
		return tempoTagCatalogScopeArm(cfg, scope, tracesSpanAttributesColumn, windowStart)
	case schema.TagCatalogScopeEvent:
		return tempoTagCatalogNestedScopeArm(cfg, scope, tracesEventsColumn, windowStart)
	case schema.TagCatalogScopeLink:
		return tempoTagCatalogNestedScopeArm(cfg, scope, tracesLinksColumn, windowStart)
	default:
		panic(fmt.Sprintf("ddl: tempoTagCatalogScopeArmFor: unhandled tag-catalog scope %q", scope))
	}
}

// renderTempoTagCatalogView renders the REFRESH-scheduled CREATE
// MATERIALIZED VIEW feeding renderTempoTagCatalogTable from the traces
// table: a UNION ALL of one arm per schema.TagCatalogCoveredScopes entry
// (tempoTagCatalogScopeArmFor dispatches each to the resource-scope,
// span-scope (tempoTagCatalogScopeArm) or event-scope, link-scope
// (tempoTagCatalogNestedScopeArm) shape), re-aggregated into one
// topKState per (Scope, TagKey). Like renderLokiLabelCatalogView this uses
// RefreshEveryMinutes rather than an on-insert trigger, because the window
// bound must be re-evaluated at EACH refresh to stay "the trailing N
// hours".
func renderTempoTagCatalogView(cfg Config) string {
	windowStart := chsql.Sub(chsql.Call("now"), chsql.Call("toIntervalHour", chsql.InlineLit(int64(tempoTagCatalogWindowHours))))
	arms := make([]chsql.Frag, len(schema.TagCatalogCoveredScopes))
	for i, scope := range schema.TagCatalogCoveredScopes {
		arms[i] = tempoTagCatalogScopeArmFor(cfg, scope, windowStart).Frag()
	}
	body := chsql.NewQuery().
		Select(
			chsql.Col(schema.TagCatalogScopeColumn),
			chsql.Col(schema.TagCatalogKeyColumn),
			chsql.As(tempoTagCatalogTopValuesStateFrag(chsql.Col(tempoTagValueColumn)), schema.TagCatalogTopValuesStateColumn),
		).
		From(chsql.Paren(chsql.UnionAll(arms...))).
		GroupBy(chsql.Col(schema.TagCatalogScopeColumn), chsql.Col(schema.TagCatalogKeyColumn))
	stmt := chsql.CreateMaterializedView(schema.TagCatalogTable+schema.TagCatalogViewSuffix).
		Database(cfg.Database).
		IfNotExists().
		RefreshEveryMinutes(tempoTagCatalogRefreshMinutes).
		To(cfg.Database, schema.TagCatalogTable).
		As(body)
	if cluster := cfg.tableCluster(); cluster != "" {
		stmt.OnCluster(cluster)
	}
	return stmt.SQL()
}

// renderLogsTable renders the logs DDL. The logs template became a
// text/template upstream in v0.152.0 — execute
// [sqltemplates.LogsCreateTableTmpl] against [sqltemplates.CreateTableData],
// mirroring exporter_logs.go's renderCreateLogsTableSQL. The TTL field is
// `toDateTime(Timestamp)` (the dedicated TimestampTime column was removed
// from the schema). HasFullTextSearch threads cfg.TextIndexEnabled (cerberus
// issue #2773): false (the default) renders the bloom-filter/tokenbf_v1
// branch that works everywhere cerberus deploys; true renders the text-index
// branch, which needs ClickHouse >= 26.2 — see TextIndexEnabled's doc for the
// chopt full_text_index gate that resolves this bit.
func renderLogsTable(cfg Config) (string, error) {
	data := sqltemplates.CreateTableData{
		Database:          cfg.Database,
		TableName:         cfg.Tables.Logs,
		ClusterString:     cfg.clusterClause(),
		Engine:            cfg.Engine,
		TTL:               cfg.ttlExpr("Timestamp", cfg.TTL.Logs, cfg.Tiering.Logs),
		HasFullTextSearch: cfg.TextIndexEnabled,
	}
	var buf strings.Builder
	if err := sqltemplates.LogsCreateTableTmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("ddl: execute logs create-table template: %w", err)
	}
	return cfg.appendSettings(buf.String(), cfg.LogsSettings...), nil
}

// renderTracesTable formats the traces spans-table DDL. Upstream shape:
// `(database, table, cluster, engine, ttl)`. TTL field is
// `toDateTime(Timestamp)`. TracesSettings lands here (the spans table carries
// every Attributes-shaped Map column: ResourceAttributes, SpanAttributes,
// Events.Attributes, Links.Attributes) but NOT on renderTracesCreateTsTable —
// see that function's doc comment.
func renderTracesTable(cfg Config) string {
	return cfg.appendSettings(fmt.Sprintf(
		sqltemplates.TracesCreateTable,
		cfg.Database, cfg.Tables.Traces, cfg.clusterClause(),
		cfg.Engine,
		cfg.ttlExpr("Timestamp", cfg.TTL.Traces, cfg.Tiering.Traces),
	), cfg.TracesSettings...)
}

// renderTracesCreateTsTable formats the `<table>_trace_id_ts` lookup table
// DDL. Upstream shape mirrors the spans table (db, table, cluster, engine,
// ttl) — the `_trace_id_ts` suffix is hard-coded into the template, so the
// caller passes the base traces table name. TTL field is
// `toDateTime(Start)`.
//
// Deliberately does NOT apply cfg.TracesSettings: this lookup table's only
// columns are TraceId/Start/End (see the upstream
// traces_id_ts_lookup_table.sql template) — no Map column exists here for a
// map_bucketed_serialization-shaped setting to have anything to act on, so
// stamping it would be a pure no-op MergeTree setting on a table it cannot
// possibly affect.
func renderTracesCreateTsTable(cfg Config) string {
	return cfg.appendSettings(fmt.Sprintf(
		sqltemplates.TracesCreateTsTable,
		cfg.Database, cfg.Tables.Traces, cfg.clusterClause(),
		cfg.Engine,
		cfg.ttlExpr("Start", cfg.TTL.Traces, cfg.Tiering.Traces),
	))
}

// renderTracesCreateTsView formats the `<table>_trace_id_ts_mv`
// materialized-view DDL. Upstream shape is *wider* than the table
// templates: 7 placeholders — (db, table, cluster, db, table, db, table)
// — because the MV references both the lookup table (TO clause) and the
// spans table (FROM clause). See exporter_traces.go's
// renderTraceIDTsMaterializedViewSQL.
func renderTracesCreateTsView(cfg Config) string {
	return fmt.Sprintf(
		sqltemplates.TracesCreateTsView,
		cfg.Database, cfg.Tables.Traces, cfg.clusterClause(),
		cfg.Database, cfg.Tables.Traces,
		cfg.Database, cfg.Tables.Traces,
	)
}

// --- Column compression codecs (cerberus issue #2768) ---
//
// Codecs on the metrics/logs/traces fact tables are upstream fork-template
// defaults, not tuned to cerberus's own data. Every candidate below was
// MEASURED — not merely reasoned about — against real production-shaped
// sample data (test/perf/nightly/testdata/samples/*.parquet, cerberus issue
// #2411) via a real MergeTree engine (chDB), comparing whole-table
// compressed bytes before/after the codec swap; see the PR that introduced
// this section for the full transcript. Two candidates the issue proposed
// did NOT survive measurement and are deliberately NOT adopted here:
//
//   - DateTime64(9) scrape/sample timestamps (metrics TimeUnix, span
//     Timestamp): the issue's premise was that a near-constant scrape
//     interval leaves second-order regularity DoubleDelta captures and
//     Delta alone misses. Measured against three real metrics tables
//     (gauge/sum/histogram), DoubleDelta+ZSTD(1) was 43%-166% LARGER than
//     the current Delta+ZSTD(1) — a regression — because a near-constant
//     Delta stream is already maximally redundant (the same interval
//     repeated for most of a series' run), which ZSTD(1) alone already
//     exploits about as well as physically possible (232x-443x measured);
//     DoubleDelta's own per-value framing bytes break up that redundancy
//     more than they remove. GCD+Delta measured a small, INCONSISTENT
//     effect across the three real tables (-3.5% to -6.9% on sum/histogram,
//     but +9.2% on gauge) — not a safe blanket win across every metrics
//     table sharing one codec declaration. Bare GCD (no Delta) measured
//     catastrophically worse (+650% to +3515%). None of the three
//     candidates clears the bar, so TimeUnix / Timestamp keep their
//     current Delta, ZSTD(1) — unchanged by this issue.
//   - Value (gauge/sum) / Sum (histogram/summary/exp_histogram) Float64:
//     the issue gated Gorilla/FPC adoption on beating ZSTD(1) on real
//     gauge-shaped data. Measured against the same three tables, BOTH
//     regressed — Gorilla 27%-2182% larger, FPC 84%-2662% larger — so
//     neither is adopted; Value / Sum keep ZSTD(1), unchanged.
//
// A third candidate for the same Value/Sum columns — the experimental ALP
// (Adaptive Lossless floating-Point) codec — was raised and tracked
// separately (cerberus issue #2822) instead of being benchmarked here, on
// the premise that it needed a >= 26.8 version-floor bump to resolve a
// Float32 arithmetic decode-compat risk in ALP's 26.8 release. Resolved in
// #2822: that premise did not hold up — no floor bump was needed (chopt
// already ships per-feature floors — e.g. full_text_index at 26.2 — well
// above the 24.8 global min_clickhouse), and the cited Float32
// decode-compat risk never applied in the first place, since every
// targeted column (Value, Sum) is Float64, not Float32. On the actual
// question — does ALP beat ZSTD(1) on this data — #2822 measured it
// directly against real production-shaped samples (the same #2411 corpus
// this issue used) on live ClickHouse 26.6/26.7/26.8 servers: ALP was
// dramatically WORSE than even Gorilla/FPC above, compressing the
// histogram Sum column to ~99.9% of its uncompressed size (essentially no
// compression at all, versus ZSTD(1)'s ~11x) and the counter Value column
// to ~19% of uncompressed (versus ZSTD(1)'s ~2.7%, a ~7x gap) — consistent
// across all three versions. ALP is not adopted; Value / Sum keep
// ZSTD(1), unchanged.
//
// Two candidates DID measure a real, safe win and are adopted below:
//
//   - Logs Body (String): ZSTD(3) measured ~1.3%-1.8% smaller than ZSTD(1)
//     on a representative leveled-log-line corpus, consistently across
//     repeated runs, at only the modest extra write-side CPU a higher ZSTD
//     level costs (ZSTD decode cost is level-independent, so read-side
//     query latency is unaffected).
//   - Span Duration (UInt64 nanoseconds): the issue's own rationale — a
//     ns-precision column whose real values carry coarser precision is
//     GCD's exact case — measured true ONLY for the codec's designed
//     shape, `GCD, ZSTD(1)` (no Delta stage): Duration values are
//     independent per-span measurements, not a running sequence, so
//     chaining a Delta stage ahead of ZSTD (`Delta, ZSTD(1)` or
//     `GCD, Delta, ZSTD(1)`, the issue's own proposed pairing) measured
//     3%-10% LARGER — against synthetic data spanning both a genuinely
//     nanosecond-precision scenario and a millisecond-rounded one (no real
//     trace sample data exists in this repo to benchmark against — traces
//     are outside the #2411 sample set's scope). Bare `GCD, ZSTD(1)`
//     measured a real 3.5% win on the coarse-precision scenario and was
//     statistically a no-op (+0.02%, measurement noise) on the
//     fine-precision one: GCD finds no common divisor when there genuinely
//     isn't one, so it costs nothing on a deployment whose real Duration
//     values don't carry the coarse-precision pattern this codec targets.
//
// All codecs used above — Delta, GCD, Gorilla, FPC (the last two named here
// only because the reasoning above needs to identify exactly what was
// rejected) — are supported at ClickHouse >= 22.9, well under this repo's
// 24.8 version floor (docs/toolchain.md), so — like ADD PROJECTION / ADD
// INDEX above, and unlike ADD STATISTICS's chopt-gated column_statistics
// feature below — this registry renders UNCONDITIONALLY: no Config flag, no
// chopt feature gate.
//
// A MODIFY COLUMN codec change is metadata-only for NEW parts; existing
// parts keep their prior codec until a background merge (or an
// operator-run `OPTIMIZE ... FINAL`) rewrites them — see
// docs/operations.md. Re-running the identical statement is a no-op:
// ClickHouse only schedules work when the declared codec actually differs
// from the column's current one, so applying this on every boot never
// re-triggers a conversion once converged — see
// chsql.ModifyColumnCodecBuilder's doc comment for why that (not any
// `IF EXISTS`-shaped guard) is what makes re-applying this safe.
const (
	// bodyColumn is the logs table's fixed OTel-CH exporter text column the
	// curated Body codec ALTER targets.
	bodyColumn = "Body"

	// zstdLevelLogsBody is the curated ZSTD level for the logs Body column —
	// see the package doc comment above for the measured win over the
	// upstream ZSTD(1) default.
	zstdLevelLogsBody = 3

	// zstdLevelDefault mirrors the upstream ZSTD(1) baseline level the span
	// Duration codec below keeps as its final compression stage — not
	// itself a curated change, just the existing level reused verbatim
	// alongside the new GCD stage.
	zstdLevelDefault = 1
)

// logsBodyCodec returns the curated logs Body codec: CODEC(ZSTD(3)).
func logsBodyCodec() chsql.Frag {
	return chsql.Codec(chsql.Call("ZSTD", chsql.InlineLit(zstdLevelLogsBody)))
}

// spanDurationCodec returns the curated span Duration codec:
// CODEC(GCD, ZSTD(1)) — deliberately no Delta stage; see the package doc
// comment above for why chaining Delta ahead of ZSTD measured worse on this
// column than GCD alone.
func spanDurationCodec() chsql.Frag {
	return chsql.Codec(chsql.BareIdent("GCD"), chsql.Call("ZSTD", chsql.InlineLit(zstdLevelDefault)))
}

// renderLogsCodecs returns the curated codec ALTER for the logs table's
// Body column (issue #2768).
func renderLogsCodecs(cfg Config) []string {
	return []string{renderModifyColumnCodec(cfg, cfg.Tables.Logs, bodyColumn, logsBodyCodec())}
}

// renderTracesCodecs returns the curated codec ALTER for the traces spans
// table's Duration column (issue #2768).
func renderTracesCodecs(cfg Config) []string {
	return []string{renderModifyColumnCodec(cfg, cfg.Tables.Traces, durationColumn, spanDurationCodec())}
}

// renderModifyColumnCodec builds one idempotent MODIFY COLUMN CODEC ALTER —
// see chsql.AlterTableModifyColumnCodec's doc comment for the exact
// idempotency contract (re-apply is a no-op once the codec has converged,
// not guard-based). ON CLUSTER is threaded so the ALTER replicates the same
// way the CREATE statements do.
func renderModifyColumnCodec(cfg Config, table, column string, codec chsql.Frag) string {
	stmt := chsql.AlterTableModifyColumnCodec(cfg.Database, table, column, codec)
	if cluster := cfg.tableCluster(); cluster != "" {
		stmt.OnCluster(cluster)
	}
	return stmt.SQL()
}

// --- Column statistics (cerberus issue #2766) ---
//
// Zero statistics usage existed anywhere in production before this: PREWHERE
// conjunct ordering (internal/chsql/prewhere.go) is a hand-rolled static
// heuristic ("cheap and references no wide column"), and TraceQL structural
// joins pick a build side with no cardinality estimate at all. ClickHouse
// column statistics give the query planner real minmax/uniq/tdigest estimates
// to drive both — a substrate cerberus never asks the server for today. A
// live probe against ClickHouse 26.5 (via chDB) confirms `allow_statistics_
// optimize` DOES reorder an explicitly multi-condition PREWHERE clause by
// statistics-derived selectivity rather than only column byte-size (upstream
// RFC https://github.com/ClickHouse/ClickHouse/pull/53240), resolving the
// issue's own flagged uncertainty in this feature's favor.
//
// Column choice mirrors the issue's own curated list: the columns cerberus's
// OWN query patterns filter or join on most, not a blanket "every column"
// sweep that would only tax every insert and merge for no read-side benefit.
//
// STATISTICS-TYPE-PER-COLUMN-TYPE (verified against a live server, NOT
// assumed from the issue's text): `minmax` and `tdigest` are numeric-only —
// ClickHouse rejects ADD STATISTICS outright (code 708, ILLEGAL_STATISTICS)
// for either type on a String or LowCardinality(String) column. Only `uniq`
// applies to a string-typed column. So ServiceName/MetricName/SpanName/
// TraceId (all String or LowCardinality(String) in the upstream OTel-CH
// schema) carry `uniq` ONLY — which is also the semantically right stat for
// an equality-filtered identity column: `minmax` exists for RANGE predicates
// a string equality never issues anyway. AggregationTemporality (Int32) and
// SeverityNumber (UInt8) are numeric, so they carry `minmax, uniq`. Duration
// (UInt64) additionally carries `tdigest`, since Duration is filtered by
// RANGE (a latency threshold) far more than by equality, and tdigest is what
// lets the planner estimate a range predicate's selectivity rather than just
// its bounds.
const (
	statTypeMinMax  = "minmax"
	statTypeUniq    = "uniq"
	statTypeTDigest = "tdigest"

	// spanNameColumn / durationColumn / traceIdColumn / severityNumberColumn
	// name fixed OTel-CH exporter columns outside the metrics tables that the
	// statistics registry below targets — SpanName and Duration on the traces
	// spans table, TraceId on both the spans and logs tables, SeverityNumber
	// on the logs table. ServiceName is common to all three signals' base
	// OTel-CH tables, so metricServiceNameColumn's value ("ServiceName") is
	// reused directly for logs/traces rather than duplicated under a second
	// name.
	spanNameColumn       = "SpanName"
	durationColumn       = "Duration"
	traceIdColumn        = "TraceId"
	severityNumberColumn = "SeverityNumber"
)

// stringStatTypes is the TYPE list for every String / LowCardinality(String)
// statistics column below (ServiceName, MetricName, SpanName, TraceId) — see
// the package doc comment above for why `minmax`/`tdigest` are excluded
// (ClickHouse rejects them outright on a string-typed column).
var stringStatTypes = []string{statTypeUniq}

// numericMinMaxUniqStatTypes is the TYPE list for the numeric non-Duration
// statistics columns (AggregationTemporality, SeverityNumber).
var numericMinMaxUniqStatTypes = []string{statTypeMinMax, statTypeUniq}

// durationStatTypes additionally carries tdigest — see the package doc
// comment above for why Duration alone gets a third statistics type.
var durationStatTypes = []string{statTypeMinMax, statTypeUniq, statTypeTDigest}

// renderAddColumnStatistics builds one idempotent ADD STATISTICS ALTER
// installing every entry of types on every entry of columns of one table. ON
// CLUSTER is threaded so the ALTER replicates the same way the CREATE
// statements do. ADD STATISTICS IF NOT EXISTS is metadata-only and
// idempotent, so the same Apply path covers both freshly-created and
// pre-existing tables — mirroring renderAddMetricProjection /
// renderAddTemporalityIndex.
func renderAddColumnStatistics(cfg Config, table string, columns, types []string) string {
	stmt := chsql.AlterTableAddStatistics(cfg.Database, table, columns, types)
	if cluster := cfg.tableCluster(); cluster != "" {
		stmt.OnCluster(cluster)
	}
	return stmt.SQL()
}

// renderMetricsColumnStatistics returns the curated ADD STATISTICS ALTERs for
// all five metrics fact tables: ServiceName + MetricName (`uniq` — both are
// String-family) everywhere, plus AggregationTemporality (`minmax, uniq` — an
// Int32 column, its own separate ALTER) on the SAME sum/histogram pair
// renderAddTemporalityIndex already indexes — the two tables a
// rate()/increase() range window can route natively onto (see that
// function's doc comment); gauge never carries the column at all, and
// exp_histogram carries it but sits outside every temporality-aware routing
// path, so statistics on it would only tax writes for a column no read path
// ever filters.
func renderMetricsColumnStatistics(cfg Config) []tableAlter {
	tables := []string{
		cfg.Tables.MetricsGauge,
		cfg.Tables.MetricsSum,
		cfg.Tables.MetricsHistogram,
		cfg.Tables.MetricsExpHistogram,
		cfg.Tables.MetricsSummary,
	}
	alters := make([]tableAlter, 0, len(tables)+2)
	for _, table := range tables {
		alters = append(alters, tableAlter{table, renderAddColumnStatistics(cfg, table,
			[]string{metricServiceNameColumn, metricNameColumn}, stringStatTypes)})
	}
	for _, table := range []string{cfg.Tables.MetricsSum, cfg.Tables.MetricsHistogram} {
		alters = append(alters, tableAlter{table, renderAddColumnStatistics(cfg, table,
			[]string{aggregationTemporalityColumn}, numericMinMaxUniqStatTypes)})
	}
	return alters
}

// tableAlter is an ALTER statement and the table it alters.
type tableAlter struct {
	table string
	stmt  string
}

// renderLogsColumnStatistics returns the curated ADD STATISTICS ALTERs for
// the logs table: ServiceName + TraceId (`uniq` — both String-family; the
// highest-selectivity equality filter on almost every LogQL query, and the
// trace-to-logs correlation join key, respectively), and SeverityNumber
// (`minmax, uniq` — a UInt8 column) in its own separate ALTER.
func renderLogsColumnStatistics(cfg Config) []string {
	return []string{
		renderAddColumnStatistics(cfg, cfg.Tables.Logs,
			[]string{metricServiceNameColumn, traceIdColumn},
			stringStatTypes),
		renderAddColumnStatistics(cfg, cfg.Tables.Logs,
			[]string{severityNumberColumn},
			numericMinMaxUniqStatTypes),
	}
}

// renderTracesColumnStatistics returns the curated ADD STATISTICS ALTERs for
// the traces spans table: ServiceName + SpanName + TraceId in one ALTER
// (`uniq` — all three are String-family: ServiceName and SpanName are the
// structural query's own ORDER BY prefix, TraceId is the join key TraceQL
// structural queries and the logs/traces correlation both key on), and
// Duration in a second ALTER (`minmax, uniq, tdigest` — a UInt64 column; see
// the package doc comment for why it alone gets the extra tdigest type).
func renderTracesColumnStatistics(cfg Config) []string {
	return []string{
		renderAddColumnStatistics(cfg, cfg.Tables.Traces,
			[]string{metricServiceNameColumn, spanNameColumn, traceIdColumn},
			stringStatTypes),
		renderAddColumnStatistics(cfg, cfg.Tables.Traces,
			[]string{durationColumn},
			durationStatTypes),
	}
}

// isColumnStatisticsUnsupported reports whether err looks like ClickHouse
// refusing an ADD STATISTICS ALTER because column statistics are not
// supported on the connected server — most notably ClickHouse Cloud, which
// the upstream docs state does not support statistics at all
// (https://clickhouse.com/docs/sql-reference/statements/alter/statistics).
// cerberus could not pin ClickHouse's exact error code for that specific
// rejection (unlike, say, chclient.IsUnknownTable's typed code-60 check), so
// detection here is a narrow phrase match rather than a typed
// *clickhouse.Exception check: it requires "statist" together with a refusal
// word ("not supported" / "not implemented" / "disabled" / "cloud"), so a
// genuine connectivity or syntax error on an unrelated statement is never
// misclassified as this tolerable case.
func isColumnStatisticsUnsupported(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "statist") {
		return false
	}
	return strings.Contains(msg, "not supported") ||
		strings.Contains(msg, "not implemented") ||
		strings.Contains(msg, "disabled") ||
		strings.Contains(msg, "cloud")
}

// --- Column TTL (cerberus issue #2769) ---
//
// See ColumnTTL's doc comment for the design rationale (why Body /
// Events.Attributes / Links.Attributes, why a row's own retention TTL must
// stay strictly longer) and chsql.ModifyColumnTTLBuilder's doc comment for
// the empirically-verified ClickHouse behavior (type re-declaration
// required, indexed columns and Nested subcolumns both accept a TTL,
// ttl_only_drop_parts does not block it, a Nested subcolumn TTL is safe only
// with the chopt.NestedColumnTTLDefect fix).
const (
	// eventsAttributesColumn / linksAttributesColumn name the traces spans
	// table's two Nested-subcolumn TTL targets, materialized by ClickHouse
	// as ordinary Array(...) columns addressable by their dotted name.
	eventsAttributesColumn = "Events.Attributes"
	linksAttributesColumn  = "Links.Attributes"

	// bodyColumnType / attributesArrayColumnType are the exact ClickHouse
	// types MODIFY COLUMN TTL must re-declare for each target column — see
	// chsql.ModifyColumnTTLBuilder's doc comment for why the type cannot be
	// omitted. Fixed by the upstream OTel-CH exporter template (Body) and
	// by ClickHouse's own Nested-to-Array materialization rule
	// (Events.Attributes / Links.Attributes both being
	// `Map(LowCardinality(String), String)` Nested members, per
	// sqltemplates' TracesCreateTable), not configurable.
	bodyColumnType            = "String"
	attributesArrayColumnType = "Array(Map(LowCardinality(String), String))"
)

// renderLogsBodyTTL builds the curated Body column TTL ALTER for the logs
// table, keyed on the same Timestamp column the table's own row-level TTL
// (TTL.Logs) uses.
func renderLogsBodyTTL(cfg Config) string {
	return renderModifyColumnTTL(cfg, cfg.Tables.Logs, bodyColumn, bodyColumnType, cfg.ColumnTTL.LogsBody)
}

// renderTracesEventsLinksTTL builds the curated Events.Attributes and
// Links.Attributes column TTL ALTERs for the traces spans table, both keyed
// on the same Timestamp column the table's own row-level TTL (TTL.Traces)
// uses and sharing the one TracesEventsLinks duration.
func renderTracesEventsLinksTTL(cfg Config) []string {
	return []string{
		renderModifyColumnTTL(cfg, cfg.Tables.Traces, eventsAttributesColumn, attributesArrayColumnType, cfg.ColumnTTL.TracesEventsLinks),
		renderModifyColumnTTL(cfg, cfg.Tables.Traces, linksAttributesColumn, attributesArrayColumnType, cfg.ColumnTTL.TracesEventsLinks),
	}
}

// guardNestedColumnTTL protects the traces spans table on a server without
// the chopt.NestedColumnTTLDefect fix. There a column TTL on
// Events.Attributes / Links.Attributes empties the Nested block's shared
// array sizes in a Wide part whenever it fires — a MATERIALIZE TTL mutation
// (including the one the TTL ALTER itself schedules under
// materialize_ttl_after_modify), a background merge once spans have expired,
// or the insert of an already-expired span — wiping the expired span's
// Events.Name / Events.Timestamp / Links.* and shifting elements into live
// spans, or leaving a part no read of Events.Attributes can decode. The TTL
// lives in the table's metadata, so it stays armed whether or not cerberus
// runs.
//
// It judges cfg.Fleet, the build of every server the deployment's fleet
// probe reaches. When one of them lacks the fix, or the fleet's builds are
// not all known, it removes the TTL from both subcolumns whenever the table
// carries one, whatever TracesEventsLinks says — removal is the data-safe
// direction, and on a fleet later known to carry the fix the traces DDL puts
// a configured TTL back — and then refuses a non-zero TracesEventsLinks. The
// TTL is read from, and removed on, the table that carries the columns: the
// per-shard local table under DataShardCount > 1, with the same ON CLUSTER
// the TTL ALTER itself uses. With TracesEventsLinks at zero and no column TTL
// on the table it consults no fleet, so the default path costs one
// system.tables lookup.
func guardNestedColumnTTL(ctx context.Context, conn driver.Conn, cfg Config) error {
	target := physicalTableConfig(cfg, Traces)
	table := target.Database + "." + target.Tables.Traces
	ttlColumns, err := nestedColumnsWithTTL(ctx, conn, target.Database, target.Tables.Traces)
	if err != nil {
		return fmt.Errorf("ddl: read the column TTLs of %s: %w", table, err)
	}
	if len(ttlColumns) == 0 && cfg.ColumnTTL.TracesEventsLinks <= 0 {
		return nil
	}
	reason, safe := nestedColumnTTLFleetVerdict(ctx, cfg.Fleet)
	if safe {
		return nil
	}
	for _, column := range ttlColumns {
		stmt := chsql.AlterTableModifyColumnRemoveTTL(target.Database, target.Tables.Traces, column)
		if cluster := target.tableCluster(); cluster != "" {
			stmt.OnCluster(cluster)
		}
		if err := conn.Exec(ctx, stmt.SQL()); err != nil {
			return fmt.Errorf("ddl: remove the column TTL from %s %s: %w", table, column, err)
		}
		slog.Default().Warn(
			"ddl: removed a column TTL that corrupts the other Nested subcolumns unless every ClickHouse server "+
				"carries the fix; spans it already expired cannot be recovered",
			"table", table, "column", column, "reason", reason,
		)
	}
	if cfg.ColumnTTL.TracesEventsLinks > 0 {
		return fmt.Errorf(
			"ddl: ColumnTTL.TracesEventsLinks (CERBERUS_SCHEMA_TRACES_EVENTS_LINKS_TTL) refused: %s. "+
				"Upgrade ClickHouse or set the TTL to 0",
			reason,
		)
	}
	return nil
}

// nestedColumnTTLFleetUnknown is guardNestedColumnTTL's reason when the
// fleet's builds are not all known: no fleet was given, or the reading
// behind it did not reach every server.
const nestedColumnTTLFleetUnknown = "the build of every ClickHouse server the traces DDL lands on is not known " +
	"(the fleet probe has not reached them all, or a Replicated database's replicas could not be read), " +
	"and each one needs the Nested column TTL fix (" + chopt.NestedColumnTTLDefect + ")"

// nestedColumnTTLFleetVerdict judges fleet for the traces Events/Links column
// TTL: safe when every build is known and carries the fix, otherwise the
// reason it is not. A build without the fix decides on its own, even in a
// fleet the probe did not read in full.
func nestedColumnTTLFleetVerdict(ctx context.Context, fleet func(context.Context) chopt.Fleet) (reason string, safe bool) {
	var f chopt.Fleet
	if fleet != nil {
		f = fleet(ctx)
	}
	if unsafe, ok := chopt.NestedColumnTTLUnsafeBuild(f.Versions); ok {
		return chopt.NestedColumnTTLUnsafeReason(unsafe), false
	}
	if !f.Complete || len(f.Versions) == 0 {
		return nestedColumnTTLFleetUnknown, false
	}
	return "", true
}

// nestedTTLColumns are the traces Nested subcolumns ColumnTTL.TracesEventsLinks
// puts a TTL on, in the order renderTracesEventsLinksTTL alters them.
var nestedTTLColumns = []string{eventsAttributesColumn, linksAttributesColumn}

// nestedColumnsWithTTL returns which of nestedTTLColumns carry a column TTL
// in database.table's current definition, read from system.tables. An
// absent table carries none.
func nestedColumnsWithTTL(ctx context.Context, conn driver.Conn, database, table string) ([]string, error) {
	sql, args := chsql.NewQuery().
		Select(chsql.Col("create_table_query")).
		From(chsql.Qual("system", "tables")).
		Where(chsql.Eq(chsql.Col("database"), chsql.Lit(database)), chsql.Eq(chsql.Col("name"), chsql.Lit(table))).
		Build()
	rows, err := conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = rows.Close()
	}()
	var create string
	for rows.Next() {
		if err := rows.Scan(&create); err != nil {
			return nil, err
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []string
	for _, column := range nestedTTLColumns {
		if columnDefinitionHasTTL(create, column) {
			out = append(out, column)
		}
	}
	return out, nil
}

// columnDefinitionHasTTL reports whether column's definition in a
// system.tables create_table_query carries a TTL clause. ClickHouse renders
// the column list on one line, each definition starting with the
// backtick-quoted name after `(` or `, ` and running to the next `,` or `)`
// outside parentheses and string literals; the TTL keyword sits at that same
// top level of the definition.
func columnDefinitionHasTTL(createQuery, column string) bool {
	const ttlKeyword = " TTL "
	name := "`" + column + "`"
	start := -1
	for _, lead := range []string{"(", ", "} {
		if i := strings.Index(createQuery, lead+name+" "); i >= 0 && (start < 0 || i+len(lead) < start) {
			start = i + len(lead)
		}
	}
	if start < 0 {
		return false
	}
	def := createQuery[start+len(name):]
	depth, quoted := 0, false
	for i := 0; i < len(def); i++ {
		switch c := def[i]; {
		case quoted && c == '\\':
			i++
		case c == '\'':
			quoted = !quoted
		case quoted:
		case c == '(':
			depth++
		case c == ')' && depth == 0, c == ',' && depth == 0:
			return false
		case c == ')':
			depth--
		case depth == 0 && strings.HasPrefix(def[i:], ttlKeyword):
			return true
		}
	}
	return false
}

// renderModifyColumnTTL builds one idempotent MODIFY COLUMN TTL ALTER via
// chsql.AlterTableModifyColumnTTL — see that builder's doc comment for the
// exact idempotency contract (re-apply is a no-op once the TTL clause has
// converged, the same ClickHouse behavior renderModifyColumnCodec relies
// on) and for why colType cannot be omitted the way a codec-only MODIFY
// COLUMN omits it. ON CLUSTER is threaded so the ALTER replicates the same
// way the CREATE statements do. Both targets key on "Timestamp", matching
// the literal renderLogsTable / renderTracesTable already pass their own
// ttlExpr calls for the SAME tables' row-level TTL.
func renderModifyColumnTTL(cfg Config, table, column, colType string, ttl time.Duration) string {
	stmt := chsql.AlterTableModifyColumnTTL(cfg.Database, table, column, chsql.BareIdent(colType), "Timestamp", ttl)
	if cluster := cfg.tableCluster(); cluster != "" {
		stmt.OnCluster(cluster)
	}
	return stmt.SQL()
}

// renderTraceMaterializedAttrColumns builds the idempotent ADD COLUMN
// ALTERs installing cfg.MaterializedSpanAttributeColumns /
// MaterializedResourceAttributeColumns on the traces spans table (cerberus
// issue #2776) — cerberus's first ADD COLUMN onto a table it does not
// otherwise own the CREATE TABLE body of. Each column is declared
// `LowCardinality(String) DEFAULT <map>['<key>']` — DEFAULT, not
// MATERIALIZED — so it is metadata-only for existing parts and
// immediately, lazily correct on read; see chsql.AddColumnBuilder.Default's
// doc comment for the real-ClickHouse (26.6) evidence this relies on.
//
// This renders ONLY the ADD COLUMN half. The MATERIALIZE COLUMN backfill
// that physically rewrites existing parts — pure read-performance, never
// correctness, per the same evidence — is, like every other
// MATERIALIZE-style backfill in this package (MATERIALIZE PROJECTION /
// INDEX / TTL), a manual operator runbook rather than an auto-applied boot
// statement: see docs/operations.md's materialized attribute columns
// section. An unbounded-duration mutation has no business running inside
// the server's boot path.
//
// Each key set is sorted before rendering so the emitted statement order
// is deterministic regardless of Go's randomized map iteration — the same
// discipline this package's other map-keyed rendering paths (e.g.
// appendSettings) already follow for their own ordered inputs.
func renderTraceMaterializedAttrColumns(cfg Config) []string {
	var stmts []string
	stmts = append(stmts, renderAddMaterializedAttrColumns(cfg, tracesSpanAttributesColumn, cfg.MaterializedSpanAttributeColumns)...)
	stmts = append(stmts, renderAddMaterializedAttrColumns(cfg, metricResourceAttributesColumn, cfg.MaterializedResourceAttributeColumns)...)
	return stmts
}

// renderAddMaterializedAttrColumns builds one ADD COLUMN ALTER per {key:
// column} entry. mapColumn is tracesSpanAttributesColumn for the
// span-scoped registry or metricResourceAttributesColumn (reused
// cross-signal, see that constant's doc) for the resource-scoped one.
//
// Each key's type and DEFAULT expression come from
// schema.MaterializedAttributeColumnKindFor (cerberus issue #2869): the
// MaterializedColumnKindString default renders `LowCardinality(String)
// DEFAULT <mapColumn>['<key>']`; a MaterializedColumnKindNumeric key (e.g.
// http.status_code) renders `Nullable(Int32) DEFAULT
// toInt32OrNull(<mapColumn>['<key>'])` instead — toInt32OrNull, not the
// bare cast, so an absent key or a non-numeric map value resolves to NULL
// rather than aborting the ALTER's lazy per-row DEFAULT evaluation (see
// AddColumnBuilder.Default's doc for why that evaluation is lazy at all).
func renderAddMaterializedAttrColumns(cfg Config, mapColumn string, keyToColumn map[string]string) []string {
	if len(keyToColumn) == 0 {
		return nil
	}
	keys := make([]string, 0, len(keyToColumn))
	for k := range keyToColumn {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	stmts := make([]string, 0, len(keys))
	for _, key := range keys {
		mapAccess := chsql.Subscript(chsql.Col(mapColumn), chsql.InlineLit(key))
		var colType, defaultExpr chsql.Frag
		switch schema.MaterializedAttributeColumnKindFor(key) {
		case schema.MaterializedColumnKindNumeric:
			// TypeNullable(TypeRaw("Int32")) renders "Nullable(Int32)" —
			// byte-identical to schema.NumericMaterializedAttributeColumnType,
			// the string preflight compares system.columns' reported type
			// against.
			colType = chsql.TypeNullable(chsql.TypeRaw("Int32"))
			defaultExpr = chsql.Call("toInt32OrNull", mapAccess)
		default:
			// TypeLowCardinality(TypeRaw("String")) renders
			// "LowCardinality(String)" — byte-identical to
			// schema.MaterializedAttributeColumnType, the string preflight
			// compares system.columns' reported type against.
			colType = chsql.TypeLowCardinality(chsql.TypeRaw("String"))
			defaultExpr = mapAccess
		}
		stmt := chsql.AlterTableAddColumn(cfg.Database, cfg.Tables.Traces, keyToColumn[key], colType).
			Default(defaultExpr)
		if cluster := cfg.tableCluster(); cluster != "" {
			stmt.OnCluster(cluster)
		}
		stmts = append(stmts, stmt.SQL())
	}
	return stmts
}
