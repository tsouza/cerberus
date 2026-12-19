package chplan

// NativeHistogramAnalyzerHazard reports whether n is a node that makes the
// engine run its plan under ClickHouse's legacy analyzer
// (enable_analyzer=0) on a fleet whose builds still plan it faster there: a
// native-histogram quantile or projection, or a range bucket fan-out over
// exponential-histogram rows (its row type carries HistogramFieldScale).
// The engine's settings rules read it to stamp the setting
// (internal/engine's applyNativeHistogramAnalyzerFix), and the emitter reads
// it to keep a shape out of a plan that may run under the legacy analyzer
// when that analyzer answers the shape slower (chsql's shared scalar
// subqueries).
func NativeHistogramAnalyzerHazard(n Node) bool {
	switch v := n.(type) {
	case *HistogramQuantileNative, *HistogramQuantilesNative, *HistogramProjection:
		return true
	case *RangeBucketFanout:
		_, ok := v.RowType().FindHistogramField(HistogramFieldScale)
		return ok
	}
	return false
}
