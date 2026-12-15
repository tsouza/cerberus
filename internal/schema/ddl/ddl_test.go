package ddl

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/schema"
)

// TestRenderSignal_Metrics checks all five metrics templates render with
// the right table names + engine + database substituted in, followed by the
// curated registry's idempotent ADD PROJECTION ALTERs — proj_series +
// proj_metric_metadata on each of the gauge/sum/histogram/exponential
// histogram catalog tables —
// and the AggregationTemporality skip-index ALTERs on the sum/histogram
// tables (see renderAddTemporalityIndex, issue #2458).
func TestRenderSignal_Metrics(t *testing.T) {
	cfg := Config{}.withDefaults()

	stmts, err := renderSignal(cfg, Metrics)
	if err != nil {
		t.Fatalf("renderSignal(Metrics): %v", err)
	}
	// 5 CREATE TABLE + (4 catalog tables × 2 curated projections) ADD
	// PROJECTION + (2 temporality-bearing tables) ADD INDEX + (3 merge()
	// tables) stored-`le` ADD INDEX and MATERIALIZE INDEX.
	const wantCreates = 5
	const wantTemporalityIndex = 2
	const wantCatalogTables = 4
	const wantLeIndex = 3 * 2
	wantProj := wantCatalogTables * len(metricCatalogProjections)
	if got, want := len(stmts), wantCreates+wantProj+wantTemporalityIndex+wantLeIndex; got != want {
		t.Fatalf("metrics: got %d statements, want %d", got, want)
	}
	leIndex := stmts[wantCreates+wantProj+wantTemporalityIndex:]
	for i, table := range []string{"otel_metrics_gauge", "otel_metrics_sum", "otel_metrics_histogram"} {
		wantAdd := "ALTER TABLE default." + table + " ADD INDEX IF NOT EXISTS idx_attr_le " +
			"if(mapContainsKey(`Attributes`, 'le') OR mapContainsKey(`ResourceAttributes`, 'le'), `MetricName`, '') " +
			"TYPE set(0) GRANULARITY 1"
		if got := leIndex[2*i]; got != wantAdd {
			t.Errorf("stored-le ADD INDEX on %s:\n got %s\nwant %s", table, got, wantAdd)
		}
		wantMaterialize := "ALTER TABLE default." + table + " MATERIALIZE INDEX idx_attr_le"
		if got := leIndex[2*i+1]; got != wantMaterialize {
			t.Errorf("stored-le MATERIALIZE INDEX on %s:\n got %s\nwant %s", table, got, wantMaterialize)
		}
	}
	wantTables := []string{
		"otel_metrics_gauge",
		"otel_metrics_sum",
		"otel_metrics_histogram",
		"otel_metrics_exponential_histogram",
		"otel_metrics_summary",
	}
	for i, stmt := range stmts[:wantCreates] {
		if !strings.Contains(stmt, "CREATE TABLE IF NOT EXISTS") {
			t.Errorf("metrics[%d]: missing IF NOT EXISTS:\n%s", i, stmt)
		}
		if !strings.Contains(stmt, wantTables[i]) {
			t.Errorf("metrics[%d]: missing table %q in:\n%s", i, wantTables[i], stmt)
		}
		if !strings.Contains(stmt, "MergeTree()") {
			t.Errorf("metrics[%d]: missing default MergeTree() engine", i)
		}
		if strings.Contains(stmt, "ON CLUSTER") {
			t.Errorf("metrics[%d]: empty cluster should not render ON CLUSTER", i)
		}
		if strings.Contains(stmt, "TTL toDateTime") {
			t.Errorf("metrics[%d]: zero TTL should not render TTL clause", i)
		}
	}
	// The projection ALTERs follow the CREATEs, grouped per catalog table in
	// gauge/sum/histogram/exponential-histogram order, each table carrying
	// every registry entry in registry order. CREATE precedes ALTER so the
	// ALTER never races a missing table.
	catalogTables := []string{"otel_metrics_gauge", "otel_metrics_sum", "otel_metrics_histogram", "otel_metrics_exponential_histogram"}
	proj := stmts[wantCreates:]
	idx := 0
	for _, table := range catalogTables {
		for _, p := range metricCatalogProjections {
			stmt := proj[idx]
			wantPrefix := "ALTER TABLE default." + table +
				" ADD PROJECTION IF NOT EXISTS " + p.name + " "
			if !strings.HasPrefix(stmt, wantPrefix) {
				t.Errorf("metrics projection[%d]: got %q, want prefix %q", idx, stmt, wantPrefix)
			}
			if !strings.Contains(stmt, "max(`TimeUnix`)") {
				t.Errorf("metrics projection[%d]: missing max(TimeUnix) aggregate in:\n%s", idx, stmt)
			}
			if strings.Contains(stmt, "ON CLUSTER") {
				t.Errorf("metrics projection[%d]: empty cluster should not render ON CLUSTER", idx)
			}
			idx++
		}
	}
	// Pin the two distinct projection bodies so a registry shape regression is
	// caught here, not only at routing time.
	all := strings.Join(proj, "\n")
	if !strings.Contains(all, "ADD PROJECTION IF NOT EXISTS proj_series "+
		"(SELECT `MetricName`, `Attributes`, max(`TimeUnix`) GROUP BY `MetricName`, `Attributes`)") {
		t.Errorf("missing proj_series body in:\n%s", all)
	}
	// gauge/histogram have no IsMonotonic column, so their proj_metric_metadata
	// body stays the plain (MetricName, description, unit, TimeUnix) shape.
	if !strings.Contains(all, "ADD PROJECTION IF NOT EXISTS proj_metric_metadata "+
		"(SELECT `MetricName`, any(`MetricDescription`), any(`MetricUnit`), max(`TimeUnix`) GROUP BY `MetricName`)") {
		t.Errorf("missing plain proj_metric_metadata body in:\n%s", all)
	}
	// otel_metrics_sum is the only catalog table with an IsMonotonic column
	// (see isMonotonicColumn's doc comment) — its proj_metric_metadata body
	// must carry any(IsMonotonic) so the counter/gauge split filter
	// (internal/api/prom/metadata.go) can route to this projection via an
	// aggregate HAVING predicate instead of falling back to a raw WHERE
	// IsMonotonic full scan. A regression here silently reintroduces the
	// full-table-scan bug even though the plain-body assertion above still
	// passes (gauge/histogram still render it).
	sumIdx := len(catalogTables[:1]) * len(metricCatalogProjections) // gauge's entries precede sum's
	sumStmts := proj[sumIdx : sumIdx+len(metricCatalogProjections)]
	sumAll := strings.Join(sumStmts, "\n")
	if !strings.Contains(sumAll, "ADD PROJECTION IF NOT EXISTS proj_metric_metadata "+
		"(SELECT `MetricName`, any(`MetricDescription`), any(`MetricUnit`), max(`TimeUnix`), any(`IsMonotonic`) GROUP BY `MetricName`)") {
		t.Errorf("otel_metrics_sum proj_metric_metadata body missing any(IsMonotonic) widening:\n%s", sumAll)
	}
	gaugeAll := strings.Join(proj[:sumIdx], "\n")
	if strings.Contains(gaugeAll, "IsMonotonic") {
		t.Errorf("otel_metrics_gauge projections must not reference IsMonotonic (no such column):\n%s", gaugeAll)
	}
	histIdx := sumIdx + len(metricCatalogProjections)
	histAll := strings.Join(proj[histIdx:histIdx+len(metricCatalogProjections)], "\n")
	if strings.Contains(histAll, "IsMonotonic") {
		t.Errorf("otel_metrics_histogram projections must not reference IsMonotonic (no such column):\n%s", histAll)
	}
	expIdx := histIdx + len(metricCatalogProjections)
	expAll := strings.Join(proj[expIdx:expIdx+len(metricCatalogProjections)], "\n")
	if strings.Contains(expAll, "IsMonotonic") {
		t.Errorf("otel_metrics_exponential_histogram projections must not reference IsMonotonic (no such column):\n%s", expAll)
	}

	// The temporality skip-index ALTERs trail the projection ALTERs, one per
	// temporality-bearing table in sum-then-histogram order — see #2458.
	tempIdx := stmts[wantCreates+wantProj : wantCreates+wantProj+wantTemporalityIndex]
	if len(tempIdx) != wantTemporalityIndex {
		t.Fatalf("metrics temporality index: got %d statements, want %d", len(tempIdx), wantTemporalityIndex)
	}
	wantTempTables := []string{"otel_metrics_sum", "otel_metrics_histogram"}
	for i, table := range wantTempTables {
		want := "ALTER TABLE default." + table +
			" ADD INDEX IF NOT EXISTS idx_agg_temporality `AggregationTemporality` TYPE minmax GRANULARITY 1"
		if tempIdx[i] != want {
			t.Errorf("metrics temporality index[%d]: got %q, want %q", i, tempIdx[i], want)
		}
	}
}

