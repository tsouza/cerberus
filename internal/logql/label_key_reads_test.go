package logql

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// labelKeyReadQueries are log queries whose label filter reads one label of a
// map a `| drop`, `| keep` or `| label_format` before it defines.
var labelKeyReadQueries = []string{
	`{job="j"} | drop env | env="prod"`,
	`{job="j"} | drop env | env=""`,
	`{job="j"} | drop env="prod" | env="prod"`,
	`{job="j"} | drop env="prod" | env!="prod"`,
	`{job="j"} | drop env=~"m-.*" | env=~".+"`,
	`{job="j"} | drop tenant | env="prod"`,
	`{job="j"} | keep env | env="prod"`,
	`{job="j"} | keep env | tenant="t1"`,
	`{job="j"} | keep env="prod" | env!=""`,
	`{job="j"} | keep env="prod" | env="s-env"`,
	`{job="j"} | keep num | num > 10`,
	`{job="j"} | label_format dst="{{.env}}" | dst="prod"`,
	`{job="j"} | label_format dst="{{.env}}" | dst!=""`,
	`{job="j"} | label_format dst="x-{{.tenant}}" | dst=~"x-t.*"`,
	`{job="j"} | label_format dst="{{.num}}" | dst >= 7`,
	`{job="j"} | label_format dst=env | dst="prod"`,
	`{job="j"} | label_format dst=env | dst="m-dst"`,
	`{job="j"} | label_format dst=env | env=""`,
	`{job="j"} | label_format env=env | env="prod"`,
	`{job="j"} | label_format dst=env | drop dst="prod" | dst=""`,
	`{job="j"} | label_format a="{{.env}}" | label_format b="{{.a}}" | b="prod"`,
	`{job="j"} | label_format dst="{{.env}}" | keep dst | dst="prod" or env="prod"`,
}

// TestLabelFilterAfterStageReadsKeys pins that no filter of a log query
// reads a map a `| drop`, `| keep` or `| label_format` defines: each reads
// the filtered label's own keys of the table's maps, so the scan reads
// neither map whole for the filter.
func TestLabelFilterAfterStageReadsKeys(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelLogs()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, q := range labelKeyReadQueries {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			expr, err := syntax.ParseExpr(q)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			plan, err := LowerAtRangeOpts(context.Background(), expr, s, start, start.Add(time.Minute), 0, LowerOpts{LogLineLimit: 100, LogLineBackward: true})
			if err != nil {
				t.Fatalf("lower: %v", err)
			}
			sortedBelow := false
			for n := plan; n != nil; n = inputOf(n) {
				if _, ok := n.(*chplan.OrderBy); ok {
					sortedBelow = true
				}
				var exprs []chplan.Expr
				switch v := n.(type) {
				case *chplan.Filter:
					exprs = []chplan.Expr{v.Predicate}
				case *chplan.Project:
					if sortedBelow {
						for _, p := range v.Projections {
							exprs = append(exprs, p.Expr)
						}
					}
				}
				for _, e := range exprs {
					if reads := (stageMaps{maps: logMapColumns(s)}); sortedBelow && reads.readsWhole(e) && !isColumn(e) {
						t.Errorf("below the limit, %T reads a table map whole", n)
					}
					read := map[string]bool{}
					addColumnsRead(read, e)
					for name := range read {
						if sortedBelow && (strings.HasPrefix(name, pipelineLabelsAliasPrefix) || strings.HasPrefix(name, pipelineMetadataAliasPrefix)) {
							t.Errorf("below the limit, %T reads %s", n, name)
						}
					}
				}
			}
			if !sortedBelow {
				t.Fatal("the plan has no ORDER BY … LIMIT")
			}
		})
	}
}

// isColumn reports whether e passes a column through.
func isColumn(e chplan.Expr) bool {
	_, ok := e.(*chplan.ColumnRef)
	return ok
}

// TestKeyResolverLeavesWhatItCannotRead pins the reads a filter keeps making
// from the stage's own map: a parser's map, whose keys are known only per
// row, and a value larger than [maxKeyReadSize].
func TestKeyResolverLeavesWhatItCannotRead(t *testing.T) {
	t.Parallel()
	labels := &chplan.ColumnRef{Name: "ResourceAttributes"}
	large := chplan.Expr(labels)
	for range maxKeyReadSize {
		large = fnCall(chplan.FnLower, large)
	}
	for name, def := range map[string]chplan.Expr{
		"parser":            fnCall(chplan.FnMapMerge, labels, fnCall(chplan.FnMap, &chplan.LitString{V: "k"}, &chplan.LitString{V: "v"})),
		"per-row key":       fnCall(chplan.FnMap, labels, &chplan.LitString{V: "v"}),
		"past the size cap": fnCall(chplan.FnMap, &chplan.LitString{V: "k"}, large),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			k := &keyResolver{defs: map[string]chplan.Expr{"_m": def}, memo: map[tableRead]*keyRead{}}
			read := &chplan.MapAccess{Map: &chplan.ColumnRef{Name: "_m"}, Key: &chplan.LitString{V: "k"}}
			if got := k.rewrite(read); got != chplan.Expr(read) {
				t.Errorf("the read became %v, want it kept", got)
			}
		})
	}
}
