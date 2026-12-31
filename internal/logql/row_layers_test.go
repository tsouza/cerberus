package logql

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// projectedNames lists the output column names of p, in order.
func projectedNames(p *chplan.Project) []string {
	names := make([]string, 0, len(p.Projections))
	for _, projection := range p.Projections {
		names = append(names, chplan.ProjectionOutputName(projection))
	}
	return names
}

func lowerOf(column string) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnLower, Args: []chplan.Expr{&chplan.ColumnRef{Name: column}}}
}

// TestRowLayersSeal pins how [rowLayers.seal] shapes the stack under a
// consumer:
//
//   - a layer whose value nothing above reads is spliced out;
//   - a kept layer passes through exactly the columns read above it,
//     sorted, followed by its own value — never its own alias;
//   - a filter between two layers adds the columns its predicate reads
//     to what the layers below it carry, so a value defined below the
//     filter and read only by the filter survives;
//   - the walk stops at the stream scan.
func TestRowLayersSeal(t *testing.T) {
	t.Parallel()

	scan := &chplan.Scan{Table: "otel_logs"}
	rows := newRowLayers(scan)
	a := rows.define("_a", lowerOf("X"))
	layerA := rows.node
	rows.filter(&chplan.Binary{Op: chplan.OpEq, Left: a, Right: &chplan.LitString{V: "x"}})
	filter := rows.node
	b := rows.define("_b", lowerOf("Y"))
	layerB := rows.node
	rows.define("_unread", lowerOf("Z"))

	consumer := &chplan.Project{
		Input: rows.node,
		Projections: []chplan.Projection{
			{Expr: b, Alias: "out"},
			{Expr: &chplan.ColumnRef{Name: "Timestamp"}},
		},
	}
	rows.seal(consumer)

	if consumer.Input != layerB {
		t.Fatalf("consumer input = %T, want the _b layer — the unread _unread layer must be spliced out", consumer.Input)
	}
	if got, want := projectedNames(layerB.(*chplan.Project)), []string{"Timestamp", "_b"}; !slices.Equal(got, want) {
		t.Errorf("_b layer projects %v, want %v", got, want)
	}
	if layerB.(*chplan.Project).Input != filter {
		t.Fatalf("_b layer input = %T, want the filter", layerB.(*chplan.Project).Input)
	}
	if filter.(*chplan.Filter).Input != layerA {
		t.Fatalf("filter input = %T, want the _a layer — a value only the filter reads must survive", filter.(*chplan.Filter).Input)
	}
	// Y is read by the _b layer above the filter and _a by the filter;
	// the _a layer passes the former through and defines the latter.
	if got, want := projectedNames(layerA.(*chplan.Project)), []string{"Timestamp", "Y", "_a"}; !slices.Equal(got, want) {
		t.Errorf("_a layer projects %v, want %v", got, want)
	}
	if layerA.(*chplan.Project).Input != scan {
		t.Errorf("_a layer input = %T, want the stream scan", layerA.(*chplan.Project).Input)
	}
}

// TestRowLayersSealCarry pins that a carried column passes through every
// kept layer although the consumer does not read it.
func TestRowLayersSealCarry(t *testing.T) {
	t.Parallel()

	rows := newRowLayers(&chplan.Scan{Table: "otel_logs"})
	a := rows.define("_a", lowerOf("X"))
	layer := rows.node
	consumer := &chplan.Project{Input: rows.node, Projections: []chplan.Projection{{Expr: a, Alias: "out"}}}
	rows.seal(consumer, "Body")

	if got, want := projectedNames(layer.(*chplan.Project)), []string{"Body", "_a"}; !slices.Equal(got, want) {
		t.Errorf("layer projects %v, want %v", got, want)
	}
}