// TestRenderSignal_Logs checks the single logs template renders with the
// v0.152.0 schema shape: no TimestampTime column, the new partition/order
// keys, the materialized resource-attribute columns, and the bloom-filter
// index branch (HasFullTextSearch=false — the text-index branch needs
// ClickHouse >= 26.2).
func TestRenderSignal_Logs(t *testing.T) {
	cfg := Config{}.withDefaults()
	stmts, err := renderSignal(cfg, Logs)
	if err != nil {
		t.Fatalf("renderSignal(Logs): %v", err)
	}
	// CREATE TABLE + the curated Body codec ALTER (issue #2768).
	if got, want := len(stmts), 2; got != want {
		t.Fatalf("logs: got %d statements, want %d", got, want)
	}
	wantCodec := "ALTER TABLE default.otel_logs MODIFY COLUMN IF EXISTS `Body` CODEC(ZSTD(3))"
	if stmts[1] != wantCodec {
		t.Errorf("logs Body codec:\ngot  %s\nwant %s", stmts[1], wantCodec)
	}
	logs := stmts[0]
	if !strings.Contains(logs, "otel_logs") {
		t.Errorf("logs: missing table name in:\n%s", logs)
	}
	if !strings.Contains(logs, "CREATE TABLE IF NOT EXISTS") {
		t.Errorf("logs: missing IF NOT EXISTS")
	}
	if strings.Contains(logs, "TimestampTime") {
		t.Errorf("logs: TimestampTime column was removed upstream in v0.150.0 and must not render:\n%s", logs)
	}
	if !strings.Contains(logs, "PARTITION BY toDate(Timestamp)") {
		t.Errorf("logs: missing PARTITION BY toDate(Timestamp):\n%s", logs)
	}
	if !strings.Contains(logs, "ORDER BY (toStartOfFiveMinutes(Timestamp), ServiceName, Timestamp)") {
		t.Errorf("logs: missing v0.152.0 ORDER BY key:\n%s", logs)
	}
	if strings.Contains(logs, "PRIMARY KEY") {
		t.Errorf("logs: v0.152.0 schema carries no explicit PRIMARY KEY:\n%s", logs)
	}
	// The 8 materialized resource-attribute columns introduced upstream.
	for _, col := range []string{
		"`__otel_materialized_k8s.cluster.name`",
		"`__otel_materialized_k8s.container.name`",
		"`__otel_materialized_k8s.deployment.name`",
		"`__otel_materialized_k8s.namespace.name`",
		"`__otel_materialized_k8s.node.name`",
		"`__otel_materialized_k8s.pod.name`",
		"`__otel_materialized_k8s.pod.uid`",
		"`__otel_materialized_deployment.environment.name`",
	} {
		if !strings.Contains(logs, col) {
			t.Errorf("logs: missing materialized column %s:\n%s", col, logs)
		}
	}
	// HasFullTextSearch=false renders the bloom-filter index branch, not
	// the TYPE text() branch (which needs ClickHouse >= 26.2).
	if !strings.Contains(logs, "INDEX idx_trace_id TraceId TYPE bloom_filter(0.001) GRANULARITY 1") {
		t.Errorf("logs: missing bloom_filter trace-id index:\n%s", logs)
	}
	if !strings.Contains(logs, "INDEX idx_lower_body lower(Body) TYPE tokenbf_v1(32768, 3, 0) GRANULARITY 8") {
		t.Errorf("logs: missing tokenbf_v1 body index:\n%s", logs)
	}
	if strings.Contains(logs, "TYPE text(") {
		t.Errorf("logs: full-text-search index branch must not render with HasFullTextSearch=false:\n%s", logs)
	}
}

// TestRenderSignal_Traces checks the four traces statements render — the
// spans table, the trace_id_ts lookup table, its materialized view, and the
// curated Duration codec ALTER (issue #2768).
func TestRenderSignal_Traces(t *testing.T) {
	cfg := Config{}.withDefaults()
	stmts, err := renderSignal(cfg, Traces)
	if err != nil {
		t.Fatalf("renderSignal(Traces): %v", err)
	}
	if got, want := len(stmts), 4; got != want {
		t.Fatalf("traces: got %d statements, want %d", got, want)
	}
	if !strings.Contains(stmts[0], "CREATE TABLE IF NOT EXISTS") || !strings.Contains(stmts[0], "otel_traces") {
		t.Errorf("traces[0]: missing spans-table CREATE:\n%s", stmts[0])
	}
	if !strings.Contains(stmts[1], "otel_traces_trace_id_ts") {
		t.Errorf("traces[1]: missing trace_id_ts lookup table:\n%s", stmts[1])
	}
	if !strings.Contains(stmts[2], "CREATE MATERIALIZED VIEW IF NOT EXISTS") {
		t.Errorf("traces[2]: missing MV CREATE:\n%s", stmts[2])
	}
	if !strings.Contains(stmts[2], "otel_traces_trace_id_ts_mv") {
		t.Errorf("traces[2]: missing MV name:\n%s", stmts[2])
	}
	// The MV body should reference the spans table in its FROM clause.
	if !strings.Contains(stmts[2], `FROM "default"."otel_traces"`) {
		t.Errorf("traces[2]: MV should select FROM the spans table:\n%s", stmts[2])
	}
	wantCodec := "ALTER TABLE default.otel_traces MODIFY COLUMN IF EXISTS `Duration` CODEC(GCD, ZSTD(1))"
	if stmts[3] != wantCodec {
		t.Errorf("traces Duration codec:\ngot  %s\nwant %s", stmts[3], wantCodec)
	}
}

// TestRenderSignal_LogsSettings pins that LogsSettings (cerberus issue #2774
// — chopt's map_bucketed_serialization) lands in the logs table's SETTINGS
// tail, continuing the baked `index_granularity=..., ttl_only_drop_parts=1`
// clause rather than opening a second one.
func TestRenderSignal_LogsSettings(t *testing.T) {
	cfg := Config{
		LogsSettings: []schema.KV{{Key: "map_serialization_version", Value: "with_buckets"}},
	}.withDefaults()
	stmts, err := renderSignal(cfg, Logs)
	if err != nil {
		t.Fatalf("renderSignal(Logs): %v", err)
	}
	logs := stmts[0]
	if !strings.Contains(logs, "ttl_only_drop_parts = 1, map_serialization_version = 'with_buckets'") {
		t.Errorf("logs: LogsSettings not appended after the baked SETTINGS tail:\n%s", logs)
	}
}

