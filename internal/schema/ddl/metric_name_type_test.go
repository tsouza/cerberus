package ddl

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
)

const (
	lcStringType    = "LowCardinality(String)"
	plainStringType = "String"
)

func TestMetricNameTypeTarget(t *testing.T) {
	tables := func(types ...string) []metricNameTable {
		out := make([]metricNameTable, 0, len(types))
		for i, typ := range types {
			out = append(out, metricNameTable{name: string(rune('a' + i)), typ: typ})
		}
		return out
	}
	for _, tt := range []struct {
		name       string
		tables     []metricNameTable
		wantTarget string
		wantMixed  bool
	}{
		{name: "no_tables"},
		{name: "all_agree", tables: tables(lcStringType, lcStringType, lcStringType)},
		{name: "collector_won_sum", tables: tables(lcStringType, plainStringType, lcStringType), wantTarget: lcStringType, wantMixed: true},
		{name: "collector_won_two", tables: tables(plainStringType, plainStringType, lcStringType), wantTarget: plainStringType, wantMixed: true},
		{name: "minority_first_in_order", tables: tables(lcStringType, plainStringType, plainStringType), wantTarget: plainStringType, wantMixed: true},
		{name: "tie_goes_to_first_table", tables: tables(plainStringType, lcStringType), wantTarget: plainStringType, wantMixed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			target, mixed := metricNameTypeTarget(tt.tables)
			if target != tt.wantTarget || mixed != tt.wantMixed {
				t.Errorf("metricNameTypeTarget = (%q, %v), want (%q, %v)", target, mixed, tt.wantTarget, tt.wantMixed)
			}
		})
	}
}

// TestMetricUnionTables pins the vote to the tables the read path unions
// through merge(), each once.
func TestMetricUnionTables(t *testing.T) {
	cfg := Config{}.withDefaults()
	want := []string{cfg.Tables.MetricsGauge, cfg.Tables.MetricsSum, cfg.Tables.MetricsHistogram}
	if got := metricUnionTables(cfg); !slices.Equal(got, want) {
		t.Errorf("metricUnionTables = %v, want %v", got, want)
	}
	shared := Config{Tables: Tables{MetricsGauge: "m", MetricsSum: "m"}}.withDefaults()
	if got, want := metricUnionTables(shared), []string{"m", shared.Tables.MetricsHistogram}; !slices.Equal(got, want) {
		t.Errorf("metricUnionTables with gauge == sum = %v, want %v", got, want)
	}
}

// captureWarnings routes slog.Default to a buffer for the rest of the test.
func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// statementIndex returns the index of the first statement in stmts that
// contains every one of parts, or -1.
func statementIndex(stmts []string, parts ...string) int {
	return slices.IndexFunc(stmts, func(s string) bool {
		for _, p := range parts {
			if !strings.Contains(s, p) {
				return false
			}
		}
		return true
	})
}

func retypes(stmts []string) []string {
	var out []string
	for _, s := range stmts {
		if strings.Contains(s, "MODIFY COLUMN") && strings.Contains(s, "`MetricName`") {
			out = append(out, s)
		}
	}
	return out
}

// mixedTypes is the failing e2e run's state: the collector created sum with
// `MetricName String`, cerberus the rest with LowCardinality(String). The
// exponential histogram and summary tables carry String too, which would make
// String the majority if they voted.
func mixedTypes(cfg Config) map[string]string {
	return map[string]string{
		cfg.Tables.MetricsGauge:        lcStringType,
		cfg.Tables.MetricsSum:          plainStringType,
		cfg.Tables.MetricsHistogram:    lcStringType,
		cfg.Tables.MetricsExpHistogram: plainStringType,
		cfg.Tables.MetricsSummary:      plainStringType,
	}
}

// TestApplyWithConfig_RetypesUnblockedMinority drives the failing run's order:
// sum, the unioned table in the minority, carries nothing that reads
// MetricName, so it is retyped right after the last metrics CREATE and before
// the first projection ALTER. The tables outside the union never vote and are
// never retyped.
func TestApplyWithConfig_RetypesUnblockedMinority(t *testing.T) {
	cfg := Config{Database: "otel"}.withDefaults()
	rc := &recordingConn{metricNameTypes: mixedTypes(cfg)}
	if err := ApplyWithConfig(context.Background(), rc, cfg, []Signal{Metrics}); err != nil {
		t.Fatalf("ApplyWithConfig: %v", err)
	}
	want := []string{"ALTER TABLE otel." + cfg.Tables.MetricsSum + " MODIFY COLUMN IF EXISTS `MetricName` LowCardinality(String)"}
	if got := retypes(rc.execs); !slices.Equal(got, want) {
		t.Fatalf("retypes = %v, want %v", got, want)
	}
	modify := statementIndex(rc.execs, want[0])
	lastCreate := statementIndex(rc.execs, "CREATE TABLE", cfg.Tables.MetricsSummary)
	firstAdd := statementIndex(rc.execs, "ADD PROJECTION")
	if modify < lastCreate || modify > firstAdd {
		t.Errorf("retype at %d, want after the last CREATE (%d) and before the first ADD PROJECTION (%d)",
			modify, lastCreate, firstAdd)
	}
}