// TestRowLayersHoist pins how [rowLayers.hoist] splits the stack at a log
// query's ORDER BY … LIMIT:
//
//   - a value a filter reads is defined below the limit, and a value only
//     the consumer reads is defined above it alone;
//   - a wide value both read is defined once on each side, never carried
//     through the sort, while any other value both read is defined
//     below and carried;
//   - between the filter and the sort a Project passes on only the
//     columns read above it.
func TestRowLayersHoist(t *testing.T) {
	t.Parallel()

	rows := newRowLayers(&chplan.Scan{Table: "otel_logs"})
	both := rows.defineWide("_both", lowerOf("X"))
	filterOnly := rows.define("_filter_only", lowerOf("Y"))
	consumerOnly := rows.define("_consumer_only", lowerOf("Z"))
	carried := rows.define("_carried", lowerOf("W"))
	rows.filter(&chplan.Binary{
		Op:   chplan.OpAnd,
		Left: &chplan.Binary{Op: chplan.OpEq, Left: both, Right: &chplan.LitString{V: "x"}},
		Right: &chplan.Binary{
			Op:    chplan.OpAnd,
			Left:  &chplan.Binary{Op: chplan.OpEq, Left: filterOnly, Right: &chplan.LitString{V: "y"}},
			Right: &chplan.Binary{Op: chplan.OpEq, Left: carried, Right: &chplan.LitString{V: "w"}},
		},
	})
	order := &chplan.OrderBy{Keys: []chplan.OrderKey{{Expr: &chplan.ColumnRef{Name: "Timestamp"}, Desc: true}}}
	limit := &chplan.Limit{Count: 100}
	rows.hoist(nil, order, limit)
	consumer := &chplan.Project{
		Input: rows.node,
		Projections: []chplan.Projection{
			{Expr: both, Alias: "out_both"},
			{Expr: consumerOnly, Alias: "out_consumer"},
			{Expr: carried, Alias: "out_carried"},
			{Expr: &chplan.ColumnRef{Name: "Timestamp"}},
		},
	}
	rows.seal(consumer)

	var above, below []string
	side := &above
	var narrow *chplan.Project
	for n := consumer.Input; n != nil; n = inputOf(n) {
		switch v := n.(type) {
		case *chplan.Limit:
			side = &below
		case *chplan.Project:
			if slices.Contains(rows.passes, n) {
				narrow = v
				continue
			}
			*side = append(*side, v.Projections[len(v.Projections)-1].Alias)
		}
	}
	if want := []string{"_consumer_only", "_both"}; !slices.Equal(above, want) {
		t.Errorf("values defined above the limit, top first = %v, want %v", above, want)
	}
	if want := []string{"_carried", "_filter_only", "_both"}; !slices.Equal(below, want) {
		t.Errorf("values defined below the limit, top first = %v, want %v", below, want)
	}
	if narrow == nil {
		t.Fatal("no Project between the filter and the sort")
	}
	if _, ok := narrow.Input.(*chplan.Filter); !ok {
		t.Fatalf("the narrowing Project reads %T, want the filter", narrow.Input)
	}
	if order.Input != narrow {
		t.Fatalf("the sort reads %T, want the narrowing Project", order.Input)
	}
	// Above the limit _both reads X and _consumer_only Z; the consumer
	// reads Timestamp, which the sort orders by too, and _carried.
	if got, want := projectedNames(narrow), []string{"Timestamp", "X", "Z", "_carried"}; !slices.Equal(got, want) {
		t.Errorf("the sort carries %v, want %v: no wide value, and the narrow one the consumer reads", got, want)
	}
}

