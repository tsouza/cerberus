package main

import (
	"slices"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
)

// analyzerMandatoryOnFleet decides whether queries must no longer disable the
// analyzer (chopt.EnabledSet.AnalyzerMandatory), given what the fleet probe
// saw and the decision in force. fv is the remembered fleet
// (rememberingFleetProber): the servers the pass reached and those earlier
// passes reached. It is conservative across nodes in the opposite direction to
// feature resolution: a node of the fleet on a build where
// the analyzer is mandatory refuses enable_analyzer=0, and a query can land on
// it however old the others are, so one such node is enough. A complete pass
// with every node on an older build clears it; a pass that could not reach
// every node and saw no mandatory-analyzer build leaves the decision in force,
// because the node it missed may be the upgraded one.
func analyzerMandatoryOnFleet(fv chclient.FleetVersions, current bool) bool {
	if slices.ContainsFunc(fv.Versions, chopt.AnalyzerMandatory) {
		return true
	}
	if !fv.Complete {
		return current
	}
	return false
}

// nativeHistogramAnalyzerFasterOnFleet decides whether every server the heads
// read runs native-histogram plans faster under the analyzer
// (chopt.EnabledSet.NativeHistogramAnalyzerFaster), given what the fleet probe
// saw and the decision in force. fv is the remembered fleet
// (rememberingFleetProber). A reached node on a build that is not faster clears
// it, because a query can land on that node, and such a build can be newer
// than one that is (chopt's per-build list). A complete pass that read every
// node on a faster build sets it. A pass that missed a node and saw no slower
// build leaves the decision in force, as analyzerMandatoryOnFleet does; at
// boot nothing is in force, so the plans keep the stamp until a pass reads
// every node.
func nativeHistogramAnalyzerFasterOnFleet(fv chclient.FleetVersions, current bool) bool {
	if slices.ContainsFunc(fv.Versions, func(v chopt.Version) bool { return !chopt.NativeHistogramAnalyzerFaster(v) }) {
		return false
	}
	if !fv.Complete || len(fv.Versions) == 0 {
		return current
	}
	return true
}
