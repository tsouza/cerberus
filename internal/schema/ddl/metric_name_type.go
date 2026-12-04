package ddl

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/tsouza/cerberus/internal/chsql"
)

// The metrics tables' MetricName column must have ONE type across every
// metrics table. The read path unions them through the merge() table function
// and filters MetricName in PREWHERE, and ClickHouse rejects PREWHERE on a
// merge() column whose type differs between member tables (code 182,
// ILLEGAL_PREWHERE): every PromQL query over the union then fails.
//
// Two writers create these tables with different MetricName types. Cerberus
// renders the cerberus-ddl fork's templates, which declare
// `MetricName LowCardinality(String)`; the stock OTel collector's
// clickhouseexporter (`create_schema: true`, its default) renders the upstream
// templates, which declare `MetricName String`. Every CREATE is
// `CREATE TABLE IF NOT EXISTS`, one table at a time, so when both writers
// start against an empty database each table goes to whichever writer reaches
// it first, and the set can come out mixed.
//
// applySignal therefore reconciles the type right after the metrics CREATEs,
// when every metrics table exists and no writer creates another one: a table
// whose MetricName type differs from the one most metrics tables carry is
// retyped to that type. The choice depends only on the tables' current
// types, and every retype moves a table to it, so concurrent cerberus
// replicas reconciling the same tables converge on the same type. Retyping the
// minority keeps the rewrite to the fewest tables: in a startup race those
// are freshly created, and alongside an existing collector-created schema they
// are the tables cerberus just added. A schema whose tables already agree is
// never touched.
//
// The reconcile runs before the projection ALTERs that follow the CREATEs,
// because ClickHouse refuses to retype a column a projection reads (code 524).
// A table that already carries cerberus's catalog projections — a mixed
// schema left by an earlier cerberus — has them dropped before the retype;
// the projection ALTERs right after re-add them.

// metricsFactTables returns the configured metrics tables in a fixed order
// (gauge, sum, histogram, exponential histogram, summary), each name once.
func metricsFactTables(cfg Config) []string {
	names := []string{
		cfg.Tables.MetricsGauge,
		cfg.Tables.MetricsSum,
		cfg.Tables.MetricsHistogram,
		cfg.Tables.MetricsExpHistogram,
		cfg.Tables.MetricsSummary,
	}
	tables := make([]string, 0, len(names))
	for _, table := range names {
		if !slices.Contains(tables, table) {
			tables = append(tables, table)
		}
	}
	return tables
}

// metricCatalogTables returns the metrics tables that carry the
// metricCatalogProjections: gauge, sum and histogram.
func metricCatalogTables(cfg Config) []string {
	return []string{cfg.Tables.MetricsGauge, cfg.Tables.MetricsSum, cfg.Tables.MetricsHistogram}
}

// metricNameTypes reads the deployed MetricName type of each of tables from
// system.columns. A table that does not exist, or has no MetricName column,
// has no entry.
func metricNameTypes(ctx context.Context, conn driver.Conn, cfg Config, tables []string) (map[string]string, error) {
	names := make([]chsql.Frag, 0, len(tables))
	for _, table := range tables {
		names = append(names, chsql.Lit(table))
	}
	query, args := chsql.NewQuery().
		Select(chsql.Col("table"), chsql.Col("type")).
		From(chsql.Qual("system", "columns")).
		Where(chsql.And(
			chsql.Eq(chsql.Col("database"), chsql.Lit(cfg.Database)),
			chsql.In(chsql.Col("table"), names...),
			chsql.Eq(chsql.Col("name"), chsql.Lit(metricNameColumn)),
		)).
		Build()
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	types := make(map[string]string, len(tables))
	for rows.Next() {
		var table, typ string
		if err := rows.Scan(&table, &typ); err != nil {
			return nil, err
		}
		types[table] = typ
	}
	return types, rows.Err()
}

// metricNameTypeTarget returns the MetricName type the most of tables carry,
// and whether tables disagree at all. A tie goes to the type seen first in
// tables' order. Tables absent from types are ignored.
func metricNameTypeTarget(tables []string, types map[string]string) (string, bool) {
	counts := make(map[string]int, len(tables))
	var seen []string
	for _, table := range tables {
		typ, ok := types[table]
		if !ok {
			continue
		}
		if counts[typ] == 0 {
			seen = append(seen, typ)
		}
		counts[typ]++
	}
	if len(seen) < 2 {
		return "", false
	}
	target := seen[0]
	for _, typ := range seen[1:] {
		if counts[typ] > counts[target] {
			target = typ
		}
	}
	return target, true
}

// renderRetypeMetricName returns the ALTERs that retype table's MetricName
// column to typ: on a catalog table, first a DROP PROJECTION for each catalog
// projection (ClickHouse refuses to retype a column a projection reads), then
// the type-only MODIFY COLUMN, which keeps the column's codec and statistics.
// typ is a type name as system.columns reports it.
func renderRetypeMetricName(cfg Config, table, typ string) []string {
	cluster := cfg.tableCluster()
	var stmts []string
	if slices.Contains(metricCatalogTables(cfg), table) {
		for _, p := range metricCatalogProjections {
			drop := chsql.AlterTableDropProjection(cfg.Database, table, p.name)
			if cluster != "" {
				drop.OnCluster(cluster)
			}
			stmts = append(stmts, drop.SQL())
		}
	}
	modify := chsql.AlterTableModifyColumn(cfg.Database, table, metricNameColumn, chsql.TypeRaw(typ))
	if cluster != "" {
		modify.OnCluster(cluster)
	}
	return append(stmts, modify.SQL())
}

// reconcileMetricNameType retypes every metrics table whose MetricName type
// differs from the type most metrics tables carry, so the merge() union the
// read path filters in PREWHERE has one MetricName type. It is a no-op when
// the tables already agree.
func reconcileMetricNameType(ctx context.Context, conn driver.Conn, cfg Config) error {
	tables := metricsFactTables(cfg)
	types, err := metricNameTypes(ctx, conn, cfg, tables)
	if err != nil {
		return fmt.Errorf("ddl: inspect metrics %s types: %w", metricNameColumn, err)
	}
	target, mixed := metricNameTypeTarget(tables, types)
	if !mixed {
		return nil
	}
	for _, table := range tables {
		got, ok := types[table]
		if !ok || got == target {
			continue
		}
		slog.Default().Warn(
			"ddl: metrics table's MetricName type differs from the other metrics tables; retyping it",
			"table", table, "from", got, "to", target,
		)
		for _, stmt := range renderRetypeMetricName(cfg, table, target) {
			if err := conn.Exec(ctx, stmt); err != nil {
				return fmt.Errorf("ddl: retype %s.%s %s to %s: %w", cfg.Database, table, metricNameColumn, target, err)
			}
		}
	}
	return nil
}