// TestRowLayersGatherAtScan pins how [rowLayers.gatherAtScan] splits a
// range aggregation's stack at the stream scan:
//
//   - a filter conjunct that reads no value joins the scan's own filter;
//   - a value that reads only the table's columns, and one a moved filter
//     reads, move into the scan's scope with that filter, in their order;
//   - a value whose reads of another value would take the scope past
//     [maxScanScopeExpansion] stays above, with every filter that reads it;
//   - a value that reads another value and that no moved filter reads goes
//     back to its place above;
//   - seal marks the Project directly above the moved part.
func TestRowLayersGatherAtScan(t *testing.T) {
	t.Parallel()

	eq := func(left chplan.Expr, v string) chplan.Expr {
		return &chplan.Binary{Op: chplan.OpEq, Left: left, Right: &chplan.LitString{V: v}}
	}
	// deep is an 8-node value of the table's column X.
	deep := chplan.Expr(&chplan.ColumnRef{Name: "X"})
	for range 7 {
		deep = &chplan.FuncCall{Fn: chplan.FnLower, Args: []chplan.Expr{deep}}
	}

	scanFilter := &chplan.Filter{Input: &chplan.Scan{Table: "otel_logs"}, Predicate: eq(&chplan.ColumnRef{Name: "Job"}, "api")}
	rows := newRowLayers(scanFilter)
	source := rows.define("_source", deep)
	reads := make([]chplan.Expr, 8)
	for i := range reads {
		reads[i] = source
	}
	wide := rows.define("_wide", &chplan.FuncCall{Fn: chplan.FnConcat, Args: reads})
	rows.filter(eq(&chplan.ColumnRef{Name: "Body"}, "line"))
	parsed := rows.define("_parsed", lowerOf("Y"))
	pick := rows.define("_pick", &chplan.Binary{Op: chplan.OpOr, Left: eq(parsed, "a"), Right: eq(parsed, "b")})
	rows.filter(eq(pick, "1"))
	unfiltered := rows.define("_unfiltered", &chplan.FuncCall{Fn: chplan.FnConcat, Args: []chplan.Expr{parsed, source}})
	rows.filter(eq(wide, "w"))
	projections := []chplan.Projection{
		{Expr: unfiltered, Alias: "out"},
		{Expr: &chplan.ColumnRef{Name: "Timestamp"}},
	}
	rows.gatherAtScan(nil, false, projections...)

	consumer := &chplan.Project{Input: rows.node, Projections: projections}
	rows.seal(consumer)

	var stack []string
	var marked []string
	var bottom chplan.Node
	for n := consumer.Input; n != nil; n = inputOf(n) {
		switch v := n.(type) {
		case *chplan.Project:
			alias := v.Projections[len(v.Projections)-1].Alias
			stack = append(stack, alias)
			if v.OneScopeRows {
				marked = append(marked, alias)
			}
		case *chplan.Filter:
			stack = append(stack, "filter")
		}
		bottom = n
	}
	want := []string{"filter", "_unfiltered", "_wide", "filter", "_pick", "_parsed", "_source", "filter"}
	if !slices.Equal(stack, want) {
		t.Errorf("stack, top first = %v, want %v", stack, want)
	}
	if want := []string{"_wide"}; !slices.Equal(marked, want) {
		t.Errorf("marked OneScopeRows = %v, want %v", marked, want)
	}
	if bottom != scanFilter.Input {
		t.Fatalf("the stack bottoms out at %T, want the scan", bottom)
	}
	got := scanFilter.Predicate
	if f, ok := rows.atScan[0].(*chplan.Project).Input.(*chplan.Filter); ok {
		got = f.Predicate
	}
	if want := (&chplan.Binary{Op: chplan.OpAnd, Left: eq(&chplan.ColumnRef{Name: "Job"}, "api"), Right: eq(&chplan.ColumnRef{Name: "Body"}, "line")}); !got.Equal(want) {
		t.Errorf("the scan's filter = %v, want the selector's predicate AND the line filter", got)
	}
}

