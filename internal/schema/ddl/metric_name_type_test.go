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

func TestRenderRetypeMetricName_OnCluster(t *testing.T) {
	cfg := Config{Database: "otel", Cluster: "prod"}.withDefaults()
	want := "ALTER TABLE otel.otel_metrics_sum ON CLUSTER `prod` MODIFY COLUMN IF EXISTS `MetricName` LowCardinality(String)"
	if got := renderRetypeMetricName(cfg, cfg.Tables.MetricsSum, lcStringType); got != want {
		t.Errorf("renderRetypeMetricName = %q, want %q", got, want)
	}
	replicated := Config{Database: "otel", Cluster: "prod", DatabaseEngine: DatabaseEngine{Replicated: true, ReplicatedZooPath: "/db"}}.withDefaults()
	if got := renderRetypeMetricName(replicated, replicated.Tables.MetricsSum, lcStringType); strings.Contains(got, "ON CLUSTER") {
		t.Errorf("a Replicated database retype carries ON CLUSTER: %q", got)
	}
}
