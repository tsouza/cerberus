package traceql_test

import (
	"strings"
	"testing"
)

// A backslash at the end of a selected attribute's name stays inside the
// alias: ClickHouse reads backslash escapes between backticks.
func TestSelect_AliasEscapesBackslash(t *testing.T) {
	t.Parallel()

	sql := lowerSearchSQL(t, `{ } | select(span."a\\", span.b)`)
	if want := "AS `a\\\\`"; !strings.Contains(sql, want) {
		t.Errorf("SQL lacks %s:\n%s", want, sql)
	}
}
