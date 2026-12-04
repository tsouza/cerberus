package ddl

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/tsouza/cerberus/internal/chopt"
)

// ttlCarryingCreate is a system.tables create_table_query for a traces table
// whose Events.Attributes and Links.Attributes both carry a column TTL.
const ttlCarryingCreate = "CREATE TABLE otel.otel_traces (`Timestamp` DateTime64(9), " +
	"`Events.Name` Array(LowCardinality(String)), " +
	"`Events.Attributes` Array(Map(LowCardinality(String), String)) TTL toDateTime(Timestamp) + toIntervalSecond(5), " +
	"`Links.TraceId` Array(String), " +
	"`Links.Attributes` Array(Map(LowCardinality(String), String)) TTL toDateTime(Timestamp) + toIntervalSecond(5)) " +
	"ENGINE = MergeTree ORDER BY Timestamp"

// createQueryConn is a driver.Conn whose system.tables read answers one
// create_table_query for the table named createFor, and no row for any other
// table. It records every Exec, and the table each system.tables read asked
// for.
type createQueryConn struct {
	driver.Conn
	createFor string
	create    string
	execs     []string
	tableRead []string
}

func (c *createQueryConn) Exec(_ context.Context, query string, _ ...any) error {
	c.execs = append(c.execs, query)
	return nil
}

func (c *createQueryConn) Query(_ context.Context, query string, args ...any) (driver.Rows, error) {
	if !strings.Contains(query, "`system`.`tables`") {
		return emptyRows{}, nil
	}
	table := queriedTable(args)
	c.tableRead = append(c.tableRead, table)
	if table != c.createFor {
		return emptyRows{}, nil
	}
	return &stringRows{values: []string{c.create}}, nil
}

func (c *createQueryConn) QueryRow(context.Context, string, ...any) driver.Row {
	return recordingRow{}
}

// queriedTable returns the `name` the system.tables read filters on, its
// last bound argument.
func queriedTable(args []any) string {
	if len(args) == 0 {
		return ""
	}
	name, _ := args[len(args)-1].(string)
	return name
}

// stringRows is a driver.Rows over one String column.
type stringRows struct {
	driver.Rows
	values []string
	next   int
}

func (r *stringRows) Next() bool {
	r.next++
	return r.next <= len(r.values)
}

func (r *stringRows) Scan(dest ...any) error {
	p, ok := dest[0].(*string)
	if !ok {
		return fmt.Errorf("stringRows: scan into %T", dest[0])
	}
	*p = r.values[r.next-1]
	return nil
}

func (r *stringRows) Err() error   { return nil }
func (r *stringRows) Close() error { return nil }

// fleetOf is a Config.Fleet reporting builds, read in full when complete.
func fleetOf(t *testing.T, complete bool, builds ...string) func(context.Context) chopt.Fleet {
	t.Helper()
	versions := make([]chopt.Version, 0, len(builds))
	for _, b := range builds {
		v, ok := chopt.ParseVersion(b)
		if !ok {
			t.Fatalf("ParseVersion(%q) failed", b)
		}
		versions = append(versions, v)
	}
	return func(context.Context) chopt.Fleet { return chopt.Fleet{Versions: versions, Complete: complete} }
}

func removeTTLStatements(execs []string) []string {
	var out []string
	for _, e := range execs {
		if strings.Contains(e, "REMOVE TTL") {
			out = append(out, e)
		}
	}
	return out
}

