package chsql_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
)

// unpinnedFractionSums are sums of histogram_fraction() terms, each between
// its own bounds over its own names, whose selectors pin no one name: the
// format of term N's selector, and how many terms an instant query and a range
// query must fit within the emitted-statement bound.
var unpinnedFractionSums = []struct {
	name, selector string
	instant, step  int
}{
	{"native or float", `{__name__=~"hN_exp_hist|fN"}`, 24, 15},
	{"native or classic", `{__name__=~"hN_exp_hist|cN_bucket"}`, 24, 15},
	{"classic or float", `{__name__=~"cN_bucket|fN"}`, 24, 15},
	{"no name", `{job="xN"}`, 34, 23},
}

// unpinnedFractionSum is the sum of the first terms terms over selector.
func unpinnedFractionSum(selector string, terms int) string {
	out := make([]string, terms)
	for i := range out {
		out[i] = fmt.Sprintf("histogram_fraction(%d, %g, %s)", -1-i, 2.5+float64(i), strings.ReplaceAll(selector, "N", fmt.Sprint(i)))
	}
	return strings.Join(out, " + ")
}

// TestUnpinnedFractionSumSQLSize pins the statement size of
// unpinnedFractionSums: a term reads the classic and the native histograms of
// its selector, and the compact form writes what the terms share once.
func TestUnpinnedFractionSumSQLSize(t *testing.T) {
	t.Parallel()
	end := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range unpinnedFractionSums {
		for _, ask := range []struct {
			kind  string
			terms int
			start time.Time
			step  time.Duration
		}{{"instant", c.instant, end, 0}, {"range", c.step, end.Add(-10 * time.Minute), time.Minute}} {
			t.Run(c.name+"/"+ask.kind, func(t *testing.T) {
				t.Parallel()
				query := unpinnedFractionSum(c.selector, ask.terms)
				expr, err := parser.NewParser(parser.Options{}).ParseExpr(query)
				if err != nil {
					t.Fatalf("parse: %v", err)
				}
				plan, err := promql.LowerAtRange(context.Background(), expr, schema.DefaultOTelMetrics(), ask.start, end, ask.step)
				if err != nil {
					t.Fatalf("lower: %v", err)
				}
				sql, args, err := chsql.Emit(context.Background(), optimizer.Default().Run(context.Background(), plan))
				if err != nil {
					t.Fatalf("%d terms: %.300v", ask.terms, err)
				}
				size := chsql.InlinedLength(sql, args)
				t.Logf("%d terms render %d bytes", ask.terms, size)
				if size > chsql.MaxEmittedSQLBytes {
					t.Errorf("%d terms render %d bytes, past the %d-byte bound", ask.terms, size, chsql.MaxEmittedSQLBytes)
				}
			})
		}
	}
}
