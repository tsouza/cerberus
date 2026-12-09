package promql

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestCompanionSelectors_ReadTheBasesTheirCompanionNameSelects pins the
// stored names a pinned companion selector reads on the histogram table:
// the stored bases whose companion an equality on the companion's own name
// selects. Below the candidates' cap those are the base's own candidates;
// a companion one separator past the cap is spelled in the grammar only by
// the base stored in the grammar, so its dotted spelling, whose companion
// the wire spells as stored, is never read; a name outside the grammar
// reads itself alone. Every companion shape — the bucket fan-out, the
// count and sum companions, histogram_quantile's bucket selector — reads
// the same set.
func TestCompanionSelectors_ReadTheBasesTheirCompanionNameSelects(t *testing.T) {
	t.Parallel()
	end := time.Date(2026, 12, 7, 14, 0, 0, 0, time.UTC)
	s := schema.DefaultOTelMetrics()
	cases := []struct {
		base string
		want []string
	}{
		{"fleeting_latency_seconds", format.PromLabelToOTelCandidates("fleeting_latency_seconds")},
		{"q_w_e_r_t_y_u", []string{"q_w_e_r_t_y_u"}},
		{"q.w.e.r.t.y.u", []string{"q.w.e.r.t.y.u"}},
		{"spell-lat", []string{"spell-lat"}},
		{"spell-lat_x", []string{"spell-lat_x"}},
	}
	for _, c := range cases {
		for _, query := range []string{
			`{__name__="` + c.base + `_bucket"}`,
			`{__name__="` + c.base + `_count"}`,
			`rate({__name__="` + c.base + `_sum"}[5m])`,
			`histogram_quantile(0.9, {__name__="` + c.base + `_bucket"})`,
		} {
			t.Run(query, func(t *testing.T) {
				expr, err := parser.NewParser(parser.Options{}).ParseExpr(query)
				if err != nil {
					t.Fatal(err)
				}
				plan, err := LowerAt(context.Background(), expr, s, end, end)
				if err != nil {
					t.Fatal(err)
				}
				var read [][]string
				for _, f := range scanFilters(plan) {
					if !slices.Contains(f.tables, s.HistogramTable) {
						continue
					}
					read = append(read, storedNamesRead(f.pred, s))
				}
				if len(read) == 0 {
					t.Fatalf("no scan of the histogram table")
				}
				for _, names := range read {
					if !slices.Equal(names, c.want) {
						t.Errorf("the histogram scan reads %q, want %q", names, c.want)
					}
				}
			})
		}
	}
}

// storedNamesRead returns the stored metric names an equality or IN list
// on the MetricName column in pred admits.
func storedNamesRead(pred chplan.Expr, s schema.Metrics) []string {
	var names []string
	chplan.InspectExpr(pred, func(x chplan.Expr) bool {
		switch n := x.(type) {
		case *chplan.InList:
			if ref, ok := n.Left.(*chplan.ColumnRef); ok && ref.Name == s.MetricNameColumn && !n.Negated {
				for _, lit := range n.List {
					names = append(names, lit.(*chplan.LitString).V)
				}
				return false
			}
		case *chplan.Binary:
			if ref, ok := n.Left.(*chplan.ColumnRef); ok && ref.Name == s.MetricNameColumn && n.Op == chplan.OpEq {
				names = append(names, n.Right.(*chplan.LitString).V)
				return false
			}
		}
		return true
	})
	return names
}
