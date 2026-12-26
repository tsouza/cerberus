package logql_test

import (
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/schema"
)

// TestLowerDropKeep_OnAggregation is the metric-form counterpart of
// TestLowerDropKeep_NoSQLImpact, and asserts the OPPOSITE: in a range
// aggregation the projection is NOT post-fetch-only, because the series
// identity it narrows is also the RangeWindow's grouping key.
//
// Two streams differing only in a label the query drops are one series
// upstream. If the projection never reaches the GROUP BY, ClickHouse
// aggregates them separately and the caller gets a split matrix whose
// labels look plausible — the silently-wrong shape of issue #1491.
func TestLowerDropKeep_OnAggregation(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelLogs()
	cases := []struct {
		name string
		// `with` carries the projection stage; `without` strips it.
		// Unlike the log form, these must lower to DIFFERENT SQL.
		with    string
		without string
	}{
		{
			name:    "drop bare name narrows the grouping key",
			with:    `count_over_time({job="api"} | drop env [5m])`,
			without: `count_over_time({job="api"} [5m])`,
		},
		{
			name:    "drop matcher form narrows the grouping key",
			with:    `count_over_time({job="api"} | drop env="prod" [5m])`,
			without: `count_over_time({job="api"} [5m])`,
		},
		{
			name:    "keep narrows the grouping key",
			with:    `rate({job="api"} | keep job [5m])`,
			without: `rate({job="api"} [5m])`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotWith := emitSelectionSQL(t, tc.with, s)
			gotWithout := emitSelectionSQL(t, tc.without, s)
			if gotWith == gotWithout {
				t.Errorf("projection stage left the SQL untouched, so it never reached the grouping key\nSQL: %s",
					gotWith)
			}
			if !strings.Contains(gotWith, "mapFilter") {
				t.Errorf("lowered SQL carries no mapFilter narrowing\nSQL: %s", gotWith)
			}
		})
	}
}
