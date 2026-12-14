//go:build integration

package ddl_test

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// The stock OTel collector's clickhouseexporter v0.152 metrics templates
// (exporter/clickhouseexporter/internal/sqltemplates/metrics_*_table.sql),
// rendered as the collector renders them for database `otel`, engine
// MergeTree() and no TTL: `MetricName String` and a ServiceName-first
// sorting key, where cerberus's own templates declare
// `MetricName LowCardinality(String)`.
const (
	stockCollectorGaugeDDL = `CREATE TABLE IF NOT EXISTS "otel"."otel_metrics_gauge" (
    ResourceAttributes Map(LowCardinality(String), String) CODEC(ZSTD(1)),
    ResourceSchemaUrl String CODEC(ZSTD(1)),
    ScopeName String CODEC(ZSTD(1)),
    ScopeVersion String CODEC(ZSTD(1)),
    ScopeAttributes Map(LowCardinality(String), String) CODEC(ZSTD(1)),
    ScopeDroppedAttrCount UInt32 CODEC(ZSTD(1)),
    ScopeSchemaUrl String CODEC(ZSTD(1)),
    ServiceName LowCardinality(String) CODEC(ZSTD(1)),
    MetricName String CODEC(ZSTD(1)),
    MetricDescription String CODEC(ZSTD(1)),
    MetricUnit String CODEC(ZSTD(1)),
    Attributes Map(LowCardinality(String), String) CODEC(ZSTD(1)),
    StartTimeUnix DateTime64(9) CODEC(Delta, ZSTD(1)),
    TimeUnix DateTime64(9) CODEC(Delta, ZSTD(1)),
    Value Float64 CODEC(ZSTD(1)),
    Flags UInt32 CODEC(ZSTD(1)),
    Exemplars Nested (
        FilteredAttributes Map(LowCardinality(String), String),
        TimeUnix DateTime64(9),
        Value Float64,
        SpanId String,
        TraceId String
    ) CODEC(ZSTD(1)),
    INDEX idx_res_attr_key mapKeys(ResourceAttributes) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_res_attr_value mapValues(ResourceAttributes) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_scope_attr_key mapKeys(ScopeAttributes) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_scope_attr_value mapValues(ScopeAttributes) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_attr_key mapKeys(Attributes) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_attr_value mapValues(Attributes) TYPE bloom_filter(0.01) GRANULARITY 1
    ) ENGINE = MergeTree()
    PARTITION BY toDate(TimeUnix)
    ORDER BY (ServiceName, MetricName, Attributes, toUnixTimestamp64Nano(TimeUnix))
    SETTINGS index_granularity=8192, ttl_only_drop_parts = 1`

	stockCollectorSumDDL = `CREATE TABLE IF NOT EXISTS "otel"."otel_metrics_sum" (
    ResourceAttributes Map(LowCardinality(String), String) CODEC(ZSTD(1)),
    ResourceSchemaUrl String CODEC(ZSTD(1)),
    ScopeName String CODEC(ZSTD(1)),
    ScopeVersion String CODEC(ZSTD(1)),
    ScopeAttributes Map(LowCardinality(String), String) CODEC(ZSTD(1)),
    ScopeDroppedAttrCount UInt32 CODEC(ZSTD(1)),
    ScopeSchemaUrl String CODEC(ZSTD(1)),
    ServiceName LowCardinality(String) CODEC(ZSTD(1)),
    MetricName String CODEC(ZSTD(1)),
    MetricDescription String CODEC(ZSTD(1)),
    MetricUnit String CODEC(ZSTD(1)),
    Attributes Map(LowCardinality(String), String) CODEC(ZSTD(1)),
    StartTimeUnix DateTime64(9) CODEC(Delta, ZSTD(1)),
    TimeUnix DateTime64(9) CODEC(Delta, ZSTD(1)),
    Value Float64 CODEC(ZSTD(1)),
    Flags UInt32  CODEC(ZSTD(1)),
    Exemplars Nested (
        FilteredAttributes Map(LowCardinality(String), String),
        TimeUnix DateTime64(9),
        Value Float64,
        SpanId String,
        TraceId String
    ) CODEC(ZSTD(1)),
    AggregationTemporality Int32 CODEC(ZSTD(1)),
    IsMonotonic Boolean CODEC(Delta, ZSTD(1)),
    INDEX idx_res_attr_key mapKeys(ResourceAttributes) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_res_attr_value mapValues(ResourceAttributes) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_scope_attr_key mapKeys(ScopeAttributes) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_scope_attr_value mapValues(ScopeAttributes) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_attr_key mapKeys(Attributes) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_attr_value mapValues(Attributes) TYPE bloom_filter(0.01) GRANULARITY 1
    ) ENGINE = MergeTree()
    PARTITION BY toDate(TimeUnix)
    ORDER BY (ServiceName, MetricName, Attributes, toUnixTimestamp64Nano(TimeUnix))
    SETTINGS index_granularity=8192, ttl_only_drop_parts = 1`

	stockCollectorHistogramDDL = `CREATE TABLE IF NOT EXISTS "otel"."otel_metrics_histogram" (
    ResourceAttributes Map(LowCardinality(String), String) CODEC(ZSTD(1)),
    ResourceSchemaUrl String CODEC(ZSTD(1)),
    ScopeName String CODEC(ZSTD(1)),
    ScopeVersion String CODEC(ZSTD(1)),
    ScopeAttributes Map(LowCardinality(String), String) CODEC(ZSTD(1)),
    ScopeDroppedAttrCount UInt32 CODEC(ZSTD(1)),
    ScopeSchemaUrl String CODEC(ZSTD(1)),
    ServiceName LowCardinality(String) CODEC(ZSTD(1)),
    MetricName String CODEC(ZSTD(1)),
    MetricDescription String CODEC(ZSTD(1)),
    MetricUnit String CODEC(ZSTD(1)),
    Attributes Map(LowCardinality(String), String) CODEC(ZSTD(1)),
    StartTimeUnix DateTime64(9) CODEC(Delta, ZSTD(1)),
    TimeUnix DateTime64(9) CODEC(Delta, ZSTD(1)),
    Count UInt64 CODEC(Delta, ZSTD(1)),
    Sum Float64 CODEC(ZSTD(1)),
    BucketCounts Array(UInt64) CODEC(ZSTD(1)),
    ExplicitBounds Array(Float64) CODEC(ZSTD(1)),
    Exemplars Nested (
        FilteredAttributes Map(LowCardinality(String), String),
        TimeUnix DateTime64(9),
        Value Float64,
        SpanId String,
        TraceId String
    ) CODEC(ZSTD(1)),
    Flags UInt32 CODEC(ZSTD(1)),
    Min Float64 CODEC(ZSTD(1)),
    Max Float64 CODEC(ZSTD(1)),
    AggregationTemporality Int32 CODEC(ZSTD(1)),
    INDEX idx_res_attr_key mapKeys(ResourceAttributes) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_res_attr_value mapValues(ResourceAttributes) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_scope_attr_key mapKeys(ScopeAttributes) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_scope_attr_value mapValues(ScopeAttributes) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_attr_key mapKeys(Attributes) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_attr_value mapValues(Attributes) TYPE bloom_filter(0.01) GRANULARITY 1
    ) ENGINE = MergeTree()
    PARTITION BY toDate(TimeUnix)
    ORDER BY (ServiceName, MetricName, Attributes, toUnixTimestamp64Nano(TimeUnix))
    SETTINGS index_granularity=8192, ttl_only_drop_parts = 1`

	// stockSumUpRow is one `up` sample in the collector's sum table, so a
	// test can check the rows a retype rewrites still answer.
	stockSumUpRow = `INSERT INTO "otel"."otel_metrics_sum" (ServiceName, MetricName, TimeUnix, Value)
    VALUES ('svc', 'up', now64(9), 1)`

	// legacySeriesProjectionDDL is cerberus's proj_series catalog projection
	// as an earlier cerberus added it to the collector's sum table after
	// losing the race for it, leaving a mixed schema behind.
	legacySeriesProjectionDDL = `ALTER TABLE "otel"."otel_metrics_sum"
    ADD PROJECTION IF NOT EXISTS proj_series
    (SELECT MetricName, Attributes, max(TimeUnix) GROUP BY MetricName, Attributes)`

	// metricNameSkipIndexDDL is an operator's skip index over MetricName on
	// the collector's sum table.
	metricNameSkipIndexDDL = `ALTER TABLE "otel"."otel_metrics_sum"
    ADD INDEX idx_metric_name MetricName TYPE bloom_filter GRANULARITY 1`
)

