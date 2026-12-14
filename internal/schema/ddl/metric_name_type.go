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
// The check probes the unioned tables right after the metrics CREATEs, when
// every one of them exists, and before the ALTERs that add cerberus's catalog
// projections. Under data sharding the tables it probes and retypes are the
// per-shard `_local` tables. With a cluster configured the probe reads every
// host's system tables through clusterAllReplicas.
//
// When the unioned tables' MetricName types differ, the target is the type
// most of them carry (a tie goes to the first table in gauge, sum, histogram
// order). A table with another type is retyped to the target only when all of
// these hold:
//
//   - every host reports the table with one type and one engine, and that
//     engine is MergeTree or ReplicatedMergeTree;
//   - the change is String to LowCardinality(String) or back, the one
//     conversion that cannot fail on existing rows;
//   - no projection of any kind and no skip index whose expression reads
//     MetricName is on the table. ClickHouse refuses to retype a column a
//     projection reads (code 524), and 24.8 one a skip index reads; the
//     projection data a drop-and-re-add would lose on existing parts is why
//     the check never drops one;
//   - no earlier MetricName retype of the table is still mutating it.
//
// The retype is a type-only MODIFY COLUMN (codec and statistics stay) sent
// with alter_sync=0, ON CLUSTER where the table's other DDL is, so it returns
// once the new type is committed, without waiting for the mutation that
// rewrites the column's parts. When it runs depends on the engine:
//
//   - MergeTree: at once, before the table's other ALTERs, which do not wait
//     on the mutation;
//   - ReplicatedMergeTree: after every other statement of the metrics apply.
//     There the next ALTER on the table waits for the mutation, so the apply
//     skips the table's own ALTERs (catalog projections, skip index,
//     statistics) and returns them in its FollowUp, which runs them once the
//     mutation has finished on every host.
//
// A ReplicatedMergeTree union table that a MetricName mutation is still
// rewriting, started by this apply or by an earlier process, has its ALTERs
// deferred the same way and is never retyped a second time.
//
// Under data sharding each Distributed wrapper copied its column types from
// its `_local` table when it was created, so once every `_local` union table
// carries one type, the check retypes each wrapper that differs from it; a
// wrapper ALTER changes metadata only.
//
// Every other table with another type is left as it is, and the check logs
// one warning naming each unioned table, its type and why it was not
// retyped; docs/operations.md has the repair runbook and
// docs/operations.background.md the measurements behind each rule. The check
// never fails the apply: a failed probe or retype is logged, and the apply
// goes on.

const (
	// alterSyncSetting / alterSyncNoWait make an ALTER return once its
	// metadata change is committed, without waiting for the mutation it
	// starts. The default, 1, waits for the mutation.
	alterSyncSetting = "alter_sync"
	alterSyncNoWait  = 0

	// mergeTreeEngine is the engine whose tables are retyped before their
	// other ALTERs.
	mergeTreeEngine = "MergeTree"
	// replicatedMergeTreeEngine is the engine whose tables are retyped last,
	// with their other ALTERs deferred to the FollowUp.
	replicatedMergeTreeEngine = "ReplicatedMergeTree"
	// distributedEngine is the engine of the data-sharded layout's wrappers.
	distributedEngine = "Distributed"

	// projectionKeyword opens a projection element in a CREATE statement's
	// column list.
	projectionKeyword = "PROJECTION "

	// metricNameMutationPattern matches system.mutations.command for a
	// MODIFY COLUMN of MetricName: 24.8 reports the retype as
	// "MODIFY COLUMN IF EXISTS `MetricName` LowCardinality(String)", 26.8 the
	// same in parentheses.
	metricNameMutationPattern = "MODIFY COLUMN (IF EXISTS )?`?" + metricNameColumn + "`? "

	// clusterAllReplicasFunction reads a system table on every host of a
	// cluster.
	clusterAllReplicasFunction = "clusterAllReplicas"

	// metricNameRunbook points the warning at the repair procedure.
	metricNameRunbook = "docs/operations.md#repairing-mixed-metricname-types"
)

