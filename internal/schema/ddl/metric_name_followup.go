package ddl

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// followUpPollInterval is how often FollowUp.Run re-reads the MetricName
// mutations it waits on.
const followUpPollInterval = 10 * time.Second

// FollowUp is the work a schema apply deferred until a MetricName retype's
// mutation finishes: the ALTERs of each ReplicatedMergeTree metrics table a
// MetricName mutation was rewriting (see metric_name_type.go). The zero value
// holds no work.
//
// The deferred ALTERs are idempotent, and the next apply defers them again
// while the mutation runs and runs them itself once it has finished, so a
// FollowUp that never runs, or stops early, loses nothing a later apply does
// not redo.
type FollowUp struct {
	cfg    Config
	tables []deferredTable
	// poll is how often Run re-reads the mutations: followUpPollInterval.
	poll time.Duration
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
// before each wait and once more, with none, when every table is done. Run
// returns when every table is done or ctx ends.
func (f FollowUp) Run(ctx context.Context, conn driver.Conn, report func(pending []string)) {
	pending := f.tables
	for len(pending) > 0 {
		pending = f.step(ctx, conn, pending)
		if len(pending) == 0 {
			break
		}
		report(FollowUp{tables: pending}.Tables())
		select {
		case <-ctx.Done():
			return
		case <-time.After(f.poll):
		}
	}
	report(nil)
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
		if err := runDeferred(ctx, conn, d); err != nil {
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

// runDeferred runs d's statements in order.
func runDeferred(ctx context.Context, conn driver.Conn, d deferredTable) error {
	for _, stmt := range d.statements {
		if err := tolerateUnsupportedStatistics(Metrics, conn.Exec(ctx, stmt)); err != nil {
			return err
		}
	}
	return nil
}
