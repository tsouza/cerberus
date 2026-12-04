package ddl

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/tsouza/cerberus/internal/chsql"
)

// The metrics MetricName check.
//
// The read path unions the gauge, sum and histogram tables through the
// merge() table function and filters MetricName in PREWHERE. ClickHouse
// rejects PREWHERE on a merge() column whose type differs between member
// tables (code 182, ILLEGAL_PREWHERE), so those three tables need one
// MetricName type. Two writers create them with different types: cerberus
// renders the cerberus-ddl fork's templates (`MetricName
// LowCardinality(String)`), and the stock OTel collector's clickhouseexporter
// renders the upstream templates (`MetricName String`). Both create each table
// with CREATE TABLE IF NOT EXISTS, one table at a time, so the set can come
// out mixed.
//
// The check runs right after the metrics CREATEs, when every unioned table
// exists, and before the ALTERs that add cerberus's catalog projections. When
// the unioned tables' MetricName types differ, the target is the type most of
// them carry (a tie goes to the first table in gauge, sum, histogram order).
// A table with another type is retyped to the target only when nothing else
// on it reads MetricName: no projection of any kind and no skip index whose
// expression reads MetricName. ClickHouse refuses to retype a column a
// projection reads (code 524), and 24.8 one a skip index reads; the
// projection data a drop-and-re-add would lose on existing parts is why the
// check never drops one (docs/operations.background.md). Every other table
// with another type is left as it is, and the check logs one warning naming
// each unioned table, its type and what blocked the retype;
// docs/operations.md has the repair runbook.
//
// The retype is a type-only MODIFY COLUMN (codec and statistics stay) sent
// with alter_sync=0, so the apply never waits on the mutation that rewrites
// the column's parts. The check never fails the apply: a failed probe or
// retype is logged, and the apply goes on.
//
// The data-sharded layout gets a report-only check over its Distributed
// wrappers, the tables merge() reads there. Each wrapper copied its columns
// from its `_local` table when it was created, and one node's system tables
// show only that node's `_local` tables, so the check cannot retype a sharded
// schema consistently; it warns, and the runbook covers that layout.

const (
	// alterSyncSetting / alterSyncNoWait make an ALTER return once its
	// metadata change is committed, without waiting for the mutation it
	// starts. The default, 1, waits for the mutation.
	alterSyncSetting = "alter_sync"
	alterSyncNoWait  = 0

	// projectionNamePattern extracts each projection name from a table's
	// create_table_query; a name is either back-quoted or runs to the next
	// space or parenthesis.
	projectionNamePattern = "PROJECTION (`[^`]+`|[^ (]+)"

	// metricNameRunbook points the warning at the repair procedure.
	metricNameRunbook = "docs/operations.md#repairing-mixed-metricname-types"
)

// metricNameCheck is the MetricName check a metrics signal plan carries.
type metricNameCheck struct {
	// tables are the merge()-unioned metrics tables, in tie-break order.
	tables []string
	// reportOnly makes the check warn without retyping anything.
	reportOnly bool
}

// metricNameTable is one unioned table as the check found it.
type metricNameTable struct {
	name string
	typ  string
	// blockers name what reads MetricName on the table besides the column
	// itself: each projection and each skip index whose expression reads it.
	blockers []string
}

// metricNameLeft is a table the check left with a MetricName type that differs
// from the target, and why.
type metricNameLeft struct {
	table  metricNameTable
	reason string
}

// metricNameOutcome is what one check found and did.
type metricNameOutcome struct {
	tables  []metricNameTable
	target  string
	retyped []string
	left    []metricNameLeft
}

// metricUnionTables returns the metrics tables the read path unions through
// merge() (schema.Metrics.ConfiguredMetricTables): gauge, sum and histogram,
// each name once.
func metricUnionTables(cfg Config) []string {
	var tables []string
	for _, table := range metricCatalogTables(cfg) {
		if !slices.Contains(tables, table) {
			tables = append(tables, table)
		}
	}
	return tables
}

// run runs the check and logs its outcome. It never fails the apply.
func (c metricNameCheck) run(ctx context.Context, conn driver.Conn, cfg Config) {
	out, err := c.reconcile(ctx, conn, cfg)
	if err != nil {
		slog.Default().Warn(
			"ddl: could not inspect the metrics tables' MetricName types; skipping the MetricName check",
			"tables", c.tables, "err", err, "runbook", metricNameRunbook,
		)
		return
	}
	for _, table := range out.retyped {
		slog.Default().Info(
			"ddl: retyped a metrics table's MetricName to match the other unioned metrics tables",
			"table", table, "to", out.target,
		)
	}
	if len(out.left) == 0 {
		return
	}
	tables := make([]string, 0, len(out.tables))
	for _, t := range out.tables {
		tables = append(tables, t.name+": "+t.typ)
	}
	left := make([]string, 0, len(out.left))
	for _, l := range out.left {
		left = append(left, l.table.name+": "+l.reason)
	}
	slog.Default().Warn(
		"ddl: the metrics tables unioned through merge() have different MetricName types, "+
			"and cerberus left them unchanged; PromQL queries that read them together fail with "+
			"ClickHouse code 182 until they are retyped by hand",
		"tables", strings.Join(tables, "; "),
		"target", out.target,
		"not_retyped", strings.Join(left, "; "),
		"runbook", metricNameRunbook,
	)
}

