package logql

import (
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestDropMatchersScanPastOtherLabels kills the loop-control mutants of
// [syntheticLabel.drop]'s entry loop.
//
// `| drop` takes a comma-separated matcher list and the synthetic label can
// sit anywhere in it, so a matcher for another label has to be stepped
// over rather than end the scan. The selector below puts the unrelated
// `foo="x"` FIRST for exactly that reason: a scan that ends there leaves
// `detected_level` on every row, and one that reaches the matcher behind it
// leaves it per row, as `if(<survives>, <value>, ”)`.
func TestDropMatchersScanPastOtherLabels(t *testing.T) {
	t.Parallel()

	const query = `{a="b"} | drop foo="x", detected_level="info"`
	got := pipelineRowForTest(t, parseProjectionExpr(t, query), schema.DefaultOTelLogs()).synthetic.level.projected()
	fc, ok := got.(*chplan.FuncCall)
	if !ok || fc.Fn != chplan.FnIf {
		t.Fatalf("%s: projected level = %#v, want a *chplan.FuncCall(%q) row predicate — the entry scan stopped early and left the level untouched, keeping a value the pipeline drops", query, got, chplan.FnIf)
	}
}