// TestApplyWithConfig_BlockedMinorityIsWarnedNotRetyped covers a minority
// table something else reads MetricName on. It gets no ALTER, the apply still
// succeeds and runs every other signal's DDL, and one warning names each
// unioned table, its type and the blocking objects.
func TestApplyWithConfig_BlockedMinorityIsWarnedNotRetyped(t *testing.T) {
	for _, tt := range []struct {
		name        string
		projections map[string][]string
		indexes     map[string][]string
		blocker     string
	}{
		{name: "projection", projections: map[string][]string{"otel_metrics_sum": {"proj_operator"}}, blocker: "projection proj_operator"},
		{name: "skip_index", indexes: map[string][]string{"otel_metrics_sum": {"idx_name"}}, blocker: "skip index idx_name"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureWarnings(t)
			cfg := Config{Database: "otel"}.withDefaults()
			rc := &recordingConn{
				metricNameTypes:       mixedTypes(cfg),
				metricNameProjections: tt.projections,
				metricNameIndexes:     tt.indexes,
			}
			if err := ApplyWithConfig(context.Background(), rc, cfg, All); err != nil {
				t.Fatalf("ApplyWithConfig: %v", err)
			}
			if got := retypes(rc.execs); len(got) != 0 {
				t.Errorf("retyped a blocked table: %v", got)
			}
			assertOtherSignalsApplied(t, cfg, rc.execs)
			for _, want := range []string{
				"level=WARN",
				"otel_metrics_gauge: LowCardinality(String)",
				"otel_metrics_sum: String",
				"otel_metrics_histogram: LowCardinality(String)",
				"otel_metrics_sum: read by " + tt.blocker,
				metricNameRunbook,
			} {
				if !strings.Contains(logs.String(), want) {
					t.Errorf("warning lacks %q; log:\n%s", want, logs.String())
				}
			}
		})
	}
}

// assertOtherSignalsApplied fails unless the logs and traces CREATEs ran.
func assertOtherSignalsApplied(t *testing.T, cfg Config, execs []string) {
	t.Helper()
	for _, table := range []string{cfg.Tables.Logs, cfg.Tables.Traces} {
		if statementIndex(execs, "CREATE TABLE", table) < 0 {
			t.Errorf("the %s CREATE did not run after the MetricName check", table)
		}
	}
}

func TestApplyWithConfig_FailedRetypeDoesNotFailApply(t *testing.T) {
	logs := captureWarnings(t)
	cfg := Config{Database: "otel"}.withDefaults()
	rc := &recordingConn{
		metricNameTypes: mixedTypes(cfg),
		execErr:         map[string]error{"MODIFY COLUMN IF EXISTS `MetricName`": errors.New("code: 524, cannot alter")},
	}
	if err := ApplyWithConfig(context.Background(), rc, cfg, All); err != nil {
		t.Fatalf("ApplyWithConfig: %v", err)
	}
	assertOtherSignalsApplied(t, cfg, rc.execs)
	if want := "otel_metrics_sum: retype failed: code: 524"; !strings.Contains(logs.String(), want) {
		t.Errorf("warning lacks %q; log:\n%s", want, logs.String())
	}
}

func TestApplyWithConfig_MetricNameProbeFailureDoesNotFailApply(t *testing.T) {
	logs := captureWarnings(t)
	cfg := Config{Database: "otel"}.withDefaults()
	rc := &recordingConn{queryErr: errors.New("probe failed")}
	if err := ApplyWithConfig(context.Background(), rc, cfg, All); err != nil {
		t.Fatalf("ApplyWithConfig: %v", err)
	}
	assertOtherSignalsApplied(t, cfg, rc.execs)
	if !strings.Contains(logs.String(), "probe failed") {
		t.Errorf("no warning about the failed probe; log:\n%s", logs.String())
	}
}

