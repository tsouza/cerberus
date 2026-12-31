package logql_test

import (
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

// TestIdleUnpackIsNoStage pins that a `| unpack` the reference does not run is
// absent from the statement, and that one it runs is in it.
func TestIdleUnpackIsNoStage(t *testing.T) {
	t.Parallel()
	const selector = `{job="j"}`
	for _, tc := range []struct {
		head, unpack, tail string
		idle               bool
	}{
		{`sum(bytes_over_time(`, ` | unpack`, ` [5m]))`, true},
		{`sum by () (count_over_time(`, ` | unpack`, ` | drop n |= "x" [5m]))`, true},
		{`sum(bytes_rate(`, ` | unpack`, ` | label_format a="b" | logfmt [5m]))`, true},
		{`absent_over_time(`, ` | unpack | unpack | n=~"(.*?)"`, ` |= "x" [5m])`, true},
		{`sum(bytes_over_time(`, ` | unpack`, ` | line_format "{{$.n}}" [5m]))`, true},
		{`sum by (job) (bytes_over_time(`, ` | unpack`, ` [5m]))`, false},
		{`sum without () (bytes_over_time(`, ` | unpack`, ` [5m]))`, false},
		{`max(bytes_over_time(`, ` | unpack`, ` [5m]))`, false},
		{`bytes_over_time(`, ` | unpack`, ` [5m])`, false},
		{`sum(bytes_over_time(`, ` | unpack`, ` | n="1" [5m]))`, false},
		{`sum(bytes_over_time(`, ` | unpack`, ` | n!=".*" [5m]))`, false},
		{`sum(bytes_over_time(`, ` | unpack`, ` | line_format "{{.n}}" [5m]))`, false},
		{`absent_over_time(`, ` | unpack`, ` |= "x" | unwrap n [5m])`, false},
	} {
		query := tc.head + selector + tc.unpack + tc.tail
		with, _ := rangeAggregationSQLUnder(t, query, chplan.SchemaStrategies{})
		without, _ := rangeAggregationSQLUnder(t, tc.head+selector+tc.tail, chplan.SchemaStrategies{})
		if (with == without) != tc.idle {
			t.Errorf("%s: the statement is the one without the stage: %t, want %t", query, with == without, tc.idle)
		}
	}
}