// reconcile probes the unioned tables and retypes each table it may. It
// returns an error only when the probe fails; a failed retype is recorded in
// the outcome.
func (c metricNameCheck) reconcile(ctx context.Context, conn driver.Conn, cfg Config) (metricNameOutcome, error) {
	tables, err := probeMetricNameTables(ctx, conn, cfg.Database, c.tables)
	if err != nil {
		return metricNameOutcome{}, err
	}
	out := metricNameOutcome{tables: tables}
	target, mixed := metricNameTypeTarget(tables)
	if !mixed {
		return out, nil
	}
	out.target = target
	retypeCtx := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{alterSyncSetting: alterSyncNoWait}))
	for _, t := range tables {
		switch {
		case t.typ == target:
			continue
		case c.reportOnly:
			out.left = append(out.left, metricNameLeft{table: t, reason: "data-sharded layout, report only"})
		case len(t.blockers) > 0:
			out.left = append(out.left, metricNameLeft{table: t, reason: "read by " + strings.Join(t.blockers, ", ")})
		default:
			if err := conn.Exec(retypeCtx, renderRetypeMetricName(cfg, t.name, target)); err != nil {
				out.left = append(out.left, metricNameLeft{table: t, reason: "retype failed: " + err.Error()})
				continue
			}
			out.retyped = append(out.retyped, t.name)
		}
	}
	return out, nil
}

// metricNameTypeTarget returns the MetricName type most of tables carry, and
// whether tables disagree at all. A tie goes to the type seen first in
// tables' order.
func metricNameTypeTarget(tables []metricNameTable) (string, bool) {
	counts := make(map[string]int, len(tables))
	var seen []string
	for _, t := range tables {
		if counts[t.typ] == 0 {
			seen = append(seen, t.typ)
		}
		counts[t.typ]++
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

// renderRetypeMetricName returns the type-only MODIFY COLUMN that retypes
// table's MetricName to typ, a type name as system.columns reports it.
func renderRetypeMetricName(cfg Config, table, typ string) string {
	stmt := chsql.AlterTableModifyColumn(cfg.Database, table, metricNameColumn, chsql.TypeRaw(typ))
	if cluster := cfg.tableCluster(); cluster != "" {
		stmt.OnCluster(cluster)
	}
	return stmt.SQL()
}

// probeMetricNameTables reads, for each of tables that exists with a
// MetricName column, its MetricName type and what else on it reads
// MetricName. The result keeps tables' order.
func probeMetricNameTables(ctx context.Context, conn driver.Conn, database string, tables []string) ([]metricNameTable, error) {
	names := make([]chsql.Frag, 0, len(tables))
	for _, table := range tables {
		names = append(names, chsql.Lit(table))
	}
	types, err := queryPairs(ctx, conn, chsql.NewQuery().
		Select(chsql.Col("table"), chsql.Col("type")).
		From(chsql.Qual("system", "columns")).
		Where(chsql.And(
			chsql.Eq(chsql.Col("database"), chsql.Lit(database)),
			chsql.In(chsql.Col("table"), names...),
			chsql.Eq(chsql.Col("name"), chsql.Lit(metricNameColumn)),
		)))
	if err != nil {
		return nil, fmt.Errorf("read MetricName types: %w", err)
	}
	indexes, err := queryPairs(ctx, conn, chsql.NewQuery().
		Select(chsql.Col("table"), chsql.Col("name")).
		From(chsql.Qual("system", "data_skipping_indices")).
		Where(chsql.And(
			chsql.Eq(chsql.Col("database"), chsql.Lit(database)),
			chsql.In(chsql.Col("table"), names...),
			chsql.Call("match", chsql.Col("expr"), chsql.Lit(`\b`+metricNameColumn+`\b`)),
		)))
	if err != nil {
		return nil, fmt.Errorf("read skip indexes: %w", err)
	}
	// system.projections is absent on ClickHouse 24.8, so the projection
	// names come from each table's CREATE statement, on every version.
	projections, err := queryPairs(ctx, conn, chsql.NewQuery().
		Select(chsql.Col("name"), chsql.Call("arrayJoin",
			chsql.Call("extractAll", chsql.Col("create_table_query"), chsql.Lit(projectionNamePattern)))).
		From(chsql.Qual("system", "tables")).
		Where(chsql.And(
			chsql.Eq(chsql.Col("database"), chsql.Lit(database)),
			chsql.In(chsql.Col("name"), names...),
		)))
	if err != nil {
		return nil, fmt.Errorf("read projections: %w", err)
	}
	var out []metricNameTable
	for _, table := range tables {
		typ, ok := types[table]
		if !ok {
			continue
		}
		var blockers []string
		for _, p := range projections[table] {
			blockers = append(blockers, "projection "+p)
		}
		for _, i := range indexes[table] {
			blockers = append(blockers, "skip index "+i)
		}
		out = append(out, metricNameTable{name: table, typ: typ[0], blockers: blockers})
	}
	return out, nil
}

// queryPairs runs a two-string-column query and groups the second column by
// the first.
func queryPairs(ctx context.Context, conn driver.Conn, q *chsql.QueryBuilder) (map[string][]string, error) {
	query, args := q.Build()
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string][]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		out[key] = append(out[key], value)
	}
	return out, rows.Err()
}