const (
	metricNameTypeTestTimeout = 2 * time.Minute
	// retypeNoWaitTimeout bounds an apply whose retype mutation cannot run.
	// An apply that waited on the mutation would run into it.
	retypeNoWaitTimeout = time.Minute
	upSampleName        = "up"
	wantUpSamples       = 1
	lcString            = "LowCardinality(String)"
	plainString         = "String"
)

// metricNameImages are the servers the MetricName check runs against: the
// oldest supported LTS and the newest.
var metricNameImages = []string{
	"clickhouse/clickhouse-server:24.8-alpine",
	defaultClickHouseImage,
}

// unionTables are the default gauge, sum and histogram tables, the ones the
// read path unions through merge().
var unionTables = []string{"otel_metrics_gauge", "otel_metrics_sum", "otel_metrics_histogram"}

// forEachImage runs fn as one subtest per metricNameImages server.
func forEachImage(t *testing.T, fn func(t *testing.T, conn driver.Conn, database string)) {
	for _, image := range metricNameImages {
		t.Run(image[strings.LastIndex(image, ":")+1:], func(t *testing.T) {
			conn, database := startClickHouseImage(t, image)
			fn(t, conn, database)
		})
	}
}

// captureLog routes slog.Default to a buffer for the rest of the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// metricNameTypesIn reads the union tables' MetricName types.
func metricNameTypesIn(ctx context.Context, t *testing.T, conn driver.Conn, database string) map[string]string {
	t.Helper()
	return metricNameTypesOf(ctx, t, conn, database, unionTables)
}

