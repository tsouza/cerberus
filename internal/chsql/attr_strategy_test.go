package chsql_test

import (
	"context"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// renderExpr renders x against a Builder carrying strategies (nil is the
// pre-#2777 default: AttrStrategyMap everywhere) and returns the rendered
// SQL and bound args.
func renderExpr(t *testing.T, strategies chsql.AttrStrategies, x chplan.Expr) (string, []any) {
	t.Helper()
	b := chsql.NewBuilder()
	var err error
	chsql.UnderSchemaStrategies(chsql.SchemaStrategies{Attrs: strategies}, func(b *chsql.Builder) { err = b.Expr(x) })(b)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	sql, args, err := b.Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	return sql, args
}

// TestAttrStrategy_MapPathByteIdentical is the refactor guard cerberus
// issue #2777 requires: proof that threading AttrStrategies through
// chsql.Builder / chsql.QueryBuilder's construction did not change ONE
// BYTE of the SQL emitted for the Map path — the only path every one of
// chsql's pre-existing call sites exercises. This is DELIBERATELY separate
// from, and is NOT evidence for, the JSON-path tests below: it only proves
// the pre-#2777 behaviour survived the strategy-threading refactor
// unchanged.
//
// Four constructions of the identical chplan trees are compared against
// the exact literal pre-#2777 SQL shape:
//   - chsql.NewBuilder() (no strategies field even settable before this
//     change existed) — the zero-value / "never heard of AttrStrategies"
//     caller every one of chsql's ~50+ existing NewQuery() sites is,
//   - UnderSchemaStrategies(nil),
//   - UnderSchemaStrategies with an explicit AttrStrategyMap entry
//     for the column, and
//   - UnderSchemaStrategies with a non-nil map that has NO entry at
//     all for the column (the real production shape: a per-signal
//     strategies map that only ever carries entries for columns preflight
//     actually detected as JSON — every other column resolves via the
//     map-miss zero value).
//
// All four must render `<col>[?]` for MapAccess and
// `mapContains(<col>, ?)` for FnMapContainsKey — the exact shape
// TestAttrStrategy_MapPathByteIdentical's git history shows chsql emitted
// before cerberus issue #2777 touched this file.
func TestAttrStrategy_MapPathByteIdentical(t *testing.T) {
	t.Parallel()

	mapAccess := &chplan.MapAccess{
		Map: &chplan.ColumnRef{Name: "ResourceAttributes"},
		Key: &chplan.LitString{V: "service.name"},
	}
	mapContains := &chplan.FuncCall{
		Fn:   chplan.FnMapContainsKey,
		Args: []chplan.Expr{&chplan.ColumnRef{Name: "ResourceAttributes"}, &chplan.LitString{V: "service.name"}},
	}

	const wantMapAccessSQL = "`ResourceAttributes`[?]"
	const wantMapContainsSQL = "mapContains(`ResourceAttributes`, ?)"

	variants := []struct {
		name       string
		strategies chsql.AttrStrategies
	}{
		{"legacy NewBuilder (no strategies field settable)", nil},
		{"UnderSchemaStrategies(nil)", nil},
		{"explicit AttrStrategyMap for the column", chsql.AttrStrategies{"ResourceAttributes": chsql.AttrStrategyMap}},
		{"non-nil map with no entry for the column", chsql.AttrStrategies{"SomeOtherColumn": chsql.AttrStrategyJSON}},
	}

	for _, v := range variants {
		t.Run("MapAccess/"+v.name, func(t *testing.T) {
			t.Parallel()
			sql, args := renderExpr(t, v.strategies, mapAccess)
			if sql != wantMapAccessSQL {
				t.Errorf("MapAccess SQL = %q, want %q", sql, wantMapAccessSQL)
			}
			if len(args) != 1 || args[0] != "service.name" {
				t.Errorf("MapAccess args = %v, want [service.name]", args)
			}
		})
		t.Run("FnMapContainsKey/"+v.name, func(t *testing.T) {
			t.Parallel()
			sql, args := renderExpr(t, v.strategies, mapContains)
			if sql != wantMapContainsSQL {
				t.Errorf("FnMapContainsKey SQL = %q, want %q", sql, wantMapContainsSQL)
			}
			if len(args) != 1 || args[0] != "service.name" {
				t.Errorf("FnMapContainsKey args = %v, want [service.name]", args)
			}
		})
	}

	// chsql.NewBuilder() itself (not UnderSchemaStrategies) is the
	// literal call every pre-existing production site makes — confirm it
	// independently, not just via the nil-strategies variant above.
	t.Run("MapAccess/chsql.NewBuilder()", func(t *testing.T) {
		t.Parallel()
		b := chsql.NewBuilder()
		if err := b.Expr(mapAccess); err != nil {
			t.Fatalf("render: %v", err)
		}
		sql, _, err := b.Build()
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		if sql != wantMapAccessSQL {
			t.Errorf("MapAccess SQL = %q, want %q", sql, wantMapAccessSQL)
		}
	})
}

// TestAttrStrategy_JSONMapAccess pins the JSON-strategy rendering of
// chplan.MapAccess (exprMapAccess's JSON branch), including its
// restriction to a bare ColumnRef with a literal key.
func TestAttrStrategy_JSONMapAccess(t *testing.T) {
	t.Parallel()

	strategies := chsql.AttrStrategies{"ResourceAttributes": chsql.AttrStrategyJSON}

	t.Run("literal key renders the dynamic subcolumn path", func(t *testing.T) {
		t.Parallel()
		mapAccess := &chplan.MapAccess{
			Map: &chplan.ColumnRef{Name: "ResourceAttributes"},
			Key: &chplan.LitString{V: "http.status_code"},
		}
		sql, args := renderExpr(t, strategies, mapAccess)
		const want = "if(isNull(dynamicElement(CAST(`ResourceAttributes`.`http.status_code` AS Dynamic), 'String')), ifNull(JSONExtractString(toJSONString(`ResourceAttributes`.`http.status_code`)), ''), assumeNotNull(dynamicElement(CAST(`ResourceAttributes`.`http.status_code` AS Dynamic), 'String')))"
		if sql != want {
			t.Errorf("SQL = %q, want %q", sql, want)
		}
		if len(args) != 0 {
			t.Errorf("args = %v, want none — the JSON path key is a compile-time literal, never bound", args)
		}
	})

	t.Run("non-literal key falls back to the Map subscript shape", func(t *testing.T) {
		t.Parallel()
		// ClickHouse's JSON dynamic-subcolumn path syntax is a
		// compile-time path expression, not a function argument — a
		// non-literal key cannot use it, so this MUST fall back to the
		// bracket-subscript shape (which will fail at CH query time
		// against a genuine JSON column — no worse than before this
		// issue's work, and no plan in this codebase currently builds
		// this shape against a bare attribute-map column).
		dynamicKey := &chplan.FuncCall{Fn: chplan.FnLower, Args: []chplan.Expr{&chplan.LitString{V: "X"}}}
		mapAccess := &chplan.MapAccess{
			Map: &chplan.ColumnRef{Name: "ResourceAttributes"},
			Key: dynamicKey,
		}
		sql, _ := renderExpr(t, strategies, mapAccess)
		const want = "`ResourceAttributes`[lower(?)]"
		if sql != want {
			t.Errorf("SQL = %q, want %q", sql, want)
		}
	})

	t.Run("composed map operand falls back to the Map subscript shape", func(t *testing.T) {
		t.Parallel()
		// mapUpdate/mapConcat/map(...) — anything that ISN'T a bare
		// ColumnRef — really is a ClickHouse Map at the SQL level
		// regardless of the strategy of the column it was seeded from,
		// so it must never take the JSON branch even when the strategies
		// map happens to carry an entry matching no real column here.
		composedMap := &chplan.FuncCall{Fn: chplan.FnMap, Args: []chplan.Expr{&chplan.LitString{V: "k"}, &chplan.LitString{V: "v"}}}
		mapAccess := &chplan.MapAccess{
			Map: composedMap,
			Key: &chplan.LitString{V: "k"},
		}
		sql, _ := renderExpr(t, strategies, mapAccess)
		const want = "map(?, ?)[?]"
		if sql != want {
			t.Errorf("SQL = %q, want %q", sql, want)
		}
	})

	t.Run("qualified column renders the qualified path", func(t *testing.T) {
		t.Parallel()
		mapAccess := &chplan.MapAccess{
			Map: &chplan.ColumnRef{Name: "ResourceAttributes", Qualifier: "L"},
			Key: &chplan.LitString{V: "service.name"},
		}
		sql, _ := renderExpr(t, strategies, mapAccess)
		const want = "if(isNull(dynamicElement(CAST(`L`.`ResourceAttributes`.`service.name` AS Dynamic), 'String')), ifNull(JSONExtractString(toJSONString(`L`.`ResourceAttributes`.`service.name`)), ''), assumeNotNull(dynamicElement(CAST(`L`.`ResourceAttributes`.`service.name` AS Dynamic), 'String')))"
		if sql != want {
			t.Errorf("SQL = %q, want %q", sql, want)
		}
	})

	t.Run("key with an embedded backtick is safely escaped", func(t *testing.T) {
		t.Parallel()
		mapAccess := &chplan.MapAccess{
			Map: &chplan.ColumnRef{Name: "ResourceAttributes"},
			Key: &chplan.LitString{V: "weird`key"},
		}
		sql, _ := renderExpr(t, strategies, mapAccess)
		const want = "if(isNull(dynamicElement(CAST(`ResourceAttributes`.`weird``key` AS Dynamic), 'String')), ifNull(JSONExtractString(toJSONString(`ResourceAttributes`.`weird``key`)), ''), assumeNotNull(dynamicElement(CAST(`ResourceAttributes`.`weird``key` AS Dynamic), 'String')))"
		if sql != want {
			t.Errorf("SQL = %q, want %q", sql, want)
		}
	})
}

// TestAttrStrategy_JSONEquality pins which read of a JSON path an equality
// with a literal renders: the path's strings alone where only a string reads
// as the literal, in the operand itself and in what if, multiIf or the end of
// a coalesce answers, and the value's text in every other place.
func TestAttrStrategy_JSONEquality(t *testing.T) {
	t.Parallel()

	strategies := chsql.AttrStrategies{"R": chsql.AttrStrategyJSON}
	key := func(k string) chplan.Expr {
		return &chplan.MapAccess{Map: &chplan.ColumnRef{Name: "R"}, Key: &chplan.LitString{V: k}}
	}
	fn := func(f chplan.Fn, args ...chplan.Expr) chplan.Expr { return &chplan.FuncCall{Fn: f, Args: args} }
	str := func(v string) chplan.Expr { return &chplan.LitString{V: v} }
	text := func(k string) string {
		s := "dynamicElement(CAST(`R`.`" + k + "` AS Dynamic), 'String')"
		return "if(isNull(" + s + "), ifNull(JSONExtractString(toJSONString(`R`.`" + k + "`)), ''), assumeNotNull(" + s + "))"
	}
	alone := func(k string) string { return "coalesce(`R`.`" + k + "`.:String, '')" }

	for _, tc := range []struct {
		name        string
		op          chplan.BinaryOp
		left, right chplan.Expr
		want        string
	}{
		{"a text", chplan.OpEq, key("a"), str("z1"), "(" + alone("a") + " = ?)"},
		{"a text on the left", chplan.OpEq, str("z1"), key("a"), "(? = " + alone("a") + ")"},
		{"another text", chplan.OpNe, key("a"), str("z1"), "(" + alone("a") + " != ?)"},
		{"the empty text", chplan.OpEq, key("a"), str(""), "(" + text("a") + " = ?)"},
		{"any text", chplan.OpNe, key("a"), str(""), "(" + text("a") + " != ?)"},
		{"a number", chplan.OpEq, key("a"), str("8080"), "(" + text("a") + " = ?)"},
		{"a negative number", chplan.OpNe, key("a"), str("-3"), "(" + text("a") + " != ?)"},
		{"a boolean", chplan.OpEq, key("a"), str("true"), "(" + text("a") + " = ?)"},
		{"the other boolean", chplan.OpEq, key("a"), str("false"), "(" + text("a") + " = ?)"},
		{"an array", chplan.OpEq, key("a"), str("[1,2]"), "(" + text("a") + " = ?)"},
		{"an object", chplan.OpEq, key("a"), str(`{"b":1}`), "(" + text("a") + " = ?)"},
		{"an order", chplan.OpLt, key("a"), str("z1"), "(" + text("a") + " < ?)"},
		{"another path", chplan.OpEq, key("a"), key("b"), "(" + text("a") + " = " + text("b") + ")"},
		{
			"the branches of an if",
			chplan.OpEq,
			fn(chplan.FnIf, &chplan.Binary{Op: chplan.OpNe, Left: key("a"), Right: str("")}, key("a"), key("b")), str("z1"),
			"(if((" + text("a") + " != ?), " + alone("a") + ", " + alone("b") + ") = ?)",
		},
		{
			"the branches of a multiIf",
			chplan.OpNe,
			fn(chplan.FnMultiIf, key("a"), key("b"), key("c"), key("d"), key("e")), str("z1"),
			"(multiIf(" + text("a") + ", " + alone("b") + ", " + text("c") + ", " + alone("d") + ", " + alone("e") + ") != ?)",
		},
		{
			"a coalesce, which tests all but its last argument",
			chplan.OpEq,
			fn(chplan.FnCoalesce, fn(chplan.FnNullIf, key("a"), str("")), key("b")), str("z1"),
			"(coalesce(nullIf(" + text("a") + ", ?), " + alone("b") + ") = ?)",
		},
		{"another function", chplan.OpEq, fn(chplan.FnLower, key("a")), str("z1"), "(lower(" + text("a") + ") = ?)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, _ := renderExpr(t, strategies, &chplan.Binary{Op: tc.op, Left: tc.left, Right: tc.right})
			if got != tc.want {
				t.Errorf("SQL = %s\nwant  %s", got, tc.want)
			}
		})
	}
}