// TestApplyWithConfig_DataShardReportsOnly pins the data-sharded layout's
// check: it reads the Distributed wrappers after their CREATEs, warns on a
// mixed set, and never retypes, even a minority nothing else reads.
func TestApplyWithConfig_DataShardReportsOnly(t *testing.T) {
	logs := captureWarnings(t)
	cfg := Config{Database: "otel", Cluster: "prod", DataShardCount: 2}.withDefaults()
	rc := &recordingConn{metricNameTypes: mixedTypes(cfg)}
	if err := ApplyWithConfig(context.Background(), rc, cfg, []Signal{Metrics}); err != nil {
		t.Fatalf("ApplyWithConfig: %v", err)
	}
	if got := retypes(rc.execs); len(got) != 0 {
		t.Errorf("retyped a data-sharded table: %v", got)
	}
	if rc.queries == 0 {
		t.Fatal("the data-sharded check never read the wrappers")
	}
	if want := "otel_metrics_sum: data-sharded layout, report only"; !strings.Contains(logs.String(), want) {
		t.Errorf("warning lacks %q; log:\n%s", want, logs.String())
	}
	plan, err := planSignal(cfg, Metrics)
	if err != nil {
		t.Fatalf("planSignal: %v", err)
	}
	if plan.checkAt != len(plan.stmts) || !strings.Contains(plan.stmts[len(plan.stmts)-1], "Distributed") {
		t.Errorf("data-sharded check at %d of %d statements, want after the last wrapper CREATE", plan.checkAt, len(plan.stmts))
	}
	if !slices.Equal(plan.metricNameCheck.tables, metricUnionTables(cfg)) {
		t.Errorf("data-sharded check reads %v, want the wrappers %v", plan.metricNameCheck.tables, metricUnionTables(cfg))
	}
}

// TestApplyWithConfig_ConsistentMetricNameTypesAreUntouched pins that a set
// whose unioned tables agree gets no ALTER and no warning, whatever the
// tables outside the union carry.
func TestApplyWithConfig_ConsistentMetricNameTypesAreUntouched(t *testing.T) {
	logs := captureWarnings(t)
	cfg := Config{Database: "otel"}.withDefaults()
	types := mixedTypes(cfg)
	types[cfg.Tables.MetricsSum] = lcStringType
	rc := &recordingConn{metricNameTypes: types}
	if err := ApplyWithConfig(context.Background(), rc, cfg, []Signal{Metrics}); err != nil {
		t.Fatalf("ApplyWithConfig: %v", err)
	}
	if got := retypes(rc.execs); len(got) != 0 {
		t.Errorf("retypes on a consistent union: %v", got)
	}
	if strings.Contains(logs.String(), "level=WARN") {
		t.Errorf("warning on a consistent union:\n%s", logs.String())
	}
}

// TestApplyWithConfig_NonSingleNodeLayoutsReportOnly pins that every layout
// other than a single node only warns, even for an unblocked minority table.
func TestApplyWithConfig_NonSingleNodeLayoutsReportOnly(t *testing.T) {
	for _, tt := range []struct {
		name   string
		cfg    Config
		reason string
	}{
		{name: "on_cluster", cfg: Config{Database: "otel", Cluster: "prod"}, reason: "ON CLUSTER layout"},
		{
			name: "replicated_database",
			cfg: Config{Database: "otel", Cluster: "prod", DatabaseEngine: DatabaseEngine{
				Replicated: true, ReplicatedZooPath: "/clickhouse/databases/otel",
			}},
			reason: "Replicated database",
		},
		{
			name:   "replicated_engine",
			cfg:    Config{Database: "otel", Engine: "ReplicatedMergeTree('/clickhouse/tables/{shard}/{database}/{table}', '{replica}')"},
			reason: "Replicated table engine",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureWarnings(t)
			cfg := tt.cfg.withDefaults()
			rc := &recordingConn{metricNameTypes: mixedTypes(cfg)}
			if err := ApplyWithConfig(context.Background(), rc, cfg, All); err != nil {
				t.Fatalf("ApplyWithConfig: %v", err)
			}
			if got := retypes(rc.execs); len(got) != 0 {
				t.Errorf("retyped under a %s: %v", tt.reason, got)
			}
			assertOtherSignalsApplied(t, cfg, rc.execs)
			if want := "otel_metrics_sum: " + tt.reason + ", report only"; !strings.Contains(logs.String(), want) {
				t.Errorf("warning lacks %q; log:\n%s", want, logs.String())
			}
		})
	}
}