// TestGuardNestedColumnTTL_JudgesEveryBuildOfTheFleet drives the guard over a
// traces table carrying the column TTL with fleets that differ in one build,
// in its position, or in whether the probe read them all. Only a complete
// fleet whose every build carries the fix keeps the TTL and accepts a
// non-zero knob.
func TestGuardNestedColumnTTL_JudgesEveryBuildOfTheFleet(t *testing.T) {
	const knob = 5 * time.Second
	cases := []struct {
		name       string
		fleet      func(context.Context) chopt.Fleet
		wantSafe   bool
		wantReason string
	}{
		{"complete, all fixed", fleetOf(t, true, "26.8.55.16", "26.8.48.11", "26.12.1.1"), true, ""},
		{"complete, unfixed replica last", fleetOf(t, true, "26.8.55.16", "26.8.40.7"), false, "ClickHouse 26.8.40.7 lacks"},
		{"complete, unfixed replica first", fleetOf(t, true, "26.8.40.7", "26.8.55.16"), false, "ClickHouse 26.8.40.7 lacks"},
		{"complete, lowest fixed, newer line unfixed", fleetOf(t, true, "26.3.72.6", "26.7.38.18"), false, "ClickHouse 26.7.38.18 lacks"},
		{"incomplete, unfixed build read", fleetOf(t, false, "26.8.55.16", "26.8.40.7"), false, "ClickHouse 26.8.40.7 lacks"},
		{"incomplete, all read builds fixed", fleetOf(t, false, "26.8.55.16"), false, nestedColumnTTLFleetUnknown},
		{"complete but empty", fleetOf(t, true), false, nestedColumnTTLFleetUnknown},
		{"no fleet", nil, false, nestedColumnTTLFleetUnknown},
		{
			"vendor build judged by its line", fleetOf(t, true, "26.8.60.10001.altinitystable"), false,
			"ClickHouse 26.8.60.10001 (a non-upstream build, judged by its release line) lacks",
		},
	}
	for _, tc := range cases {
		for _, knobSet := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/knob=%v", tc.name, knobSet), func(t *testing.T) {
				cfg := Config{Fleet: tc.fleet}.withDefaults()
				if knobSet {
					cfg.ColumnTTL.TracesEventsLinks = knob
				}
				conn := &createQueryConn{createFor: cfg.Tables.Traces, create: ttlCarryingCreate}
				err := guardNestedColumnTTL(context.Background(), conn, cfg)
				removed := removeTTLStatements(conn.execs)
				if tc.wantSafe {
					if err != nil || len(removed) != 0 {
						t.Fatalf("guard = %v, removed %q; want the TTL kept and no error", err, removed)
					}
					return
				}
				if len(removed) != len(nestedTTLColumns) {
					t.Fatalf("removed %q; want one REMOVE TTL per column %v", removed, nestedTTLColumns)
				}
				for i, column := range nestedTTLColumns {
					if !strings.Contains(removed[i], "`"+column+"`") {
						t.Errorf("REMOVE TTL %d = %q; want it on %s", i, removed[i], column)
					}
				}
				if !knobSet {
					if err != nil {
						t.Fatalf("guard with the knob at 0 = %v; want nil once the TTL is removed", err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.wantReason) {
					t.Fatalf("guard with the knob set = %v; want a refusal naming %q", err, tc.wantReason)
				}
			})
		}
	}
}

// TestGuardNestedColumnTTL_ConsultsNoFleetWithoutATTL pins the default path:
// no column TTL on the table and the knob at 0 reads no fleet and issues no
// statement.
func TestGuardNestedColumnTTL_ConsultsNoFleetWithoutATTL(t *testing.T) {
	cfg := Config{Fleet: func(context.Context) chopt.Fleet {
		t.Fatal("the guard read the fleet with no column TTL to judge")
		return chopt.Fleet{}
	}}.withDefaults()
	conn := &createQueryConn{}
	if err := guardNestedColumnTTL(context.Background(), conn, cfg); err != nil {
		t.Fatalf("guard: %v", err)
	}
	if len(conn.execs) != 0 {
		t.Fatalf("guard issued %q; want nothing", conn.execs)
	}
}

