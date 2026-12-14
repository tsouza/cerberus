package promql_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	promparser "github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/util/annotations"

	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/promql/promparse"
	"github.com/tsouza/cerberus/internal/schema"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// annotationEvalTime is the instant the annotation tests evaluate at, a
// second past a minute so a subquery's grid and its range do not line up.
var annotationEvalTime = time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)

// TestStaticAnnotations_MatchReference lowers each query with an
// annotation sink and holds the annotations raised from the query's text
// and parameters alone to those the reference raises over no data, where
// it can raise no other: text, position, and the evaluator window a sort
// warning depends on (a range query, a step-invariant subtree, a subquery
// of one instant or several, an `@`-pinned subquery, an empty subquery
// grid).
func TestStaticAnnotations_MatchReference(t *testing.T) {
	t.Parallel()
	parser := promparse.New()
	queries := []string{
		`histogram_quantile(1.01, foo)`, `histogram_quantile(-1, foo)`, `histogram_quantile(NaN, foo)`,
		`histogram_quantile(-Inf, foo)`, `histogram_quantile((1.5), foo)`, `histogram_quantile(0.5 + 1, foo)`,
		`histogram_quantile(0.5, foo)`,
		`histogram_quantile(1.01, foo) + histogram_quantile(1.01, foo)`,
		`histogram_quantile(1.5, foo) or histogram_quantile(2, foo)`,
		`histogram_quantiles(foo, "q", 0.5, 1.5, -2)`,
		`quantile(1.5, foo)`, `quantile(-1, foo)`, `quantile(NaN, foo)`, `quantile(Inf, foo)`, `quantile((2), foo)`,
		`quantile(1.5, foo) or quantile(-1, foo)`, `count_values("v", quantile(2, foo))`,
		`limit_ratio(1.5, foo)`, `limit_ratio(-1.5, foo)`, `limit_ratio(0, foo)`, `limit_ratio(0.5, foo)`,
		`limit_ratio(2, foo) + limit_ratio(-3, foo)`,
		`sort(foo)`, `sort_desc(foo)`, `sort_by_label(foo, "a")`, `sort_by_label_desc(foo, "a")`,
		`sort(sort(foo))`, `topk(2, sort(foo))`, `vector(0) and on() sort(foo)`, `nosuch and sort(foo)`,
		`sort(vector(1))`, `sort(foo @ 100)`, `sort(foo @ start())`, `sort(foo) * 0`, `-sort(foo)`,
		`sort(foo)[5m:1m]`, `max_over_time(sort(foo)[1m:1m])`, `max_over_time(sort(foo)[30s:1m])`,
		`max_over_time(sort(foo)[1s:1m])`, `max_over_time(sort(foo)[5m:1m] @ 100)`,
		`max_over_time(sort(foo)[1m:1m] offset 30s)`, `max_over_time(histogram_quantile(1.5, foo)[1s:1m])`,
		`label_replace(sort(foo), "a", "b", "c", "d")`, `info(sort(foo))`, `timestamp(sort(foo))`,
		`sort(foo @ 100) + sort(bar)`, `scalar(sort(foo))`,
	}
	for _, query := range queries {
		steps := []time.Duration{0, time.Minute}
		if expr, err := parser.ParseExpr(query); err == nil && expr.Type() == promparser.ValueTypeMatrix {
			// A range query answers instant vectors and scalars only.
			steps = steps[:1]
		}
		for _, step := range steps {
			// Sequential: each subtest opens a reference test storage, and
			// opening them all at once costs over a gigabyte.
			t.Run(fmt.Sprintf("%s/step=%s", query, step), func(t *testing.T) {
				end := annotationEvalTime
				if step > 0 {
					end = end.Add(2 * step)
				}
				q := oracle.Query{Expr: query, Start: annotationEvalTime, End: end, Step: step}
				_, want, refErr := oracle.EvaluateAnnotated(t, nil, q)
				if refErr != nil {
					t.Fatalf("reference: %v", refErr)
				}
				expr, err := parser.ParseExpr(query)
				if err != nil {
					t.Fatal(err)
				}
				var sink promql.Annotations
				if _, err := promql.LowerAtRangeOpts(context.Background(), expr, schema.DefaultOTelMetrics(), annotationEvalTime, end, step, promql.LowerOpts{Annotations: &sink}); err != nil {
					t.Fatalf("lower: %v", err)
				}
				var set annotations.Annotations
				for _, a := range sink.List {
					if a.Condition != "" {
						t.Fatalf("a data condition over no data: %v", a.Err)
					}
					set.Add(a.Err)
				}
				warnings, infos := set.AsStrings(query, 0, 0)
				slices.Sort(warnings)
				slices.Sort(infos)
				if !slices.Equal(warnings, want.Warnings) || !slices.Equal(infos, want.Infos) {
					t.Fatalf("warnings=%q infos=%q, reference warnings=%q infos=%q", warnings, infos, want.Warnings, want.Infos)
				}
			})
		}
	}
}