// metricNameTypesOf reads tables' MetricName types.
func metricNameTypesOf(ctx context.Context, t *testing.T, conn driver.Conn, database string, tables []string) map[string]string {
	t.Helper()
	names := make([]chsql.Frag, 0, len(tables))
	for _, table := range tables {
		names = append(names, chsql.Lit(table))
	}
	query, args := chsql.NewQuery().
		Select(chsql.Col("table"), chsql.Col("type")).
		From(chsql.Qual("system", "columns")).
		Where(chsql.And(
			chsql.Eq(chsql.Col("database"), chsql.Lit(database)),
			chsql.In(chsql.Col("table"), names...),
			chsql.Eq(chsql.Col("name"), chsql.Lit("MetricName")),
		)).
		Build()
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		t.Fatalf("query MetricName types: %v", err)
	}
	defer func() { _ = rows.Close() }()
	types := map[string]string{}
	for rows.Next() {
		var table, typ string
		if err := rows.Scan(&table, &typ); err != nil {
			t.Fatalf("scan MetricName type: %v", err)
		}
		types[table] = typ
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read MetricName types: %v", err)
	}
	return types
}

// assertMetricNameTypes fails unless each union table carries the type want
// gives it.
func assertMetricNameTypes(ctx context.Context, t *testing.T, conn driver.Conn, database string, want map[string]string) {
	t.Helper()
	got := metricNameTypesIn(ctx, t, conn, database)
	for _, table := range unionTables {
		if got[table] != want[table] {
			t.Errorf("%s MetricName type = %q, want %q; all: %v", table, got[table], want[table], got)
		}
	}
}

// oneType maps every union table to typ.
func oneType(typ string) map[string]string {
	out := map[string]string{}
	for _, table := range unionTables {
		out[table] = typ
	}
	return out
}

// countUpOverGaugeAndSum runs the shape every failing query in the e2e run
// had: the gauge+sum merge() union, filtered on MetricName in PREWHERE.
// ClickHouse answers it only when both tables share the MetricName type.
func countUpOverGaugeAndSum(ctx context.Context, t *testing.T, conn driver.Conn) uint64 {
	t.Helper()
	query, args := chsql.NewQuery().
		Select(chsql.Call("count")).
		From(chsql.Call("merge", chsql.Call("currentDatabase"),
			chsql.InlineLit("^(otel_metrics_gauge|otel_metrics_sum)$"))).
		Prewhere(chsql.Eq(chsql.Col("MetricName"), chsql.Lit(upSampleName))).
		Build()
	var n uint64
	if err := conn.QueryRow(ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("PREWHERE MetricName over merge(gauge|sum): %v", err)
	}
	return n
}

