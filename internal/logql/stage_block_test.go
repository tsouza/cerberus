package logql

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/qlcommon"
	"github.com/tsouza/cerberus/internal/schema"
)

// maxPaths is what [pathCounter.of] answers for any larger count.
const maxPaths = 1 << 30

// conditionPaths is the number of nodes ClickHouse visits in the largest
// filter condition of plan once it has merged the projections below the
// filter into it: a read of a projected value counts what the value does, on
// every path to it, and a lambda counts the columns its body reads, once
// each, and none of its body. It is at most [maxPaths].
func conditionPaths(t *testing.T, plan chplan.Node) int {
	t.Helper()
	largest := 0
	counter := pathCounter{}
	chplan.Walk(plan, func(n chplan.Node) bool {
		if f, ok := n.(*chplan.Filter); ok {
			largest = max(largest, counter.of(f.Predicate, f.Input))
		}
		return true
	})
	if largest == 0 {
		t.Fatal("the plan has no filter")
	}
	return largest
}

// columnOf is a column of a node's rows.
type columnOf struct {
	input chplan.Node
	name  string
}

// pathCounter holds the paths of the columns counted so far.
type pathCounter map[columnOf]int

// column is [conditionPaths] of a read of c.
func (p pathCounter) column(c columnOf) int {
	if paths, done := p[c]; done {
		return paths
	}
	paths := 1
	for input := c.input; input != nil; input = inputOf(input) {
		project, ok := input.(*chplan.Project)
		if !ok {
			continue
		}
		i := slices.IndexFunc(project.Projections, func(column chplan.Projection) bool {
			ref, passes := column.Expr.(*chplan.ColumnRef)
			return column.Alias == c.name && (!passes || ref.Name != c.name)
		})
		if i >= 0 {
			paths = p.of(project.Projections[i].Expr, project.Input)
			break
		}
	}
	p[c] = paths
	return paths
}

// of is [conditionPaths] of e over input's columns.
func (p pathCounter) of(e chplan.Expr, input chplan.Node) int {
	paths := 0
	chplan.InspectExpr(e, func(sub chplan.Expr) bool {
		switch v := sub.(type) {
		case *chplan.ColumnRef:
			paths = min(paths+p.column(columnOf{input, v.Name}), maxPaths)
			return false
		case *chplan.Lambda:
			paths++
			read := map[string]bool{}
			addColumnsRead(read, v.Body)
			for name := range read {
				paths = min(paths+p.column(columnOf{input, name}), maxPaths)
			}
			return false
		}
		paths++
		return true
	})
	return paths
}

// conditionPathsPerStage bounds what each stage may add to [conditionPaths]
// of a query past [maxConditionExpansion].
const conditionPathsPerStage = 400

