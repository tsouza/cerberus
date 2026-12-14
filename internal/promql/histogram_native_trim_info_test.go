package promql_test

import (
	"context"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/promql/promparse"
	"github.com/tsouza/cerberus/internal/schema"
)

// scanCount counts the table reads in plan, those inside its expressions
// included.
func scanCount(plan chplan.Node) int {
	n := 0
	chplan.WalkDeep(plan, func(node chplan.Node) bool {
		if _, ok := node.(*chplan.Scan); ok {
			n++
		}
		return true
	})
	return n
}

// TestTrimInfoReadsEachOperandOnce pins where a trim's dropped pairs are
// read: the query's plan reads none of a trim's operands when the trim
// drops every pairing, and the annotation statement reads each operand of
// each trim once, whatever the pairings its info covers. A table read
// counts once per operand it serves.
func TestTrimInfoReadsEachOperandOnce(t *testing.T) {
	parser := promparse.New()
	end := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		query      string
		planScans  int
		probeScans int
	}{
		{`trim_float </ 3`, 0, 1},
		{`3 </ trim_float`, 0, 1},
		{`trim_float >/ trim_other`, 0, 2},
		{`trim_float </ on(series) trim_other`, 0, 2},
		{`(trim_float </ 3) or (trim_other </ 4)`, 0, 2},
		{`sum(trim_float >/ trim_other)`, 0, 2},
		{`trim_exp_hist </ trim_exp_hist`, 0, 2},
		{`3 >/ trim_exp_hist`, 0, 1},
		{`trim_float </ trim_exp_hist`, 0, 2},
		{`3 </ (trim_exp_hist or trim_other)`, 0, 2},
		{`trim_other </ (trim_exp_hist or trim_other)`, 0, 3},
		// A mixed operand's histograms are trimmed, so the plan reads it,
		// and the annotation statement reads it again (#4841).
		{`(trim_exp_hist or trim_other) </ 3`, 2, 2},
		{`(trim_exp_hist or trim_other) </ trim_float`, 3, 3},
		{`trim_exp_hist </ 3`, 1, 0},
	} {
		for _, step := range []time.Duration{0, 15 * time.Second} {
			t.Run(tc.query+"/step="+step.String(), func(t *testing.T) {
				expr, err := parser.ParseExpr(tc.query)
				if err != nil {
					t.Fatal(err)
				}
				var sink promql.Annotations
				start := end
				if step > 0 {
					start = end.Add(-30 * time.Minute)
				}
				s := schema.DefaultOTelMetrics()
				plan, err := promql.LowerAtRangeOpts(context.Background(), expr, s, start, end, step, promql.LowerOpts{Annotations: &sink})
				if err != nil {
					t.Fatalf("lower: %v", err)
				}
				if got := scanCount(plan); got != tc.planScans {
					t.Errorf("the plan reads %d tables, want %d", got, tc.planScans)
				}
				if got := scanCount(sink.Statement(s)); got != tc.probeScans {
					t.Errorf("the annotation statement reads %d tables, want %d", got, tc.probeScans)
				}
			})
		}
	}
}
