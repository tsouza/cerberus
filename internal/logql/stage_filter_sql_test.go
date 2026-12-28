package logql

import (
	"slices"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

// TestLabelFilterAfterStageEmitsTheKeysOutcome pins the predicate a label
// filter emits after a stage that settles, for its key, part of what the
// filter reads: a dropped or not kept key is absent, a written key holds
// what was written, a key the stage does not touch reads the stored maps
// alone, and only what still depends on the row is left in the text.
func TestLabelFilterAfterStageEmitsTheKeysOutcome(t *testing.T) {
	t.Parallel()
	const stored = "if(has(`ResourceAttributes`.`keys`, 'env'), `ResourceAttributes`['env'], `LogAttributes`['env'])"
	for query, want := range map[string]string{
		`{job="j"} | drop env | env="prod"`:          "false",
		`{job="j"} | drop tenant | env="prod"`:       "(" + stored + " = 'prod')",
		`{job="j"} | n > 2 | env="prod"`:             "(if(mapContains(`ResourceAttributes`, 'env'), `ResourceAttributes`['env'], `LogAttributes`['env']) = 'prod')",
		`{job="j"} | keep tenant | env="prod"`:       "false",
		`{job="j"} | keep env | env="prod"`:          "(" + stored + " = 'prod')",
		`{job="j"} | keep env | env=~"a|b"`:          "(" + stored + " IN ('a', 'b'))",
		`{job="j"} | label_format env="b" | env="b"`: "true",
		// The reserved error labels of the stream are always kept.
		`{job="j"} | keep env | __error__="x"`: "(if(has(`ResourceAttributes`.`keys`, '__error__'), `ResourceAttributes`['__error__'], '') = 'x')",
		// Every template of the stage writes its own label.
		`{job="j"} | label_format x="1", env="b" | env="b"`:   "true",
		`{job="j"} | label_format env="b", x="1" | env="a"`:   "false",
		`{job="j"} | label_format tenant=region | env="prod"`: "(" + stored + " = 'prod')",
	} {
		t.Run(query, func(t *testing.T) {
			t.Parallel()
			filters := emittedFilters(t, logPlan(t, query, LowerOpts{}))
			if !slices.Contains(filters, want) {
				t.Errorf("the plan's filters are\n%s\nwant one of them to be\n%s", strings.Join(filters, "\n"), want)
			}
		})
	}
}

// keyReadSQL is what a read of key from the map `_m`, defined in defs,
// becomes, as it is emitted.
func keyReadSQL(t *testing.T, defs map[string]chplan.Expr, key string) string {
	t.Helper()
	k := &keyResolver{defs: defs, memo: map[tableRead]*keyRead{}}
	return emittedSQL(t, k.rewrite(&chplan.MapAccess{Map: &chplan.ColumnRef{Name: "_m"}, Key: lit(key)}))
}

// TestKeyReadThroughAStagesMap pins what a read of a constant key becomes
// for the map forms where it is easy to answer wrongly: a map the resolver
// cannot read keeps the read, on the map nearest the table.
func TestKeyReadThroughAStagesMap(t *testing.T) {
	t.Parallel()
	stored := &chplan.ColumnRef{Name: "R"}
	param := func(name string) chplan.Expr { return &chplan.BareIdent{Name: name} }
	filter := func(params []string, body chplan.Expr) chplan.Expr {
		return fnCall(chplan.FnMapFilter, &chplan.Lambda{Params: params, Body: body}, stored)
	}
	entry := []string{projectionKeyParam, projectionValueParam}
	keyIsEnv := func() chplan.Expr { return bin(chplan.OpEq, param(projectionKeyParam), lit("env")) }
	for _, tc := range []struct {
		name string
		defs map[string]chplan.Expr
		want string
	}{
		{
			"each entry of a literal map, the last of a key's entries winning",
			map[string]chplan.Expr{"_m": fnCall(chplan.FnMap, lit("a"), lit("1"), lit("env"), lit("2"), lit("env"), lit("3"), lit("z"), lit("4"))},
			"'3'",
		},
		{
			"a map that is a parser's map under another name",
			map[string]chplan.Expr{"_m": &chplan.ColumnRef{Name: "_p"}, "_p": fnCall(chplan.FnMapMerge, stored, fnCall(chplan.FnMap))},
			"`_p`['env']",
		},
		{
			"a filter whose first parameter is the value",
			map[string]chplan.Expr{"_m": filter([]string{projectionValueParam, projectionKeyParam}, keyIsEnv())},
			"`_m`['env']",
		},
		{
			"a filter with a condition that binds a name of its own",
			map[string]chplan.Expr{"_m": filter(entry, bin(chplan.OpAnd, keyIsEnv(), bin(chplan.OpEq, param("w"), lit("x"))))},
			"`_m`['env']",
		},
		{
			"a filter on the key",
			map[string]chplan.Expr{"_m": filter(entry, keyIsEnv())},
			"`R`['env']",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := keyReadSQL(t, tc.defs, "env"); got != tc.want {
				t.Errorf("the read is emitted as %s, want %s", got, tc.want)
			}
		})
	}
}

