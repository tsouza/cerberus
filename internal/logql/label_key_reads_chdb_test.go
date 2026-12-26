//go:build chdb

package logql

import (
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"testing"

	_ "github.com/chdb-io/chdb-go/chdb/driver"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// TestKeyResolverMatchesTheMap evaluates, on ClickHouse, what [keyResolver]
// reads for a key beside the key's presence and value in the map itself, for
// each map form it resolves and rows that hold the key in either table map,
// in both with different values, with an empty value, and in neither.
func TestKeyResolverMatchesTheMap(t *testing.T) {
	r, l := &chplan.ColumnRef{Name: "R"}, &chplan.ColumnRef{Name: "L"}
	lit := func(s string) chplan.Expr { return &chplan.LitString{V: s} }
	inL := func(k string) chplan.Expr { return fnCall(chplan.FnMapContainsKey, l, lit(k)) }
	valueIs := func(op chplan.BinaryOp, v string) chplan.Expr {
		return &chplan.Binary{Op: op, Left: &chplan.BareIdent{Name: projectionValueParam}, Right: lit(v)}
	}
	isEnv := func() chplan.Expr { return keyIsLabel("env") }
	set := fnCall(chplan.FnMap, lit("dst"), &chplan.MapAccess{Map: l, Key: lit("env")}, lit("a"), lit(""))
	defs := map[string]chplan.Expr{
		"m_stored":    r,
		"m_drop":      mapWithout(r, isEnv()),
		"m_drop_if":   mapWithout(r, &chplan.Binary{Op: chplan.OpAnd, Left: isEnv(), Right: valueIs(chplan.OpEq, "prod")}),
		"m_keep":      mapWithout(r, notExpr(&chplan.Binary{Op: chplan.OpOr, Left: specialLabelKeyPredicate(), Right: isEnv()})),
		"m_keep_if":   mapWithout(l, notExpr(&chplan.Binary{Op: chplan.OpAnd, Left: isEnv(), Right: valueIs(chplan.OpNe, "prod")})),
		"m_set":       fnCall(chplan.FnMapUpdate, r, set),
		"m_set_maybe": fnCall(chplan.FnMapUpdate, r, fnCall(chplan.FnIf, inL("env"), set, emptyLabelMap())),
		"m_over":      fnCall(chplan.FnMapUpdate, r, l),
		"m_chain":     mapWithout(fnCall(chplan.FnMapUpdate, &chplan.ColumnRef{Name: "m_set_maybe"}, &chplan.ColumnRef{Name: "m_keep_if"}), keyIsLabel("a")),
	}
	db, err := sql.Open("chdb", "")
	if err != nil {
		t.Fatalf("open chdb: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	const table = "CREATE OR REPLACE TABLE key_rows (R Map(LowCardinality(String), String), L Map(LowCardinality(String), String)) ENGINE = MergeTree ORDER BY tuple()"
	const seed = `INSERT INTO key_rows VALUES (map('env','prod','dst','r'), map('x','y')), (map('x','y'), map('env','prod')), (map('env','r-env'), map('env','l-env','dst','l')), (map('env','prod'), map('env','')), (map('env',''), map('env','prod')), (map(), map())`
	const seeded = 6
	for _, stmt := range []string{table, seed} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	render := func(e chplan.Expr) string {
		b := chsql.NewBuilder()
		if err := b.Expr(e); err != nil {
			t.Fatalf("emit: %v", err)
		}
		text, args, err := b.Build()
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		for _, arg := range args {
			literal := fmt.Sprintf("'%v'", arg)
			if v, ok := arg.(bool); ok {
				literal = strconv.FormatBool(v)
			}
			text = strings.Replace(text, "?", literal, 1)
		}
		return text
	}
	var with strings.Builder
	for _, alias := range []string{"m_stored", "m_drop", "m_drop_if", "m_keep", "m_keep_if", "m_set", "m_set_maybe", "m_over", "m_chain"} {
		with.WriteString(", " + render(defs[alias]) + " AS " + alias)
	}
	if want := 9; len(defs) != want {
		t.Fatalf("%d maps, want the %d selected below", len(defs), want)
	}
	for alias := range defs {
		for _, key := range []string{"env", "dst", "a", "x"} {
			t.Run(alias+"/"+key, func(t *testing.T) {
				k := &keyResolver{defs: defs, memo: map[tableRead]*keyRead{}}
				got := k.layer(alias, key)
				if got == nil {
					t.Fatal("the key does not resolve")
				}
				q := fmt.Sprintf("SELECT countIf((%s) = mapContains(%s, '%s') AND (%s) = %s['%s']) FROM (SELECT *%s FROM key_rows)",
					render(got.present), alias, key, render(got.value), alias, key, with.String())
				var agree int
				if err := db.QueryRow(q).Scan(&agree); err != nil {
					t.Fatalf("query: %v\nsql: %s", err, q)
				}
				if agree != seeded {
					t.Errorf("%d of %d rows agree with the map\nsql: %s", agree, seeded, q)
				}
			})
		}
	}
}