// TestFilterConditionGrowsLinearlyWithStages pins that the condition a label
// filter hands ClickHouse stays within [maxConditionExpansion] and a bounded
// amount for each stage ahead of it, whatever the stages are and in log and
// metric queries alike. Each stage that reads the labels before it several
// times otherwise multiplies the condition: three renames between parsers
// took ClickHouse seconds to plan.
func TestFilterConditionGrowsLinearlyWithStages(t *testing.T) {
	t.Parallel()
	const longest = 9
	for name, stage := range map[string]string{
		"rename":                   ` | label_format m1=a`,
		"rename then logfmt":       ` | label_format m1=a | logfmt`,
		"rename then json":         ` | label_format m1=a | json`,
		"rename then pattern":      ` | label_format m1=a | pattern "<x> <y>"`,
		"rename then regexp":       ` | label_format m1=a | regexp "(?P<x>a+)"`,
		"rename then unpack":       ` | label_format m1=a | unpack`,
		"three renames":            ` | label_format m1=a, m2=b, m3=c`,
		"rename of the filtered":   ` | label_format n=a, a=n`,
		"template":                 ` | label_format m1="{{.a}}-{{.b}}" | logfmt`,
		"template that can fail":   ` | label_format m1="{{ substr 1 .n .a }}" | logfmt`,
		"rename and template":      ` | label_format m1=a, m2="{{.m1}}{{.b}}"`,
		"line_format":              ` | line_format "{{.msg}} {{.a}}" | logfmt`,
		"drop with a matcher":      ` | drop a="1", b`,
		"keep with a matcher":      ` | keep n, a="1"`,
		"decolorize":               ` | label_format m1=a | decolorize | logfmt`,
		"filter after each rename": ` | label_format m1=a | m1!="1" | logfmt`,
		"filter after each stage":  ` | label_format m1=a | m1!="1" | logfmt | n!="2"`,
		"numeric filter":           ` | label_format m1=a | m1>1 | logfmt`,
		"duration filter":          ` | label_format m1=a | m1>1s | logfmt`,
		"line filter":              ` | label_format m1=a |= "x" | logfmt`,
		"rename of the level":      ` | label_format lvl=detected_level | logfmt`,
	} {
		for kind, wrap := range map[string][2]string{
			"log query":    {`{job="lf"} | logfmt`, ` | n!="3"`},
			"metric query": {`sum by (n) (count_over_time({job="lf"} | logfmt`, ` | n!="3" [5m]))`},
			"unwrap":       {`sum by (n) (sum_over_time({job="lf"} | logfmt`, ` | n!="3" | unwrap b | __error__="" [5m]))`},
		} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				t.Parallel()
				for stages := 1; stages <= longest; stages++ {
					paths := conditionPaths(t, logPlan(t, wrap[0]+strings.Repeat(stage, stages)+wrap[1], LowerOpts{LogLineLimit: 100}))
					if limit := maxConditionExpansion + conditionPathsPerStage*stages; paths > limit {
						t.Errorf("%d stages: the condition has %d paths, want at most %d", stages, paths, limit)
					}
				}
			})
		}
	}
}

// nestedStageQueries filter behind stages [rowLayers.nestStages] nests: with
// a filter between two runs of stages, with one run, and with a value
// only a later run reads.
var nestedStageQueries = []string{
	`{job="j"} | logfmt | label_format a=num, b=env | logfmt | a > 10 | label_format c=a | logfmt | c < 100`,
	`{job="j"} | label_format a=num | a > 1 | label_format b=a, a=env | b > 10 | a="prod" | __error__=""`,
	`{job="j"} | logfmt | label_format a=num | logfmt | a != 7 | label_format b=env | b="prod"`,
	`{job="j"} | logfmt | label_format a=num, b=env | logfmt | a > 10 | a < 70 | __error__=""`,
	`{job="j"} | logfmt | label_format a=env, b=num | logfmt | a > 10 | b > 10 | __error__!=""`,
	`{job="j"} | label_format a=lvl, num=env | a > 10 | label_format b=a | num > 1 | b="error"`,
	`{job="j"} | drop num="70" | label_format a=num | a >= 7 | drop a="7" | label_format b=a | b != 7`,
	`{job="j"} | logfmt | label_format a=num, env=tenant | logfmt | a > 10 | env="t2" | __error__=""`,
}

// nestsStages reports whether a filter of plan reads a condition
// [rowLayers.nestStages] computed.
func nestsStages(plan chplan.Node) bool {
	nested := false
	chplan.Walk(plan, func(n chplan.Node) bool {
		if p, ok := n.(*chplan.Project); ok {
			for _, column := range p.Projections {
				nested = nested || strings.HasPrefix(column.Alias, stageConditionAliasPrefix)
			}
		}
		return !nested
	})
	return nested
}

// longChainPathsPerStage bounds [conditionPaths] of a chain of
// [TestLongChainsStayLinear], for each of its stages.
const longChainPathsPerStage = 100