// TestGuardNestedColumnTTL_TargetsThePhysicalTable pins where the TTL is read
// and removed: under DataShardCount > 1 on the per-shard local table with the
// same ON CLUSTER the TTL ALTER uses — the public name is a Distributed
// wrapper with no column TTL of its own — and inside a Replicated database
// with no ON CLUSTER at all.
func TestGuardNestedColumnTTL_TargetsThePhysicalTable(t *testing.T) {
	unfixed := fleetOf(t, true, "26.8.40.7")
	cases := []struct {
		name        string
		cfg         Config
		wantTable   string
		wantCluster string
	}{
		{"single node", Config{Fleet: unfixed}, "otel_traces", ""},
		{"cluster", Config{Fleet: unfixed, Cluster: "c1"}, "otel_traces", "c1"},
		{"data-sharded", Config{Fleet: unfixed, Cluster: "c1", DataShardCount: 2}, "otel_traces" + DataShardLocalSuffix, "c1"},
		{
			"replicated database",
			Config{Fleet: unfixed, Cluster: "c1", DatabaseEngine: DatabaseEngine{Replicated: true}},
			"otel_traces", "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg.withDefaults()
			conn := &createQueryConn{createFor: tc.wantTable, create: ttlCarryingCreate}
			if err := guardNestedColumnTTL(context.Background(), conn, cfg); err != nil {
				t.Fatalf("guard: %v", err)
			}
			if !slices.Equal(conn.tableRead, []string{tc.wantTable}) {
				t.Fatalf("guard read the column TTLs of %q; want %q", conn.tableRead, tc.wantTable)
			}
			removed := removeTTLStatements(conn.execs)
			if len(removed) != len(nestedTTLColumns) {
				t.Fatalf("removed %q; want one REMOVE TTL per column", removed)
			}
			for _, stmt := range removed {
				if !strings.Contains(stmt, "`"+tc.wantTable+"`") && !strings.Contains(stmt, "."+tc.wantTable+" ") {
					t.Errorf("%q does not alter %s", stmt, tc.wantTable)
				}
				hasCluster := strings.Contains(stmt, "ON CLUSTER")
				if tc.wantCluster == "" && hasCluster {
					t.Errorf("%q carries an ON CLUSTER; want none", stmt)
				}
				if tc.wantCluster != "" && !strings.Contains(stmt, "ON CLUSTER `"+tc.wantCluster+"`") {
					t.Errorf("%q lacks ON CLUSTER `%s`", stmt, tc.wantCluster)
				}
			}
		})
	}
}

// TestApply_NestedColumnTTLRefusalSkipsOnlyTraces pins that a refused
// TracesEventsLinks holds back the traces DDL alone: the TTL is removed, the
// logs DDL still runs, no traces CREATE is issued, and the refusal is
// returned. Traces comes first in the signal list, so a refusal that ended
// the apply would skip the logs DDL.
func TestApply_NestedColumnTTLRefusalSkipsOnlyTraces(t *testing.T) {
	cfg := Config{Fleet: fleetOf(t, true, "26.8.55.16", "26.8.40.7")}
	cfg.ColumnTTL.TracesEventsLinks = 5 * time.Second
	defaults := cfg.withDefaults()
	conn := &createQueryConn{createFor: defaults.Tables.Traces, create: ttlCarryingCreate}
	err := ApplyWithConfig(context.Background(), conn, cfg, []Signal{Traces, Logs})
	if err == nil || !strings.Contains(err.Error(), "ClickHouse 26.8.40.7 lacks") {
		t.Fatalf("Apply = %v; want the refusal naming 26.8.40.7", err)
	}
	if got := len(removeTTLStatements(conn.execs)); got != len(nestedTTLColumns) {
		t.Errorf("Apply issued %d REMOVE TTL; want %d", got, len(nestedTTLColumns))
	}
	var logsCreated bool
	for _, stmt := range conn.execs {
		if strings.HasPrefix(stmt, "CREATE TABLE") && strings.Contains(stmt, defaults.Tables.Traces) {
			t.Errorf("Apply created a traces table after the refusal: %q", stmt)
		}
		if strings.HasPrefix(stmt, "CREATE TABLE") && strings.Contains(stmt, defaults.Tables.Logs) {
			logsCreated = true
		}
	}
	if !logsCreated {
		t.Errorf("Apply skipped the logs DDL; want the refusal to hold back traces alone")
	}
}
