package promql

import (
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestSeriesNameExpr_ConstantHasTheStoredColumnsType requires the name a
// latest-sample read of several stored spellings groups by to be a
// LowCardinality constant, which keeps ClickHouse 26.8's adaptive aggregator
// off the read (#5196), and constantName to read the name back from it, which
// is how a sort finds the name it writes into its tie order.
func TestSeriesNameExpr_ConstantHasTheStoredColumnsType(t *testing.T) {
	const pinned = "node_memory_bytes"
	got := seriesNameExpr(pinned, lowerCtx{}, schema.DefaultOTelMetrics())
	want := &chplan.FuncCall{Fn: chplan.FnToLowCardinality, Args: []chplan.Expr{&chplan.LitString{V: pinned}}}
	if !got.Equal(want) {
		t.Errorf("seriesNameExpr(%q) = %#v; want %#v", pinned, got, want)
	}
	for _, tc := range []struct {
		expr chplan.Expr
		name string
		ok   bool
	}{
		{got, pinned, true},
		{&chplan.LitString{V: pinned}, pinned, true},
		{&chplan.ColumnRef{Name: pinned}, "", false},
		{&chplan.FuncCall{Fn: chplan.FnToLowCardinality, Args: []chplan.Expr{&chplan.ColumnRef{Name: pinned}}}, "", false},
	} {
		if name, ok := constantName(tc.expr); name != tc.name || ok != tc.ok {
			t.Errorf("constantName(%#v) = %q, %v; want %q, %v", tc.expr, name, ok, tc.name, tc.ok)
		}
	}
}
