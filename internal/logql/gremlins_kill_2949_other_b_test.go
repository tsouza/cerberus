package logql

import (
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

// TestDropMatchersScanPastOtherLabels pins that a `| drop` entry for another
// label is stepped over rather than ending the scan of the entries: the
// level's own matcher behind it still decides per row, where a scan that
// stopped would keep a level the query drops.
func TestDropMatchersScanPastOtherLabels(t *testing.T) {
	t.Parallel()

	const query = `{a="b"} | drop foo="x", detected_level="info"`
	got := levelAfterPipeline(t, parseProjectionExpr(t, query), &chplan.LitString{V: "info"})
	if fc, ok := got.(*chplan.FuncCall); !ok || fc.Fn != chplan.FnIf {
		t.Fatalf("%s: the level left = %#v, want a *chplan.FuncCall(%q) row predicate", query, got, chplan.FnIf)
	}
}