// metricNameCheck is the MetricName check a metrics signal plan carries.
type metricNameCheck struct {
	// tables are the merge()-unioned physical metrics tables, in tie-break
	// order: the `_local` tables under data sharding.
	tables []string
	// wrappers are, under data sharding, the Distributed wrappers over
	// tables; nil otherwise.
	wrappers []string
}

// metricNameRetypable are the MetricName types the check converts between.
var metricNameRetypable = []string{"String", "LowCardinality(String)"}

// metricNameTable is one unioned table as the check found it, over every
// host the probe read.
type metricNameTable struct {
	name    string
	types   []string
	engines []string
	// blockers name what reads MetricName on the table besides the column
	// itself: each projection and each skip index whose expression reads it.
	blockers []string
	// mutating is set when a MetricName MODIFY COLUMN mutation is not done on
	// some host. It is read only when some unioned table is
	// ReplicatedMergeTree.
	mutating bool
}

// typ returns the table's MetricName type, or "" when hosts disagree.
func (t metricNameTable) typ() string {
	if len(t.types) == 1 {
		return t.types[0]
	}
	return ""
}

// engine returns the table's engine, or "" when hosts disagree.
func (t metricNameTable) engine() string {
	if len(t.engines) == 1 {
		return t.engines[0]
	}
	return ""
}

// metricNameLeft is a table the check left with a MetricName type that differs
// from the target, and why.
type metricNameLeft struct {
	table  metricNameTable
	reason string
}

// metricNameRetyped is a table the check retyped, and to what.
type metricNameRetyped struct {
	table string
	to    string
}

// metricNameReconcile is one check's state across an apply of the metrics
// signal: what the probe found, the retypes it ran or has still to run, and
// the ALTERs it deferred.
type metricNameReconcile struct {
	check   metricNameCheck
	probeOK bool
	tables  []metricNameTable
	target  string
	retyped []metricNameRetyped
	left    []metricNameLeft
	// last are the tables retyped after every other statement.
	last []metricNameTable
	// deferred are the tables whose ALTERs the apply skips, in probe order,
	// with the statements skipped so far.
	deferred []deferredTable
}

// deferredTable is a metrics table whose ALTERs an apply deferred until its
// MetricName mutation finishes, and those ALTERs, in apply order.
type deferredTable struct {
	table      string
	statements []string
}

// metricUnionTables returns the metrics tables the read path unions through
// merge() (schema.Metrics.ConfiguredMetricTables): gauge, sum and histogram,
// each name once.
func metricUnionTables(cfg Config) []string {
	var tables []string
	for _, table := range metricMergeTables(cfg) {
		if !slices.Contains(tables, table) {
			tables = append(tables, table)
		}
	}
	return tables
}

// begin probes the unioned tables, retypes each MergeTree table it may, and
// records the ReplicatedMergeTree tables to retype last and to defer. It
// never fails the apply: a failed probe is logged, and the check stops.
func (c metricNameCheck) begin(ctx context.Context, conn driver.Conn, cfg Config) *metricNameReconcile {
	r := &metricNameReconcile{check: c}
	tables, err := probeMetricNameTables(ctx, conn, cfg, c.tables)
	if err != nil {
		slog.Default().Warn(
			"ddl: could not inspect the metrics tables' MetricName types; skipping the MetricName check",
			"tables", c.tables, "err", err, "runbook", metricNameRunbook,
		)
		return r
	}
	r.probeOK = true
	r.tables = tables
	for _, t := range tables {
		if t.mutating && t.engine() == replicatedMergeTreeEngine {
			r.deferTable(t.name)
		}
	}
	target, mixed := metricNameTypeTarget(tables)
	if !mixed {
		return r
	}
	r.target = target
	for _, t := range tables {
		if t.typ() == target {
			continue
		}
		if reason := retypeRefusal(t, target); reason != "" {
			r.left = append(r.left, metricNameLeft{table: t, reason: reason})
			continue
		}
		if t.engine() == replicatedMergeTreeEngine {
			r.last = append(r.last, t)
			r.deferTable(t.name)
			continue
		}
		r.retype(ctx, conn, cfg, t, target)
	}
	return r
}

