package ddl

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

const (
	lcStringType    = "LowCardinality(String)"
	plainStringType = "String"
)

func TestMetricNameTypeTarget(t *testing.T) {
	tables := []string{"g", "s", "h", "e", "m"}
	for _, tt := range []struct {
		name       string
		types      map[string]string
		wantTarget string
		wantMixed  bool
	}{
		{name: "no_tables", types: map[string]string{}},
		{name: "all_agree", types: map[string]string{"g": lcStringType, "s": lcStringType, "h": lcStringType}},
		{
			name:       "collector_won_one_table",
			types:      map[string]string{"g": lcStringType, "s": plainStringType, "h": lcStringType, "e": lcStringType, "m": lcStringType},
			wantTarget: lcStringType, wantMixed: true,
		},
		{
			name:       "collector_won_most_tables",
			types:      map[string]string{"g": plainStringType, "s": plainStringType, "h": plainStringType, "e": lcStringType, "m": lcStringType},
			wantTarget: plainStringType, wantMixed: true,
		},
		{
			name:       "minority_first_in_order",
			types:      map[string]string{"g": lcStringType, "s": plainStringType, "h": plainStringType, "e": plainStringType, "m": lcStringType},
			wantTarget: plainStringType, wantMixed: true,
		},
		{
			name:       "tie_goes_to_first_table_in_order",
			types:      map[string]string{"g": plainStringType, "s": lcStringType, "h": lcStringType, "e": plainStringType},
			wantTarget: plainStringType, wantMixed: true,
		},
		{
			name:       "absent_table_ignored",
			types:      map[string]string{"s": plainStringType, "h": lcStringType, "e": lcStringType},
			wantTarget: lcStringType, wantMixed: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			target, mixed := metricNameTypeTarget(tables, tt.types)
			if target != tt.wantTarget || mixed != tt.wantMixed {
				t.Errorf("metricNameTypeTarget = (%q, %v), want (%q, %v)", target, mixed, tt.wantTarget, tt.wantMixed)
			}
		})
	}
}

