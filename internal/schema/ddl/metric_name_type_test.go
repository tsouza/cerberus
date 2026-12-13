package ddl

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	lcStringType    = "LowCardinality(String)"
	plainStringType = "String"
)

func TestMetricNameTypeTarget(t *testing.T) {
	tables := func(types ...string) []metricNameTable {
		out := make([]metricNameTable, 0, len(types))
		for i, typ := range types {
			out = append(out, metricNameTable{name: string(rune('a' + i)), types: []string{typ}})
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
		{
			name: "hosts_disagree_on_one_table",
			tables: append(tables(lcStringType, lcStringType),
				metricNameTable{name: "split", types: []string{lcStringType, plainStringType}}),
			wantTarget: lcStringType, wantMixed: true,
		},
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

// TestApplyWithConfig_DataShardRetypesLocalsThenWrappers pins the
// data-sharded layout: the check votes over the `_local` union tables, retypes
// the minority `_local` table ON CLUSTER before its ALTERs, and then retypes
// the Distributed wrapper over it, after the wrapper CREATEs.
func TestApplyWithConfig_DataShardRetypesLocalsThenWrappers(t *testing.T) {
	cfg := Config{Database: "otel", Cluster: "prod", DataShardCount: 2}.withDefaults()
	types := map[string]string{}
	engines := map[string]string{}
	for table, typ := range mixedTypes(cfg) {
		types[table] = typ
		engines[table] = distributedEngine
		types[table+DataShardLocalSuffix] = typ
	}
	rc := &recordingConn{metricNameTypes: types, metricNameEngines: engines}
	if err := ApplyWithConfig(context.Background(), rc, cfg, []Signal{Metrics}); err != nil {
		t.Fatalf("ApplyWithConfig: %v", err)
	}
	sum := cfg.Tables.MetricsSum
	want := []string{
		"ALTER TABLE otel." + sum + DataShardLocalSuffix + " ON CLUSTER `prod` MODIFY COLUMN IF EXISTS `MetricName` LowCardinality(String)",
		"ALTER TABLE otel." + sum + " ON CLUSTER `prod` MODIFY COLUMN IF EXISTS `MetricName` LowCardinality(String)",
	}
	if got := retypes(rc.execs); !slices.Equal(got, want) {
		t.Fatalf("retypes = %v, want %v", got, want)
	}
	if at, firstAdd := statementIndex(rc.execs, want[0]), statementIndex(rc.execs, "ADD PROJECTION"); at > firstAdd {
		t.Errorf("local retype at %d, want before the first ADD PROJECTION (%d)", at, firstAdd)
	}
	if at, wrapper := statementIndex(rc.execs, want[1]), statementIndex(rc.execs, "CREATE TABLE", "otel."+sum+" ", "Distributed"); wrapper < 0 || at < wrapper {
		t.Errorf("wrapper retype at %d, want after the wrapper CREATE (%d)", at, wrapper)
	}
}

// TestApplyWithConfig_DataShardLeavesWrappersWhileALocalIsLeft pins that the
// wrappers keep their types while a `_local` union table could not be
// retyped, so a wrapper never claims a type its local table lacks.
func TestApplyWithConfig_DataShardLeavesWrappersWhileALocalIsLeft(t *testing.T) {
	logs := captureWarnings(t)
	cfg := Config{Database: "otel", Cluster: "prod", DataShardCount: 2}.withDefaults()
	sumLocal := cfg.Tables.MetricsSum + DataShardLocalSuffix
	types := map[string]string{}
	for table, typ := range mixedTypes(cfg) {
		types[table] = typ
		types[table+DataShardLocalSuffix] = typ
	}
	rc := &recordingConn{metricNameTypes: types, metricNameProjections: map[string][]string{sumLocal: {"proj_operator"}}}
	if err := ApplyWithConfig(context.Background(), rc, cfg, []Signal{Metrics}); err != nil {
		t.Fatalf("ApplyWithConfig: %v", err)
	}
	if got := retypes(rc.execs); len(got) != 0 {
		t.Errorf("retyped with a blocked local table: %v", got)
	}
	if want := sumLocal + ": read by projection proj_operator"; !strings.Contains(logs.String(), want) {
		t.Errorf("warning lacks %q; log:\n%s", want, logs.String())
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

// replicatedEngine is a ReplicatedMergeTree engine with explicit
// coordinates.
const replicatedEngine = "ReplicatedMergeTree('/clickhouse/tables/{shard}/{database}/{table}', '{replica}')"

// TestApplyWithConfig_OnClusterMergeTreeRetypesBeforeALTERs pins an ON
// CLUSTER layout of plain MergeTree tables: the probe reads every host, and the
// retype runs ON CLUSTER right after the CREATEs, as on a single node.
func TestApplyWithConfig_OnClusterMergeTreeRetypesBeforeALTERs(t *testing.T) {
	cfg := Config{Database: "otel", Cluster: "prod"}.withDefaults()
	rc := &recordingConn{metricNameTypes: mixedTypes(cfg)}
	followUp, err := ApplyWithFollowUp(context.Background(), rc, cfg, []Signal{Metrics})
	if err != nil {
		t.Fatalf("ApplyWithFollowUp: %v", err)
	}
	want := []string{"ALTER TABLE otel." + cfg.Tables.MetricsSum + " ON CLUSTER `prod` MODIFY COLUMN IF EXISTS `MetricName` LowCardinality(String)"}
	if got := retypes(rc.execs); !slices.Equal(got, want) {
		t.Fatalf("retypes = %v, want %v", got, want)
	}
	if at, firstAdd := statementIndex(rc.execs, want[0]), statementIndex(rc.execs, "ADD PROJECTION"); at > firstAdd {
		t.Errorf("retype at %d, want before the first ADD PROJECTION (%d)", at, firstAdd)
	}
	if !slices.ContainsFunc(rc.queryLog, func(q string) bool { return strings.Contains(q, "clusterAllReplicas") }) {
		t.Errorf("the ON CLUSTER probe did not read every host: %v", rc.queryLog)
	}
	if tables := followUp.Tables(); len(tables) != 0 {
		t.Errorf("follow-up = %v, want none for MergeTree tables", tables)
	}
}

// TestApplyWithConfig_ReplicatedRetypeRunsLast pins the ReplicatedMergeTree
// layouts: the minority table's own ALTERs are skipped and returned in the
// follow-up, and its retype is the last statement of the metrics apply, so no
// ALTER of the apply waits on its mutation.
func TestApplyWithConfig_ReplicatedRetypeRunsLast(t *testing.T) {
	for _, tt := range []struct {
		name    string
		cfg     Config
		cluster string
	}{
		{
			name: "replicated_database",
			cfg: Config{Database: "otel", Cluster: "prod", DatabaseEngine: DatabaseEngine{
				Replicated: true, ReplicatedZooPath: "/clickhouse/databases/otel",
			}},
		},
		{name: "on_cluster_replicated_engine", cfg: Config{Database: "otel", Cluster: "prod", Engine: replicatedEngine}, cluster: " ON CLUSTER `prod`"},
		{name: "replicated_engine", cfg: Config{Database: "otel", Engine: replicatedEngine}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg.withDefaults()
			sum := cfg.Tables.MetricsSum
			rc := &recordingConn{metricNameTypes: mixedTypes(cfg), metricNameEngines: replicatedEngines(cfg)}
			followUp, err := ApplyWithFollowUp(context.Background(), rc, cfg, []Signal{Metrics})
			if err != nil {
				t.Fatalf("ApplyWithFollowUp: %v", err)
			}
			want := "ALTER TABLE otel." + sum + tt.cluster + " MODIFY COLUMN IF EXISTS `MetricName` LowCardinality(String)"
			if got := retypes(rc.execs); !slices.Equal(got, []string{want}) {
				t.Fatalf("retypes = %v, want [%s]", got, want)
			}
			if at := statementIndex(rc.execs, want); at != len(rc.execs)-1 {
				t.Errorf("retype at %d of %d statements, want the last", at, len(rc.execs))
			}
			stmts, err := RenderAll(cfg, []Signal{Metrics})
			if err != nil {
				t.Fatalf("RenderAll: %v", err)
			}
			var sumAlters []string
			for _, stmt := range stmts {
				if strings.HasPrefix(stmt, "ALTER TABLE otel."+sum+" ") {
					sumAlters = append(sumAlters, stmt)
				}
			}
			if len(sumAlters) == 0 {
				t.Fatal("premise: the plan has no ALTER of the sum table")
			}
			for _, stmt := range sumAlters {
				if slices.Contains(rc.execs, stmt) {
					t.Errorf("the apply ran an ALTER of the table it retypes: %s", stmt)
				}
			}
			if len(followUp.tables) != 1 || followUp.tables[0].table != sum || !slices.Equal(followUp.tables[0].statements, sumAlters) {
				t.Errorf("follow-up = %+v, want %s with %v", followUp.tables, sum, sumAlters)
			}
		})
	}
}

// replicatedEngines reports every metrics table as ReplicatedMergeTree.
func replicatedEngines(cfg Config) map[string]string {
	engines := map[string]string{}
	for table := range mixedTypes(cfg) {
		engines[table] = replicatedMergeTreeEngine
	}
	return engines
}

// TestApplyWithConfig_RunningMutationIsDeferredNotReissued covers an apply
// that starts while an earlier retype's mutation still rewrites a
// ReplicatedMergeTree table, whose type already matches: the apply must not
// retype it again and must defer its ALTERs.
func TestApplyWithConfig_RunningMutationIsDeferredNotReissued(t *testing.T) {
	cfg := Config{Database: "otel", Cluster: "prod", Engine: replicatedEngine}.withDefaults()
	sum := cfg.Tables.MetricsSum
	types := mixedTypes(cfg)
	types[sum] = lcStringType
	rc := &recordingConn{
		metricNameTypes:    types,
		metricNameEngines:  replicatedEngines(cfg),
		metricNameMutating: map[string][]string{sum: {""}},
		mutatingReads:      1,
	}
	followUp, err := ApplyWithFollowUp(context.Background(), rc, cfg, All)
	if err != nil {
		t.Fatalf("ApplyWithFollowUp: %v", err)
	}
	if got := retypes(rc.execs); len(got) != 0 {
		t.Errorf("retyped a table a MetricName mutation is rewriting: %v", got)
	}
	if statementIndex(rc.execs, "ALTER TABLE otel."+sum+" ") >= 0 {
		t.Errorf("the apply altered %s while its mutation runs", sum)
	}
	if got := followUp.Tables(); !slices.Equal(got, []string{sum}) {
		t.Errorf("follow-up tables = %v, want [%s]", got, sum)
	}
	assertOtherSignalsApplied(t, cfg, rc.execs)
}

// TestApplyWithConfig_ReportOnlyTables pins the tables the check reports and
// never retypes: an engine other than MergeTree and ReplicatedMergeTree, and
// a table whose hosts disagree on its type.
func TestApplyWithConfig_ReportOnlyTables(t *testing.T) {
	for _, tt := range []struct {
		name    string
		engines map[string]string
		other   map[string]string
		want    string
	}{
		{
			name:    "shared_engine",
			engines: map[string]string{"otel_metrics_sum": "SharedMergeTree"},
			want:    "otel_metrics_sum: SharedMergeTree engine, report only",
		},
		{
			name:  "hosts_disagree",
			other: map[string]string{"otel_metrics_sum": lcStringType},
			want:  "otel_metrics_sum: hosts disagree on its type (LowCardinality(String), String), report only",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureWarnings(t)
			cfg := Config{Database: "otel", Cluster: "prod"}.withDefaults()
			rc := &recordingConn{metricNameTypes: mixedTypes(cfg), metricNameEngines: tt.engines, otherHostTypes: tt.other}
			if err := ApplyWithConfig(context.Background(), rc, cfg, All); err != nil {
				t.Fatalf("ApplyWithConfig: %v", err)
			}
			if got := retypes(rc.execs); len(got) != 0 {
				t.Errorf("retyped a report-only table: %v", got)
			}
			assertOtherSignalsApplied(t, cfg, rc.execs)
			if !strings.Contains(logs.String(), tt.want) {
				t.Errorf("warning lacks %q; log:\n%s", tt.want, logs.String())
			}
		})
	}
}

// TestFollowUpRun_WaitsForTheMutation drives a follow-up whose mutation runs
// for two reads: the deferred ALTERs must not run before the mutation is
// done, must run in order once it is, and the pending set is reported.
func TestFollowUpRun_WaitsForTheMutation(t *testing.T) {
	const sum = "otel_metrics_sum"
	held := []string{"ALTER TABLE otel.otel_metrics_sum ADD PROJECTION IF NOT EXISTS a", "ALTER TABLE otel.otel_metrics_sum ADD INDEX IF NOT EXISTS b"}
	rc := &recordingConn{metricNameMutating: map[string][]string{sum: {""}}, mutatingReads: 2}
	var reports [][]string
	f := FollowUp{cfg: Config{Database: "otel"}, tables: []deferredTable{{table: sum, statements: held}}, poll: time.Millisecond}
	f.Run(context.Background(), rc, func(pending []string) {
		reports = append(reports, pending)
		if pending != nil && len(rc.execs) != 0 {
			t.Errorf("deferred ALTERs ran while the mutation was pending: %v", rc.execs)
		}
	})
	if !slices.Equal(rc.execs, held) {
		t.Errorf("execs = %v, want %v", rc.execs, held)
	}
	want := [][]string{{sum}, {sum}, nil}
	if !slices.EqualFunc(reports, want, slices.Equal) {
		t.Errorf("reports = %v, want %v", reports, want)
	}
	if rc.mutationReads != 3 {
		t.Errorf("mutation reads = %d, want 3", rc.mutationReads)
	}
}

// TestFollowUpRun_RetriesAFailedALTER pins that a deferred ALTER that fails
// is retried on the next read, and that a column-statistics refusal does not
// count as a failure.
func TestFollowUpRun_RetriesAFailedALTER(t *testing.T) {
	const sum = "otel_metrics_sum"
	stmts := []string{"ALTER TABLE otel.otel_metrics_sum ADD STATISTICS IF NOT EXISTS s", "ALTER TABLE otel.otel_metrics_sum ADD PROJECTION IF NOT EXISTS a"}
	rc := &recordingConn{execErr: map[string]error{
		"ADD STATISTICS": errors.New("code: 344, statistics are not supported (SUPPORT_IS_DISABLED)"),
		"ADD PROJECTION": errors.New("code: 159, timeout"),
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var reports int
	f := FollowUp{cfg: Config{Database: "otel"}, tables: []deferredTable{{table: sum, statements: stmts}}, poll: time.Millisecond}
	f.Run(ctx, rc, func(pending []string) {
		reports++
		if reports == 2 {
			delete(rc.execErr, "ADD PROJECTION")
		}
	})
	if got := statementIndex(rc.execs, "ADD PROJECTION"); got < 0 || len(rc.execs) != 3*len(stmts) {
		t.Errorf("execs = %v, want the ALTERs run three times, the last time with no error", rc.execs)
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

// TestMetricNameMutationPattern pins the pattern against the retype's
// system.mutations.command as 24.8 and 26.8 report it, and against commands
// that do not retype MetricName.
func TestMetricNameMutationPattern(t *testing.T) {
	pattern := regexp.MustCompile(metricNameMutationPattern)
	for command, want := range map[string]bool{
		"MODIFY COLUMN IF EXISTS `MetricName` LowCardinality(String)":   true, // 24.8
		"(MODIFY COLUMN IF EXISTS `MetricName` LowCardinality(String))": true, // 26.8
		"(MODIFY COLUMN `MetricName` String)":                           true, // the runbook's form
		"(MODIFY COLUMN `MetricNameX` String)":                          false,
		"(MODIFY COLUMN `MetricUnit` LowCardinality(String))":           false,
		"(MATERIALIZE PROJECTION proj_series)":                          false,
	} {
		if got := pattern.MatchString(command); got != want {
			t.Errorf("pattern matches %q = %v, want %v", command, got, want)
		}
	}
}