// TestKeyReadSizeCap pins the largest expression put in place of a key's
// read: one of [maxKeyReadSize] nodes, the presence check's included.
func TestKeyReadSizeCap(t *testing.T) {
	t.Parallel()
	const presenceNodes, columnNodes = 1, 1
	for _, tc := range []struct {
		calls int
		kept  bool
	}{
		{maxKeyReadSize - presenceNodes - columnNodes, false},
		{maxKeyReadSize - presenceNodes - columnNodes + 1, true},
	} {
		value := chplan.Expr(&chplan.ColumnRef{Name: "Body"})
		for range tc.calls {
			value = fnCall(chplan.FnLower, value)
		}
		got := keyReadSQL(t, map[string]chplan.Expr{"_m": fnCall(chplan.FnMap, lit("env"), value)}, "env")
		if kept := got == "`_m`['env']"; kept != tc.kept {
			t.Errorf("a value of %d calls: the read kept is %v, want %v", tc.calls, kept, tc.kept)
		}
	}
}

// TestCallOverALayerAndAConstantIsNoKeyRead pins that a call of two
// arguments over a value of the stack and a constant, such as a prefix
// test, is not taken for a check of a key's presence.
func TestCallOverALayerAndAConstantIsNoKeyRead(t *testing.T) {
	t.Parallel()
	k := &keyResolver{defs: map[string]chplan.Expr{"_line": &chplan.ColumnRef{Name: "Body"}}, memo: map[tableRead]*keyRead{}}
	got := emittedSQL(t, k.rewrite(fnCall(chplan.FnStartsWith, &chplan.ColumnRef{Name: "_line"}, lit("GET"))))
	if want := "startsWith(`_line`, 'GET')"; got != want {
		t.Errorf("the call is emitted as %s, want %s", got, want)
	}
}

// TestKeyReadInAListTest pins that a read in either side of an IN list is
// replaced, whether or not the other side changes.
func TestKeyReadInAListTest(t *testing.T) {
	t.Parallel()
	k := &keyResolver{defs: map[string]chplan.Expr{"_m": &chplan.ColumnRef{Name: "R"}}, memo: map[tableRead]*keyRead{}}
	read := &chplan.MapAccess{Map: &chplan.ColumnRef{Name: "_m"}, Key: lit("env")}
	body := &chplan.ColumnRef{Name: "Body"}
	for want, in := range map[string]*chplan.InList{
		"(`R`['env'] IN ('a'))":            {Left: read, List: []chplan.Expr{lit("a")}},
		"(`Body` IN (`R`['env']))":         {Left: body, List: []chplan.Expr{read}},
		"(`R`['env'] NOT IN (`R`['env']))": {Left: read, List: []chplan.Expr{read}, Negated: true},
	} {
		if got := emittedSQL(t, k.rewrite(in)); got != want {
			t.Errorf("the list test is emitted as %s, want %s", got, want)
		}
	}
}

// TestLiftKeysLeavesAPresenceCheckOfTheWholeMap pins that
// [rowLayers.liftKeys] defines a presence check in the scan's scope only
// when it reads the map's keys subcolumn: mapContains stays where a skip
// index over the keys matches it.
func TestLiftKeysLeavesAPresenceCheckOfTheWholeMap(t *testing.T) {
	t.Parallel()
	r := &rowLayers{}
	m := &chplan.ColumnRef{Name: "A"}
	consumer := []chplan.Projection{
		{Expr: fnCall(chplan.FnMapContainsKey, m, lit("k"))},
		{Expr: fnCall(chplan.FnMapKeysContain, m, lit("k"))},
	}
	lifted := r.liftKeys(stageMaps{maps: []string{"A"}}, nil, consumer)
	if len(lifted) != 1 || emittedSQL(t, lifted[0].Projections[0].Expr) != "has(`A`.`keys`, 'k')" {
		t.Errorf("lifted %d values, want the keys subcolumn's check alone", len(lifted))
	}
	if got, want := emittedSQL(t, consumer[0].Expr), "mapContains(`A`, 'k')"; got != want {
		t.Errorf("the consumer reads %s, want %s", got, want)
	}
}

