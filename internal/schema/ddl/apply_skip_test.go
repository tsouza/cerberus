package ddl

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// recordingConn is a driver.Conn that records the SQL passed to Exec and
// no-ops it. QueryRow answers the logs body text-index probe; Query answers
// the metrics MetricName check's three probes from metricNameTypes,
// metricNameEngines (MergeTree when absent), metricNameProjections and
// metricNameIndexes, and the traces Nested column TTL guard's read with no
// rows (the traces table does not exist yet). The embedded nil driver.Conn
// supplies the rest of the interface (never called here).
type recordingConn struct {
	driver.Conn
	execs              []string
	bodyTextIndexCount uint64
	queryRowErr        error
	metricNameTypes    map[string]string
	metricNameEngines  map[string]string
	// otherHostTypes are MetricName types a second host reports.
	otherHostTypes        map[string]string
	metricNameProjections map[string][]string
	metricNameIndexes     map[string][]string
	// metricNameMutating is what the MetricName mutation probe reports for
	// its first mutatingReads reads; later reads report no mutation.
	metricNameMutating map[string][]string
	mutatingReads      int
	mutationReads      int
	queryErr           error // fails every MetricName probe
	execErr            map[string]error
	queries            int // MetricName probes made
	queryLog           []string
}

func (r *recordingConn) Exec(_ context.Context, query string, _ ...any) error {
	r.execs = append(r.execs, query)
	for marker, err := range r.execErr {
		if strings.Contains(query, marker) {
			return err
		}
	}
	return nil
}

func (r *recordingConn) Query(_ context.Context, query string, _ ...any) (driver.Rows, error) {
	if strings.Contains(query, "`tables`") && !strings.Contains(query, "`engine`") {
		// The traces Nested column TTL guard's create_table_query read.
		return &stringRows{}, nil
	}
	r.queries++
	r.queryLog = append(r.queryLog, query)
	if r.queryErr != nil {
		return nil, r.queryErr
	}
	rows := &stringRows{}
	switch {
	case strings.Contains(query, "`mutations`"):
		r.mutationReads++
		if r.mutationReads <= r.mutatingReads {
			for table, reasons := range r.metricNameMutating {
				for _, reason := range reasons {
					rows.rows = append(rows.rows, []string{table, reason})
				}
			}
		}
	case strings.Contains(query, "`columns`"):
		for table, typ := range r.metricNameTypes {
			rows.rows = append(rows.rows, []string{table, typ})
		}
		for table, typ := range r.otherHostTypes {
			rows.rows = append(rows.rows, []string{table, typ})
		}
	case strings.Contains(query, "`data_skipping_indices`"):
		for table, names := range r.metricNameIndexes {
			for _, name := range names {
				rows.rows = append(rows.rows, []string{table, name})
			}
		}
	case strings.Contains(query, "`tables`"):
		for table := range r.metricNameTypes {
			engine := r.metricNameEngines[table]
			if engine == "" {
				engine = "MergeTree"
			}
			elements := []string{"`MetricName` String"}
			for _, name := range r.metricNameProjections[table] {
				elements = append(elements, "PROJECTION "+name+" (SELECT MetricName)")
			}
			create := "CREATE TABLE otel." + table + " (" + strings.Join(elements, ", ") + ") ENGINE = " + engine
			rows.rows = append(rows.rows, []string{table, engine, create})
		}
	}
	return rows, nil
}

// stringRows is a driver.Rows over all-string rows, the shape every
// MetricName check probe scans.
type stringRows struct {
	driver.Rows
	rows [][]string
	next int
}

func (r *stringRows) Next() bool {
	r.next++
	return r.next <= len(r.rows)
}

func (r *stringRows) Scan(dest ...any) error {
	for i, v := range r.rows[r.next-1] {
		*dest[i].(*string) = v
	}
	return nil
}

func (r *stringRows) Err() error   { return nil }
func (r *stringRows) Close() error { return nil }

// emptyRows is a driver.Rows with no rows; the embedded nil interface
// supplies the methods an empty read never calls.
type emptyRows struct{ driver.Rows }

