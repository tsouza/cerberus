package promql

import "testing"

// TestClassicLayoutWindowReductions_OneSampleFloor pins the precondition the
// two-level window stage rests on: the fan-out's sample-count floor is a
// HAVING over each level-one group, which there is one (series, layout) pair
// rather than one series, so a floor above one sample would drop a window
// whose samples are split across layouts. Every window function the stage
// lowers must therefore need no floor.
func TestClassicLayoutWindowReductions_OneSampleFloor(t *testing.T) {
	if len(classicLayoutWindowReductions) == 0 {
		t.Fatal("classicLayoutWindowReductions is empty")
	}
	for fn := range classicLayoutWindowReductions {
		if got := histogramWindowMinSamples(fn); got > noMinSampleFilter {
			t.Errorf("%s needs %d samples per window; the two-level stage cannot apply a floor above %d", fn, got, noMinSampleFilter)
		}
	}
}
