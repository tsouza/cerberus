package logql_test

import (
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

// TestLabelsMapStaysWhereTheTableIsReadUnderALevelFilterAboveIt pins that a
// stage's labels map, which reads the table's columns alone, is defined in
// the SELECT that reads otel_logs although the detected_level filter after
// it runs above that SELECT: the filter on n reads the stage's structured
// metadata, so the level's own key of that map does not move either.
func TestLabelsMapStaysWhereTheTableIsReadUnderALevelFilterAboveIt(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{`drop foo`, `keep env, detected_level`, `label_format a="x"`} {
		sql, _ := rangeAggregationSQLUnder(t, `sum by (tenant, a) (count_over_time({job="api"} | `+stage+` | n > 1 | detected_level="error" |= "err" [5m]))`, chplan.SchemaStrategies{})
		const filter = "lower(`_logql_level_source`)))"
		scope := scopeAround(t, sql, "FROM `otel_logs`")
		if strings.Contains(scope, filter) || !strings.Contains(sql, filter) {
			t.Fatalf("| %s: the level filter does not run above the SELECT reading otel_logs: %s", stage, sql)
		}
		for _, column := range []string{"AS `_logql_labels_0`", "AS `_logql_metadata_0`"} {
			if !strings.Contains(scope, column) {
				t.Errorf("| %s: the SELECT reading otel_logs does not define %s: %s", stage, column, scope)
			}
		}
	}
}

// TestLevelBesideAnotherLabelInOneFilterReadsTheSource pins that a filter
// naming detected_level in either operand of an `or`, ahead of a line filter,
// compares the level's source rather than its normalised value.
func TestLevelBesideAnotherLabelInOneFilterReadsTheSource(t *testing.T) {
	t.Parallel()
	for _, filter := range []string{`tenant="x" or detected_level="error"`, `detected_level="error" or tenant="x"`} {
		sql, _ := rangeAggregationSQLUnder(t, `sum(count_over_time({job="api"} | `+filter+` |= "err" [5m]))`, chplan.SchemaStrategies{})
		if !strings.Contains(sql, "has(array(?, ?), lower(`_logql_level_source`))") || strings.Contains(sql, "`_logql_detected_level` = ?") {
			t.Errorf("| %s does not compare the level's source: %s", filter, sql)
		}
	}
}