// TestRowLayersGatherAtScanLeavesWhatItMustNotMove pins what gatherAtScan
// leaves above the scan's scope: a value that reads a value left above it
// — wherever in its expression that read sits — with the filter on it,
// and, over a map the stage reads as a whole, a filter that reads the map
// whole and a value that reads a key of it. A value nothing reads is no
// read of the stage: its whole-map read keeps no key read out of the scope.
func TestRowLayersGatherAtScanLeavesWhatItMustNotMove(t *testing.T) {
	t.Parallel()

	eq := func(left chplan.Expr, v string) chplan.Expr {
		return &chplan.Binary{Op: chplan.OpEq, Left: left, Right: &chplan.LitString{V: v}}
	}
	mapCol := &chplan.ColumnRef{Name: "M"}
	key := &chplan.MapAccess{Map: mapCol, Key: &chplan.LitString{V: "k"}}
	hasKey := &chplan.FuncCall{Fn: chplan.FnMapContainsKey, Args: []chplan.Expr{mapCol, &chplan.LitString{V: "k"}}}

	for _, tc := range []struct {
		name string
		// build defines the stack and returns what the consumer reads.
		build func(rows *rowLayers) []chplan.Expr
		maps  []string
		// moved are the aliases the scan's scope must define, bottom
		// first, and "filter" for the filter it must run, with filtered
		// conjuncts; folded is whether the scan's own filter gains a
		// conjunct.
		moved    []string
		filtered int
		folded   bool
	}{
		{
			name: "a value reading an outside value before a moved one",
			build: func(rows *rowLayers) []chplan.Expr {
				// deep is an 8-node value of the table's column X.
				deep := chplan.Expr(&chplan.ColumnRef{Name: "X"})
				for range 7 {
					deep = &chplan.FuncCall{Fn: chplan.FnLower, Args: []chplan.Expr{deep}}
				}
				source := rows.define("_source", deep)
				reads := make([]chplan.Expr, 8)
				for i := range reads {
					reads[i] = source
				}
				// _wide multiplies _source past the bound and stays above.
				wide := rows.define("_wide", &chplan.FuncCall{Fn: chplan.FnConcat, Args: reads})
				part := rows.define("_part", lowerOf("Y"))
				mix := rows.define("_mix", &chplan.FuncCall{Fn: chplan.FnConcat, Args: []chplan.Expr{wide, part}})
				rows.filter(eq(mix, "m"))
				return []chplan.Expr{&chplan.ColumnRef{Name: "Timestamp"}}
			},
			moved: []string{"_source", "_part"},
		},
		{
			name: "a map read whole by the consumer",
			build: func(rows *rowLayers) []chplan.Expr {
				value := rows.define("_key", key)
				rows.filter(hasKey)
				return []chplan.Expr{value, mapCol}
			},
			maps: []string{"M"},
		},
		{
			name: "a map read whole by a filter",
			build: func(rows *rowLayers) []chplan.Expr {
				value := rows.define("_key", key)
				rows.filter(hasKey)
				return []chplan.Expr{value}
			},
			maps: []string{"M"},
		},
		{
			name: "a map read whole by a value nothing reads",
			build: func(rows *rowLayers) []chplan.Expr {
				value := rows.define("_key", key)
				rows.define("_unread", &chplan.FuncCall{Fn: chplan.FnMapKeys, Args: []chplan.Expr{mapCol}})
				return []chplan.Expr{value}
			},
			maps:  []string{"M"},
			moved: []string{"_key"},
		},
		{
			name: "a filter reading a value and a map whole",
			build: func(rows *rowLayers) []chplan.Expr {
				value := rows.define("_value", lowerOf("Y"))
				rows.filter(&chplan.Binary{Op: chplan.OpOr, Left: eq(value, "v"), Right: hasKey})
				return []chplan.Expr{&chplan.ColumnRef{Name: "Timestamp"}}
			},
			maps:  []string{"M"},
			moved: []string{"_value"},
		},
		{
			name: "a filter reading a value",
			build: func(rows *rowLayers) []chplan.Expr {
				value := rows.define("_value", lowerOf("Y"))
				rows.filter(eq(value, "v"))
				return []chplan.Expr{&chplan.ColumnRef{Name: "Timestamp"}}
			},
			maps:     []string{"M"},
			moved:    []string{"_value", "filter"},
			filtered: 1,
		},
		{
			name: "a line filter after a moved filter",
			build: func(rows *rowLayers) []chplan.Expr {
				value := rows.define("_value", lowerOf("Y"))
				rows.filter(eq(value, "v"))
				rows.filter(eq(&chplan.ColumnRef{Name: "Body"}, "line"))
				return []chplan.Expr{&chplan.ColumnRef{Name: "Timestamp"}}
			},
			moved:    []string{"_value", "filter"},
			filtered: 2,
		},
		{
			name: "a key filter after a moved filter, over a map read whole",
			build: func(rows *rowLayers) []chplan.Expr {
				value := rows.define("_value", lowerOf("Y"))
				rows.filter(eq(value, "v"))
				rows.filter(eq(key, "v"))
				return []chplan.Expr{mapCol}
			},
			maps:     []string{"M"},
			moved:    []string{"_value", "filter"},
			filtered: 1,
			folded:   true,
		},
		{
			name: "a map read by key alone",
			build: func(rows *rowLayers) []chplan.Expr {
				value := rows.define("_key", key)
				rows.filter(eq(key, "v"))
				return []chplan.Expr{value}
			},
			maps:   []string{"M"},
			moved:  []string{"_key"},
			folded: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			scanFilter := &chplan.Filter{Input: &chplan.Scan{Table: "otel_logs"}, Predicate: eq(&chplan.ColumnRef{Name: "Job"}, "api")}
			rows := newRowLayers(scanFilter)
			var consumer []chplan.Projection
			for _, read := range tc.build(rows) {
				consumer = append(consumer, chplan.Projection{Expr: read})
			}
			rows.gatherAtScan(tc.maps, false, consumer...)

			var moved []string
			var scan *chplan.Filter
			filtered := 0
			for _, n := range rows.atScan {
				switch v := n.(type) {
				case *chplan.Project:
					moved = append(moved, v.Projections[len(v.Projections)-1].Alias)
				case *chplan.Filter:
					moved = append(moved, "filter")
					filtered = len(conjuncts(v.Predicate))
				}
			}
			for n := rows.node; n != nil; n = inputOf(n) {
				if f, ok := n.(*chplan.Filter); ok {
					if _, onScan := f.Input.(*chplan.Scan); onScan {
						scan = f
					}
				}
			}
			if !slices.Equal(moved, tc.moved) {
				t.Errorf("moved into the scan's scope = %v, want %v", moved, tc.moved)
			}
			if filtered != tc.filtered {
				t.Errorf("the moved filter has %d conjuncts, want %d", filtered, tc.filtered)
			}
			if scan == nil {
				t.Fatal("no filter over the scan")
			}
			if folded := !scan.Predicate.Equal(scanFilter.Predicate); folded != tc.folded {
				t.Errorf("the scan's filter gained a conjunct = %v, want %v: %v", folded, tc.folded, scan.Predicate)
			}
		})
	}
}

