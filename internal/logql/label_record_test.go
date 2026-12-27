package logql

import (
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chsql"
)

// TestLabelRecordCostsNothingElsewhere pins which statements carry the record
// of extracted and written labels: that of a pipeline with a `| drop`,
// `| keep` or `| label_format` before a parser that leaves recorded labels as
// they are, and no other.
func TestLabelRecordCostsNothingElsewhere(t *testing.T) {
	t.Parallel()
	const regexpMatched = "match("
	for query, want := range map[string]struct{ recorded, matched bool }{
		"{job=\"api\"} | logfmt | logfmt":                          {},
		"{job=\"api\"} | logfmt | drop msg":                        {},
		"{job=\"api\"} | logfmt | logfmt | drop msg":               {},
		"{job=\"api\"} | logfmt | drop msg | logfmt msg":           {},
		"{job=\"api\"} | logfmt | drop __error__ | logfmt":         {},
		"{job=\"api\"} | regexp `(?P<msg>a)` | logfmt":             {},
		"{job=\"api\"} | regexp `(?P<msg>a)` | drop msg":           {},
		"{job=\"api\"} | regexp `(?P<msg>a)` | drop msg | logfmt":  {recorded: true, matched: true},
		"{job=\"api\"} | logfmt | drop msg | logfmt":               {recorded: true},
		"{job=\"api\"} | logfmt | keep msg | logfmt":               {recorded: true},
		"{job=\"api\"} | label_format msg=was | logfmt":            {recorded: true},
		"{job=\"api\"} | label_format msg=was | logfmt | drop msg": {recorded: true},
	} {
		sql, _, err := chsql.Emit(t.Context(), logPlan(t, query, LowerOpts{}))
		if err != nil {
			t.Fatalf("emit %s: %v", query, err)
		}
		if got := strings.Contains(sql, "_"+parsedLabelsPart+"`") || strings.Contains(sql, "_"+formattedNamePart+"0`"); got != want.recorded {
			t.Errorf("%s: carries a record = %t, want %t in %s", query, got, want.recorded, sql)
		}
		if got := strings.Contains(sql, regexpMatched); got != want.matched {
			t.Errorf("%s: tests the regexp = %t, want %t in %s", query, got, want.matched, sql)
		}
	}
}