func execAll(ctx context.Context, t *testing.T, conn driver.Conn, stmts ...string) {
	t.Helper()
	for _, stmt := range stmts {
		if err := conn.Exec(ctx, stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
}

// TestApply_CollectorWonSumTable replays the e2e run's startup order: the
// collector's exporter created otel_metrics_sum (MetricName String) and wrote
// to it before cerberus's auto-create reached it, and cerberus created the
// other tables. The union tables must end with one MetricName type, and the
// gauge+sum merge() union must answer a PREWHERE MetricName filter, including
// the row the collector wrote.
func TestApply_CollectorWonSumTable(t *testing.T) {
	forEachImage(t, func(t *testing.T, conn driver.Conn, database string) {
		ctx, cancel := context.WithTimeout(context.Background(), metricNameTypeTestTimeout)
		defer cancel()

		execAll(ctx, t, conn, stockCollectorSumDDL, stockSumUpRow)
		if err := ddl.ApplyWithConfig(ctx, conn, ddl.Config{Database: database}, []ddl.Signal{ddl.Metrics}); err != nil {
			t.Fatalf("apply metrics schema: %v", err)
		}
		assertMetricNameTypes(ctx, t, conn, database, oneType(lcString))
		if got := countUpOverGaugeAndSum(ctx, t, conn); got != wantUpSamples {
			t.Errorf("up samples over merge(gauge|sum) = %d, want %d", got, wantUpSamples)
		}
	})
}

// TestApply_CollectorWonMostTables covers cerberus starting next to a
// collector that already created gauge, sum and histogram: they agree, so
// nothing is retyped.
func TestApply_CollectorWonMostTables(t *testing.T) {
	forEachImage(t, func(t *testing.T, conn driver.Conn, database string) {
		ctx, cancel := context.WithTimeout(context.Background(), metricNameTypeTestTimeout)
		defer cancel()

		execAll(ctx, t, conn, stockCollectorGaugeDDL, stockCollectorSumDDL, stockCollectorHistogramDDL, stockSumUpRow)
		if err := ddl.ApplyWithConfig(ctx, conn, ddl.Config{Database: database}, []ddl.Signal{ddl.Metrics}); err != nil {
			t.Fatalf("apply metrics schema: %v", err)
		}
		assertMetricNameTypes(ctx, t, conn, database, oneType(plainString))
		if got := countUpOverGaugeAndSum(ctx, t, conn); got != wantUpSamples {
			t.Errorf("up samples over merge(gauge|sum) = %d, want %d", got, wantUpSamples)
		}
	})
}

// TestApply_RetypeDoesNotWaitOnItsMutation stops merges on the collector's
// sum table, so the mutation a retype starts cannot finish. The apply must
// return anyway, with the sum table retyped and its rows still answering.
func TestApply_RetypeDoesNotWaitOnItsMutation(t *testing.T) {
	forEachImage(t, func(t *testing.T, conn driver.Conn, database string) {
		ctx, cancel := context.WithTimeout(context.Background(), metricNameTypeTestTimeout)
		defer cancel()

		execAll(ctx, t, conn, stockCollectorSumDDL, stockSumUpRow, `SYSTEM STOP MERGES "otel"."otel_metrics_sum"`)
		defer execAll(ctx, t, conn, `SYSTEM START MERGES "otel"."otel_metrics_sum"`)
		applyCtx, applyCancel := context.WithTimeout(ctx, retypeNoWaitTimeout)
		defer applyCancel()
		if err := ddl.ApplyWithConfig(applyCtx, conn, ddl.Config{Database: database}, []ddl.Signal{ddl.Metrics}); err != nil {
			t.Fatalf("apply metrics schema with the retype mutation stalled: %v", err)
		}
		assertMetricNameTypes(ctx, t, conn, database, oneType(lcString))
		if got := countUpOverGaugeAndSum(ctx, t, conn); got != wantUpSamples {
			t.Errorf("up samples over merge(gauge|sum) = %d, want %d", got, wantUpSamples)
		}
	})
}

// TestApply_BlockedMinorityIsLeftAndWarned covers a collector-created sum
// table that something else reads MetricName on: cerberus's own projection,
// left by an earlier cerberus, or an operator's skip index. The apply leaves
// the table's type alone, warns naming the blocker, and still applies every
// signal.
func TestApply_BlockedMinorityIsLeftAndWarned(t *testing.T) {
	for _, tc := range []struct {
		name    string
		blocker string
		want    string
	}{
		{name: "projection", blocker: legacySeriesProjectionDDL, want: "otel_metrics_sum: read by projection proj_series"},
		{name: "skip_index", blocker: metricNameSkipIndexDDL, want: "otel_metrics_sum: read by skip index idx_metric_name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachImage(t, func(t *testing.T, conn driver.Conn, database string) {
				ctx, cancel := context.WithTimeout(context.Background(), metricNameTypeTestTimeout)
				defer cancel()
				logs := captureLog(t)

				execAll(ctx, t, conn, stockCollectorSumDDL, stockSumUpRow, tc.blocker)
				if err := ddl.ApplyWithConfig(ctx, conn, ddl.Config{Database: database}, ddl.All); err != nil {
					t.Fatalf("apply over a blocked mixed schema: %v", err)
				}
				assertMetricNameTypes(ctx, t, conn, database, map[string]string{
					"otel_metrics_gauge":     lcString,
					"otel_metrics_sum":       plainString,
					"otel_metrics_histogram": lcString,
				})
				for _, want := range []string{"level=WARN", tc.want, "otel_metrics_sum: String"} {
					if !strings.Contains(logs.String(), want) {
						t.Errorf("log lacks %q:\n%s", want, logs.String())
					}
				}
				tables := listTables(ctx, t, conn, database)
				for _, want := range []string{"otel_logs", "otel_traces"} {
					if !slices.Contains(tables, want) {
						t.Errorf("%s missing after the warned MetricName check: %v", want, tables)
					}
				}
			})
		})
	}
}