// retypeRefusal returns why t may not be retyped to target, or "".
func retypeRefusal(t metricNameTable, target string) string {
	switch {
	case t.typ() == "":
		return "hosts disagree on its type (" + strings.Join(t.types, ", ") + "), report only"
	case t.engine() == "":
		return "hosts disagree on its engine (" + strings.Join(t.engines, ", ") + "), report only"
	case t.engine() != mergeTreeEngine && t.engine() != replicatedMergeTreeEngine:
		return t.engine() + " engine, report only"
	case !slices.Contains(metricNameRetypable, t.typ()) || !slices.Contains(metricNameRetypable, target):
		return "only String and LowCardinality(String) are retyped"
	case len(t.blockers) > 0:
		return "read by " + strings.Join(t.blockers, ", ")
	case t.mutating:
		return "a MetricName mutation is still running on it"
	}
	return ""
}

// retype runs t's retype to typ, recording the outcome.
func (r *metricNameReconcile) retype(ctx context.Context, conn driver.Conn, cfg Config, t metricNameTable, typ string) {
	noWait := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{alterSyncSetting: alterSyncNoWait}))
	if err := conn.Exec(noWait, renderRetypeMetricName(cfg, t.name, typ)); err != nil {
		r.left = append(r.left, metricNameLeft{table: t, reason: "retype failed: " + err.Error()})
		return
	}
	r.retyped = append(r.retyped, metricNameRetyped{table: t.name, to: typ})
}

// deferTable marks table's ALTERs as deferred.
func (r *metricNameReconcile) deferTable(table string) {
	if !r.defers(table) {
		r.deferred = append(r.deferred, deferredTable{table: table})
	}
}

// defers reports whether the apply skips the ALTERs on table.
func (r *metricNameReconcile) defers(table string) bool {
	return r != nil && table != "" && slices.ContainsFunc(r.deferred, func(d deferredTable) bool { return d.table == table })
}

// deferStatement records stmt, an ALTER on table, for the FollowUp.
func (r *metricNameReconcile) deferStatement(table, stmt string) {
	for i := range r.deferred {
		if r.deferred[i].table == table {
			r.deferred[i].statements = append(r.deferred[i].statements, stmt)
		}
	}
}

// finish runs the retypes held for the end of the apply, aligns the
// data-sharded wrappers, logs the outcome and returns the deferred tables.
func (r *metricNameReconcile) finish(ctx context.Context, conn driver.Conn, cfg Config) []deferredTable {
	if r == nil || !r.probeOK {
		return nil
	}
	for _, t := range r.last {
		r.retype(ctx, conn, cfg, t, r.target)
	}
	r.alignWrappers(ctx, conn, cfg)
	r.log()
	return r.deferred
}

// alignWrappers retypes, under data sharding, each Distributed wrapper whose
// MetricName type differs from the one type every `_local` union table now
// carries. It does nothing while a `_local` union table is left with another
// type.
func (r *metricNameReconcile) alignWrappers(ctx context.Context, conn driver.Conn, cfg Config) {
	if r.check.wrappers == nil || len(r.left) > 0 || len(r.tables) == 0 {
		return
	}
	target := r.target
	if target == "" {
		target = r.tables[0].typ()
	}
	wrappers, err := probeMetricNameTables(ctx, conn, cfg, r.check.wrappers)
	if err != nil {
		slog.Default().Warn(
			"ddl: could not inspect the Distributed metrics tables' MetricName types; leaving them unchanged",
			"tables", r.check.wrappers, "err", err, "runbook", metricNameRunbook,
		)
		return
	}
	for _, w := range wrappers {
		switch {
		case w.typ() == target:
		case w.typ() == "" || w.engine() != distributedEngine:
			r.left = append(r.left, metricNameLeft{table: w, reason: "not a Distributed table with one type on every host, report only"})
		default:
			r.retype(ctx, conn, cfg, w, target)
		}
	}
}