// TestLongChainsStayLinear pins that a filter behind dozens of stages stays
// linear in them. The expanded size of these chains passes an int64 at a few
// dozen stages, and a size that wrapped to a small one left the layers
// ClickHouse cannot plan.
func TestLongChainsStayLinear(t *testing.T) {
	t.Parallel()
	const shortest, longest = 20, 64
	oneStage := func(stages int) string {
		renames := make([]string, stages)
		for i := range renames {
			renames[i] = fmt.Sprintf("m%d=a%d", i, i)
		}
		return " | label_format " + strings.Join(renames, ", ")
	}
	each := func(stage string) func(int) string {
		return func(stages int) string {
			var chain strings.Builder
			for i := range stages {
				chain.WriteString(strings.ReplaceAll(stage, "#", strconv.Itoa(i)))
			}
			return chain.String()
		}
	}
	for name, chain := range map[string]func(stages int) string{
		"parser and rename":    each(` | logfmt | label_format m#=a#`),
		"rename":               each(` | label_format m#=a#`),
		"conditional drop":     each(` | drop a#="1"`),
		"template":             each(` | label_format m#="{{.a#}}-{{.b}}"`),
		"renames in one stage": oneStage,
	} {
		for kind, wrap := range map[string][2]string{
			"log query":    {`{job="lf"} | logfmt`, ` | n!="3"`},
			"metric query": {`sum by (n) (count_over_time({job="lf"} | logfmt`, ` | n!="3" [5m]))`},
		} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				t.Parallel()
				for stages := shortest; stages <= longest; stages++ {
					paths := conditionPaths(t, logPlan(t, wrap[0]+chain(stages)+wrap[1], LowerOpts{LogLineLimit: 100}))
					if limit := longChainPathsPerStage * stages; paths > limit {
						t.Errorf("%d stages: the condition has %d paths, want at most %d", stages, paths, limit)
					}
				}
			})
		}
	}
}

// lambdaDepth is how many lambdas of e the innermost one sits in, itself
// included.
func lambdaDepth(e chplan.Expr) int {
	deepest := 0
	root := true
	chplan.InspectExpr(e, func(sub chplan.Expr) bool {
		if root {
			root = false
			return true
		}
		deepest = max(deepest, lambdaDepth(sub))
		return false
	})
	if _, ok := e.(*chplan.Lambda); ok {
		deepest++
	}
	return deepest
}

// deepestLambdas bounds how deep the lambdas of a statement may nest. Each
// one of a stage block takes several levels of the 1000 ClickHouse parses.
const deepestLambdas = 40

// TestLongChainsStayShallow pins that the lambdas of a chain of stages nest
// no deeper than one run's: ClickHouse refuses to parse a statement nested
// 1000 levels deep, which 34 parsers each followed by a rename reached.
func TestLongChainsStayShallow(t *testing.T) {
	t.Parallel()
	const pairs = 90
	query := `sum by (n) (count_over_time({job="lf"}` + strings.Repeat(` | logfmt | label_format m1=a`, pairs) + ` | n!="3" [5m]))`
	deepest := 0
	chplan.Walk(logPlan(t, query, LowerOpts{}), func(n chplan.Node) bool {
		if p, ok := n.(*chplan.Project); ok {
			for _, column := range p.Projections {
				deepest = max(deepest, lambdaDepth(column.Expr))
			}
		}
		return true
	})
	if deepest > deepestLambdas {
		t.Errorf("%d lambdas nest, want at most %d", deepest, deepestLambdas)
	}
}

// TestNestedStageQueriesNest pins that each of [nestedStageQueries] takes the
// path its comparison with the reference is there for.
func TestNestedStageQueriesNest(t *testing.T) {
	t.Parallel()
	for _, query := range nestedStageQueries {
		if !nestsStages(logPlan(t, query, LowerOpts{LogLineLimit: 100})) {
			t.Errorf("%s: no stage nests", query)
		}
	}
}