// replicatedLayout is one replicated or clustered layout the MetricName check
// reconciles without an operator step.
type replicatedLayout struct {
	name     string
	cfg      ddl.Config
	createDB string
	// engine is the engine the collector created its sum table with.
	engine string
	// physical names the sum table the collector created: the table the
	// check retypes.
	physical string
	// wrapped is set for the data-sharded layout, whose union tables are
	// Distributed wrappers over the `_local` tables.
	wrapped bool
}

// replicatedLayouts are the layouts #4553 only reported on: a Replicated
// database, ON CLUSTER with ReplicatedMergeTree, and data sharding over
// ReplicatedMergeTree `_local` tables.
func replicatedLayouts() []replicatedLayout {
	const replicatedEngine = "ReplicatedMergeTree('/clickhouse/tables/{shard}/{database}/{table}', '{replica}')"
	return []replicatedLayout{
		{
			name: "replicated_database",
			cfg: ddl.Config{Database: "otel_rdb", Cluster: replicatedTestCluster, DatabaseEngine: ddl.DatabaseEngine{
				Replicated: true, ReplicatedZooPath: "/clickhouse/databases/otel_rdb",
			}},
			createDB: `CREATE DATABASE otel_rdb ENGINE = Replicated('/clickhouse/databases/otel_rdb', '{shard}', '{replica}')`,
			engine:   "ReplicatedMergeTree",
			physical: "otel_metrics_sum",
		},
		{
			name:     "on_cluster_replicated_engine",
			cfg:      ddl.Config{Database: "otel_oc", Cluster: replicatedTestCluster, Engine: replicatedEngine},
			createDB: "CREATE DATABASE otel_oc",
			engine:   replicatedEngine,
			physical: "otel_metrics_sum",
		},
		{
			name:     "data_sharded",
			cfg:      ddl.Config{Database: "otel_ds", Cluster: replicatedTestCluster, Engine: replicatedEngine, DataShardCount: 2},
			createDB: "CREATE DATABASE otel_ds",
			engine:   replicatedEngine,
			physical: "otel_metrics_sum" + ddl.DataShardLocalSuffix,
			wrapped:  true,
		},
	}
}

