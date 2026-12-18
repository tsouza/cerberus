package nightly

import (
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/choptwire"
	"github.com/tsouza/cerberus/internal/promql"
)

// harnessLowerers is the range-lowerer table the nightly harness mounts for a
// resolved set: the one cmd/cerberus's boot wiring mounts (nativeRangeLowerers,
// choptwire.RangeLowerers), so every sentinel measures the plan production
// dispatches.
func harnessLowerers(set chopt.EnabledSet) promql.RangeLowerers {
	return choptwire.RangeLowerers(set)
}
