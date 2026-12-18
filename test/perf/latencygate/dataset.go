package latencygate

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/tsouza/cerberus/internal/testsql"
	"github.com/tsouza/cerberus/test/perf/nightly"
	"github.com/tsouza/cerberus/test/perf/smoke"
)

// The gate's scale: how much data the sentinel stand-ins write. Each is a
// fraction of its own lane's scale, sized so a sentinel's request costs at
// most a few seconds of ClickHouse CPU on a four-CPU runner while the
// costs the sentinels exist for (a per-step fold over every series, a
// spill-sized GROUP BY, a wide trace scan) still dominate it.
const (
	nightlyStandInSeries    = 400
	smokeNativeSeries       = 100
	smokeWideCounterSeries  = 2_000
	smokeTraceCount         = 4_000
	smokeSortedSlabSeries   = 100
	smokeLogLines           = 50_000
	smokeClassicSeries      = 300
	smokeClassicBounds      = 15
	smokeClassicSmallSeries = 9
	smokeClassicSmallBounds = 4
)

// clickHouseHTTPTimeout bounds one seed statement sent through ClickHouse's
// HTTP interface.
const clickHouseHTTPTimeout = 2 * time.Minute

// Dataset writes the gate's dataset into Database: every fixture's seed,
// each under its own FixtureLabel, and the sentinels' stand-ins.
type Dataset struct {
	// Conn reaches Database as its default database.
	Conn     driver.Conn
	Database string
	// HTTPURL is ClickHouse's HTTP interface, which runs a fixture's seed
	// against a scratch database of its own.
	HTTPURL  string
	User     string
	Password string
}

// fixtureScratchDB is the database a fixture's seed script runs in before
// its rows are copied into the gate's tables.
const fixtureScratchDB = "latency_gate_fixture"

// LoadFixture runs shape's seed in a scratch database as the fixture's
// round trip seeds it, then copies every row of each table the gate's
// dataset also has into it, by column name, marking the rows with the
// fixture's label.
func (d Dataset) LoadFixture(ctx context.Context, shape Shape) error {
	for _, stmt := range []string{"DROP DATABASE IF EXISTS " + fixtureScratchDB, "CREATE DATABASE " + fixtureScratchDB} {
		if err := d.exec(ctx, "default", stmt); err != nil {
			return err
		}
	}
	stmts := testsql.BackfillLogsColumns(testsql.BackfillTracesColumns(testsql.BackfillMetricsColumns(testsql.SplitStatements(shape.Seed))))
	for _, stmt := range stmts {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if err := d.exec(ctx, fixtureScratchDB, stmt); err != nil {
			return fmt.Errorf("%s seed: %w", shape.ID, err)
		}
	}
	tables, err := d.strings(ctx, `SELECT name FROM system.tables WHERE database = ? AND name IN
		(SELECT name FROM system.tables WHERE database = ?) ORDER BY name`, fixtureScratchDB, d.Database)
	if err != nil {
		return err
	}
	for _, table := range tables {
		if err := d.copyTable(ctx, table, shape.Label); err != nil {
			return fmt.Errorf("%s: copy %s: %w", shape.ID, table, err)
		}
	}
	return d.exec(ctx, "default", "DROP DATABASE "+fixtureScratchDB)
}

// labelColumn is the column of table a fixture's label is written into: the
// one each head reads a selector's labels from.
func labelColumn(table string) string {
	if strings.HasPrefix(table, "otel_metrics_") {
		return "Attributes"
	}
	return "ResourceAttributes"
}

// copyTable copies the scratch table into the gate's table of the same name,
// over the columns both have that the gate's table stores, with label added
// to its labelColumn.
func (d Dataset) copyTable(ctx context.Context, table, label string) error {
	gateColumns, err := d.strings(ctx, `SELECT name FROM system.columns WHERE database = ? AND table = ?
		AND default_kind NOT IN ('MATERIALIZED', 'ALIAS', 'EPHEMERAL') ORDER BY position`, d.Database, table)
	if err != nil {
		return err
	}
	seeded, err := d.strings(ctx, `SELECT name FROM system.columns WHERE database = ? AND table = ?`, fixtureScratchDB, table)
	if err != nil {
		return err
	}
	labelled := labelColumn(table)
	mark := "map('" + FixtureLabel + "', " + quoteString(label) + ")"
	var columns, values []string
	for _, column := range gateColumns {
		quoted := "`" + column + "`"
		switch {
		case column == labelled && slices.Contains(seeded, column):
			columns = append(columns, quoted)
			values = append(values, "mapUpdate(CAST("+quoted+", 'Map(String, String)'), "+mark+")")
		case column == labelled:
			columns = append(columns, quoted)
			values = append(values, mark)
		case slices.Contains(seeded, column):
			columns = append(columns, quoted)
			values = append(values, quoted)
		}
	}
	return d.Conn.Exec(ctx, "INSERT INTO `"+d.Database+"`.`"+table+"` ("+strings.Join(columns, ", ")+") SELECT "+
		strings.Join(values, ", ")+" FROM `"+fixtureScratchDB+"`.`"+table+"`")
}

