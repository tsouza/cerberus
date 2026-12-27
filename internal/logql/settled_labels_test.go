package logql

import (
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chsql"
)

// TestSettledLabelsCostNothingElsewhere pins which statements carry the part
// a `| drop`, `| keep` or `| label_format` ahead of a parser adds: that of a
// pipeline with such a stage before such a parser, and no other.
func TestSettledLabelsCostNothingElsewhere(t *testing.T) {
	t.Parallel()
	const regexpMatched = "match("
	for query, want := range map[string]struct{ settled, matched bool }{
		"{job=\"api\"} | logfmt | logfmt":                            {},
		"{job=\"api\"} | logfmt | drop msg":                          {},
		"{job=\"api\"} | logfmt | drop msg | logfmt msg":             {},
		"{job=\"api\"} | logfmt | drop __error__ | logfmt":           {},
		"{job=\"api\"} | regexp `(?P<msg>a)` | logfmt":               {},
		"{job=\"api\"} | regexp `(?P<msg>a)` | drop msg":             {},
		"{job=\"api\"} | regexp `(?P<msg>a)` | drop msg | logfmt":    {settled: true, matched: true},
		"{job=\"api\"} | logfmt | drop msg | logfmt":                 {settled: true},
		"{job=\"api\"} | logfmt | keep msg | logfmt":                 {settled: true},
		"{job=\"api\"} | label_format msg=\"k\" | logfmt":            {settled: true},
		"{job=\"api\"} | label_format msg=\"k\" | logfmt | drop msg": {settled: true},
	} {
		sql, _, err := chsql.Emit(t.Context(), logPlan(t, query, LowerOpts{}))
		if err != nil {
			t.Fatalf("emit %s: %v", query, err)
		}
		if got := strings.Contains(sql, "_"+settledLabelsPart+"`"); got != want.settled {
			t.Errorf("%s: carries settled labels = %t, want %t in %s", query, got, want.settled, sql)
		}
		if got := strings.Contains(sql, regexpMatched); got != want.matched {
			t.Errorf("%s: tests the regexp = %t, want %t in %s", query, got, want.matched, sql)
		}
	}
}