// TestShortChainsKeepTheirLayers pins that a filter on a parsed label or on a
// value one conversion fails for reads the layers themselves: on these the
// nested form took up to 43% more CPU and twice the memory.
func TestShortChainsKeepTheirLayers(t *testing.T) {
	t.Parallel()
	for _, query := range []string{
		`{job="lf"} | logfmt | n > 1`,
		`{job="lf"} | logfmt | label_format m1=a | n != 3`,
		`sum_over_time({job="lf"} | logfmt | unwrap spans | status >= 500 [5m])`,
		`sum_over_time({job="lf"} | logfmt | unwrap duration(d) | __error__="" [5m])`,
		`sum by (n) (count_over_time({job="lf"} | logfmt | line_format "{{.msg}}" | logfmt | label_format m="{{.n}}x" | m!="3x" [5m]))`,
	} {
		if nestsStages(logPlan(t, query, LowerOpts{LogLineLimit: 100})) {
			t.Errorf("%s: the stages nest", query)
		}
	}
}

// TestBlockComputesAValueOnceForALambda pins that a value the block's only
// reader of reads inside a lambda is bound outside it: written in the
// lambda's body it would be computed for each element.
func TestBlockComputesAValueOnceForALambda(t *testing.T) {
	t.Parallel()
	layer := func(alias string, value chplan.Expr) *chplan.Project {
		return &chplan.Project{Projections: []chplan.Projection{{Expr: value, Alias: alias}}}
	}
	call := func(fn chplan.Fn, args ...chplan.Expr) chplan.Expr { return &chplan.FuncCall{Fn: fn, Args: args} }
	parsed := call(chplan.FnLower, &chplan.ColumnRef{Name: "Body"})
	run := &stageRun{
		nested: []*chplan.Project{
			layer("parsed", parsed),
			layer("kept", call(chplan.FnArrayFilter,
				&chplan.Lambda{Params: []string{"k"}, Body: &chplan.Binary{Op: chplan.OpNe, Left: &chplan.BareIdent{Name: "k"}, Right: &chplan.ColumnRef{Name: "parsed"}}},
				&chplan.ColumnRef{Name: "Keys"})),
		},
		read: map[string]bool{"kept": true},
	}
	inLambda := false
	chplan.InspectExpr(run.block("block", nil, nil, nil).value, func(e chplan.Expr) bool {
		if l, ok := e.(*chplan.Lambda); ok {
			chplan.InspectExpr(l.Body, func(sub chplan.Expr) bool {
				inLambda = inLambda || sub.Equal(parsed)
				return true
			})
		}
		return true
	})
	if inLambda {
		t.Error("the value is computed inside the lambda that reads it")
	}
}

// TestBlockBindsTableMapsWithPlainKeys pins that a block reads a map column
// of the table whole only to cast it to plain String keys, outside its
// lambdas: ClickHouse would copy the column's LowCardinality keys once per
// element at each level of nesting. On ClickHouse 26.3 the first query
// took 17.2 s of CPU over a million lines so, and 9.8 s with the maps bound.
func TestBlockBindsTableMapsWithPlainKeys(t *testing.T) {
	t.Parallel()
	tableMaps := stageMaps{maps: logMapColumns(schema.DefaultOTelLogs())}
	for _, query := range nestedStageQueries {
		blocks := 0
		chplan.Walk(logPlan(t, query, LowerOpts{LogLineLimit: 100}), func(n chplan.Node) bool {
			p, ok := n.(*chplan.Project)
			if !ok {
				return true
			}
			for _, projection := range p.Projections {
				if !strings.HasPrefix(projection.Alias, stageBlockAliasPrefix) && !strings.HasPrefix(projection.Alias, stageConditionAliasPrefix) {
					continue
				}
				blocks++
				chplan.InspectExpr(projection.Expr, func(e chplan.Expr) bool {
					switch v := e.(type) {
					case *chplan.Lambda:
						if tableMaps.readsWhole(v.Body) {
							t.Errorf("%s: a lambda of %s reads a map column whole", query, projection.Alias)
						}
						return false
					case *chplan.FuncCall:
						return !slices.ContainsFunc(tableMaps.maps, func(m string) bool {
							return v.Equal(castToLabelMap(&chplan.ColumnRef{Name: m}))
						})
					case *chplan.ColumnRef:
						if slices.Contains(tableMaps.maps, v.Name) {
							t.Errorf("%s: %s binds %s with its LowCardinality keys", query, projection.Alias, v.Name)
						}
					}
					return true
				})
			}
			return true
		})
		if blocks == 0 {
			t.Errorf("%s: no block", query)
		}
	}
}