// TestLineFilterReadsTheLineItsPlaceLeaves pins which line a line filter
// matches after each kind of stage, in the reference's order of stages: it
// moves ahead of a `| decolorize` or a parser, and so matches the stored
// line, but never ahead of a `| line_format` or an `| unpack`, whose line
// it matches; and only a match on the stored line asks for the text index
// the body has.
func TestLineFilterReadsTheLineItsPlaceLeaves(t *testing.T) {
	t.Parallel()
	const stored, rewritten = "`Body`", "`_logql_line_0`"
	for query, line := range map[string]string{
		`{job="j"} |= "connection reset by"`:                                  stored,
		`{job="j"} | logfmt |= "connection reset by"`:                         stored,
		`{job="j"} | decolorize | logfmt |= "connection reset by"`:            stored,
		`{job="j"} | decolorize | json |= "connection reset by"`:              stored,
		`{job="j"} | decolorize | regexp "(?P<a>.)" |= "connection reset by"`: stored,
		`{job="j"} | unpack |= "connection reset by"`:                         rewritten,
		`{job="j"} | line_format "{{.app}}" |= "connection reset by"`:         rewritten,
	} {
		t.Run(query, func(t *testing.T) {
			t.Parallel()
			filters := emittedFilters(t, logPlan(t, query, LowerOpts{TextIndexLineFilter: true}))
			at := slices.IndexFunc(filters, func(f string) bool { return strings.Contains(f, "position("+line+", 'connection reset by')") })
			if at < 0 {
				t.Fatalf("no filter matches %s: %s", line, strings.Join(filters, "\n"))
			}
			if got, want := strings.Contains(filters[at], "lower("+line+") LIKE "), line == stored; got != want {
				t.Errorf("the filter %s asks for the text index: %v, want %v", filters[at], got, want)
			}
		})
	}
}

// TestLabelFiltersAfterPatternReadTheCaptures pins that every label filter
// that follows a `| pattern` with no stage between reads the capture's own
// column, not only the first: a filter that marks no row leaves the labels
// as the pattern stage defined them.
func TestLabelFiltersAfterPatternReadTheCaptures(t *testing.T) {
	t.Parallel()
	filters := emittedFilters(t, logPlan(t, `{job="j"} | pattern "<ip> <_> <method>" | ip="a" | method="b"`, LowerOpts{}))
	for _, capture := range []string{"`_logql_labels_0_cap0`", "`_logql_labels_0_cap2`"} {
		if !slices.ContainsFunc(filters, func(f string) bool { return strings.Contains(f, capture) }) {
			t.Errorf("no filter reads %s: %s", capture, strings.Join(filters, "\n"))
		}
	}
	for _, f := range filters {
		if strings.Contains(f, "`_logql_labels_0`") {
			t.Errorf("a filter reads the stage's whole labels map: %s", f)
		}
	}
}

// TestPatternCaptureColumns pins the column of each named capture: the text
// up to the literal after it, or the rest of the line for the one that ends
// the pattern. The unnamed capture defines none.
func TestPatternCaptureColumns(t *testing.T) {
	t.Parallel()
	const (
		start0 = "if(((`Body` != '') AND startsWith(`Body`, 'x')), toNullable(toUInt64(2)), NULL)"
		at0    = "nullIf(position(`Body`, ' ', " + start0 + "), 0)"
		start1 = "(" + at0 + " + 1)"
		start2 = "(nullIf(position(`Body`, '--', " + start1 + "), 0) + 2)"
	)
	plan := logPlan(t, `{job="j"} | pattern "x<ip> <_>--<method>"`, LowerOpts{})
	for alias, want := range map[string]string{
		"_logql_labels_0_cap0": "substring(`Body`, " + start0 + ", ifNull((" + at0 + " - " + start0 + "), length(`Body`)))",
		"_logql_labels_0_cap1": "",
		"_logql_labels_0_cap2": "substring(`Body`, " + start2 + ")",
	} {
		if got := emittedColumn(t, plan, alias); got != want {
			t.Errorf("%s is\n%s\nwant\n%s", alias, got, want)
		}
	}
}