// TestMetricsFactTables_Deduplicates pins that a table configured under two
// metric kinds is reconciled once.
func TestMetricsFactTables_Deduplicates(t *testing.T) {
	cfg := Config{Tables: Tables{MetricsGauge: "m", MetricsSum: "m"}}.withDefaults()
	got := metricsFactTables(cfg)
	want := []string{"m", cfg.Tables.MetricsHistogram, cfg.Tables.MetricsExpHistogram, cfg.Tables.MetricsSummary}
	if !slices.Equal(got, want) {
		t.Errorf("metricsFactTables = %v, want %v", got, want)
	}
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

// TestApplyWithConfig_ReconcilesMixedMetricNameType drives the startup order
// of the failing run: the collector created otel_metrics_sum with
// `MetricName String` and cerberus created the other four with
// `LowCardinality(String)`. Apply must retype sum to the majority type, after
// every metrics CREATE and before the first projection ALTER, dropping sum's
// catalog projections first.
func TestApplyWithConfig_ReconcilesMixedMetricNameType(t *testing.T) {
	cfg := Config{Database: "otel"}.withDefaults()
	rc := &recordingConn{metricNameTypes: map[string]string{
		cfg.Tables.MetricsGauge:        lcStringType,
		cfg.Tables.MetricsSum:          plainStringType,
		cfg.Tables.MetricsHistogram:    lcStringType,
		cfg.Tables.MetricsExpHistogram: lcStringType,
		cfg.Tables.MetricsSummary:      lcStringType,
	}}
	if err := ApplyWithConfig(context.Background(), rc, cfg, []Signal{Metrics}); err != nil {
		t.Fatalf("ApplyWithConfig: %v", err)
	}

	sum := "otel." + cfg.Tables.MetricsSum + " "
	modify := statementIndex(rc.execs, sum, "MODIFY COLUMN IF EXISTS `MetricName` LowCardinality(String)")
	if modify < 0 {
		t.Fatalf("no MetricName retype on %s; statements: %v", cfg.Tables.MetricsSum, rc.execs)
	}
	for _, p := range metricCatalogProjections {
		drop := statementIndex(rc.execs, sum, "DROP PROJECTION IF EXISTS "+p.name)
		if drop < 0 || drop > modify {
			t.Errorf("DROP PROJECTION %s on sum at %d, want before the retype at %d", p.name, drop, modify)
		}
	}
	lastCreate := statementIndex(rc.execs, "CREATE TABLE", cfg.Tables.MetricsSummary)
	firstAdd := statementIndex(rc.execs, "ADD PROJECTION")
	if lastCreate < 0 || firstAdd < 0 || modify < lastCreate || modify > firstAdd {
		t.Errorf("retype at %d, want after the last CREATE (%d) and before the first ADD PROJECTION (%d)",
			modify, lastCreate, firstAdd)
	}
	for _, table := range []string{cfg.Tables.MetricsGauge, cfg.Tables.MetricsHistogram, cfg.Tables.MetricsExpHistogram, cfg.Tables.MetricsSummary} {
		if i := statementIndex(rc.execs, "otel."+table+" ", "MODIFY COLUMN"); i >= 0 {
			t.Errorf("retyped %s, which already carries the majority type: %s", table, rc.execs[i])
		}
	}
}

// TestApplyWithConfig_AdoptsCollectorMetricNameType covers a collector that
// created most of the metrics tables: the tables cerberus added take the
// collector's `String`, and no collector table is retyped. The two tables
// retyped carry no catalog projection, so no projection is dropped.
func TestApplyWithConfig_AdoptsCollectorMetricNameType(t *testing.T) {
	cfg := Config{Database: "otel"}.withDefaults()
	rc := &recordingConn{metricNameTypes: map[string]string{
		cfg.Tables.MetricsGauge:        plainStringType,
		cfg.Tables.MetricsSum:          plainStringType,
		cfg.Tables.MetricsHistogram:    plainStringType,
		cfg.Tables.MetricsExpHistogram: lcStringType,
		cfg.Tables.MetricsSummary:      lcStringType,
	}}
	if err := ApplyWithConfig(context.Background(), rc, cfg, []Signal{Metrics}); err != nil {
		t.Fatalf("ApplyWithConfig: %v", err)
	}
	var retyped []string
	for _, s := range rc.execs {
		if strings.Contains(s, "MODIFY COLUMN") {
			retyped = append(retyped, s)
		}
		if strings.Contains(s, "DROP PROJECTION") {
			t.Errorf("dropped a projection, but no retyped table carries one: %s", s)
		}
	}
	want := []string{
		"ALTER TABLE otel." + cfg.Tables.MetricsExpHistogram + " MODIFY COLUMN IF EXISTS `MetricName` String",
		"ALTER TABLE otel." + cfg.Tables.MetricsSummary + " MODIFY COLUMN IF EXISTS `MetricName` String",
	}
	if !slices.Equal(retyped, want) {
		t.Errorf("retypes = %v, want %v", retyped, want)
	}
}

// TestApplyWithConfig_MetricNameRetypeOnCluster pins that the retype ALTERs
// replicate the way the CREATEs do.
func TestApplyWithConfig_MetricNameRetypeOnCluster(t *testing.T) {
	cfg := Config{Database: "otel", Cluster: "prod"}.withDefaults()
	stmts := renderRetypeMetricName(cfg, cfg.Tables.MetricsSum, lcStringType)
	if len(stmts) != len(metricCatalogProjections)+1 {
		t.Fatalf("renderRetypeMetricName returned %d statements, want %d: %v", len(stmts), len(metricCatalogProjections)+1, stmts)
	}
	for _, s := range stmts {
		if !strings.Contains(s, "ON CLUSTER `prod`") {
			t.Errorf("retype statement without ON CLUSTER: %s", s)
		}
	}
}

func TestApplyWithConfig_MetricNameProbeFailureFailsApply(t *testing.T) {
	rc := &recordingConn{queryErr: errors.New("probe failed")}
	err := ApplyWithConfig(context.Background(), rc, Config{}, []Signal{Metrics})
	if err == nil || !strings.Contains(err.Error(), "inspect metrics MetricName types: probe failed") {
		t.Fatalf("ApplyWithConfig error = %v, want the probe failure", err)
	}
}

// TestApplyWithConfig_DataShardSkipsMetricNameReconcile pins that a
// data-sharded schema never probes: its physical tables are cerberus-only
// `_local` names.
func TestApplyWithConfig_DataShardSkipsMetricNameReconcile(t *testing.T) {
	rc := &recordingConn{queryErr: errors.New("probe must not run")}
	cfg := Config{Database: "otel", Cluster: "prod", DataShardCount: 2}
	if err := ApplyWithConfig(context.Background(), rc, cfg, []Signal{Metrics}); err != nil {
		t.Fatalf("ApplyWithConfig: %v", err)
	}
	if rc.queries != 0 {
		t.Errorf("probed MetricName types %d times on a data-sharded schema, want 0", rc.queries)
	}
}
