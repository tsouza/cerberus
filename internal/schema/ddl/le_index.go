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
	"github.com/tsouza/cerberus/internal/schema"
)

// The stored-`le` index.
//
// histogram_quantile counts every float series that carries an `le` label as
// a bucket rung, whatever its metric name. Whether a plain-named selector's
// rows carry one is a fact about the stored data, so the read path asks
// ClickHouse — and must not read the query window to find out. The
// idx_attr_le skip index answers it from the index alone: a set index over
// an expression that is the row's MetricName when its Attributes or
// ResourceAttributes hold an `le` key and the empty string otherwise
// (schema.LeIndex). `<expression> = '<name>'` then skips every granule whose rows of
// that name carry no `le`, a granule shared with another metric's `le` rows
// included, so for a metric with no `le` it reads no row.
//
// The metrics apply adds the index to each merge()-unioned metrics table
// (gauge, sum, histogram). A newly added skip index covers only the parts
// written afterwards, so when the ADD INDEX adds it, the apply also queues
// `MATERIALIZE INDEX idx_attr_le`, without waiting for the mutation. The
// index serves a table only once it exists there and no MATERIALIZE INDEX
// of it is pending; until then the read path keeps answering a plain-named
// selector as one with no `le`, reading nothing. The FollowUp watches the
// pending mutations and reports each table as it becomes ready.

const (
	// leIndexName is the stored-`le` skip index's name.
	leIndexName = "idx_attr_le"
	// leIndexType is a set index with no size cap: a granule's set holds the
	// empty string and the names of the metrics in it whose rows carry `le`,
	// a handful at most, and a capped set that overflows stops skipping.
	leIndexType = "set(0)"
	// leIndexGranularity gives one set per granule, the finest skip.
	leIndexGranularity = 1

	// leIndexMutationPattern matches system.mutations.command for the
	// index's MATERIALIZE INDEX.
	leIndexMutationPattern = "MATERIALIZE INDEX `?" + leIndexName + "`?"

	// leIndexRunbook points the warnings at the operations section.
	leIndexRunbook = "docs/operations.md#the-stored-le-index"
)

// leIndexTables returns the tables the stored-`le` index is added to: the
// physical merge()-unioned metrics tables, the `_local` tables under data
// sharding.
func leIndexTables(cfg Config) []string {
	return metricUnionTables(physicalTableConfig(cfg, Metrics))
}

// renderAddLeIndex returns the idempotent ADD INDEX of the stored-`le` index
// on table, ON CLUSTER where the table's other DDL is.
func renderAddLeIndex(cfg Config, table string) string {
	stmt := chsql.AlterTableAddIndex(cfg.Database, table, leIndexName, leIndexExpr(), leIndexType, leIndexGranularity)
	if cluster := cfg.tableCluster(); cluster != "" {
		stmt.OnCluster(cluster)
	}
	return stmt.SQL()
}

// renderMaterializeLeIndex returns the MATERIALIZE INDEX that builds the
// stored-`le` index on table's existing parts.
func renderMaterializeLeIndex(cfg Config, table string) string {
	stmt := chsql.AlterTableMaterializeIndex(cfg.Database, table, leIndexName)
	if cluster := cfg.tableCluster(); cluster != "" {
		stmt.OnCluster(cluster)
	}
	return stmt.SQL()
}

// leIndexExpr is the indexed expression over the OTel-CH metric columns: `if(mapContainsKey(Attributes, 'le') OR
// mapContainsKey(ResourceAttributes, 'le'), MetricName, ”)`.
func leIndexExpr() chsql.Frag {
	label := chsql.InlineLit(schema.BucketBoundLabel)
	return chsql.Call(
		"if",
		chsql.Or(
			chsql.Call("mapContainsKey", chsql.Col(metricAttributesColumn), label),
			chsql.Call("mapContainsKey", chsql.Col(metricResourceAttributesColumn), label),
		),
		chsql.Col(metricNameColumn),
		chsql.InlineLit(""),
	)
}

// leIndexApply runs the stored-`le` index's statements of one apply: the
// ADD INDEX, and the MATERIALIZE INDEX that follows it, which runs only when
// the ADD INDEX added the index and never waits for the mutation. The zero
// value is ready to use.
type leIndexApply struct {
	// skip records the tables whose MATERIALIZE INDEX does not run: the index
	// was already there, or reading whether it was failed.
	skip map[string]bool
}

// exec runs stmt, a statement on table, when it is one of the stored-`le`
// index's, and reports whether it was.
func (a *leIndexApply) exec(ctx context.Context, conn driver.Conn, cfg Config, table, stmt string) (bool, error) {
	switch stmt {
	case renderAddLeIndex(cfg, table):
		existed, err := leIndexExists(ctx, conn, cfg, table)
		if err != nil {
			slog.Default().Warn(
				"ddl: could not read whether a metrics table carries the stored-le index; "+
					"leaving it without the index until the next schema apply",
				"table", table, "err", err, "runbook", leIndexRunbook,
			)
			a.skipMaterialize(table)
			return true, nil
		}
		if existed {
			a.skipMaterialize(table)
		}
		return true, conn.Exec(ctx, stmt)
	case renderMaterializeLeIndex(cfg, table):
		if a.skip[table] {
			return true, nil
		}
		noWait := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{alterSyncSetting: alterSyncNoWait}))
		if err := conn.Exec(noWait, stmt); err != nil {
			return true, fmt.Errorf("queue the %s backfill of %s: %w", leIndexName, table, err)
		}
		slog.Default().Info(
			"ddl: added the stored-le index to a metrics table and queued its backfill; "+
				"histogram_quantile reads stored le labels of plain-named series there once it finishes",
			"table", table, "runbook", leIndexRunbook,
		)
		return true, nil
	}
	return false, nil
}