// TestAttrStrategy_JSONMapContainsKey pins the JSON-strategy rendering of
// chplan.FnMapContainsKey (exprMapContainsKey's JSON branch).
func TestAttrStrategy_JSONMapContainsKey(t *testing.T) {
	t.Parallel()

	strategies := chsql.AttrStrategies{"ResourceAttributes": chsql.AttrStrategyJSON}

	t.Run("JSON-strategy column renders has(JSONAllPaths(...))", func(t *testing.T) {
		t.Parallel()
		call := &chplan.FuncCall{
			Fn:   chplan.FnMapContainsKey,
			Args: []chplan.Expr{&chplan.ColumnRef{Name: "ResourceAttributes"}, &chplan.LitString{V: "http.status_code"}},
		}
		sql, args := renderExpr(t, strategies, call)
		const want = "has(JSONAllPaths(`ResourceAttributes`), ?)"
		if sql != want {
			t.Errorf("SQL = %q, want %q", sql, want)
		}
		if len(args) != 1 || args[0] != "http.status_code" {
			t.Errorf("args = %v, want [http.status_code] — unlike MapAccess, the key need not be a literal", args)
		}
	})

	t.Run("non-ColumnRef first argument falls back to mapContains", func(t *testing.T) {
		t.Parallel()
		composedMap := &chplan.FuncCall{Fn: chplan.FnMap, Args: []chplan.Expr{&chplan.LitString{V: "k"}, &chplan.LitString{V: "v"}}}
		call := &chplan.FuncCall{
			Fn:   chplan.FnMapContainsKey,
			Args: []chplan.Expr{composedMap, &chplan.LitString{V: "k"}},
		}
		sql, _ := renderExpr(t, strategies, call)
		const want = "mapContains(map(?, ?), ?)"
		if sql != want {
			t.Errorf("SQL = %q, want %q", sql, want)
		}
	})
}

