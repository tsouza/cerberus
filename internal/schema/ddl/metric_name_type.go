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
// A table with another type is retyped to the target only when all of these
// hold:
//
//   - the layout is single-node: no data sharding, no Replicated database, no
//     ON CLUSTER and no Replicated* table engine in the config, and the table
//     itself is a plain MergeTree. On ReplicatedMergeTree the next ALTER on
//     the table waits for the retype's mutation, so the apply would wait at
//     boot; under ON CLUSTER this node's probe does not see the other hosts'
//     tables;
//   - the change is String to LowCardinality(String) or back, the one
//     conversion that cannot fail on existing rows;
//   - no projection of any kind and no skip index whose expression reads
//     MetricName is on the table. ClickHouse refuses to retype a column a
//     projection reads (code 524), and 24.8 one a skip index reads; the
//     projection data a drop-and-re-add would lose on existing parts is why
//     the check never drops one.
//
// Every other table with another type is left as it is, and the check logs
// one warning naming each unioned table, its type and why it was not
// retyped; docs/operations.md has the repair runbook and
// docs/operations.background.md the measurements behind each rule.
//
// The retype is a type-only MODIFY COLUMN (codec and statistics stay) sent
// with alter_sync=0, so the apply never waits on the mutation that rewrites
// the column's parts; on a plain MergeTree the ALTERs that follow do not wait
// on it either. The check never fails the apply: a failed probe or retype is
// logged, and the apply goes on.
//
// The data-sharded layout's check reads the Distributed wrappers, the tables
// merge() reads there, after their CREATEs.

const (
	// alterSyncSetting / alterSyncNoWait make an ALTER return once its
	// metadata change is committed, without waiting for the mutation it
	// starts. The default, 1, waits for the mutation.
	alterSyncSetting = "alter_sync"
	alterSyncNoWait  = 0

	// mergeTreeEngine is the only live table engine the check retypes.
	mergeTreeEngine = "MergeTree"

	// projectionKeyword opens a projection element in a CREATE statement's
	// column list.
	projectionKeyword = "PROJECTION "

	// metricNameRunbook points the warning at the repair procedure.
	metricNameRunbook = "docs/operations.md#repairing-mixed-metricname-types"
)

// metricNameCheck is the MetricName check a metrics signal plan carries.
type metricNameCheck struct {
	// tables are the merge()-unioned metrics tables, in tie-break order.
	tables []string
	// reportOnly, when not empty, names the layout that makes the check warn
	// without retyping anything.
	reportOnly string
}

// metricNameRetypable are the MetricName types the check converts between.
var metricNameRetypable = []string{"String", "LowCardinality(String)"}

// metricNameReportOnly returns why cfg's layout makes the MetricName check
// report-only, or "" for a single-node layout the check may retype.
func metricNameReportOnly(cfg Config) string {
	switch {
	case cfg.DataShardCount > 1:
		return "data-sharded layout"
	case cfg.DatabaseEngine.Replicated:
		return "Replicated database"
	case cfg.Cluster != "":
		return "ON CLUSTER layout"
	case strings.HasPrefix(cfg.Engine, "Replicated"):
		return "Replicated table engine"
	}
	return ""
}

// metricNameTable is one unioned table as the check found it.
type metricNameTable struct {
	name   string
	typ    string
	engine string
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
		case c.reportOnly != "":
			out.left = append(out.left, metricNameLeft{table: t, reason: c.reportOnly + ", report only"})
		case t.engine != mergeTreeEngine:
			out.left = append(out.left, metricNameLeft{table: t, reason: t.engine + " engine, report only"})
		case !slices.Contains(metricNameRetypable, t.typ) || !slices.Contains(metricNameRetypable, target):
			out.left = append(out.left, metricNameLeft{table: t, reason: "only String and LowCardinality(String) are retyped"})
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
// table's MetricName to typ, a type name as system.columns reports it. It
// carries no ON CLUSTER: a clustered layout is report-only.
func renderRetypeMetricName(cfg Config, table, typ string) string {
	return chsql.AlterTableModifyColumn(cfg.Database, table, metricNameColumn, chsql.TypeRaw(typ)).SQL()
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
	query, args := chsql.NewQuery().
		Select(chsql.Col("name"), chsql.Col("engine"), chsql.Col("create_table_query")).
		From(chsql.Qual("system", "tables")).
		Where(chsql.And(
			chsql.Eq(chsql.Col("database"), chsql.Lit(database)),
			chsql.In(chsql.Col("name"), names...),
		)).Build()
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read tables: %w", err)
	}
	defer func() { _ = rows.Close() }()
	engines := map[string]string{}
	projections := map[string][]string{}
	for rows.Next() {
		var name, engine, create string
		if err := rows.Scan(&name, &engine, &create); err != nil {
			return nil, fmt.Errorf("read tables: %w", err)
		}
		engines[name] = engine
		projections[name] = projectionNames(create)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read tables: %w", err)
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
		out = append(out, metricNameTable{name: table, typ: typ[0], engine: engines[table], blockers: blockers})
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

// projectionNames returns the names of the projections a CREATE TABLE
// statement declares, unquoted. It reads only the top level of the statement's
// first parenthesised list, the column list, so a PROJECTION inside a string
// literal, a quoted identifier or a later clause (a table COMMENT) is not one.
func projectionNames(create string) []string {
	var names []string
	depth := 0
	elementStart := false
	for i := 0; i < len(create); i++ {
		switch c := create[i]; c {
		case '\'', '`', '"':
			i = skipQuoted(create, i)
			elementStart = false
		case '(':
			depth++
			elementStart = depth == 1
		case ')':
			depth--
			if depth == 0 {
				return names
			}
		case ',':
			elementStart = depth == 1
		case ' ', '\t', '\n', '\r':
		default:
			if elementStart && strings.HasPrefix(create[i:], projectionKeyword) {
				name, end := readIdentifier(create, i+len(projectionKeyword))
				names = append(names, name)
				i = end - 1
			}
			elementStart = false
		}
	}
	return names
}

// skipQuoted returns the index of the quote that closes the quoted token
// opening at s[start]. A doubled quote or a backslash escapes the next byte.
func skipQuoted(s string, start int) int {
	quote := s[start]
	for i := start + 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case quote:
			if i+1 < len(s) && s[i+1] == quote {
				i++
				continue
			}
			return i
		}
	}
	return len(s)
}

// readIdentifier reads the identifier starting at s[start], back-quoted or
// bare, and returns it unquoted with the index just past it.
func readIdentifier(s string, start int) (string, int) {
	if start < len(s) && s[start] == '`' {
		end := skipQuoted(s, start)
		name := strings.ReplaceAll(s[start+1:min(end, len(s))], "``", "`")
		return strings.ReplaceAll(name, "\\`", "`"), end + 1
	}
	end := start
	for end < len(s) && !strings.ContainsRune(" (\t\n", rune(s[end])) {
		end++
	}
	return s[start:end], end
}