// skipMaterialize records that table's MATERIALIZE INDEX does not run.
func (a *leIndexApply) skipMaterialize(table string) {
	if a.skip == nil {
		a.skip = map[string]bool{}
	}
	a.skip[table] = true
}

// leIndexExists reports whether table carries the stored-`le` index on the
// connected host.
func leIndexExists(ctx context.Context, conn driver.Conn, cfg Config, table string) (bool, error) {
	indexes, err := queryPairs(ctx, conn, chsql.NewQuery().
		Select(chsql.Col("table"), chsql.Col("name")).
		From(chsql.Qual("system", "data_skipping_indices")).
		Where(chsql.And(
			chsql.Eq(chsql.Col("database"), chsql.Lit(cfg.Database)),
			chsql.Eq(chsql.Col("table"), chsql.Lit(table)),
		)))
	if err != nil {
		return false, err
	}
	return slices.Contains(indexes[table], leIndexName), nil
}

// leIndexTable is one table the stored-`le` index is added to: its physical
// name, and the name the read path scans it under (the Distributed wrapper's
// under data sharding).
type leIndexTable struct {
	physical string
	served   string
}

// leIndexTargets returns the tables the stored-`le` index is added to under
// cfg, with the names the read path scans them under.
func leIndexTargets(cfg Config) []leIndexTable {
	physical := leIndexTables(cfg)
	served := metricUnionTables(cfg)
	targets := make([]leIndexTable, len(physical))
	for i := range physical {
		targets[i] = leIndexTable{physical: physical[i], served: served[i]}
	}
	return targets
}

// leIndexReadiness splits tables into those the stored-`le` index serves —
// it exists on every host holding the table, and no MATERIALIZE INDEX of it
// is pending on any — and those still waiting, each in tables' order. It
// warns about each waiting table whose backfill reports a failure.
func leIndexReadiness(ctx context.Context, conn driver.Conn, cfg Config, tables []leIndexTable) (ready, waiting []leIndexTable, err error) {
	physical := make([]string, 0, len(tables))
	for _, t := range tables {
		physical = append(physical, t.physical)
	}
	hosts := func(system string, extra chsql.Frag) (map[string][]string, error) {
		where := []chsql.Frag{
			chsql.Eq(chsql.Col("database"), chsql.Lit(cfg.Database)),
			chsql.In(chsql.Col("table"), tableNames(physical)...),
		}
		if extra != nil {
			where = append(where, extra)
		}
		return queryPairs(ctx, conn, chsql.NewQuery().
			Select(chsql.Col("table"), chsql.Call("hostName")).
			From(systemTable(cfg, system)).
			Where(chsql.And(where...)))
	}
	holding, err := hosts("tables", nil)
	if err != nil {
		return nil, nil, fmt.Errorf("read the metrics tables' hosts: %w", err)
	}
	indexed, err := hosts("data_skipping_indices", chsql.Eq(chsql.Col("name"), chsql.Lit(leIndexName)))
	if err != nil {
		return nil, nil, fmt.Errorf("read the %s indexes: %w", leIndexName, err)
	}
	pending, err := pendingLeIndexMutations(ctx, conn, cfg, physical)
	if err != nil {
		return nil, nil, err
	}
	warnFailingLeIndexMutations(pending)
	for _, t := range tables {
		_, materializing := pending[t.physical]
		held := holding[t.physical]
		everywhere := len(held) > 0 && !slices.ContainsFunc(held, func(host string) bool {
			return !slices.Contains(indexed[t.physical], host)
		})
		if everywhere && !materializing {
			ready = append(ready, t)
		} else {
			waiting = append(waiting, t)
		}
	}
	return ready, waiting, nil
}

// pendingLeIndexMutations returns each of tables that a MATERIALIZE INDEX
// of the stored-`le` index is not done on, on some host systemTable reads,
// with the mutation's latest failure reasons (empty while it has not
// failed).
func pendingLeIndexMutations(ctx context.Context, conn driver.Conn, cfg Config, tables []string) (map[string][]string, error) {
	pending, err := queryPairs(ctx, conn, chsql.NewQuery().
		Select(chsql.Col("table"), chsql.Col("latest_fail_reason")).
		From(systemTable(cfg, "mutations")).
		Where(chsql.And(
			chsql.Eq(chsql.Col("database"), chsql.Lit(cfg.Database)),
			chsql.In(chsql.Col("table"), tableNames(tables)...),
			chsql.Not(chsql.Col("is_done")),
			chsql.Call("match", chsql.Col("command"), chsql.Lit(leIndexMutationPattern)),
		)))
	if err != nil {
		return nil, fmt.Errorf("read the %s backfill mutations: %w", leIndexName, err)
	}
	return pending, nil
}

// warnFailingLeIndexMutations warns about each table whose stored-`le`
// backfill mutation reports a failure.
func warnFailingLeIndexMutations(pending map[string][]string) {
	tables := make([]string, 0, len(pending))
	for table := range pending {
		tables = append(tables, table)
	}
	slices.Sort(tables)
	for _, table := range tables {
		if failure := strings.Join(distinct(pending[table]), "; "); failure != "" {
			slog.Default().Warn(
				"ddl: the stored-le index backfill on a metrics table is failing; "+
					"histogram_quantile keeps reading plain-named series there as carrying no le until it finishes",
				"table", table, "latest_fail_reason", failure, "runbook", leIndexRunbook,
			)
		}
	}
}

// servedNames returns the read-path names of tables.
func servedNames(tables []leIndexTable) []string {
	names := make([]string, 0, len(tables))
	for _, t := range tables {
		names = append(names, t.served)
	}
	return names
}