// keyPresence is the check that the table's map column M holds key k, fn
// naming the function that makes it.
func keyPresence(fn chplan.Fn) chplan.Expr {
	return &chplan.FuncCall{Fn: fn, Args: []chplan.Expr{&chplan.ColumnRef{Name: "M"}, &chplan.LitString{V: "k"}}}
}

// TestRowLayersGatherAtScanLiftsPresence pins that gatherAtScan defines in
// the scan's scope, read from the map's keys subcolumn, a presence check of
// a constant key that a value left above the scan makes.
func TestRowLayersGatherAtScanLiftsPresence(t *testing.T) {
	t.Parallel()
	rows := newRowLayers(&chplan.Scan{Table: "otel_logs"})
	rows.keyPresence = true
	// deep is an 8-node value of the table's column X; _wide multiplies it
	// past the scope's expansion bound, so _wide and the value reading it
	// stay above the scan.
	deep := chplan.Expr(&chplan.ColumnRef{Name: "X"})
	for range 7 {
		deep = &chplan.FuncCall{Fn: chplan.FnLower, Args: []chplan.Expr{deep}}
	}
	source := rows.define("_source", deep)
	reads := make([]chplan.Expr, 8)
	for i := range reads {
		reads[i] = source
	}
	wide := rows.define("_wide", &chplan.FuncCall{Fn: chplan.FnConcat, Args: reads})
	present := rows.define("_present", &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{keyPresence(chplan.FnMapContainsKey), wide, &chplan.LitString{V: ""}}})
	rows.gatherAtScan([]string{"M"}, false, chplan.Projection{Expr: present, Alias: "out"})

	var moved []chplan.Expr
	for _, n := range rows.atScan {
		if p, ok := n.(*chplan.Project); ok {
			moved = append(moved, p.Projections[0].Expr)
		}
	}
	if !slices.ContainsFunc(moved, keyPresence(chplan.FnMapKeysContain).Equal) {
		t.Errorf("the scan's scope defines %v, want the key's presence read from the keys subcolumn", moved)
	}
}

