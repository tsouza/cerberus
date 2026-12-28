package logql

import (
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

// conditionPaths is the number of nodes ClickHouse visits in the largest
// filter condition of plan once it has merged the projections below the
// filter into it: a read of a projected value counts what the value does, on
// every path to it, and a lambda counts the columns its body reads, once
// each, and none of its body.
func conditionPaths(t *testing.T, plan chplan.Node) int {
	t.Helper()
	largest := 0
	chplan.Walk(plan, func(n chplan.Node) bool {
		if f, ok := n.(*chplan.Filter); ok {
			largest = max(largest, exprPaths(f.Predicate, f.Input))
		}
		return true
	})
	if largest == 0 {
		t.Fatal("the plan has no filter")
	}
	return largest
}

// exprPaths is [conditionPaths] of e over input's columns.
func exprPaths(e chplan.Expr, input chplan.Node) int {
	switch v := e.(type) {
	case *chplan.ColumnRef:
		for ; input != nil; input = inputOf(input) {
			p, ok := input.(*chplan.Project)
			if !ok {
				continue
			}
			for _, column := range p.Projections {
				if ref, passes := column.Expr.(*chplan.ColumnRef); column.Alias == v.Name && (!passes || ref.Name != v.Name) {
					return exprPaths(column.Expr, p.Input)
				}
			}
		}
		return 1
	case *chplan.Lambda:
		read := map[string]bool{}
		addColumnsRead(read, v.Body)
		paths := 1
		for name := range read {
			paths += exprPaths(&chplan.ColumnRef{Name: name}, input)
		}
		return paths
	}
	paths, root := 1, true
	chplan.InspectExpr(e, func(sub chplan.Expr) bool {
		if root {
			root = false
			return true
		}
		paths += exprPaths(sub, input)
		return false
	})
	return paths
}

// conditionPathsPerStage bounds what one more stage may add to
// [conditionPaths] of a query of [TestFilterConditionGrowsLinearlyWithStages].
const conditionPathsPerStage = 400

// TestFilterConditionGrowsLinearlyWithStages pins that the condition a label
// filter hands ClickHouse grows by a bounded amount with each stage ahead of
// it, whatever the stages are and in log and metric queries alike. Each
// stage that reads the labels before it several times otherwise multiplies
// the condition: three renames between parsers took ClickHouse seconds to
// plan.
func TestFilterConditionGrowsLinearlyWithStages(t *testing.T) {
	t.Parallel()
	const longest = 6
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
				paths := func(stages int) int {
					return conditionPaths(t, logPlan(t, wrap[0]+strings.Repeat(stage, stages)+wrap[1], LowerOpts{LogLineLimit: 100}))
				}
				before := paths(1)
				for stages := 2; stages <= longest; stages++ {
					now := paths(stages)
					if now-before > conditionPathsPerStage {
						t.Errorf("%d stages: the condition has %d paths, %d more than with one stage less; want at most %d more", stages, now, now-before, conditionPathsPerStage)
					}
					before = now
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
	`{job="j"} | label_format a=num | a > 1 | label_format b=a, a=env | b > 10 | a="prod"`,
	`{job="j"} | logfmt | label_format a=num | logfmt | a != 7 | label_format b=env | b="prod"`,
	`{job="j"} | logfmt | label_format a=num | logfmt | a > 10 | __error__=""`,
	`{job="j"} | logfmt | label_format a=env | logfmt | a > 10 | __error__!=""`,
	`{job="j"} | label_format a=lvl, num=env | a > 10 | label_format b=a | num > 1 | b="error"`,
	`{job="j"} | drop num="70" | label_format a=num | a >= 7 | drop a="7" | label_format b=a | b != 7`,
	`{job="j"} | logfmt | label_format a=num, env=tenant | logfmt | a > 10 | env="t2"`,
}

// TestNestedStageQueriesNest pins that each of [nestedStageQueries] takes the
// path its comparison with the reference is there for.
func TestNestedStageQueriesNest(t *testing.T) {
	t.Parallel()
	for _, query := range nestedStageQueries {
		nested := false
		chplan.Walk(logPlan(t, query, LowerOpts{LogLineLimit: 100}), func(n chplan.Node) bool {
			if p, ok := n.(*chplan.Project); ok {
				for _, column := range p.Projections {
					nested = nested || strings.HasPrefix(column.Alias, stageBlockAliasPrefix)
				}
			}
			return true
		})
		if !nested {
			t.Errorf("%s: no stage nests", query)
		}
	}
}

// TestStageBlockOpensOnlyWhatItsReaderReads pins that a value above a block
// binds the block's column only for the names it reads.
func TestStageBlockOpensOnlyWhatItsReaderReads(t *testing.T) {
	t.Parallel()
	one, two := &stageBlock{alias: "b", names: []string{"x"}}, &stageBlock{alias: "b", names: []string{"x", "y"}}
	x, y := &chplan.BareIdent{Name: "x"}, &chplan.BareIdent{Name: "y"}
	for _, tc := range []struct {
		block *stageBlock
		body  chplan.Expr
		want  string
	}{
		{one, &chplan.ColumnRef{Name: "Body"}, "`Body`"},
		{two, &chplan.ColumnRef{Name: "Body"}, "`Body`"},
		{one, fnCall(chplan.FnLower, x), "arrayMap(x -> lower(x), array(`x`))[1]"},
		{two, fnCall(chplan.FnLower, y), "arrayMap(b -> arrayMap(y -> lower(y), array(tupleElement(b, 2)))[1], array(`b`))[1]"},
		{two, y, "arrayMap(b -> tupleElement(b, 2), array(`b`))[1]"},
	} {
		if got := emittedSQL(t, tc.block.open(tc.body)); got != tc.want {
			t.Errorf("open(%s) over %v = %s, want %s", emittedSQL(t, tc.body), tc.block.names, got, tc.want)
		}
	}
}
