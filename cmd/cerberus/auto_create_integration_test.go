//go:build integration

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	tcclickhouse "github.com/testcontainers/testcontainers-go/modules/clickhouse"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
	"github.com/tsouza/cerberus/test/containertest"
)

// TestAutoCreateSchema_StartupWiring exercises the actual startup path against
// an absent target database, including capability probes before schema DDL.
func TestAutoCreateSchema_StartupWiring(t *testing.T) {
	const startupTestTimeout = 5 * time.Minute
	const dialTimeout = 10 * time.Second
	const unknownDatabaseCode = 81
	ctx, cancel := context.WithTimeout(t.Context(), startupTestTimeout)
	defer cancel()
	addr := startAutoCreateClickHouse(ctx, t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	for _, tc := range []struct {
		name       string
		downsample bool
	}{
		{name: "base"},
		{name: "downsample", downsample: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := "auto_create_" + tc.name
			cfg := chclient.Config{
				Addr:        addr,
				Database:    database,
				Username:    "cerberus",
				Password:    "cerberus",
				DialTimeout: dialTimeout,
			}
			client, err := chclient.New(cfg)
			if err != nil {
				t.Fatalf("chclient.New: %v", err)
			}
			t.Cleanup(func() { _ = client.Close() })
			// A pre-created database would conceal the capability-probe ordering bug.
			err = client.Conn().Ping(ctx)
			var exception *clickhouse.Exception
			if !errors.As(err, &exception) || exception.Code != unknownDatabaseCode {
				t.Fatalf("target database must start absent; ping returned %v", err)
			}
			applyCfg := ddl.Config{Database: database, DownsampleTierEnabled: tc.downsample}
			metrics := schema.DefaultOTelMetrics()
			ready := setupSchema(ctx, logger, client, cfg, applyCfg, metrics, true, true, nil)
			if !ready() {
				t.Fatal("schema is not ready after synchronous startup")
			}
			want := []string{
				"otel_logs",
				"otel_metrics_exponential_histogram",
				"otel_metrics_gauge",
				"otel_metrics_histogram",
				"otel_metrics_sum",
				"otel_metrics_summary",
				"otel_traces",
				"otel_traces_trace_id_ts",
				"otel_traces_trace_id_ts_mv",
			}
			if tc.downsample {
				want = append(want, schema.DownsampleTierTable,
					"otel_metrics_sum_downsample_tier_mv", "otel_metrics_sum_downsample_tier_gauge_mv")
			}
			sort.Strings(want)
			got := listTables(ctx, t, client, database)
			if !equalStrings(got, want) {
				t.Errorf("tables after auto-create:\n got: %v\nwant: %v", got, want)
			}

			if tc.downsample {
				const expectedViews = 2
				query, args := chsql.NewQuery().
					Select(chsql.Col("name"), chsql.Col("create_table_query")).
					From(chsql.Qual("system", "tables")).
					Where(
						chsql.Eq(chsql.Col("database"), chsql.Lit(database)),
						chsql.Or(
							chsql.Eq(chsql.Col("name"), chsql.Lit("otel_metrics_sum_downsample_tier_mv")),
							chsql.Eq(chsql.Col("name"), chsql.Lit("otel_metrics_sum_downsample_tier_gauge_mv")),
						),
					).Build()
				views, err := client.QueryNameTypePairs(ctx, query, args...)
				if err != nil {
					t.Fatalf("read downsample views: %v", err)
				}
				if len(views) != expectedViews {
					t.Fatalf("downsample views: got %d, want %d", len(views), expectedViews)
				}
				for _, view := range views {
					if !strings.Contains(view.Type, metrics.FlagsColumn) {
						t.Errorf("downsample view %s does not read stale-marker Flags: %s", view.Name, view.Type)
					}
				}
			}
			// Reuse the now-existing database with database creation disabled: the
			// ordinary target-bound client must still provision idempotently.
			ready = setupSchema(ctx, logger, client, cfg, applyCfg, metrics, true, false, nil)
			if !ready() {
				t.Fatal("schema is not ready after repeated startup with an externally managed database")
			}
		})
	}
}