func (emptyRows) Next() bool   { return false }
func (emptyRows) Err() error   { return nil }
func (emptyRows) Close() error { return nil }

func (r *recordingConn) QueryRow(context.Context, string, ...any) driver.Row {
	return recordingRow{value: r.bodyTextIndexCount, err: r.queryRowErr}
}

type recordingRow struct {
	value uint64
	err   error
}

func (r recordingRow) Err() error { return r.err }

func (r recordingRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	*dest[0].(*uint64) = r.value
	return nil
}

func (r recordingRow) ScanStruct(any) error { return r.err }

func TestApplyWithConfig_TextIndexReconciliation(t *testing.T) {
	for _, tt := range []struct {
		name              string
		existingTextIndex uint64
		wantAdd           bool
	}{
		{name: "fresh_or_already_upgraded", existingTextIndex: 1, wantAdd: false},
		{name: "legacy_tokenbf_only", existingTextIndex: 0, wantAdd: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rc := &recordingConn{bodyTextIndexCount: tt.existingTextIndex}
			cfg := Config{Database: "otel", TextIndexEnabled: true}
			if err := ApplyWithConfig(context.Background(), rc, cfg, []Signal{Logs}); err != nil {
				t.Fatalf("ApplyWithConfig: %v", err)
			}
			var gotAdd bool
			for _, stmt := range rc.execs {
				gotAdd = gotAdd || strings.Contains(stmt, "ADD INDEX IF NOT EXISTS "+bodyTextIndexName)
			}
			if gotAdd != tt.wantAdd {
				t.Errorf("idx_body_text ADD executed = %v, want %v; statements: %v", gotAdd, tt.wantAdd, rc.execs)
			}
		})
	}
}

func TestApplyWithConfig_TextIndexProbeFailureStopsReconciliation(t *testing.T) {
	rc := &recordingConn{queryRowErr: errors.New("probe failed")}
	err := ApplyWithConfig(context.Background(), rc, Config{TextIndexEnabled: true}, []Signal{Logs})
	if err == nil || !strings.Contains(err.Error(), "inspect logs body text index: probe failed") {
		t.Fatalf("ApplyWithConfig error = %v, want probe failure", err)
	}
}

// TestApplyWithConfig_CreatesDatabaseFirst pins the default cold-cluster
// bootstrap: the first statement executed is the CREATE DATABASE, before any
// CREATE TABLE.
func TestApplyWithConfig_CreatesDatabaseFirst(t *testing.T) {
	rc := &recordingConn{}
	if err := ApplyWithConfig(context.Background(), rc, Config{Database: "otel"}, All); err != nil {
		t.Fatalf("ApplyWithConfig: %v", err)
	}
	if len(rc.execs) == 0 {
		t.Fatal("no statements executed")
	}
	if !strings.HasPrefix(rc.execs[0], "CREATE DATABASE IF NOT EXISTS otel") {
		t.Errorf("first statement must be CREATE DATABASE, got: %s", rc.execs[0])
	}
	for _, s := range rc.execs[1:] {
		if strings.HasPrefix(s, "CREATE DATABASE") {
			t.Errorf("CREATE DATABASE issued more than once: %s", s)
		}
	}
}

// TestApplyWithConfig_SkipDatabaseCreate pins the externally-managed-database
// path: with SkipDatabaseCreate the CREATE DATABASE is omitted entirely, but
// the (fully-qualified) table creates still run.
func TestApplyWithConfig_SkipDatabaseCreate(t *testing.T) {
	rc := &recordingConn{}
	cfg := Config{Database: "otel", SkipDatabaseCreate: true}
	if err := ApplyWithConfig(context.Background(), rc, cfg, All); err != nil {
		t.Fatalf("ApplyWithConfig: %v", err)
	}
	if len(rc.execs) == 0 {
		t.Fatal("no statements executed — tables should still be created")
	}
	for _, s := range rc.execs {
		if strings.HasPrefix(s, "CREATE DATABASE") {
			t.Errorf("SkipDatabaseCreate must omit CREATE DATABASE, got: %s", s)
		}
	}
	// Sanity: the table creates DID run and are qualified to the database.
	var sawTable bool
	for _, s := range rc.execs {
		if strings.Contains(s, "otel") && strings.Contains(s, "CREATE TABLE") {
			sawTable = true
		}
	}
	if !sawTable {
		t.Errorf("expected qualified CREATE TABLE statements, got: %v", rc.execs)
	}
}

