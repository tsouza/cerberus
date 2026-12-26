//go:build chdb

package chsql_test

import (
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/chsqltest"
)

// mapKeysContainPresent is the number of seeded rows that carry the key.
const mapKeysContainPresent = 2

// TestMapKeysContain_MatchesMapContains_ChDB checks chplan.FnMapKeysContain
// answers as FnMapContainsKey does on every row of a
// Map(LowCardinality(String), String) column — a key present with a value,
// present with an empty value, and absent — read in the SELECT that reads
// the table and through a subquery.
func TestMapKeysContain_MatchesMapContains_ChDB(t *testing.T) {
	db := chsqltest.OpenIsolatedChDB(t)
	if _, err := db.Exec(`CREATE TABLE t (
		Key           String,
		LogAttributes Map(LowCardinality(String), String)
	) ENGINE = MergeTree ORDER BY Key`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO t VALUES
		('r1', map('tenant', 't7', 'zone', 'a')),
		('r2', map('tenant', '')),
		('r3', map('zone', 'b')),
		('r4', map())`); err != nil {
		t.Fatalf("seed rows: %v", err)
	}
	render := func(fn chplan.Fn) string {
		b := chsql.NewBuilder()
		if err := b.Expr(&chplan.FuncCall{Fn: fn, Args: []chplan.Expr{&chplan.ColumnRef{Name: "LogAttributes"}, &chplan.LitString{V: "tenant"}}}); err != nil {
			t.Fatalf("render %s: %v", fn, err)
		}
		sql, args, err := b.Build()
		if err != nil {
			t.Fatalf("build %s: %v", fn, err)
		}
		if len(args) != 1 || args[0] != "tenant" {
			t.Fatalf("%s args = %v, want [tenant]", fn, args)
		}
		return sql
	}
	keys, contains := render(chplan.FnMapKeysContain), render(chplan.FnMapContainsKey)
	for _, from := range []string{"t", "(SELECT Key, LogAttributes FROM t)"} {
		query := "SELECT countIf(k != c), countIf(k) FROM (SELECT " + keys + " AS k, " + contains + " AS c FROM " + from + ")"
		var differ, present int64
		if err := db.QueryRow(query, "tenant", "tenant").Scan(&differ, &present); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		if differ != 0 {
			t.Errorf("reading from %s, %s and %s differ on %d rows", from, keys, contains, differ)
		}
		if present != mapKeysContainPresent {
			t.Errorf("reading from %s, %s holds on %d rows, want %d", from, keys, present, mapKeysContainPresent)
		}
	}
}