// TestBlockBindsEachTableMap pins that a block binds each map column its
// stages read whole to a parameter of its own.
func TestBlockBindsEachTableMap(t *testing.T) {
	t.Parallel()
	tuple := func(first, second, third chplan.Expr) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{first, second, third}}
	}
	column := func(name string) chplan.Expr { return &chplan.ColumnRef{Name: name} }
	param := func(name string) chplan.Expr { return &chplan.BareIdent{Name: name} }
	run := &stageRun{
		nested: []*chplan.Project{{Projections: []chplan.Projection{{Expr: tuple(column("C"), column("A"), column("B")), Alias: "labels"}}}},
		read:   map[string]bool{"labels": true},
	}
	want := qlcommon.LetAll(
		[]string{stageMapPrefix + "0", stageMapPrefix + "1", stageMapPrefix + "2"},
		[]chplan.Expr{castToLabelMap(column("A")), castToLabelMap(column("B")), castToLabelMap(column("C"))},
		tuple(param(stageMapPrefix+"2"), param(stageMapPrefix+"0"), param(stageMapPrefix+"1")),
	)
	if got := run.block("block", nil, nil, []string{"A", "B", "C"}).value; !got.Equal(want) {
		t.Errorf("the block's value is %#v, want %#v", got, want)
	}
}

// TestConditionSplitLeavesWhatReadsNoStageInTheFilter pins which parts of a
// filter's condition a block computes: one flag for every read of its values,
// without the operands beside them that a column outside the block settles,
// which stay ahead.
func TestConditionSplitLeavesWhatReadsNoStageInTheFilter(t *testing.T) {
	t.Parallel()
	level := func(v string) chplan.Expr {
		return &chplan.Binary{Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: detectedLevelAlias}, Right: &chplan.LitString{V: v}}
	}
	stage := func(v string) chplan.Expr {
		return &chplan.Binary{Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: "stage"}, Right: &chplan.LitString{V: v}}
	}
	or := func(l, r chplan.Expr) chplan.Expr { return &chplan.Binary{Op: chplan.OpOr, Left: l, Right: r} }
	and := func(l, r chplan.Expr) chplan.Expr { return &chplan.Binary{Op: chplan.OpAnd, Left: l, Right: r} }
	flag := &chplan.ColumnRef{Name: "kept"}
	yes := &chplan.LitBool{V: true}

	for _, tc := range []struct {
		name            string
		condition, want chplan.Expr
		computed        chplan.Expr
	}{
		{"stage alone", stage("a"), flag, stage("a")},
		{"no stage", level("info"), level("info"), nil},
		{"two stage conjuncts", and(stage("a"), stage("b")), flag, and(stage("a"), stage("b"))},
		{"and", and(stage("a"), level("info")), and(level("info"), flag), stage("a")},
		{"or", or(stage("a"), level("info")), or(level("info"), flag), stage("a")},
		{"or of three", or(or(stage("a"), level("info")), stage("b")), or(level("info"), flag), or(stage("a"), stage("b"))},
		{"or in an and", and(level("info"), or(stage("a"), level("warn"))), and(level("info"), or(level("warn"), flag)), stage("a")},
		{
			"or of ands", or(and(level("info"), stage("a")), and(level("warn"), stage("b"))),
			flag, or(and(level("info"), stage("a")), and(level("warn"), stage("b"))),
		},
		{
			"level ahead of an and of ors", and(level("info"), and(or(level("warn"), stage("a")), or(level("error"), stage("b")))),
			and(level("info"), flag), and(or(level("warn"), stage("a")), or(level("error"), stage("b"))),
		},
		{"not", notExpr(or(level("info"), stage("a"))), notExpr(or(level("info"), flag)), stage("a")},
		{"if on a level", fnCall(chplan.FnIf, level("info"), yes, stage("a")), fnCall(chplan.FnIf, level("info"), yes, flag), stage("a")},
		{"if on a stage", fnCall(chplan.FnIf, stage("a"), level("info"), yes), flag, fnCall(chplan.FnIf, stage("a"), level("info"), yes)},
		{"if with two stages", fnCall(chplan.FnIf, level("info"), stage("a"), stage("b")), flag, fnCall(chplan.FnIf, level("info"), stage("a"), stage("b"))},
		{"a constant settles nothing", or(yes, stage("a")), flag, or(yes, stage("a"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			split := conditionSplit{values: map[string]bool{"stage": true}, alias: "kept"}
			if got := split.condition(tc.condition); !got.Equal(tc.want) {
				t.Errorf("the filter keeps %#v, want %#v", got, tc.want)
			}
			switch {
			case tc.computed == nil:
				if split.flag != nil {
					t.Errorf("the block computes %#v, want nothing", split.flag.Projections[0].Expr)
				}
			case split.flag == nil:
				t.Errorf("the block computes nothing, want %#v", tc.computed)
			case !split.flag.Projections[0].Expr.Equal(tc.computed):
				t.Errorf("the block computes %#v, want %#v", split.flag.Projections[0].Expr, tc.computed)
			}
		})
	}
}