// TestApplyWithConfig_SkipDatabaseCreate_NoReplicatedValidation confirms the
// Replicated-zoo-path validation is not enforced when the database is
// externally managed (we never emit CREATE DATABASE, so the engine is moot).
func TestApplyWithConfig_SkipDatabaseCreate_NoReplicatedValidation(t *testing.T) {
	rc := &recordingConn{}
	cfg := Config{
		Database:           "otel",
		SkipDatabaseCreate: true,
		DatabaseEngine:     DatabaseEngine{Replicated: true}, // no zoo path
	}
	if err := ApplyWithConfig(context.Background(), rc, cfg, All); err != nil {
		t.Fatalf("SkipDatabaseCreate should bypass the Replicated zoo-path check: %v", err)
	}
}

// cloudRefusingStatisticsConn is a driver.Conn that mimics ClickHouse Cloud:
// every ADD STATISTICS statement fails with a "not supported ... Cloud"
// refusal, every other statement succeeds. It exercises applySignal's
// tolerance path end to end (issue #2766) — the goal is that a Cloud
// deployment with column_statistics enabled still boots successfully, with
// every non-statistics statement (CREATE, projections, skip index) still
// applied for real.
type cloudRefusingStatisticsConn struct {
	driver.Conn
	execs   []string
	skipped []string
}

// Query answers the metrics MetricName type probe and the traces Nested
// column TTL guard with no rows: metrics tables that agree need no
// reconcile, and no traces table yet means no column TTL.
func (c *cloudRefusingStatisticsConn) Query(context.Context, string, ...any) (driver.Rows, error) {
	return &stringRows{}, nil
}

func (c *cloudRefusingStatisticsConn) Exec(_ context.Context, query string, _ ...any) error {
	if strings.Contains(query, "ADD STATISTICS") {
		c.skipped = append(c.skipped, query)
		return errors.New("Code: 48. DB::Exception: Statistics is not supported in ClickHouse Cloud")
	}
	c.execs = append(c.execs, query)
	return nil
}

// TestApplyWithConfig_ColumnStatisticsUnsupported_Tolerated pins the
// end-to-end contract behind isColumnStatisticsUnsupported: on a server that
// refuses every ADD STATISTICS ALTER (ClickHouse Cloud), ApplyWithConfig
// still succeeds as a whole, still executes every other statement for real
// (CREATE tables, ADD PROJECTION, ADD INDEX), and the refused statements are
// the ones — and only the ones — that were skipped.
func TestApplyWithConfig_ColumnStatisticsUnsupported_Tolerated(t *testing.T) {
	rc := &cloudRefusingStatisticsConn{}
	cfg := Config{Database: "otel", ColumnStatisticsEnabled: true}
	if err := ApplyWithConfig(context.Background(), rc, cfg, All); err != nil {
		t.Fatalf("ApplyWithConfig should tolerate a Cloud ADD STATISTICS refusal, got: %v", err)
	}
	if len(rc.skipped) == 0 {
		t.Fatal("expected at least one ADD STATISTICS statement to be attempted and skipped")
	}
	for _, s := range rc.skipped {
		if !strings.Contains(s, "ADD STATISTICS") {
			t.Errorf("skipped a non-statistics statement: %s", s)
		}
	}
	var sawCreate, sawProjection, sawIndex bool
	for _, s := range rc.execs {
		switch {
		case strings.Contains(s, "CREATE TABLE"):
			sawCreate = true
		case strings.Contains(s, "ADD PROJECTION"):
			sawProjection = true
		case strings.Contains(s, "ADD INDEX"):
			sawIndex = true
		}
	}
	if !sawCreate || !sawProjection || !sawIndex {
		t.Errorf("expected CREATE/PROJECTION/INDEX statements to still apply for real: creates=%v projections=%v indexes=%v",
			sawCreate, sawProjection, sawIndex)
	}
}