// TestAttrStrategy_JSONPassThroughStaysRaw pins where a JSON-strategy
// column is reconstructed as a Map when one Project passes it through to
// another: the unaliased pass-through renders the stored column under its
// own name, and only the aliased projection above it reconstructs the map.
func TestAttrStrategy_JSONPassThroughStaysRaw(t *testing.T) {
	t.Parallel()
	inner := &chplan.Project{
		Input:       &chplan.Scan{Table: "otel_logs"},
		Projections: []chplan.Projection{{Expr: &chplan.ColumnRef{Name: "ResourceAttributes"}}},
	}
	outer := &chplan.Project{
		Input:       inner,
		Projections: []chplan.Projection{{Expr: &chplan.ColumnRef{Name: "ResourceAttributes"}, Alias: "Attributes"}},
	}
	ctx := chsql.WithSchemaStrategies(context.Background(), chsql.SchemaStrategies{
		Attrs: chsql.AttrStrategies{"ResourceAttributes": chsql.AttrStrategyJSON},
	})
	sql, _, err := chsql.Emit(ctx, outer)
	if err != nil {
		t.Fatalf("emit: %v", err)
	}
	const innerSQL = "FROM (SELECT `ResourceAttributes` FROM (SELECT * FROM `otel_logs`))"
	if !strings.HasSuffix(sql, innerSQL) {
		t.Fatalf("the pass-through must select the stored column by name, ending %q: %s", innerSQL, sql)
	}
	if !strings.HasPrefix(sql, "SELECT CAST(") || !strings.Contains(sql, " AS `Attributes` "+innerSQL) {
		t.Fatalf("the aliased projection must reconstruct the map once, above the pass-through: %s", sql)
	}
}