// startAutoCreateClickHouse starts a ClickHouse server with only its
// `default` database and returns its native-protocol address.
func startAutoCreateClickHouse(ctx context.Context, t *testing.T) string {
	t.Helper()
	container, err := tcclickhouse.Run(
		ctx,
		"clickhouse/clickhouse-server:25.9-alpine",
		tcclickhouse.WithUsername("cerberus"),
		tcclickhouse.WithPassword("cerberus"),
		tcclickhouse.WithDatabase("default"),
	)
	containertest.Cleanup(t, container)
	if err != nil {
		t.Fatalf("start clickhouse: %v", err)
	}
	host, err := container.Host(ctx)
	if err != nil {
		t.Fatalf("host: %v", err)
	}
	port, err := container.MappedPort(ctx, "9000/tcp")
	if err != nil {
		t.Fatalf("port: %v", err)
	}
	return fmt.Sprintf("%s:%s", host, port.Port())
}

// TestAutoCreateSchema_BlockedMetricNameRetypeKeepsReadiness starts cerberus
// against a database where the collector created the sum table with
// `MetricName String` and a projection reads that column, so the MetricName
// check cannot retype it. Startup must still report the schema ready, with
// the logs and traces tables created.
func TestAutoCreateSchema_BlockedMetricNameRetypeKeepsReadiness(t *testing.T) {
	const startupTestTimeout = 5 * time.Minute
	const dialTimeout = 10 * time.Second
	const database = "blocked_metric_name"
	ctx, cancel := context.WithTimeout(t.Context(), startupTestTimeout)
	defer cancel()
	cfg := chclient.Config{
		Addr:        startAutoCreateClickHouse(ctx, t),
		Database:    "default",
		Username:    "cerberus",
		Password:    "cerberus",
		DialTimeout: dialTimeout,
	}
	client, err := chclient.New(cfg)
	if err != nil {
		t.Fatalf("chclient.New: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	applyCfg := ddl.Config{Database: database}
	stmts, err := ddl.RenderAll(applyCfg, []ddl.Signal{ddl.Metrics})
	if err != nil {
		t.Fatalf("render metrics DDL: %v", err)
	}
	sumCreate := stmts[slices.IndexFunc(stmts, func(s string) bool {
		return strings.HasPrefix(s, "CREATE TABLE") && strings.Contains(s, `."otel_metrics_sum" `)
	})]
	for _, stmt := range []string{
		"CREATE DATABASE " + database,
		// The sum table as the stock collector declares MetricName.
		strings.Replace(sumCreate, "MetricName LowCardinality(String)", "MetricName String", 1),
		"ALTER TABLE " + database + ".otel_metrics_sum ADD PROJECTION proj_series " +
			"(SELECT MetricName, Attributes, max(TimeUnix) GROUP BY MetricName, Attributes)",
	} {
		if err := client.Conn().Exec(ctx, stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	cfg.Database = database
	target, err := chclient.New(cfg)
	if err != nil {
		t.Fatalf("chclient.New: %v", err)
	}
	t.Cleanup(func() { _ = target.Close() })
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ready := setupSchema(ctx, logger, target, cfg, applyCfg, schema.DefaultOTelMetrics(), true, false, nil)
	if !ready() {
		t.Fatal("schema is not ready after a startup whose MetricName retype was blocked")
	}
	tables := listTables(ctx, t, target, database)
	for _, want := range []string{"otel_logs", "otel_metrics_gauge", "otel_traces"} {
		if !slices.Contains(tables, want) {
			t.Errorf("%s missing after startup: %v", want, tables)
		}
	}
	query, args := chsql.NewQuery().
		Select(chsql.Col("type")).
		From(chsql.Qual("system", "columns")).
		Where(chsql.And(
			chsql.Eq(chsql.Col("database"), chsql.Lit(database)),
			chsql.Eq(chsql.Col("table"), chsql.Lit("otel_metrics_sum")),
			chsql.Eq(chsql.Col("name"), chsql.Lit("MetricName")),
		)).Build()
	var sumType string
	if err := target.Conn().QueryRow(ctx, query, args...).Scan(&sumType); err != nil {
		t.Fatalf("read the sum table's MetricName type: %v", err)
	}
	if sumType != "String" {
		t.Errorf("sum MetricName type = %q; the blocked table must keep String", sumType)
	}
}

func listTables(ctx context.Context, t *testing.T, client *chclient.Client, database string) []string {
	t.Helper()
	rows, err := client.Conn().Query(ctx,
		fmt.Sprintf("SELECT name FROM system.tables WHERE database = '%s' ORDER BY name", database))
	if err != nil {
		t.Fatalf("query tables: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}
	sort.Strings(out)
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