// TestRenderSignal_TracesSettings pins that TracesSettings lands ONLY on the
// spans table ([0]) — never the trace_id_ts lookup table ([1], no Map column
// to bucket) or its materialized view ([2], no SETTINGS tail upstream).
func TestRenderSignal_TracesSettings(t *testing.T) {
	cfg := Config{
		TracesSettings: []schema.KV{{Key: "map_serialization_version", Value: "with_buckets"}},
	}.withDefaults()
	stmts, err := renderSignal(cfg, Traces)
	if err != nil {
		t.Fatalf("renderSignal(Traces): %v", err)
	}
	if !strings.Contains(stmts[0], "map_serialization_version = 'with_buckets'") {
		t.Errorf("traces[0] (spans): missing TracesSettings:\n%s", stmts[0])
	}
	if strings.Contains(stmts[1], "map_serialization_version") {
		t.Errorf("traces[1] (trace_id_ts lookup): must not carry TracesSettings (no Map column):\n%s", stmts[1])
	}
	if strings.Contains(stmts[2], "map_serialization_version") {
		t.Errorf("traces[2] (MV): must not carry TracesSettings:\n%s", stmts[2])
	}
}

// TestRenderSignal_MapBucketedSerializationExcludesMetrics pins the
// deliberate exclusion at the heart of cerberus issue #2774's scoping: the
// per-table LogsSettings/TracesSettings fields have no metrics counterpart —
// a metrics render path only ever reads the generic Settings, so there is no
// way for the bucketed-serialization setting to reach a metrics table at all.
func TestRenderSignal_MapBucketedSerializationExcludesMetrics(t *testing.T) {
	cfg := Config{
		LogsSettings:   []schema.KV{{Key: "map_serialization_version", Value: "with_buckets"}},
		TracesSettings: []schema.KV{{Key: "map_serialization_version", Value: "with_buckets"}},
	}.withDefaults()
	stmts, err := renderSignal(cfg, Metrics)
	if err != nil {
		t.Fatalf("renderSignal(Metrics): %v", err)
	}
	for i, stmt := range stmts {
		if strings.Contains(stmt, "map_serialization_version") {
			t.Errorf("metrics[%d]: must never carry map_serialization_version:\n%s", i, stmt)
		}
	}
}

// TestRenderSignal_CustomConfig exercises every Config override.
func TestRenderSignal_CustomConfig(t *testing.T) {
	cfg := Config{
		Database: "cerberus_test",
		Cluster:  "my_cluster",
		Engine:   "ReplicatedMergeTree('/clickhouse/{shard}/tables/{table}', '{replica}')",
		TTL:      TTL{Metrics: 48 * time.Hour, Logs: 48 * time.Hour, Traces: 48 * time.Hour},
		Tables: Tables{
			MetricsGauge:        "custom_gauge",
			MetricsSum:          "custom_sum",
			MetricsHistogram:    "custom_histogram",
			MetricsExpHistogram: "custom_exp_histogram",
			MetricsSummary:      "custom_summary",
			Logs:                "custom_logs",
			Traces:              "custom_traces",
		},
	}.withDefaults()

	for _, sig := range All {
		stmts, err := renderSignal(cfg, sig)
		if err != nil {
			t.Fatalf("renderSignal(%s): %v", sig, err)
		}
		for i, stmt := range stmts {
			if !strings.Contains(stmt, "cerberus_test") {
				t.Errorf("%s[%d]: custom database not rendered:\n%s", sig, i, stmt)
			}
			if !strings.Contains(stmt, "ON CLUSTER `my_cluster`") {
				t.Errorf("%s[%d]: cluster clause not rendered:\n%s", sig, i, stmt)
			}
		}
	}

	// Metrics + Logs + Traces table renders should include the custom
	// engine + a 48-hour TTL expression.
	metrics, _ := renderSignal(cfg, Metrics)
	for i, stmt := range metrics {
		// ADD PROJECTION ALTERs carry neither engine nor TTL — those live on
		// the CREATE TABLE statements only.
		if strings.HasPrefix(stmt, "ALTER TABLE") {
			continue
		}
		if !strings.Contains(stmt, "ReplicatedMergeTree") {
			t.Errorf("metrics[%d]: custom engine not rendered", i)
		}
		if !strings.Contains(stmt, "TTL toDateTime(TimeUnix) + toIntervalDay(2)") {
			t.Errorf("metrics[%d]: TTL not rendered:\n%s", i, stmt)
		}
	}
	logs, _ := renderSignal(cfg, Logs)
	if !strings.Contains(logs[0], "TTL toDateTime(Timestamp) + toIntervalDay(2)") {
		t.Errorf("logs: TTL not rendered:\n%s", logs[0])
	}
	traces, _ := renderSignal(cfg, Traces)
	if !strings.Contains(traces[0], "TTL toDateTime(Timestamp) + toIntervalDay(2)") {
		t.Errorf("traces[0]: TTL not rendered:\n%s", traces[0])
	}
	if !strings.Contains(traces[1], "TTL toDateTime(Start) + toIntervalDay(2)") {
		t.Errorf("traces[1]: TTL not rendered:\n%s", traces[1])
	}
}

// TestRenderSignal_ReplicatedDatabaseDefaultsToReplicatedMergeTree pins the
// prod-bug fix: a Replicated database does NOT auto-convert MergeTree, so with
// DatabaseEngine.Replicated set and no explicit Engine, the tables must render
// with the BARE ReplicatedMergeTree engine — no (path, replica) args, which a
// Replicated database rejects with code 36, and never plain MergeTree() — so
// the DATA actually replicates across replicas.
func TestRenderSignal_ReplicatedDatabaseDefaultsToReplicatedMergeTree(t *testing.T) {
	cfg := Config{
		DatabaseEngine: DatabaseEngine{
			Replicated:        true,
			ReplicatedZooPath: "/clickhouse/databases/otel",
		},
	}.withDefaults()

	for _, sig := range All {
		stmts, err := renderSignal(cfg, sig)
		if err != nil {
			t.Fatalf("renderSignal(%s): %v", sig, err)
		}
		for i, stmt := range stmts {
			// The trace_id_ts MV (traces[2]) has no engine of its own.
			if sig == Traces && i == 2 {
				continue
			}
			// ADD PROJECTION ALTERs inherit the table engine; they name none.
			if strings.HasPrefix(stmt, "ALTER TABLE") {
				continue
			}
			if !strings.Contains(stmt, "ReplicatedMergeTree") {
				t.Errorf("%s[%d]: want bare ReplicatedMergeTree engine in:\n%s", sig, i, stmt)
			}
			// No explicit args: a Replicated database rejects
			// ReplicatedMergeTree('...', '...') with code 36.
			if strings.Contains(stmt, "ReplicatedMergeTree(") {
				t.Errorf("%s[%d]: ReplicatedMergeTree must take NO args under a Replicated database:\n%s", sig, i, stmt)
			}
			if strings.Contains(stmt, "MergeTree()") {
				t.Errorf("%s[%d]: plain MergeTree() must not render under a Replicated database:\n%s", sig, i, stmt)
			}
		}
	}
}

// TestRenderSignal_ExplicitEngineWinsOverReplicated pins that an explicit
// Engine override beats the Replicated-database default — the operator's
// chosen engine string is used verbatim, not the derived ReplicatedMergeTree.
func TestRenderSignal_ExplicitEngineWinsOverReplicated(t *testing.T) {
	cfg := Config{
		Engine:         "ReplicatedReplacingMergeTree('/x/{shard}', '{replica}')",
		DatabaseEngine: DatabaseEngine{Replicated: true, ReplicatedZooPath: "/clickhouse/databases/otel"},
	}.withDefaults()

	metrics, _ := renderSignal(cfg, Metrics)
	for i, stmt := range metrics {
		// ADD PROJECTION ALTERs inherit the table engine; they name none.
		if strings.HasPrefix(stmt, "ALTER TABLE") {
			continue
		}
		if !strings.Contains(stmt, "ReplicatedReplacingMergeTree('/x/{shard}', '{replica}')") {
			t.Errorf("metrics[%d]: explicit engine override not honoured:\n%s", i, stmt)
		}
	}
}