// log logs the outcome. It warns only when a table was left with another
// type.
func (r *metricNameReconcile) log() {
	for _, rt := range r.retyped {
		slog.Default().Info(
			"ddl: retyped a metrics table's MetricName to match the other unioned metrics tables",
			"table", rt.table, "to", rt.to,
		)
	}
	for _, d := range r.deferred {
		slog.Default().Info(
			"ddl: a MetricName mutation is rewriting a replicated metrics table; "+
				"its own ALTERs are deferred until the mutation finishes",
			"table", d.table, "deferred_statements", len(d.statements),
		)
	}
	if len(r.left) == 0 {
		return
	}
	tables := make([]string, 0, len(r.tables))
	for _, t := range r.tables {
		tables = append(tables, t.name+": "+strings.Join(t.types, " | "))
	}
	left := make([]string, 0, len(r.left))
	for _, l := range r.left {
		left = append(left, l.table.name+": "+l.reason)
	}
	slog.Default().Warn(
		"ddl: the metrics tables unioned through merge() have different MetricName types, "+
			"and cerberus left them unchanged; PromQL queries that read them together fail with "+
			"ClickHouse code 182 until they are retyped by hand",
		"tables", strings.Join(tables, "; "),
		"target", r.target,
		"not_retyped", strings.Join(left, "; "),
		"runbook", metricNameRunbook,
	)
}