// LoadStandIns writes the perf-nightly and perf-smoke sentinels' data at the
// gate's scale: nightly's stand-in for its real sample, and the data each
// smoke sentinel's own lane seeds, over the window the smoke requests read.
func (d Dataset) LoadStandIns(ctx context.Context) error {
	if _, err := nightly.SeedStandIn(ctx, d.Conn, nightlyStandInSeries); err != nil {
		return err
	}
	var window time.Duration
	for _, s := range smoke.Sentinels {
		window = max(window, s.Window)
	}
	end := smoke.SentinelWindowEnd
	start := end.Add(-window)
	seeds := []func() (int64, error){
		func() (int64, error) {
			return smoke.SeedNativeHistogramAtScale(ctx, d.Conn, smoke.NativeHistogramMetric, smokeNativeSeries, start, end)
		},
		func() (int64, error) {
			return smoke.SeedHighCardinalityCounter(ctx, d.Conn, smoke.WideCounterMetric, smokeWideCounterSeries, start, end)
		},
		func() (int64, error) { return smoke.SeedWideAttributeTraces(ctx, d.Conn, smokeTraceCount, start, end) },
		func() (int64, error) {
			return smoke.SeedSortedSlabOverTimeGauge(ctx, d.Conn, smoke.SortedSlabOverTimeGaugeMetric, smokeSortedSlabSeries, start, end)
		},
		func() (int64, error) { return smoke.SeedDetectedLevelLogs(ctx, d.Conn, smokeLogLines, start, end) },
		func() (int64, error) {
			return smoke.SeedClassicHistogram(ctx, d.Conn, smoke.ClassicBucketLayoutMetric, smokeClassicSeries, smokeClassicBounds, end)
		},
		func() (int64, error) {
			return smoke.SeedClassicHistogram(ctx, d.Conn, smoke.ClassicBucketLayoutSmallMetric, smokeClassicSmallSeries, smokeClassicSmallBounds, end)
		},
	}
	for _, seed := range seeds {
		if _, err := seed(); err != nil {
			return fmt.Errorf("smoke stand-in: %w", err)
		}
	}
	return nil
}

// mutationPoll is how often Optimize asks whether the dataset's mutations
// are done.
const mutationPoll = 250 * time.Millisecond

// Optimize waits for the dataset's mutations (the DDL queues index
// backfills) and merges every table into one part per partition, so no
// background work competes with a measured request.
func (d Dataset) Optimize(ctx context.Context) error {
	for {
		var pending uint64
		if err := d.Conn.QueryRow(ctx, "SELECT count() FROM system.mutations WHERE database = ? AND NOT is_done", d.Database).Scan(&pending); err != nil {
			return fmt.Errorf("read the dataset's mutations: %w", err)
		}
		if pending == 0 {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(mutationPoll):
		}
	}
	tables, err := d.strings(ctx, `SELECT name FROM system.tables WHERE database = ? AND engine LIKE '%MergeTree' ORDER BY name`, d.Database)
	if err != nil {
		return err
	}
	for _, table := range tables {
		if err := d.Conn.Exec(ctx, "OPTIMIZE TABLE `"+d.Database+"`.`"+table+"` FINAL"); err != nil {
			return fmt.Errorf("optimize %s: %w", table, err)
		}
	}
	return nil
}

// strings runs a query of one String column.
func (d Dataset) strings(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := d.Conn.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// exec runs stmt through the HTTP interface with database as its default
// database, the one a seed script's unqualified table names resolve to.
func (d Dataset) exec(ctx context.Context, database, stmt string) error {
	u := d.HTTPURL + "/?" + url.Values{"database": {database}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(stmt))
	if err != nil {
		return err
	}
	req.SetBasicAuth(d.User, d.Password)
	client := http.Client{Timeout: clickHouseHTTPTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ClickHouse HTTP %d: %s\n%s", resp.StatusCode, strings.TrimSpace(string(body)), stmt)
	}
	return nil
}

// quoteString renders s as a ClickHouse string literal.
func quoteString(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}
