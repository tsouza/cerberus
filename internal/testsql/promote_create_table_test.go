package testsql

import (
	"slices"
	"testing"
)

// TestPromoteCreateTable pins the rewrite to the bare `CREATE TABLE` form:
// every other spelling already states its own collision semantics, and
// promoting `CREATE TABLE IF NOT EXISTS` produced
// `CREATE OR REPLACE TABLE IF NOT EXISTS`, which ClickHouse rejects as a
// syntax error.
func TestPromoteCreateTable(t *testing.T) {
	cases := []struct{ in, want string }{
		{"CREATE TABLE t (a Int8) ENGINE = Memory", "CREATE OR REPLACE TABLE t (a Int8) ENGINE = Memory"},
		{"-- seed\n  create table t (a Int8)", "-- seed\n  CREATE OR REPLACE TABLE t (a Int8)"},
		{"CREATE TABLE IF NOT EXISTS t (a Int8)", "CREATE TABLE IF NOT EXISTS t (a Int8)"},
		{"create table if not exists t (a Int8)", "create table if not exists t (a Int8)"},
		{"CREATE OR REPLACE TABLE t (a Int8)", "CREATE OR REPLACE TABLE t (a Int8)"},
		{"CREATE TEMPORARY TABLE t (a Int8)", "CREATE TEMPORARY TABLE t (a Int8)"},
		{"INSERT INTO t VALUES (1)", "INSERT INTO t VALUES (1)"},
	}
	for _, c := range cases {
		if got := PromoteCreateTable(c.in); got != c.want {
			t.Errorf("PromoteCreateTable(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestSeedCreatedTables pins which tables a seed creates: every
// createTableHeads spelling, in any case, named as written, each once.
func TestSeedCreatedTables(t *testing.T) {
	seed := `-- the gauge table
create table otel_metrics_gauge (a Int8) ENGINE = Memory;
INSERT INTO otel_metrics_gauge VALUES (1);
CREATE OR REPLACE TABLE otel_metrics_sum(a Int8) ENGINE = Memory;
CREATE TABLE IF NOT EXISTS ` + "`Mixed_Case`" + ` (a Int8) ENGINE = Memory;
CREATE TABLE db.t (a Int8) ENGINE = Memory;
CREATE TABLE otel_metrics_gauge (a Int8) ENGINE = Memory;
CREATE DATABASE db;
CREATE VIEW v AS SELECT 1`
	want := []string{"otel_metrics_gauge", "otel_metrics_sum", "`Mixed_Case`", "db.t"}
	if got := SeedCreatedTables(seed); !slices.Equal(got, want) {
		t.Errorf("SeedCreatedTables = %q, want %q", got, want)
	}
}