// metricNameTypeTarget returns the MetricName type most of tables carry, and
// whether tables disagree at all: two tables with different types, or a
// table whose hosts disagree. A tie goes to the type seen first in tables'
// order; a table whose hosts disagree does not vote.
func metricNameTypeTarget(tables []metricNameTable) (string, bool) {
	counts := make(map[string]int, len(tables))
	var seen []string
	split := false
	for _, t := range tables {
		typ := t.typ()
		if typ == "" {
			split = true
			continue
		}
		if counts[typ] == 0 {
			seen = append(seen, typ)
		}
		counts[typ]++
	}
	if len(seen) == 0 || (len(seen) == 1 && !split) {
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
// table's MetricName to typ, a type name as system.columns reports it, ON
// CLUSTER where the table's other DDL is.
func renderRetypeMetricName(cfg Config, table, typ string) string {
	stmt := chsql.AlterTableModifyColumn(cfg.Database, table, metricNameColumn, chsql.TypeRaw(typ))
	if cluster := cfg.tableCluster(); cluster != "" {
		stmt.OnCluster(cluster)
	}
	return stmt.SQL()
}

// systemTable returns system.<name>, read on every host of cfg.Cluster
// through clusterAllReplicas when a cluster is configured.
func systemTable(cfg Config, name string) chsql.Frag {
	if cfg.Cluster == "" {
		return chsql.Qual("system", name)
	}
	return chsql.Call(clusterAllReplicasFunction, chsql.Lit(cfg.Cluster), chsql.Qual("system", name))
}

// tableNames returns tables as literals for an IN list.
func tableNames(tables []string) []chsql.Frag {
	names := make([]chsql.Frag, 0, len(tables))
	for _, table := range tables {
		names = append(names, chsql.Lit(table))
	}
	return names
}

// probeMetricNameTables reads, for each of tables that exists with a
// MetricName column, its MetricName types, its engines and what else on it
// reads MetricName, over every host systemTable reads. When some host holds
// one of tables as ReplicatedMergeTree it also reads which of them a
// MetricName mutation is still rewriting. The result keeps tables' order.
func probeMetricNameTables(ctx context.Context, conn driver.Conn, cfg Config, tables []string) ([]metricNameTable, error) {
	names := tableNames(tables)
	types, err := queryPairs(ctx, conn, chsql.NewQuery().
		Select(chsql.Col("table"), chsql.Col("type")).
		From(systemTable(cfg, "columns")).
		Where(chsql.And(
			chsql.Eq(chsql.Col("database"), chsql.Lit(cfg.Database)),
			chsql.In(chsql.Col("table"), names...),
			chsql.Eq(chsql.Col("name"), chsql.Lit(metricNameColumn)),
		)))
	if err != nil {
		return nil, fmt.Errorf("read MetricName types: %w", err)
	}
	indexes, err := queryPairs(ctx, conn, chsql.NewQuery().
		Select(chsql.Col("table"), chsql.Col("name")).
		From(systemTable(cfg, "data_skipping_indices")).
		Where(chsql.And(
			chsql.Eq(chsql.Col("database"), chsql.Lit(cfg.Database)),
			chsql.In(chsql.Col("table"), names...),
			chsql.Call("match", chsql.Col("expr"), chsql.Lit(`\b`+metricNameColumn+`\b`)),
		)))
	if err != nil {
		return nil, fmt.Errorf("read skip indexes: %w", err)
	}
	engines, projections, err := probeTableDefinitions(ctx, conn, cfg, names)
	if err != nil {
		return nil, err
	}
	var mutating map[string][]string
	if slices.ContainsFunc(tables, func(table string) bool {
		return slices.Contains(engines[table], replicatedMergeTreeEngine)
	}) {
		if mutating, err = pendingMetricNameMutations(ctx, conn, cfg, tables); err != nil {
			return nil, err
		}
	}
	var out []metricNameTable
	for _, table := range tables {
		typ, ok := types[table]
		if !ok {
			continue
		}
		var blockers []string
		for _, p := range distinct(projections[table]) {
			blockers = append(blockers, "projection "+p)
		}
		for _, i := range distinct(indexes[table]) {
			blockers = append(blockers, "skip index "+i)
		}
		_, pending := mutating[table]
		out = append(out, metricNameTable{
			name: table, types: distinct(typ), engines: distinct(engines[table]),
			blockers: blockers, mutating: pending,
		})
	}
	return out, nil
}

// probeTableDefinitions reads the engines and the projection names of the
// tables names lists, over every host systemTable reads.
func probeTableDefinitions(ctx context.Context, conn driver.Conn, cfg Config, names []chsql.Frag) (engines, projections map[string][]string, err error) {
	// system.projections is absent on ClickHouse 24.8, so the projection
	// names come from each table's CREATE statement, on every version.
	query, args := chsql.NewQuery().
		Select(chsql.Col("name"), chsql.Col("engine"), chsql.Col("create_table_query")).
		From(systemTable(cfg, "tables")).
		Where(chsql.And(
			chsql.Eq(chsql.Col("database"), chsql.Lit(cfg.Database)),
			chsql.In(chsql.Col("name"), names...),
		)).Build()
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("read tables: %w", err)
	}
	defer func() { _ = rows.Close() }()
	engines = map[string][]string{}
	projections = map[string][]string{}
	for rows.Next() {
		var name, engine, create string
		if err := rows.Scan(&name, &engine, &create); err != nil {
			return nil, nil, fmt.Errorf("read tables: %w", err)
		}
		engines[name] = append(engines[name], engine)
		projections[name] = append(projections[name], projectionNames(create)...)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("read tables: %w", err)
	}
	return engines, projections, nil
}

// pendingMetricNameMutations returns each of tables that a MetricName MODIFY
// COLUMN mutation is not done on, on some host systemTable reads, with the
// mutation's latest failure reasons (empty while it has not failed).
func pendingMetricNameMutations(ctx context.Context, conn driver.Conn, cfg Config, tables []string) (map[string][]string, error) {
	pending, err := queryPairs(ctx, conn, chsql.NewQuery().
		Select(chsql.Col("table"), chsql.Col("latest_fail_reason")).
		From(systemTable(cfg, "mutations")).
		Where(chsql.And(
			chsql.Eq(chsql.Col("database"), chsql.Lit(cfg.Database)),
			chsql.In(chsql.Col("table"), tableNames(tables)...),
			chsql.Not(chsql.Col("is_done")),
			chsql.Call("match", chsql.Col("command"), chsql.Lit(metricNameMutationPattern)),
		)))
	if err != nil {
		return nil, fmt.Errorf("read MetricName mutations: %w", err)
	}
	return pending, nil
}

// distinct returns values sorted, each once.
func distinct(values []string) []string {
	out := slices.Clone(values)
	slices.Sort(out)
	return slices.Compact(out)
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
