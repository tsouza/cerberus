package ddl

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/tsouza/cerberus/internal/schema"
)

// followUpPollInterval is how often FollowUp.Run re-reads the MetricName
// mutations it waits on.
const followUpPollInterval = 10 * time.Second

// FollowUp is the work a schema apply left to finish in the background:
//
//   - the ALTERs it deferred until a MetricName retype's mutation finishes,
//     on each ReplicatedMergeTree metrics table a MetricName mutation was
//     rewriting (see metric_name_type.go);
//   - watching the stored-`le` index on the metrics tables until it serves
//     each of them (see le_index.go), published on a schema.LeIndex.
//
// The zero value holds no work.
//
// The deferred ALTERs are idempotent, and the next apply defers them again
// while the mutation runs and runs them itself once it has finished, so a
// FollowUp that never runs, or stops early, loses nothing a later apply does
// not redo.
type FollowUp struct {
	cfg    Config
	tables []deferredTable
	// leIndex is the tables the stored-`le` index was added to, and
	// leIndexReady where Run publishes which of them it serves.
	leIndex      []leIndexTable
	leIndexReady *schema.LeIndex
	// poll is how often Run re-reads the mutations: followUpPollInterval.
	poll time.Duration
}

// PublishingLeIndex returns f with Run publishing on x which tables the
// stored-`le` index serves and which it does not serve yet.
func (f FollowUp) PublishingLeIndex(x *schema.LeIndex) FollowUp {
	f.leIndexReady = x
	return f
}

// Idle reports whether Run has nothing to do.
func (f FollowUp) Idle() bool {
	return len(f.tables) == 0 && (len(f.leIndex) == 0 || f.leIndexReady == nil)
}

// Tables returns the tables whose ALTERs the follow-up holds.
func (f FollowUp) Tables() []string {
	tables := make([]string, 0, len(f.tables))
	for _, d := range f.tables {
		tables = append(tables, d.table)
	}
	return tables
}

// Run waits until no MetricName mutation is running on each deferred table,
// on any host, then runs that table's deferred ALTERs. It re-reads the
// mutations every followUpPollInterval, and retries a table whose ALTERs
// failed on the next read. report is called with the tables still waiting
// before each wait and once more, with none, when every table is done.
//
// On the same reads it publishes, on the schema.LeIndex PublishingLeIndex
// named, which tables the stored-`le` index serves, until it serves all of
// them. Run returns when both are done or ctx ends.
func (f FollowUp) Run(ctx context.Context, conn driver.Conn, report func(pending []string)) {
	pending := f.tables
	var leWaiting []leIndexTable
	if f.leIndexReady != nil {
		leWaiting = f.leIndex
	}
	for {
		if len(pending) > 0 {
			pending = f.step(ctx, conn, pending)
		}
		if len(leWaiting) > 0 {
			leWaiting = f.stepLeIndex(ctx, conn, leWaiting)
		}
		if len(pending) == 0 && len(leWaiting) == 0 {
			break
		}
		if len(pending) > 0 {
			report(FollowUp{tables: pending}.Tables())
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(f.poll):
		}
	}
	report(nil)
}

// stepLeIndex reads which of the tables the stored-`le` index was added to
// it serves, publishes that, and returns the tables it does not serve yet:
// waiting, unchanged, when the read fails.
func (f FollowUp) stepLeIndex(ctx context.Context, conn driver.Conn, waiting []leIndexTable) []leIndexTable {
	ready, notReady, err := leIndexReadiness(ctx, conn, f.cfg, f.leIndex)
	if err != nil {
		slog.Default().Warn(
			"ddl: could not read the state of the stored-le index on the metrics tables; retrying",
			"tables", servedNames(waiting), "err", err,
		)
		return waiting
	}
	f.leIndexReady.Store(servedNames(ready), servedNames(notReady))
	if len(notReady) < len(waiting) {
		slog.Default().Info(
			"ddl: the stored-le index serves metrics tables; histogram_quantile reads stored le labels of plain-named series there",
			"tables", servedNames(ready), "waiting", servedNames(notReady),
		)
	}
	return notReady
}

// step runs the deferred ALTERs of every table in pending no MetricName
// mutation is running on, and returns the tables still waiting.
func (f FollowUp) step(ctx context.Context, conn driver.Conn, pending []deferredTable) []deferredTable {
	mutating, err := pendingMetricNameMutations(ctx, conn, f.cfg, FollowUp{tables: pending}.Tables())
	if err != nil {
		slog.Default().Warn(
			"ddl: could not read the MetricName mutations of the replicated metrics tables; retrying",
			"tables", FollowUp{tables: pending}.Tables(), "err", err,
		)
		return pending
	}
	var waiting []deferredTable
	for _, d := range pending {
		if reasons, running := mutating[d.table]; running {
			if failure := strings.Join(distinct(reasons), "; "); failure != "" {
				slog.Default().Warn(
					"ddl: the MetricName mutation on a replicated metrics table is failing; "+
						"its own ALTERs are held back until it finishes",
					"table", d.table, "latest_fail_reason", failure, "runbook", metricNameRunbook,
				)
			}
			waiting = append(waiting, d)
			continue
		}
		if err := f.runDeferred(ctx, conn, d); err != nil {
			slog.Default().Warn(
				"ddl: a deferred ALTER on a replicated metrics table failed; retrying",
				"table", d.table, "err", err,
			)
			waiting = append(waiting, d)
			continue
		}
		slog.Default().Info(
			"ddl: the MetricName mutation on a replicated metrics table finished; ran its deferred ALTERs",
			"table", d.table, "statements", len(d.statements),
		)
	}
	return waiting
}

// runDeferred runs d's statements in order, the stored-`le` index's as
// applySignal runs them.
func (f FollowUp) runDeferred(ctx context.Context, conn driver.Conn, d deferredTable) error {
	var leIndex leIndexApply
	for _, stmt := range d.statements {
		handled, err := leIndex.exec(ctx, conn, physicalTableConfig(f.cfg, Metrics), d.table, stmt)
		if err != nil {
			return err
		}
		if handled {
			continue
		}
		if err := tolerateUnsupportedStatistics(Metrics, conn.Exec(ctx, stmt)); err != nil {
			return err
		}
	}
	return nil
}