// TestApplyWithConfig_ReplicatedTableIsReportedNotRetyped covers a
// single-node config next to a minority table some other writer created with
// a replicated engine.
func TestApplyWithConfig_ReplicatedTableIsReportedNotRetyped(t *testing.T) {
	logs := captureWarnings(t)
	cfg := Config{Database: "otel"}.withDefaults()
	rc := &recordingConn{
		metricNameTypes:   mixedTypes(cfg),
		metricNameEngines: map[string]string{cfg.Tables.MetricsSum: "ReplicatedMergeTree"},
	}
	if err := ApplyWithConfig(context.Background(), rc, cfg, []Signal{Metrics}); err != nil {
		t.Fatalf("ApplyWithConfig: %v", err)
	}
	if got := retypes(rc.execs); len(got) != 0 {
		t.Errorf("retyped a ReplicatedMergeTree table: %v", got)
	}
	if want := "otel_metrics_sum: ReplicatedMergeTree engine, report only"; !strings.Contains(logs.String(), want) {
		t.Errorf("warning lacks %q; log:\n%s", want, logs.String())
	}
}

// TestApplyWithConfig_OnlyStringTypesAreRetyped pins that the check converts
// only between String and LowCardinality(String): a minority of another type,
// or a target of another type, is reported.
func TestApplyWithConfig_OnlyStringTypesAreRetyped(t *testing.T) {
	const nullableLC = "LowCardinality(Nullable(String))"
	for _, tt := range []struct {
		name  string
		types [3]string
		left  string
	}{
		{name: "minority_other_type", types: [3]string{lcStringType, nullableLC, lcStringType}, left: "otel_metrics_sum"},
		{name: "target_other_type", types: [3]string{nullableLC, nullableLC, plainStringType}, left: "otel_metrics_histogram"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureWarnings(t)
			cfg := Config{Database: "otel"}.withDefaults()
			rc := &recordingConn{metricNameTypes: map[string]string{
				cfg.Tables.MetricsGauge:     tt.types[0],
				cfg.Tables.MetricsSum:       tt.types[1],
				cfg.Tables.MetricsHistogram: tt.types[2],
			}}
			if err := ApplyWithConfig(context.Background(), rc, cfg, []Signal{Metrics}); err != nil {
				t.Fatalf("ApplyWithConfig: %v", err)
			}
			if got := retypes(rc.execs); len(got) != 0 {
				t.Errorf("retyped outside String/LowCardinality(String): %v", got)
			}
			if want := tt.left + ": only String and LowCardinality(String) are retyped"; !strings.Contains(logs.String(), want) {
				t.Errorf("warning lacks %q; log:\n%s", want, logs.String())
			}
		})
	}
}

func TestProjectionNames(t *testing.T) {
	for _, tt := range []struct {
		name   string
		create string
		want   []string
	}{
		{
			name:   "catalog_projections",
			create: "CREATE TABLE otel.t (`MetricName` String, `v` UInt8, INDEX i v TYPE minmax GRANULARITY 1, PROJECTION proj_series (SELECT MetricName GROUP BY MetricName), PROJECTION proj_metric_metadata (SELECT MetricName, any(v) GROUP BY MetricName)) ENGINE = MergeTree ORDER BY v",
			want:   []string{"proj_series", "proj_metric_metadata"},
		},
		{
			name:   "quoted_names",
			create: "CREATE TABLE otel.t (`MetricName` String, PROJECTION `proj series` (SELECT MetricName), PROJECTION `a``b` (SELECT MetricName)) ENGINE = MergeTree ORDER BY tuple()",
			want:   []string{"proj series", "a`b"},
		},
		{
			name:   "table_comment",
			create: "CREATE TABLE otel.t (`MetricName` String) ENGINE = MergeTree ORDER BY tuple() COMMENT 'xx PROJECTION fake ('",
		},
		{
			name:   "column_comment_and_default",
			create: "CREATE TABLE otel.t (`MetricName` String COMMENT 'a, PROJECTION fake (', `x` String DEFAULT 'b\\', PROJECTION fake2 (', `PROJECTION y` String) ENGINE = MergeTree ORDER BY tuple()",
		},
		{name: "none", create: "CREATE TABLE otel.t (`MetricName` String) ENGINE = MergeTree ORDER BY tuple()"},
		{
			// Only the column list is read, never a later parenthesised clause.
			name:   "later_clause",
			create: "CREATE TABLE otel.t (`MetricName` String) ENGINE = MergeTree ORDER BY (PROJECTION later (x))",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := projectionNames(tt.create); !slices.Equal(got, tt.want) {
				t.Errorf("projectionNames = %q, want %q", got, tt.want)
			}
		})
	}
}
