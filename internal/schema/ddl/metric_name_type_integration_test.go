//go:build integration

package ddl_test

import (
	"context"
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
)

const (
	metricNameTypeTestTimeout = 2 * time.Minute
	upSampleName              = "up"
	wantUpSamples             = 1
)

// metricsTables are the five default metrics table names.
var metricsTables = []string{
	"otel_metrics_gauge",
	"otel_metrics_sum",
	"otel_metrics_histogram",
	"otel_metrics_exponential_histogram",
	"otel_metrics_summary",
}

// metricNameTypesIn reads every metrics table's MetricName type.
func metricNameTypesIn(ctx context.Context, t *testing.T, conn driver.Conn, database string) map[string]string {
	t.Helper()
	names := make([]chsql.Frag, 0, len(metricsTables))
	for _, table := range metricsTables {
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

// assertOneMetricNameType fails unless every metrics table exists with the
// MetricName type want.
func assertOneMetricNameType(ctx context.Context, t *testing.T, conn driver.Conn, database, want string) {
	t.Helper()
	types := metricNameTypesIn(ctx, t, conn, database)
	for _, table := range metricsTables {
		if got, ok := types[table]; !ok || got != want {
			t.Errorf("%s MetricName type = %q (present %v), want %q; all: %v", table, got, ok, want, types)
		}
	}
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

// projectionsOn returns the names of the projections table carries.
func projectionsOn(ctx context.Context, t *testing.T, conn driver.Conn, database, table string) []string {
	t.Helper()
	query, args := chsql.NewQuery().
		Select(chsql.Col("name")).
		From(chsql.Qual("system", "projections")).
		Where(chsql.And(
			chsql.Eq(chsql.Col("database"), chsql.Lit(database)),
			chsql.Eq(chsql.Col("table"), chsql.Lit(table)),
		)).
		OrderBy(chsql.Col("name"), false).
		Build()
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		t.Fatalf("query projections: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan projection: %v", err)
		}
		names = append(names, name)
	}
	return names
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
// other four tables. Every metrics table must end with one MetricName type,
// and the gauge+sum merge() union must answer a PREWHERE MetricName filter,
// including the row the collector wrote.
func TestApply_CollectorWonSumTable(t *testing.T) {
	conn, database := startClickHouse(t)
	ctx, cancel := context.WithTimeout(context.Background(), metricNameTypeTestTimeout)
	defer cancel()

	execAll(ctx, t, conn, stockCollectorSumDDL, stockSumUpRow)
	if err := ddl.ApplyWithConfig(ctx, conn, ddl.Config{Database: database}, []ddl.Signal{ddl.Metrics}); err != nil {
		t.Fatalf("apply metrics schema: %v", err)
	}
	assertOneMetricNameType(ctx, t, conn, database, "LowCardinality(String)")
	if got := countUpOverGaugeAndSum(ctx, t, conn); got != wantUpSamples {
		t.Errorf("up samples over merge(gauge|sum) = %d, want %d", got, wantUpSamples)
	}
}

// TestApply_CollectorWonMostTables covers cerberus starting next to a
// collector that already created gauge, sum and histogram: the two tables
// cerberus adds take the collector's MetricName String, and the collector's
// tables keep theirs.
func TestApply_CollectorWonMostTables(t *testing.T) {
	conn, database := startClickHouse(t)
	ctx, cancel := context.WithTimeout(context.Background(), metricNameTypeTestTimeout)
	defer cancel()

	execAll(ctx, t, conn, stockCollectorGaugeDDL, stockCollectorSumDDL, stockCollectorHistogramDDL, stockSumUpRow)
	if err := ddl.ApplyWithConfig(ctx, conn, ddl.Config{Database: database}, []ddl.Signal{ddl.Metrics}); err != nil {
		t.Fatalf("apply metrics schema: %v", err)
	}
	assertOneMetricNameType(ctx, t, conn, database, "String")
	if got := countUpOverGaugeAndSum(ctx, t, conn); got != wantUpSamples {
		t.Errorf("up samples over merge(gauge|sum) = %d, want %d", got, wantUpSamples)
	}
}

// TestApply_RepairsMixedSchemaWithProjections covers a mixed schema an
// earlier cerberus left behind: it lost the sum table to the collector and
// then added its catalog projection to it. ClickHouse refuses to retype a
// column a projection reads, so the apply must drop the projection, retype,
// and re-add every catalog projection.
func TestApply_RepairsMixedSchemaWithProjections(t *testing.T) {
	conn, database := startClickHouse(t)
	ctx, cancel := context.WithTimeout(context.Background(), metricNameTypeTestTimeout)
	defer cancel()

	execAll(ctx, t, conn, stockCollectorSumDDL, stockSumUpRow, legacySeriesProjectionDDL)
	if err := ddl.ApplyWithConfig(ctx, conn, ddl.Config{Database: database}, []ddl.Signal{ddl.Metrics}); err != nil {
		t.Fatalf("apply metrics schema over a mixed schema: %v", err)
	}
	assertOneMetricNameType(ctx, t, conn, database, "LowCardinality(String)")
	if got := countUpOverGaugeAndSum(ctx, t, conn); got != wantUpSamples {
		t.Errorf("up samples over merge(gauge|sum) = %d, want %d", got, wantUpSamples)
	}
	got := projectionsOn(ctx, t, conn, database, "otel_metrics_sum")
	want := []string{"proj_metric_metadata", "proj_series"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("otel_metrics_sum projections = %v, want %v", got, want)
	}
}