// localUnionTables are the data-sharded layout's `_local` union tables.
func localUnionTables() []string {
	out := make([]string, 0, len(unionTables))
	for _, table := range unionTables {
		out = append(out, table+ddl.DataShardLocalSuffix)
	}
	return out
}

// waitMetricNameTypes polls until every table carries typ: a
// ReplicatedMergeTree replica applies a committed ALTER asynchronously.
func waitMetricNameTypes(ctx context.Context, t *testing.T, conn driver.Conn, database string, tables []string, typ string) {
	t.Helper()
	deadline := time.Now().Add(metricNameMetadataWait)
	for {
		got := metricNameTypesOf(ctx, t, conn, database, tables)
		ok := len(got) == len(tables)
		for _, table := range tables {
			ok = ok && got[table] == typ
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("MetricName types = %v, want %s on %v", got, typ, tables)
		}
		time.Sleep(metricNameMetadataPoll)
	}
}

// metricNameMutations counts the mutations of MetricName ever started on
// table, and how many are not done.
func metricNameMutations(ctx context.Context, t *testing.T, conn driver.Conn, database, table string) (started, running uint64) {
	t.Helper()
	query, args := chsql.NewQuery().
		Select(chsql.Call("count"), chsql.Call("countIf", chsql.Not(chsql.Col("is_done")))).
		From(chsql.Qual("system", "mutations")).
		Where(chsql.And(
			chsql.Eq(chsql.Col("database"), chsql.Lit(database)),
			chsql.Eq(chsql.Col("table"), chsql.Lit(table)),
			chsql.Call("position", chsql.Col("command"), chsql.Lit("`MetricName`")),
		)).Build()
	if err := conn.QueryRow(ctx, query, args...).Scan(&started, &running); err != nil {
		t.Fatalf("read MetricName mutations: %v", err)
	}
	return started, running
}

// countUpOverMerge runs countUpOverGaugeAndSum's query over database.
func countUpOverMerge(ctx context.Context, t *testing.T, conn driver.Conn, database string) uint64 {
	t.Helper()
	query, args := chsql.NewQuery().
		Select(chsql.Call("count")).
		From(chsql.Call("merge", chsql.Lit(database), chsql.InlineLit("^(otel_metrics_gauge|otel_metrics_sum)$"))).
		Prewhere(chsql.Eq(chsql.Col("MetricName"), chsql.Lit(upSampleName))).
		Build()
	var n uint64
	if err := conn.QueryRow(ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("PREWHERE MetricName over merge(gauge|sum): %v", err)
	}
	return n
}

const (
	// metricNameMetadataWait bounds how long a replica takes to apply a
	// committed ALTER's metadata.
	metricNameMetadataWait = 30 * time.Second
	metricNameMetadataPoll = 200 * time.Millisecond
	// followUpTimeout bounds a follow-up once merges run again: several of
	// its 10 s polls.
	followUpTimeout = 2 * time.Minute
	// noPrewhereOverDistributed is the server on which merge() over
	// Distributed tables refuses PREWHERE whatever the types.
	noPrewhereOverDistributed = "24.8-alpine"
)