// TestAttrStrategy_JSONRedefinedNameReadsAsMap pins the scope a
// JSON-strategy column's name resolves in. A Project that defines
// ResourceAttributes anew — a LogQL range aggregation's per-row stage
// naming the stream's computed label map so — leaves a Map(String, String)
// under the stored column's name, so the Aggregate above it reads a key
// with a Map subscript and checks one with mapContains. An Aggregate over
// a bare pass-through of the stored column still reads it as JSON.
func TestAttrStrategy_JSONRedefinedNameReadsAsMap(t *testing.T) {
	t.Parallel()
	ctx := chsql.WithSchemaStrategies(context.Background(), chsql.SchemaStrategies{
		Attrs: chsql.AttrStrategies{"ResourceAttributes": chsql.AttrStrategyJSON},
	})
	attrs := &chplan.ColumnRef{Name: "ResourceAttributes"}
	groupBy := func(input chplan.Node) chplan.Node {
		return &chplan.Aggregate{
			Input: input,
			GroupBy: []chplan.Expr{
				&chplan.MapAccess{Map: attrs, Key: &chplan.LitString{V: "job"}},
				&chplan.FuncCall{Fn: chplan.FnMapContainsKey, Args: []chplan.Expr{attrs, &chplan.LitString{V: "service.name"}}},
			},
			GroupByAliases: []string{"gkey_0", "gkey_1"},
			AggFuncs:       []chplan.AggFunc{{Fn: chplan.FnCount, Alias: "Value"}},
		}
	}
	scan := &chplan.Scan{Table: "otel_logs"}

	redefined := &chplan.Project{
		Input: scan,
		Projections: []chplan.Projection{{
			Expr:  &chplan.FuncCall{Fn: chplan.FnMapSort, Args: []chplan.Expr{attrs}},
			Alias: "ResourceAttributes",
		}},
	}
	sql, _, err := chsql.Emit(ctx, groupBy(redefined))
	if err != nil {
		t.Fatalf("emit: %v", err)
	}
	outer, _, _ := strings.Cut(sql, " FROM ")
	if !strings.Contains(outer, "`ResourceAttributes`[?]") || !strings.Contains(outer, "mapContains(`ResourceAttributes`, ?)") ||
		strings.Contains(outer, "JSONAllPaths") || strings.Contains(outer, "toJSONString") {
		t.Fatalf("the Aggregate must read the redefined name as a Map: %s", sql)
	}

	passThrough := &chplan.Project{Input: scan, Projections: []chplan.Projection{{Expr: attrs}}}
	sql, _, err = chsql.Emit(ctx, groupBy(passThrough))
	if err != nil {
		t.Fatalf("emit: %v", err)
	}
	outer, _, _ = strings.Cut(sql, " FROM ")
	if !strings.Contains(outer, "toJSONString(`ResourceAttributes`.`job`)") || !strings.Contains(outer, "JSONAllPaths(`ResourceAttributes`)") {
		t.Fatalf("the Aggregate must read the stored column passed through as JSON: %s", sql)
	}
}