// TestStageKeyPresenceReadsKeys pins which queries read a key's presence
// from a map's keys subcolumn: one whose pipeline runs a stage that checks a
// key to define its line or maps. On a map of one or two keys the subcolumn
// and the key's value cost more bytes than the map, so a query whose
// grouping label, unwrap source or parser alone checks a key reads the map.
func TestStageKeyPresenceReadsKeys(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for query, want := range map[string]bool{
		`sum by (env) (rate({job="j"}[5m]))`:                                        false,
		`sum by (env) (count_over_time({job="j"} | decolorize [5m]))`:               false,
		`sum by (env) (count_over_time({job="j"} | json [5m]))`:                     false,
		`sum by (env) (count_over_time({job="j"} | logfmt [5m]))`:                   false,
		`sum(sum_over_time({job="j"} | unwrap latency [5m]))`:                       false,
		`sum(bytes_over_time({job="j"} | line_format "{{.env}}" [5m]))`:             false,
		`sum(count_over_time({job="j"} | pattern "<ip> <_>" | ip="10.0.0.1" [5m]))`: true,
	} {
		t.Run(query, func(t *testing.T) {
			t.Parallel()
			expr, err := syntax.ParseExpr(query)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			plan, err := LowerAtRange(context.Background(), expr, schema.DefaultOTelLogs(), start, start.Add(time.Hour), time.Minute)
			if err != nil {
				t.Fatalf("lower: %v", err)
			}
			sql, _, err := chsql.Emit(context.Background(), plan)
			if err != nil {
				t.Fatalf("emit: %v", err)
			}
			if got := strings.Contains(sql, ".`keys`"); got != want {
				t.Errorf("the statement reads a keys subcolumn = %v, want %v: %s", got, want, sql)
			}
		})
	}
}