// TestLevelSettlesARowAheadOfTheBlock pins that a filter over a block tests
// the detected_level itself: ClickHouse then computes the block only for the
// rows the level leaves undecided.
func TestLevelSettlesARowAheadOfTheBlock(t *testing.T) {
	t.Parallel()
	const stages = `{job="lf"} | logfmt | label_format m1=a, m2=b, m3=y`
	for _, filter := range []string{
		`detected_level!="error" or m1>3 or m2>3 or m3>4`,
		`m1>3 or m2>3 or m3>4 or detected_level!="error"`,
		`detected_level="error" and (m1>3 or m2>3 or m3>4)`,
	} {
		tested := false
		chplan.Walk(logPlan(t, `sum by (n) (count_over_time(`+stages+` | `+filter+` [5m]))`, LowerOpts{}), func(n chplan.Node) bool {
			switch v := n.(type) {
			case *chplan.Filter:
				read := map[string]bool{}
				addColumnsRead(read, v.Predicate)
				tested = tested || read[detectedLevelAlias] && read[stageConditionAliasPrefix+"0"]
			case *chplan.Project:
				for _, projection := range v.Projections {
					if strings.HasPrefix(projection.Alias, stageBlockAliasPrefix) && chplan.ReadsAnyColumn(projection.Expr, map[string]bool{detectedLevelAlias: true}) {
						t.Errorf("%s: the block tests the detected_level", filter)
					}
				}
			}
			return true
		})
		if !tested {
			t.Errorf("%s: no filter tests the detected_level ahead of the block's flag", filter)
		}
	}
}

// TestBlockReadsTheFirstParsersLabels pins that a block over one parser reads
// the labels from the scan's scope: the parser reads no stage, only the list of
// the stream's keys beside it, and inside the block its labels would be held
// for every row at once.
func TestBlockReadsTheFirstParsersLabels(t *testing.T) {
	t.Parallel()
	plan := logPlan(t, `sum by (n) (count_over_time({job="lf"} | logfmt | d > 7ms or d < 1ms [5m]))`, LowerOpts{})
	blocks := 0
	chplan.Walk(plan, func(n chplan.Node) bool {
		p, ok := n.(*chplan.Project)
		if !ok {
			return true
		}
		for _, projection := range p.Projections {
			if !strings.HasPrefix(projection.Alias, stageBlockAliasPrefix) {
				continue
			}
			blocks++
			if chplan.ReadsAnyColumn(projection.Expr, map[string]bool{schema.DefaultOTelLogs().BodyColumn: true}) {
				t.Errorf("%s parses the line", projection.Alias)
			}
		}
		return true
	})
	if blocks != 1 {
		t.Errorf("%d blocks, want 1", blocks)
	}
}