// TestRenderSignal_UnknownSignal returns an error rather than panicking.
func TestRenderSignal_UnknownSignal(t *testing.T) {
	_, err := renderSignal(Config{}.withDefaults(), Signal(99))
	if err == nil {
		t.Fatalf("expected error for unknown signal, got nil")
	}
}

// TestTTLExpr_RoundingBuckets checks the TTL rounding logic that mirrors
// the upstream GenerateTTLExpr — round-up to day/hour/minute when the
// duration falls on a clean boundary. ttlExpr takes the bare retention
// column and wraps it in toDateTime(...) itself (via chsql.TableTTL), so
// the rendered clause is `TTL toDateTime(<col>) + toIntervalXxx(N)`.
func TestTTLExpr_RoundingBuckets(t *testing.T) {
	cases := []struct {
		name string
		ttl  time.Duration
		want string
	}{
		{"zero", 0, ""},
		{"1d", 24 * time.Hour, "TTL toDateTime(t) + toIntervalDay(1)"},
		{"2h", 2 * time.Hour, "TTL toDateTime(t) + toIntervalHour(2)"},
		{"30m", 30 * time.Minute, "TTL toDateTime(t) + toIntervalMinute(30)"},
		{"45s", 45 * time.Second, "TTL toDateTime(t) + toIntervalSecond(45)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Config{}.ttlExpr("t", tc.ttl, 0)
			if got != tc.want {
				t.Errorf("ttlExpr: got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRenderSignal_PerSignalTTL pins independent per-signal retention: a
// different TTL for metrics, logs, and traces lands on the right tables
// (and a zero for a signal emits no TTL), proving the signals don't share
// one global duration.
func TestRenderSignal_PerSignalTTL(t *testing.T) {
	cfg := Config{
		TTL: TTL{
			Metrics: 90 * 24 * time.Hour, // 90 days (not a whole week → stays days)
			Logs:    14 * 24 * time.Hour, // 14 days = 2 weeks → coarsest bucket is weeks
			Traces:  0,                   // no TTL on traces
		},
	}.withDefaults()

	metrics, _ := renderSignal(cfg, Metrics)
	for i, stmt := range metrics {
		// ADD PROJECTION ALTERs inherit retention from the table; no TTL clause.
		if strings.HasPrefix(stmt, "ALTER TABLE") {
			continue
		}
		if !strings.Contains(stmt, "TTL toDateTime(TimeUnix) + toIntervalDay(90)") {
			t.Errorf("metrics[%d]: want 90d TTL:\n%s", i, stmt)
		}
	}
	logs, _ := renderSignal(cfg, Logs)
	if !strings.Contains(logs[0], "TTL toDateTime(Timestamp) + toIntervalWeek(2)") {
		t.Errorf("logs: want 2-week TTL:\n%s", logs[0])
	}
	traces, _ := renderSignal(cfg, Traces)
	for i, stmt := range traces {
		if strings.Contains(stmt, "TTL toDateTime") {
			t.Errorf("traces[%d]: TTL=0 must emit no TTL clause:\n%s", i, stmt)
		}
	}
}

// TestRenderSignal_Tiering pins the hot/cold clause on every auto-created
// table: a configured Tiering volume + per-signal age emits
// `TTL <move> TO VOLUME '<v>', <retention> DELETE` in the ONE clause ClickHouse
// allows, on the right time column for each table. Without this rule a
// multi-volume storage_policy is inert — parts never leave the hot volume —
// which is the bug this fixture exists to keep fixed.
func TestRenderSignal_Tiering(t *testing.T) {
	const day = 24 * time.Hour
	cfg := Config{
		TTL: TTL{
			Metrics: 90 * day,
			Logs:    30 * day,
			Traces:  30 * day,
		},
		Tiering: Tiering{
			Volume:  "cold",
			Metrics: 14 * day, // 2 weeks → coarsest bucket is weeks
			Logs:    3 * day,
			Traces:  3 * day,
		},
	}.withDefaults()

	metrics, err := renderSignal(cfg, Metrics)
	if err != nil {
		t.Fatalf("renderSignal(Metrics): %v", err)
	}
	const wantMetrics = "TTL toDateTime(TimeUnix) + toIntervalWeek(2) TO VOLUME 'cold', " +
		"toDateTime(TimeUnix) + toIntervalDay(90) DELETE"
	for i, stmt := range metrics {
		// ADD PROJECTION ALTERs carry no TTL — those live on the table.
		if strings.HasPrefix(stmt, "ALTER TABLE") {
			continue
		}
		if !strings.Contains(stmt, wantMetrics) {
			t.Errorf("metrics[%d]: want tiered TTL %q:\n%s", i, wantMetrics, stmt)
		}
	}

	logs, err := renderSignal(cfg, Logs)
	if err != nil {
		t.Fatalf("renderSignal(Logs): %v", err)
	}
	const wantLogs = "TTL toDateTime(Timestamp) + toIntervalDay(3) TO VOLUME 'cold', " +
		"toDateTime(Timestamp) + toIntervalDay(30) DELETE"
	if !strings.Contains(logs[0], wantLogs) {
		t.Errorf("logs: want tiered TTL %q:\n%s", wantLogs, logs[0])
	}

	traces, err := renderSignal(cfg, Traces)
	if err != nil {
		t.Fatalf("renderSignal(Traces): %v", err)
	}
	// The spans table keys on Timestamp, the trace_id_ts lookup on Start —
	// both carry the same signal's move + delete ages.
	const wantSpans = "TTL toDateTime(Timestamp) + toIntervalDay(3) TO VOLUME 'cold', " +
		"toDateTime(Timestamp) + toIntervalDay(30) DELETE"
	if !strings.Contains(traces[0], wantSpans) {
		t.Errorf("traces[0]: want tiered TTL %q:\n%s", wantSpans, traces[0])
	}
	const wantLookup = "TTL toDateTime(Start) + toIntervalDay(3) TO VOLUME 'cold', " +
		"toDateTime(Start) + toIntervalDay(30) DELETE"
	if !strings.Contains(traces[1], wantLookup) {
		t.Errorf("traces[1]: want tiered TTL %q:\n%s", wantLookup, traces[1])
	}
}

// TestRenderSignal_TieringPerSignalOptional pins that tiering is per-signal:
// a signal with no move age keeps the retention-only clause it rendered before
// tiering existed, byte-for-byte, even while a sibling signal tiers.
func TestRenderSignal_TieringPerSignalOptional(t *testing.T) {
	const day = 24 * time.Hour
	cfg := Config{
		TTL:     TTL{Metrics: 90 * day, Logs: 30 * day},
		Tiering: Tiering{Volume: "cold", Metrics: 14 * day},
	}.withDefaults()

	logs, err := renderSignal(cfg, Logs)
	if err != nil {
		t.Fatalf("renderSignal(Logs): %v", err)
	}
	if strings.Contains(logs[0], "TO VOLUME") {
		t.Errorf("logs: no tiering age configured, must emit no TO VOLUME action:\n%s", logs[0])
	}
	if !strings.Contains(logs[0], "TTL toDateTime(Timestamp) + toIntervalDay(30)\n") {
		t.Errorf("logs: want the untouched retention-only clause:\n%s", logs[0])
	}
}

// TestRenderSignal_NoTieringUnchanged is the no-regression pin: with no
// Tiering configured the rendered DDL is IDENTICAL to what the same config
// produced before tiering existed — no stray DELETE keyword, no clause churn.
func TestRenderSignal_NoTieringUnchanged(t *testing.T) {
	cfg := Config{TTL: TTL{Metrics: 48 * time.Hour, Logs: 48 * time.Hour, Traces: 48 * time.Hour}}.withDefaults()
	for _, s := range []Signal{Metrics, Logs, Traces} {
		stmts, err := renderSignal(cfg, s)
		if err != nil {
			t.Fatalf("renderSignal(%s): %v", s, err)
		}
		for i, stmt := range stmts {
			if strings.Contains(stmt, "TO VOLUME") {
				t.Errorf("%s[%d]: no tiering configured, must emit no TO VOLUME action:\n%s", s, i, stmt)
			}
			if strings.Contains(stmt, "DELETE") {
				t.Errorf("%s[%d]: single-rule TTL must stay implicit-DELETE:\n%s", s, i, stmt)
			}
		}
	}
}

// TestValidate_TieringInertCombinations pins the fail-fast half of the fix:
// a tiering configuration that would be ACCEPTED while emitting nothing (or
// emitting a move the delete-TTL always beats) is rejected with a message
// naming what would not happen, rather than booting and silently not tiering.
func TestValidate_TieringInertCombinations(t *testing.T) {
	const day = 24 * time.Hour
	cases := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{
			name:    "age_without_volume",
			cfg:     Config{TTL: TTL{Logs: 30 * day}, Tiering: Tiering{Logs: 3 * day}},
			wantErr: true,
		},
		{
			name:    "volume_without_any_age",
			cfg:     Config{TTL: TTL{Logs: 30 * day}, Tiering: Tiering{Volume: "cold"}},
			wantErr: true,
		},
		{
			name:    "move_equals_retention",
			cfg:     Config{TTL: TTL{Logs: 30 * day}, Tiering: Tiering{Volume: "cold", Logs: 30 * day}},
			wantErr: true,
		},
		{
			name:    "move_after_retention",
			cfg:     Config{TTL: TTL{Metrics: 30 * day}, Tiering: Tiering{Volume: "cold", Metrics: 60 * day}},
			wantErr: true,
		},
		{
			name:    "move_before_retention",
			cfg:     Config{TTL: TTL{Metrics: 30 * day}, Tiering: Tiering{Volume: "cold", Metrics: 7 * day}},
			wantErr: false,
		},
		{
			// Tiering with no retention at all is legitimate: parts move to the
			// cold volume and are kept there indefinitely.
			name:    "move_without_retention",
			cfg:     Config{Tiering: Tiering{Volume: "cold", Metrics: 7 * day}},
			wantErr: false,
		},
		{
			name:    "no_tiering_at_all",
			cfg:     Config{TTL: TTL{Metrics: 30 * day}},
			wantErr: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if tc.wantErr && err == nil {
				t.Fatal("want a rejection for the inert tiering config, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("want no error, got %v", err)
			}
			// The same verdict must reach both the applying and the offline
			// rendering path, so neither can create tables the other refuses.
			_, renderErr := RenderAll(tc.cfg, []Signal{Logs})
			if (renderErr != nil) != tc.wantErr {
				t.Errorf("RenderAll error = %v; want error: %v", renderErr, tc.wantErr)
			}
		})
	}
}

// TestSignalString sanity-checks the String() method since it's surfaced
// in error messages.
func TestSignalString(t *testing.T) {
	cases := map[Signal]string{
		Metrics:    "metrics",
		Logs:       "logs",
		Traces:     "traces",
		Signal(99): "unknown",
	}
	for s, want := range cases {
		if got := s.String(); got != want {
			t.Errorf("Signal(%d).String() = %q, want %q", int(s), got, want)
		}
	}
}

// TestRenderSignal_MetricsDeltaPrefixDisabledByDefault pins that
// Config.DeltaPrefixEnabled's zero value (false) renders NO DELTA-prefix
// statements at all — cerberus issue #2389's new, unproven machinery must be
// byte-identical opt-out for every deployment that never sets
// CERBERUS_SCHEMA_DELTA_PREFIX_ENABLED. TestRenderSignal_Metrics already
// pins the exact statement COUNT for the disabled default; this test pins
// the same fact by content, so a future change to either check can't
// silently drift the other's assumption apart.
func TestRenderSignal_MetricsDeltaPrefixDisabledByDefault(t *testing.T) {
	cfg := Config{}.withDefaults()
	stmts, err := renderSignal(cfg, Metrics)
	if err != nil {
		t.Fatalf("renderSignal(Metrics): %v", err)
	}
	for i, stmt := range stmts {
		if strings.Contains(stmt, "delta_prefix") || strings.Contains(stmt, "MATERIALIZED VIEW") {
			t.Errorf("metrics[%d]: DELTA-prefix statement rendered despite DeltaPrefixEnabled=false:\n%s", i, stmt)
		}
	}
}

// TestRenderSignal_MetricsDeltaPrefixEnabled pins the CREATE TABLE + CREATE
// MATERIALIZED VIEW pair rendered when Config.DeltaPrefixEnabled is true:
// the table's AggregatingMergeTree engine, its ORDER BY column order (
// MetricName, BucketStart, Attributes, ResourceAttributes, ServiceName —
// per the plan's revised "Cost 2" pruning measurement), its
// SimpleAggregateFunction(sum, Float64) column, and the MV's DELTA-only
// filter + day-bucket GROUP BY. Both statements are appended AFTER the five
// upstream CREATEs + the projection/index ALTERs, and the table CREATE
// precedes the MV (which references it in TO).
func TestRenderSignal_MetricsDeltaPrefixEnabled(t *testing.T) {
	cfg := Config{DeltaPrefixEnabled: true}.withDefaults()
	stmts, err := renderSignal(cfg, Metrics)
	if err != nil {
		t.Fatalf("renderSignal(Metrics): %v", err)
	}
	if len(stmts) < 2 {
		t.Fatalf("expected at least 2 DELTA-prefix statements appended, got %d total: %v", len(stmts), stmts)
	}
	table := stmts[len(stmts)-2]
	view := stmts[len(stmts)-1]

	wantTable := "CREATE TABLE IF NOT EXISTS default.otel_metrics_sum_delta_prefix " +
		"(`MetricName` LowCardinality(String), `Attributes` Map(LowCardinality(String), String), " +
		"`ResourceAttributes` Map(LowCardinality(String), String), `ServiceName` LowCardinality(String), " +
		"`BucketStart` DateTime64(9), `PartialSum` SimpleAggregateFunction(sum, Float64)) " +
		"ENGINE = AggregatingMergeTree " +
		"ORDER BY (`MetricName`, `BucketStart`, `Attributes`, `ResourceAttributes`, `ServiceName`)"
	if table != wantTable {
		t.Errorf("delta-prefix CREATE TABLE =\n%s\nwant\n%s", table, wantTable)
	}

	wantView := "CREATE MATERIALIZED VIEW IF NOT EXISTS default.otel_metrics_sum_delta_prefix_mv " +
		"TO default.otel_metrics_sum_delta_prefix AS " +
		"SELECT `MetricName`, `Attributes`, `ResourceAttributes`, `ServiceName`, " +
		"toStartOfDay(`TimeUnix`) AS `BucketStart`, sum(`Value`) AS `PartialSum` " +
		"FROM `default`.`otel_metrics_sum` WHERE `AggregationTemporality` = 1 " +
		"GROUP BY `MetricName`, `Attributes`, `ResourceAttributes`, `ServiceName`, toStartOfDay(`TimeUnix`)"
	if view != wantView {
		t.Errorf("delta-prefix CREATE MATERIALIZED VIEW =\n%s\nwant\n%s", view, wantView)
	}
}

// TestRenderSignal_MetricsDeltaPrefixReplicated pins that a Replicated
// database renders the bare ReplicatedAggregatingMergeTree engine (no
// positional args — the database supplies the Keeper coordinates) for the
// DELTA-prefix table, mirroring TestRenderSignal_ReplicatedDatabaseDefaultsToReplicatedMergeTree's
// contract for the five upstream tables — and, critically, that this holds
// regardless of what cfg.Engine resolves to for those other tables: the
// DELTA-prefix table's engine FAMILY is fixed by its own
// SimpleAggregateFunction column, never inherited from Config.Engine.
func TestRenderSignal_MetricsDeltaPrefixReplicated(t *testing.T) {
	cfg := Config{
		DeltaPrefixEnabled: true,
		DatabaseEngine: DatabaseEngine{
			Replicated:        true,
			ReplicatedZooPath: "/clickhouse/databases/otel",
		},
	}.withDefaults()
	stmts, err := renderSignal(cfg, Metrics)
	if err != nil {
		t.Fatalf("renderSignal(Metrics): %v", err)
	}
	table := stmts[len(stmts)-2]
	if !strings.Contains(table, "ENGINE = ReplicatedAggregatingMergeTree") {
		t.Errorf("delta-prefix CREATE TABLE under a Replicated database must use the bare "+
			"ReplicatedAggregatingMergeTree engine:\n%s", table)
	}
	if strings.Contains(table, "ReplicatedAggregatingMergeTree(") {
		t.Errorf("ReplicatedAggregatingMergeTree must take NO arguments (Replicated database supplies "+
			"Keeper coordinates; explicit args are rejected with code 36):\n%s", table)
	}
}

// TestRenderSignal_MetricsDeltaPrefixCustomColumns pins that a custom
// Tables.MetricsDeltaPrefix / DeltaPrefixBucketColumn / DeltaPrefixSumColumn
// render everywhere the defaults would — the CREATE TABLE's column list +
// ORDER BY, the CREATE MATERIALIZED VIEW's name, TO target, SELECT aliases
// and GROUP BY.
func TestRenderSignal_MetricsDeltaPrefixCustomColumns(t *testing.T) {
	cfg := Config{
		DeltaPrefixEnabled:      true,
		Tables:                  Tables{MetricsDeltaPrefix: "custom_delta_prefix"},
		DeltaPrefixBucketColumn: "Bucket",
		DeltaPrefixSumColumn:    "Partial",
	}.withDefaults()
	stmts, err := renderSignal(cfg, Metrics)
	if err != nil {
		t.Fatalf("renderSignal(Metrics): %v", err)
	}
	table := stmts[len(stmts)-2]
	view := stmts[len(stmts)-1]

	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS default.custom_delta_prefix",
		"`Bucket` DateTime64(9)",
		"`Partial` SimpleAggregateFunction(sum, Float64)",
		"ORDER BY (`MetricName`, `Bucket`, `Attributes`, `ResourceAttributes`, `ServiceName`)",
	} {
		if !strings.Contains(table, want) {
			t.Errorf("delta-prefix CREATE TABLE missing %q:\n%s", want, table)
		}
	}
	for _, want := range []string{
		"CREATE MATERIALIZED VIEW IF NOT EXISTS default.custom_delta_prefix_mv",
		"TO default.custom_delta_prefix",
		"AS `Bucket`",
		"AS `Partial`",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("delta-prefix CREATE MATERIALIZED VIEW missing %q:\n%s", want, view)
		}
	}
}

// TestDeltaPrefixDefaultsMatchSchemaPackage is the test
// defaultMetricsDeltaPrefixTable / defaultDeltaPrefixBucketColumn /
// defaultDeltaPrefixSumColumn's doc comment names as keeping this package's
// three hardcoded DELTA-prefix defaults in lockstep with
// schema.DefaultOTelMetricsFrom's own defaults (only populated once the
// CERBERUS_SCHEMA_DELTA_PREFIX_ENABLED opt-in resolves truthy) — the two
// packages independently hardcode the same three literals rather than one
// importing the other's constants, so nothing else catches the two drifting
// apart.
func TestDeltaPrefixDefaultsMatchSchemaPackage(t *testing.T) {
	enabled := func(key string) string {
		if key == schema.EnvMetricsDeltaPrefixEnabled {
			return "true"
		}
		return ""
	}
	m := schema.DefaultOTelMetricsFrom(enabled)

	if m.DeltaPrefixTable != defaultMetricsDeltaPrefixTable {
		t.Errorf("schema.DefaultOTelMetricsFrom DeltaPrefixTable = %q; ddl's defaultMetricsDeltaPrefixTable = %q",
			m.DeltaPrefixTable, defaultMetricsDeltaPrefixTable)
	}
	if m.DeltaPrefixBucketColumn != defaultDeltaPrefixBucketColumn {
		t.Errorf("schema.DefaultOTelMetricsFrom DeltaPrefixBucketColumn = %q; ddl's defaultDeltaPrefixBucketColumn = %q",
			m.DeltaPrefixBucketColumn, defaultDeltaPrefixBucketColumn)
	}
	if m.DeltaPrefixSumColumn != defaultDeltaPrefixSumColumn {
		t.Errorf("schema.DefaultOTelMetricsFrom DeltaPrefixSumColumn = %q; ddl's defaultDeltaPrefixSumColumn = %q",
			m.DeltaPrefixSumColumn, defaultDeltaPrefixSumColumn)
	}
}

// TestRenderSignal_ColumnStatisticsDisabledByDefault pins that
// ColumnStatisticsEnabled=false (the zero value) renders byte-identical DDL
// to today across every signal — no ADD STATISTICS statement anywhere.
func TestRenderSignal_ColumnStatisticsDisabledByDefault(t *testing.T) {
	cfg := Config{}.withDefaults()
	for _, s := range []Signal{Metrics, Logs, Traces} {
		stmts, err := renderSignal(cfg, s)
		if err != nil {
			t.Fatalf("renderSignal(%s): %v", s, err)
		}
		for i, stmt := range stmts {
			if strings.Contains(stmt, "ADD STATISTICS") {
				t.Errorf("%s[%d]: ADD STATISTICS rendered despite ColumnStatisticsEnabled=false:\n%s", s, i, stmt)
			}
		}
	}
}

// TestRenderSignal_MetricsColumnStatistics pins the seven metrics ALTERs
// (issue #2766): ServiceName+MetricName `uniq` on every table (String-family
// columns — ClickHouse rejects minmax/tdigest on them, verified against a
// live server), then AggregationTemporality `minmax, uniq` (an Int32 column)
// on sum/histogram only — the same pair renderAddTemporalityIndex targets —
// and that they trail every other metrics statement (CREATE, projections,
// temporality index).
func TestRenderSignal_MetricsColumnStatistics(t *testing.T) {
	cfg := Config{ColumnStatisticsEnabled: true}.withDefaults()
	stmts, err := renderSignal(cfg, Metrics)
	if err != nil {
		t.Fatalf("renderSignal(Metrics): %v", err)
	}
	const wantStats = 7 // 5 identity (uniq) + 2 AggregationTemporality (minmax, uniq)
	if len(stmts) < wantStats {
		t.Fatalf("expected at least %d column-statistics statements appended, got %d total: %v", wantStats, len(stmts), stmts)
	}
	stats := stmts[len(stmts)-wantStats:]
	want := []string{
		"ALTER TABLE default.otel_metrics_gauge ADD STATISTICS IF NOT EXISTS `ServiceName`, `MetricName` TYPE uniq",
		"ALTER TABLE default.otel_metrics_sum ADD STATISTICS IF NOT EXISTS `ServiceName`, `MetricName` TYPE uniq",
		"ALTER TABLE default.otel_metrics_histogram ADD STATISTICS IF NOT EXISTS `ServiceName`, `MetricName` TYPE uniq",
		"ALTER TABLE default.otel_metrics_exponential_histogram ADD STATISTICS IF NOT EXISTS `ServiceName`, `MetricName` TYPE uniq",
		"ALTER TABLE default.otel_metrics_summary ADD STATISTICS IF NOT EXISTS `ServiceName`, `MetricName` TYPE uniq",
		"ALTER TABLE default.otel_metrics_sum ADD STATISTICS IF NOT EXISTS `AggregationTemporality` TYPE minmax, uniq",
		"ALTER TABLE default.otel_metrics_histogram ADD STATISTICS IF NOT EXISTS `AggregationTemporality` TYPE minmax, uniq",
	}
	for i := range want {
		if stats[i] != want[i] {
			t.Errorf("metrics column statistics[%d]:\ngot  %s\nwant %s", i, stats[i], want[i])
		}
	}
}

// TestRenderSignal_LogsColumnStatistics pins the two logs ALTERs:
// ServiceName+TraceId `uniq` (String-family), then SeverityNumber
// `minmax, uniq` (a UInt8 column) in its own ALTER — trailing the curated
// Body codec ALTER (issue #2768), which itself trails the CREATE.
func TestRenderSignal_LogsColumnStatistics(t *testing.T) {
	cfg := Config{ColumnStatisticsEnabled: true}.withDefaults()
	stmts, err := renderSignal(cfg, Logs)
	if err != nil {
		t.Fatalf("renderSignal(Logs): %v", err)
	}
	if len(stmts) != 4 {
		t.Fatalf("logs: got %d statements, want 4 (CREATE + Body codec ALTER + 2 statistics ALTERs): %v", len(stmts), stmts)
	}
	wantIdentity := "ALTER TABLE default.otel_logs ADD STATISTICS IF NOT EXISTS `ServiceName`, `TraceId` TYPE uniq"
	if stmts[2] != wantIdentity {
		t.Errorf("logs identity column statistics:\ngot  %s\nwant %s", stmts[2], wantIdentity)
	}
	wantSeverity := "ALTER TABLE default.otel_logs ADD STATISTICS IF NOT EXISTS `SeverityNumber` TYPE minmax, uniq"
	if stmts[3] != wantSeverity {
		t.Errorf("logs SeverityNumber column statistics:\ngot  %s\nwant %s", stmts[3], wantSeverity)
	}
}

// TestRenderSignal_TracesColumnStatistics pins the two traces ALTERs: the
// shared `uniq` statement over ServiceName/SpanName/TraceId (String-family),
// and the separate Duration statement (`minmax, uniq, tdigest` — a UInt64
// column) — trailing the curated Duration codec ALTER (issue #2768), which
// itself trails the three CREATEs.
func TestRenderSignal_TracesColumnStatistics(t *testing.T) {
	cfg := Config{ColumnStatisticsEnabled: true}.withDefaults()
	stmts, err := renderSignal(cfg, Traces)
	if err != nil {
		t.Fatalf("renderSignal(Traces): %v", err)
	}
	if len(stmts) != 6 {
		t.Fatalf("traces: got %d statements, want 6 (3 CREATEs + Duration codec ALTER + 2 statistics ALTERs): %v", len(stmts), stmts)
	}
	wantIdentity := "ALTER TABLE default.otel_traces ADD STATISTICS IF NOT EXISTS `ServiceName`, `SpanName`, `TraceId` TYPE uniq"
	if stmts[4] != wantIdentity {
		t.Errorf("traces identity column statistics:\ngot  %s\nwant %s", stmts[4], wantIdentity)
	}
	wantDuration := "ALTER TABLE default.otel_traces ADD STATISTICS IF NOT EXISTS `Duration` TYPE minmax, uniq, tdigest"
	if stmts[5] != wantDuration {
		t.Errorf("traces Duration column statistics:\ngot  %s\nwant %s", stmts[5], wantDuration)
	}
}

// TestRenderSignal_ColumnStatisticsOnCluster pins that the statistics ALTERs
// carry the same ON CLUSTER clause as every other curated ALTER when a
// cluster is configured.
func TestRenderSignal_ColumnStatisticsOnCluster(t *testing.T) {
	cfg := Config{ColumnStatisticsEnabled: true, Cluster: "prod"}.withDefaults()
	stmts, err := renderSignal(cfg, Logs)
	if err != nil {
		t.Fatalf("renderSignal(Logs): %v", err)
	}
	want := "ALTER TABLE default.otel_logs ON CLUSTER `prod` ADD STATISTICS IF NOT EXISTS `ServiceName`, `TraceId` TYPE uniq"
	if stmts[2] != want {
		t.Errorf("logs column statistics with cluster:\ngot  %s\nwant %s", stmts[2], want)
	}
}

// TestIsColumnStatisticsUnsupported pins the phrase-match heuristic
// (isColumnStatisticsUnsupported): it must catch a plausible ClickHouse
// Cloud rejection while NEVER matching an unrelated failure, even one that
// happens to mention "cloud" or be "disabled" without also mentioning
// statistics.
func TestIsColumnStatisticsUnsupported(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"cloud_not_supported", errors.New("Code: 48. DB::Exception: Statistics is not supported in ClickHouse Cloud"), true},
		{"disabled", errors.New("column statistics are disabled on this server"), true},
		{"unrelated_syntax_error", errors.New("Code: 62. DB::Exception: Syntax error: failed at position 12"), false},
		{"unrelated_cloud_mention", errors.New("connection refused: cloud endpoint unreachable"), false},
		{"unrelated_disabled_mention", errors.New("query cache is disabled"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isColumnStatisticsUnsupported(tc.err); got != tc.want {
				t.Errorf("isColumnStatisticsUnsupported(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestRenderSignal_ColumnTTLDisabledByDefault pins that the zero-value
// ColumnTTL (the default) renders no MODIFY COLUMN TTL statement anywhere —
// an operator on today's schema sees byte-identical DDL (cerberus issue
// #2769).
func TestRenderSignal_ColumnTTLDisabledByDefault(t *testing.T) {
	cfg := Config{}.withDefaults()
	for _, s := range []Signal{Metrics, Logs, Traces} {
		stmts, err := renderSignal(cfg, s)
		if err != nil {
			t.Fatalf("renderSignal(%s): %v", s, err)
		}
		for i, stmt := range stmts {
			if strings.Contains(stmt, "TTL toDateTime(Timestamp)") && strings.Contains(stmt, "MODIFY COLUMN") {
				t.Errorf("%s[%d]: MODIFY COLUMN TTL rendered despite ColumnTTL being unset:\n%s", s, i, stmt)
			}
		}
	}
}

// TestRenderSignal_LogsBodyTTL pins the curated Body column TTL ALTER
// (issue #2769): it trails the CREATE + Body codec ALTER, re-declares
// Body's exact String type (MODIFY COLUMN TTL cannot omit it — see
// chsql.ModifyColumnTTLBuilder), and keys the age expression on the same
// Timestamp column the table's own row-level TTL uses.
func TestRenderSignal_LogsBodyTTL(t *testing.T) {
	cfg := Config{ColumnTTL: ColumnTTL{LogsBody: 7 * 24 * time.Hour}}.withDefaults()
	stmts, err := renderSignal(cfg, Logs)
	if err != nil {
		t.Fatalf("renderSignal(Logs): %v", err)
	}
	if len(stmts) != 3 {
		t.Fatalf("logs: got %d statements, want 3 (CREATE + Body codec ALTER + Body TTL ALTER): %v", len(stmts), stmts)
	}
	want := "ALTER TABLE default.otel_logs MODIFY COLUMN IF EXISTS `Body` String TTL toDateTime(Timestamp) + toIntervalWeek(1)"
	if stmts[2] != want {
		t.Errorf("logs Body TTL:\ngot  %s\nwant %s", stmts[2], want)
	}
}

// TestRenderSignal_TracesEventsLinksTTL pins the two curated traces ALTERs
// (issue #2769): Events.Attributes then Links.Attributes, both re-declaring
// the Nested-subcolumn's materialized Array(...) type and sharing the one
// TracesEventsLinks duration, trailing the Duration codec ALTER.
func TestRenderSignal_TracesEventsLinksTTL(t *testing.T) {
	cfg := Config{ColumnTTL: ColumnTTL{TracesEventsLinks: 3 * 24 * time.Hour}}.withDefaults()
	stmts, err := renderSignal(cfg, Traces)
	if err != nil {
		t.Fatalf("renderSignal(Traces): %v", err)
	}
	if len(stmts) != 6 {
		t.Fatalf("traces: got %d statements, want 6 (3 CREATEs + Duration codec ALTER + 2 TTL ALTERs): %v", len(stmts), stmts)
	}
	wantEvents := "ALTER TABLE default.otel_traces MODIFY COLUMN IF EXISTS `Events.Attributes` Array(Map(LowCardinality(String), String)) TTL toDateTime(Timestamp) + toIntervalDay(3)"
	if stmts[4] != wantEvents {
		t.Errorf("traces Events.Attributes TTL:\ngot  %s\nwant %s", stmts[4], wantEvents)
	}
	wantLinks := "ALTER TABLE default.otel_traces MODIFY COLUMN IF EXISTS `Links.Attributes` Array(Map(LowCardinality(String), String)) TTL toDateTime(Timestamp) + toIntervalDay(3)"
	if stmts[5] != wantLinks {
		t.Errorf("traces Links.Attributes TTL:\ngot  %s\nwant %s", stmts[5], wantLinks)
	}
}

// TestRenderSignal_ColumnTTLOnCluster pins that a column TTL ALTER carries
// the same ON CLUSTER clause as every other curated ALTER when a cluster is
// configured.
func TestRenderSignal_ColumnTTLOnCluster(t *testing.T) {
	cfg := Config{ColumnTTL: ColumnTTL{LogsBody: 7 * 24 * time.Hour}, Cluster: "prod"}.withDefaults()
	stmts, err := renderSignal(cfg, Logs)
	if err != nil {
		t.Fatalf("renderSignal(Logs): %v", err)
	}
	want := "ALTER TABLE default.otel_logs ON CLUSTER `prod` MODIFY COLUMN IF EXISTS `Body` String TTL toDateTime(Timestamp) + toIntervalWeek(1)"
	if stmts[len(stmts)-1] != want {
		t.Errorf("logs Body TTL with cluster:\ngot  %s\nwant %s", stmts[len(stmts)-1], want)
	}
}

// TestConfigValidate_ColumnTTLNotShorterThanRowTTL pins the "accepted but
// inert" guard (issue #2769): a column TTL that is not strictly shorter
// than the signal's own row-level retention TTL is rejected, mirroring the
// existing Tiering-vs-retention check — the row would be deleted before the
// column ever has a chance to empty on its own.
func TestConfigValidate_ColumnTTLNotShorterThanRowTTL(t *testing.T) {
	cases := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{
			name:    "logs column TTL shorter than row TTL: ok",
			cfg:     Config{TTL: TTL{Logs: 30 * 24 * time.Hour}, ColumnTTL: ColumnTTL{LogsBody: 7 * 24 * time.Hour}},
			wantErr: false,
		},
		{
			name:    "logs column TTL equal to row TTL: rejected",
			cfg:     Config{TTL: TTL{Logs: 7 * 24 * time.Hour}, ColumnTTL: ColumnTTL{LogsBody: 7 * 24 * time.Hour}},
			wantErr: true,
		},
		{
			name:    "logs column TTL longer than row TTL: rejected",
			cfg:     Config{TTL: TTL{Logs: 7 * 24 * time.Hour}, ColumnTTL: ColumnTTL{LogsBody: 30 * 24 * time.Hour}},
			wantErr: true,
		},
		{
			name:    "logs column TTL with no row TTL configured: ok (operator-managed row retention)",
			cfg:     Config{ColumnTTL: ColumnTTL{LogsBody: 7 * 24 * time.Hour}},
			wantErr: false,
		},
		{
			name:    "traces column TTL longer than row TTL: rejected",
			cfg:     Config{TTL: TTL{Traces: 7 * 24 * time.Hour}, ColumnTTL: ColumnTTL{TracesEventsLinks: 30 * 24 * time.Hour}},
			wantErr: true,
		},
		{
			name:    "traces column TTL shorter than row TTL: ok",
			cfg:     Config{TTL: TTL{Traces: 30 * 24 * time.Hour}, ColumnTTL: ColumnTTL{TracesEventsLinks: 7 * 24 * time.Hour}},
			wantErr: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if (err != nil) != tc.wantErr {
				t.Errorf("Validate() = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

// TestColumnDefinitionHasTTL pins the create_table_query reading the Nested
// column TTL guard relies on, over the one-line shape system.tables reports:
// a TTL after a codec, a definition with no TTL whose sibling has one, a
// TTL expression with a string literal holding a comma and a paren, the
// last column of the list, an index expression naming the column, and an
// absent column.
func TestColumnDefinitionHasTTL(t *testing.T) {
	const create = "CREATE TABLE otel.otel_traces (`Timestamp` DateTime64(9) CODEC(Delta(8), ZSTD(1)), " +
		"`Events.Name` Array(LowCardinality(String)) CODEC(ZSTD(1)), " +
		"`Events.Attributes` Array(Map(LowCardinality(String), String)) CODEC(ZSTD(1)) TTL toDateTime(Timestamp) + toIntervalDay(7), " +
		"`Links.TraceState` Array(String) CODEC(ZSTD(1)), " +
		"`Links.Attributes` Array(Map(LowCardinality(String), String)) CODEC(ZSTD(1)), " +
		"INDEX idx_ev mapKeys(`Links.Attributes`) TYPE bloom_filter GRANULARITY 1) " +
		"ENGINE = MergeTree ORDER BY Timestamp SETTINGS index_granularity = 8192"
	cases := []struct {
		name   string
		create string
		column string
		want   bool
	}{
		{"ttl after codec", create, "Events.Attributes", true},
		{"no ttl, sibling has one, index names it", create, "Links.Attributes", false},
		{"no ttl", create, "Events.Name", false},
		{"absent column", create, "Links.SpanId", false},
		{"absent table", "", "Events.Attributes", false},
		{
			"ttl expression with a literal holding a comma and a paren",
			"CREATE TABLE t (`Timestamp` DateTime, `Links.Attributes` Array(Map(String, String)) TTL Timestamp + toIntervalDay(if('a,b)' = '', 1, 2))) ENGINE = MergeTree",
			"Links.Attributes", true,
		},
		{
			"last column, literal before the ttl keyword",
			"CREATE TABLE t (`Timestamp` DateTime, `Events.Attributes` Array(String) DEFAULT [' TTL '])",
			"Events.Attributes", false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := columnDefinitionHasTTL(tc.create, tc.column); got != tc.want {
				t.Errorf("columnDefinitionHasTTL(%q) = %v; want %v", tc.column, got, tc.want)
			}
		})
	}
}