// TestRowLayersValuePresenceFromKeys pins, for gatherAtScan and for hoist,
// that a value reads the presence of a constant key of a table map from the
// map's keys subcolumn when the stack has keyPresence set and the scan reads the map only by key, and keeps
// its mapContains when the scan's filter, a stage filter or another value
// reads the map whole, which the scan then reads once rather than beside
// its keys. A filter's own mapContains, which a skip index over the map's
// keys matches, is kept.
func TestRowLayersValuePresenceFromKeys(t *testing.T) {
	t.Parallel()
	presence := func() chplan.Expr { return keyPresence(chplan.FnMapContainsKey) }
	for _, tc := range []struct {
		name string
		// scan is the stream scan's filter; stage a filter behind the
		// value; whole a second value the stage filter reads.
		scan, stage, whole chplan.Expr
		// unset leaves the stack's keyPresence unset.
		unset bool
		want  chplan.Fn
	}{
		{name: "read by key", want: chplan.FnMapKeysContain},
		{name: "no stage checks a key", unset: true, want: chplan.FnMapContainsKey},
		{name: "scan filter reads the map", scan: presence(), want: chplan.FnMapContainsKey},
		{name: "stage filter reads the map", stage: presence(), want: chplan.FnMapContainsKey},
		{name: "another value reads the map", whole: &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{&chplan.ColumnRef{Name: "M"}}}, want: chplan.FnMapContainsKey},
	} {
		for _, build := range []string{"gatherAtScan", "hoist"} {
			t.Run(tc.name+"/"+build, func(t *testing.T) {
				t.Parallel()
				var base chplan.Node = &chplan.Scan{Table: "otel_logs"}
				if tc.scan != nil {
					base = &chplan.Filter{Input: base, Predicate: chplan.CloneExpr(tc.scan)}
				}
				rows := newRowLayers(base)
				rows.keyPresence = !tc.unset
				value := rows.define("_value", &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{presence(), &chplan.LitString{V: "y"}, &chplan.LitString{V: ""}}})
				layer := rows.node.(*chplan.Project)
				rows.filter(&chplan.Binary{Op: chplan.OpEq, Left: value, Right: &chplan.LitString{V: "y"}})
				if tc.stage != nil {
					rows.filter(chplan.CloneExpr(tc.stage))
				}
				if tc.whole != nil {
					rows.filter(&chplan.Binary{Op: chplan.OpEq, Left: rows.define("_whole", chplan.CloneExpr(tc.whole)), Right: &chplan.LitInt{V: 1}})
				}
				if build == "hoist" {
					rows.hoist([]string{"M"}, &chplan.OrderBy{}, &chplan.Limit{Count: 1})
				} else {
					rows.gatherAtScan([]string{"M"}, false)
				}
				if got := layer.Projections[0].Expr.(*chplan.FuncCall).Args[0]; !got.Equal(keyPresence(tc.want)) {
					t.Errorf("the value checks the key with %v, want %v", got.(*chplan.FuncCall).Fn, tc.want)
				}
				for n := rows.node; n != nil; n = inputOf(n) {
					f, ok := n.(*chplan.Filter)
					if !ok {
						continue
					}
					chplan.InspectExpr(f.Predicate, func(e chplan.Expr) bool {
						if call, ok := e.(*chplan.FuncCall); ok && call.Fn == chplan.FnMapKeysContain {
							t.Errorf("a filter checks the key with %v, want its mapContains", call.Fn)
						}
						return true
					})
				}
			})
		}
	}
}

// TestRowLayersRedefine pins that a layer takes a new value only where nothing
// on the stack reads the one it has.
func TestRowLayersRedefine(t *testing.T) {
	t.Parallel()
	column := func(name string) chplan.Expr { return &chplan.ColumnRef{Name: name} }
	lengthOf := func(e chplan.Expr) chplan.Expr { return fnCall(chplan.FnLength, e) }
	equals := func(e, value chplan.Expr) chplan.Expr { return &chplan.Binary{Op: chplan.OpEq, Left: e, Right: value} }
	lowered := lowerOf("Body")
	for name, tc := range map[string]struct {
		above func(rows *rowLayers, level chplan.Expr)
		// inPlace is whether the layer has the new value.
		inPlace bool
	}{
		"nothing reads it": {func(*rowLayers, chplan.Expr) {}, true},
		"a filter and a layer read another column": {func(rows *rowLayers, _ chplan.Expr) {
			rows.filter(equals(rows.define("length", lengthOf(column("Body"))), &chplan.LitInt{V: 1}))
		}, true},
		"a filter reads it": {func(rows *rowLayers, level chplan.Expr) {
			rows.filter(equals(level, &chplan.LitString{V: "error"}))
		}, false},
		"a layer reads it": {func(rows *rowLayers, level chplan.Expr) {
			rows.define("length", lengthOf(level))
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rows := newRowLayers(&chplan.Scan{Table: "otel_logs"})
			level := rows.define("level", lowered)
			layer := rows.layers[0]
			tc.above(rows, level)
			got := rows.redefine(level, lengthOf)
			value, result := lowered, lengthOf(level)
			if tc.inPlace {
				value, result = lengthOf(lowered), level
			}
			if !got.Equal(result) {
				t.Errorf("redefine returned %v, want %v", got, result)
			}
			if defined := layer.Projections[0].Expr; !defined.Equal(value) {
				t.Errorf("the layer defines %v, want %v", defined, value)
			}
		})
	}
	rows := newRowLayers(&chplan.Scan{Table: "otel_logs"})
	if got := rows.redefine(column("Body"), lengthOf); !got.Equal(lengthOf(column("Body"))) {
		t.Errorf("redefine of a column of the table = %v, want the new value", got)
	}
}