// TestApply_ReplicatedLayoutsReconcileWithoutWaiting covers each replicated
// or clustered layout with a collector-typed sum table (`MetricName String`,
// one row) whose merges are stopped, so the retype's mutation cannot finish.
// The full apply must return well inside retypeNoWaitTimeout, with every
// union table (and, under data sharding, every wrapper) on one type, the
// gauge+sum PREWHERE union answering, and the sum table's own ALTERs held in
// the follow-up. An apply rerun mid-mutation, as after a restart, must not
// start a second mutation. Once merges run again, the follow-up adds the
// held catalog projections.
func TestApply_ReplicatedLayoutsReconcileWithoutWaiting(t *testing.T) {
	for _, tc := range replicatedLayouts() {
		t.Run(tc.name, func(t *testing.T) {
			for _, image := range metricNameImages {
				version := image[strings.LastIndex(image, ":")+1:]
				t.Run(version, func(t *testing.T) {
					conn := startClickHouseReplicatedImage(t, image)
					ctx, cancel := context.WithTimeout(context.Background(), 2*metricNameTypeTestTimeout)
					defer cancel()
					db := tc.cfg.Database
					collector := strings.NewReplacer(
						`"otel".`, `"`+db+`".`,
						`"otel_metrics_sum"`, `"`+tc.physical+`"`,
						"ENGINE = MergeTree()", "ENGINE = "+tc.engine,
					)
					sum := `"` + db + `"."` + tc.physical + `"`
					execAll(ctx, t, conn, tc.createDB,
						collector.Replace(stockCollectorSumDDL), collector.Replace(stockSumUpRow),
						"SYSTEM STOP MERGES "+sum)
					merging := false
					defer func() {
						if !merging {
							execAll(ctx, t, conn, "SYSTEM START MERGES "+sum)
						}
					}()

					first := applyWithin(ctx, t, conn, tc.cfg)
					if got := first.Tables(); !slices.Equal(got, []string{tc.physical}) {
						t.Fatalf("follow-up tables = %v, want [%s]", got, tc.physical)
					}
					physical := unionTables
					if tc.wrapped {
						physical = localUnionTables()
						waitMetricNameTypes(ctx, t, conn, db, unionTables, lcString)
					}
					waitMetricNameTypes(ctx, t, conn, db, physical, lcString)
					if !tc.wrapped || version != noPrewhereOverDistributed {
						if got := countUpOverMerge(ctx, t, conn, db); got != wantUpSamples {
							t.Errorf("up samples over merge(gauge|sum) = %d, want %d", got, wantUpSamples)
						}
					}
					if create := createTableQuery(ctx, t, conn, db, tc.physical); strings.Contains(create, "PROJECTION") {
						t.Fatalf("the apply added a projection to the table it retyped:\n%s", create)
					}
					if started, running := metricNameMutations(ctx, t, conn, db, tc.physical); started != 1 || running != 1 {
						t.Fatalf("MetricName mutations on %s: %d started, %d running; want 1 running", tc.physical, started, running)
					}

					// A restart mid-mutation: the rerun detects the running
					// mutation instead of starting another, and holds the
					// table's ALTERs again.
					rerun := applyWithin(ctx, t, conn, tc.cfg)
					if got := rerun.Tables(); !slices.Equal(got, []string{tc.physical}) {
						t.Fatalf("rerun follow-up tables = %v, want [%s]", got, tc.physical)
					}
					if started, _ := metricNameMutations(ctx, t, conn, db, tc.physical); started != 1 {
						t.Fatalf("the rerun started another MetricName mutation: %d in all", started)
					}

					execAll(ctx, t, conn, "SYSTEM START MERGES "+sum)
					merging = true
					runCtx, runCancel := context.WithTimeout(ctx, followUpTimeout)
					defer runCancel()
					var last []string
					rerun.Run(runCtx, conn, func(pending []string) { last = pending })
					if last != nil {
						t.Fatalf("follow-up still waiting on %v after %s", last, followUpTimeout)
					}
					create := createTableQuery(ctx, t, conn, db, tc.physical)
					for _, want := range []string{"PROJECTION proj_series", "PROJECTION proj_metric_metadata", "INDEX idx_agg_temporality"} {
						if !strings.Contains(create, want) {
							t.Errorf("after the follow-up, %s lacks %q:\n%s", tc.physical, want, create)
						}
					}
					tables := listTables(ctx, t, conn, db)
					for _, want := range []string{"otel_logs", "otel_traces"} {
						if !slices.Contains(tables, want) {
							t.Errorf("%s missing after the apply: %v", want, tables)
						}
					}
				})
			}
		})
	}
}

// applyWithin runs the full apply under retypeNoWaitTimeout and fails the
// test if it does not return in time: an apply that waited on the retype's
// stalled mutation would run into the deadline.
func applyWithin(ctx context.Context, t *testing.T, conn driver.Conn, cfg ddl.Config) ddl.FollowUp {
	t.Helper()
	applyCtx, applyCancel := context.WithTimeout(ctx, retypeNoWaitTimeout)
	defer applyCancel()
	start := time.Now()
	followUp, err := ddl.ApplyWithFollowUp(applyCtx, conn, cfg, ddl.All)
	if err != nil {
		t.Fatalf("apply with the retype mutation stalled, after %s: %v", time.Since(start), err)
	}
	return followUp
}
