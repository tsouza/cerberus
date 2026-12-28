package logql

import (
	"slices"
	"strings"
	"testing"
)

// filtersAfterSelector are the filters query emits on top of its selector
// and its time range.
func filtersAfterSelector(t *testing.T, query string) []string {
	t.Helper()
	return slices.DeleteFunc(emittedFilters(t, logPlan(t, query, LowerOpts{})), func(f string) bool {
		return f == "(`ResourceAttributes`['job'] = 'j')" || strings.HasPrefix(f, "(`Timestamp` ")
	})
}

// TestLevelFilterComparesTheLabelTheStagesLeft pins the predicate of a
// detected_level filter after stages that delete, keep or write the label: a
// row that lost it compares as the empty string, a row a stage wrote it on
// compares what was written, and a filter every row passes is no filter.
func TestLevelFilterComparesTheLabelTheStagesLeft(t *testing.T) {
	t.Parallel()
	const (
		isError = "(`_logql_detected_level` = 'error')"
		isInfo  = "(`_logql_detected_level` = 'info')"
		// The variants of the level, over the source it is normalised from.
		fromError = "has(array('error', 'err'), lower(`_logql_level_source`))"
		fromInfo  = "has(array('info', 'inf', 'information'), lower(`_logql_level_source`))"
		fromWarn  = "has(array('warn', 'wrn', 'warning'), lower(`_logql_level_source`))"
	)
	for pipeline, want := range map[string][]string{
		// The label as it was stored.
		`| drop zone | detected_level="error"`:                          {isError},
		`| keep detected_level | detected_level="error"`:                {isError},
		`| label_format x="y" | detected_level="error"`:                 {isError},
		"| pattern `<detected_level> <_>` | detected_level=\"error\"":   {isError},
		`| drop zone | detected_level="error" or detected_level="info"`: {"(" + isError + " OR " + isInfo + ")"},
		`| drop zone | detected_level!="error"`:                         {"(`_logql_detected_level` != 'error')"},
		// Deleted on every row.
		`| drop detected_level | detected_level="error"`:                               {"false"},
		`| drop detected_level | detected_level!="error"`:                              nil,
		`| drop detected_level | detected_level=~"debug|error"`:                        {"false"},
		`| drop detected_level | detected_level=~"|error"`:                             nil,
		`| keep job | detected_level!~"err.*"`:                                         nil,
		`| label_format lvl=detected_level | detected_level="error"`:                   {"false"},
		`| label_format detected_level=detected_level | detected_level=""`:             nil,
		`| label_format detected_level=job | drop detected_level | detected_level="a"`: {"false"},
		`| drop detected_level | drop detected_level="error" | detected_level="info"`:  {"false"},
		`| drop detected_level | keep detected_level="error" | detected_level="error"`: {"false"},
		// Deleted on some rows.
		`| drop detected_level="error" | detected_level="info"`: {"not(" + fromError + ")", fromInfo},
		`| drop detected_level="error" | detected_level!="info"`: {
			"(not(not(" + fromError + ")) OR not(" + fromInfo + "))",
		},
		`| drop detected_level="error", detected_level="info" | detected_level="warn"`: {
			"not(" + fromError + ")", "not(" + fromInfo + ")", fromWarn,
		},
		`| keep detected_level="error" | detected_level="info"`: {fromError, fromInfo},
		`| drop detected_level="error" | detected_level="error" or detected_level="info"`: {
			"((not(" + fromError + ") AND " + fromError + ") OR (not(" + fromError + ") AND " + fromInfo + "))",
		},
		// Written.
		`| label_format detected_level="debug" | detected_level="debug"`: {"true"},
		`| label_format detected_level="debug" | detected_level="error"`: {"false"},
		`| label_format detected_level="{{.pod}}" | detected_level="error"`: {
			"(if(has(`LogAttributes`.`keys`, 'pod'), `LogAttributes`['pod'], `ResourceAttributes`['pod']) = 'error')",
		},
		`| drop detected_level="info" | label_format detected_level="{{.pod}}" | detected_level="error"`: {
			"(if(has(`LogAttributes`.`keys`, 'pod'), `LogAttributes`['pod'], `ResourceAttributes`['pod']) = 'error')",
		},
	} {
		t.Run(pipeline, func(t *testing.T) {
			t.Parallel()
			got := filtersAfterSelector(t, `{job="j"} `+pipeline)
			slices.Sort(got)
			want := slices.Sorted(slices.Values(want))
			if !slices.Equal(got, want) {
				t.Errorf("the filters are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}
