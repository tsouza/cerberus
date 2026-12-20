package latencygate

import (
	"errors"
	"fmt"
	"math"
	"testing"
)

// calibrationReport is one A/A report whose shapes carry the given CPU
// judgments (change, threshold) and no memory to compare. The i-th shape is
// named s<i>.
func calibrationReport(run string, cpu ...[2]float64) Report {
	r := Report{Run: run, ClickHouse: "26.8", Base: Build{SHA: "abc"}, Head: Build{SHA: "abc"}}
	for i, j := range cpu {
		r.Shapes = append(r.Shapes, ShapeResult{
			ID: fmt.Sprintf("s%d", i),
			Comparison: Comparison{
				CPU:    Judgment{Change: j[0], Threshold: j[1], Verdict: VerdictUnchanged},
				Memory: Judgment{Verdict: VerdictUnjudged},
			},
		})
	}
	return r
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestDeriveRule_TheHighestCutoffWhoseFloorStaysUnderTheTarget(t *testing.T) {
	reports := []Report{
		// Within their thresholds: they need no floor.
		calibrationReport("1", [2]float64{0.01, 0.02}, [2]float64{-0.03, 0.04}),
		// Misses of the threshold: 3% past a 2% threshold, 6% past a 5%
		// one, and 25% past a 12% one.
		calibrationReport("2", [2]float64{0.03, 0.02}, [2]float64{0.06, 0.05}, [2]float64{0.25, 0.12}),
		// A noisy shape that never misses.
		calibrationReport("3", [2]float64{0.10, 0.20}),
	}
	c, err := DeriveRule(reports, 0.10)
	if err != nil {
		t.Fatal(err)
	}
	// Up to the 5% threshold the floor needed is 6%; the 12% threshold
	// would need 25%, past the 10% target.
	if !near(c.Rule.UnstableCutoff, 0.05) || !near(c.Rule.Floor, 0.06) {
		t.Fatalf("rule %+v, want cut-off 5%% and floor 6%%", c.Rule)
	}
	if c.Runs != 3 || c.Reports != 3 || c.Observations != 6 || c.Unstable != 2 || c.Covered != 2 {
		t.Fatalf("%+v: want 3 runs, 3 reports, 6 CPU observations, 2 unstable, 2 held by the floor", c)
	}
	counts := Verdicts(reports, c.Rule, NoiseBars{})
	if counts[VerdictRegressed] != 0 || counts[VerdictImproved] != 0 {
		t.Fatalf("the derived rule judges the calibration runs %v, want nothing changed", counts)
	}
	// The same runs under a rule with no floor judge the misses changed.
	if counts := Verdicts(reports, Rule{UnstableCutoff: c.Rule.UnstableCutoff, NoisyThresholdScale: c.Rule.NoisyThresholdScale}, NoiseBars{}); counts[VerdictRegressed]+counts[VerdictImproved] != 2 {
		t.Fatalf("with no floor: %v, want the two misses within the cut-off changed", counts)
	}
}

func TestDeriveRule_ATargetTheQuietestShapesAlreadyMissIsAnError(t *testing.T) {
	reports := []Report{calibrationReport("1", [2]float64{0.08, 0.01}, [2]float64{0.01, 0.30})}
	if _, err := DeriveRule(reports, 0.05); err == nil {
		t.Fatal("an 8% miss at the lowest threshold left a floor under a 5% target")
	}
}

func TestDeriveRule_TwoDifferentBuildsAreNotACalibration(t *testing.T) {
	r := calibrationReport("1", [2]float64{0.01, 0.02})
	r.Head.SHA = "def"
	if _, err := DeriveRule([]Report{r}, 0.1); !errors.Is(err, errNotCalibration) {
		t.Fatalf("base abc against head def: %v, want errNotCalibration", err)
	}
}

func TestFloorAt(t *testing.T) {
	reports := []Report{calibrationReport("1", [2]float64{0.03, 0.02}, [2]float64{0.25, 0.12})}
	floors, judged, total, err := FloorAt(reports, []float64{0.01, 0.05, 0.20})
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || judged[0] != 0 || judged[1] != 1 || judged[2] != 2 {
		t.Fatalf("judged %v of %d, want [0 1 2] of 2", judged, total)
	}
	if !near(floors[0], 0) || !near(floors[1], 0.03) || !near(floors[2], 0.25) {
		t.Fatalf("floors %v, want [0 3%% 25%%]", floors)
	}
}

func TestDeriveRule_TheCutoffStaysBelowTheTarget(t *testing.T) {
	// The 15% threshold needs no floor, but a judged shape with a threshold
	// past a 10% target could not catch a 10% change.
	reports := []Report{calibrationReport("1", [2]float64{0.01, 0.02}, [2]float64{0.05, 0.15})}
	c, err := DeriveRule(reports, 0.10)
	if err != nil {
		t.Fatal(err)
	}
	if !near(c.Rule.UnstableCutoff, 0.02) || c.Rule.Floor != 0 {
		t.Fatalf("rule %+v, want cut-off 2%% and no floor", c.Rule)
	}
}

// TestDetectionPower_AddsTheRegressionToEachJudgedShape pins how the
// calibration measures what a rule catches: a regression moves each shape's
// own change, noise included, and leaves its threshold; a noisy shape is
// caught only past its noisy bar.
func TestDetectionPower_AddsTheRegressionToEachJudgedShape(t *testing.T) {
	reports := []Report{calibrationReport(
		"1",
		// Noise pulls a 5% regression down to 2.9%, under the 5% floor.
		[2]float64{-0.02, 0.01},
		// Noise pushes it to 6.05%, past the floor.
		[2]float64{0.01, 0.01},
		// Past the 3% cut-off: its noisy bar is twice its 4% threshold.
		[2]float64{0, 0.04},
	)}
	powers, err := DetectionPower(reports, Rule{Floor: 0.05, UnstableCutoff: 0.03, NoisyThresholdScale: 2}, NoiseBars{}, []float64{0.05})
	if err != nil {
		t.Fatal(err)
	}
	want := []Power{
		{Metric: MetricCPU, Change: 0.05, Observations: 3, Judged: 2, Caught: 1},
		{Metric: MetricMemory, Change: 0.05},
	}
	if len(powers) != len(want) || powers[0] != want[0] || powers[1] != want[1] {
		t.Fatalf("powers %+v, want %+v", powers, want)
	}
}

// TestDeriveRule_NoisyScaleIsTheLargestNoisyMissRatio pins the noisy
// threshold scale: the largest ratio of a noisy observation's change to its
// threshold, so no calibration observation passes its scaled threshold.
func TestDeriveRule_NoisyScaleIsTheLargestNoisyMissRatio(t *testing.T) {
	reports := []Report{
		calibrationReport("1", [2]float64{0.01, 0.02}, [2]float64{0.30, 0.10}),
		calibrationReport("2", [2]float64{-0.05, 0.20}),
	}
	c, err := DeriveRule(reports, 0.10)
	if err != nil {
		t.Fatal(err)
	}
	want := math.Log1p(0.30) / math.Log1p(0.10)
	if !near(c.Rule.NoisyThresholdScale, want) {
		t.Fatalf("noisy scale %v, want %v", c.Rule.NoisyThresholdScale, want)
	}
	if counts := Verdicts(reports, c.Rule, NoiseBars{}); counts[VerdictRegressed]+counts[VerdictImproved] != 0 {
		t.Fatalf("the derived rule judges its own runs %v", counts)
	}
}

func TestDeriveNoiseBars_IsEachShapesLargestChangeTimesTheMargin(t *testing.T) {
	reports := []Report{
		calibrationReport("1", [2]float64{0.10, 0.2}, [2]float64{0.01, 0.01}),
		calibrationReport("2", [2]float64{-0.20, 0.2}, [2]float64{0.02, 0.01}),
	}
	bars, err := DeriveNoiseBars(reports, 2)
	if err != nil {
		t.Fatal(err)
	}
	// s0 moved by ln(1/0.8) = 0.223 on the log scale at most: its bar is
	// twice that, exp(0.446) - 1 = 56.25%.
	if got := bars.For("26.8", "s0", MetricCPU); math.Abs(got-0.5625) > barResolution {
		t.Errorf("s0's bar %v, want 56.25%%", got)
	}
	if got := bars.For("26.8", "s1", MetricCPU); math.Abs(got-(math.Pow(1.02, 2)-1)) > barResolution {
		t.Errorf("s1's bar %v, want (1.02)^2 - 1", got)
	}
	if bars.For("26.3", "s0", MetricCPU) != 0 || bars.For("26.8", "absent", MetricCPU) != 0 || bars.Margin != 2 || len(bars.Runs) != 2 {
		t.Errorf("bars %+v: want no bar on another line or for another shape, the margin and both runs", bars)
	}
}

// TestDeriveMargin_HoldsEachRunOut pins the margin's check: a run whose
// shape swings further than the other runs ever saw is a false positive at a
// margin the others alone set too low, and none at one that covers it.
func TestDeriveMargin_HoldsEachRunOut(t *testing.T) {
	// One noisy shape: 10% in two runs, 18% in the third; its threshold
	// always 8%, so its scaled threshold (scale 1.25 from the others alone:
	// ln 1.1 / ln 1.08) stays under the 18%.
	reports := []Report{
		calibrationReport("1", [2]float64{0.10, 0.08}),
		calibrationReport("2", [2]float64{0.10, 0.08}),
		calibrationReport("3", [2]float64{0.18, 0.08}),
	}
	rule := Rule{Floor: 0.05, UnstableCutoff: 0.05}
	margin, table, ok, err := DeriveMargin(reports, rule, []float64{1, 2})
	if err != nil {
		t.Fatal(err)
	}
	if !ok || margin != 2 {
		t.Fatalf("margin %v (ok %v), want 2: %+v", margin, ok, table)
	}
	if table[0].FalsePositives != 1 || table[0].Reports != 1 || table[1].FalsePositives != 0 {
		t.Fatalf("held-out table %+v, want one false positive at margin 1 and none at 2", table)
	}
	if _, _, ok, _ := DeriveMargin(reports, rule, []float64{1}); ok {
		t.Fatal("a ladder whose every margin leaves a false positive derived one")
	}
}

func TestShapesPower_IsTheSmallestSizeCaughtInTheShare(t *testing.T) {
	reports := []Report{
		calibrationReport("1", [2]float64{0.01, 0.02}, [2]float64{0, 0.30}),
		calibrationReport("2", [2]float64{-0.03, 0.02}, [2]float64{0, 0.30}),
	}
	rule := Rule{Floor: 0.10, UnstableCutoff: 0.05, NoisyThresholdScale: 2}
	power, err := ShapesPower(reports, rule, NoiseBars{}, []float64{0.1, 0.15, 0.2, 1, 2}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(power) != 2 || power[0].Shape != "s0" || power[1].Shape != "s1" {
		t.Fatalf("power %+v, want s0 then s1", power)
	}
	// s0 is quiet: +15% on top of -3% is 11.6%, past the 10% floor.
	if power[0].Detectable != 0.15 || power[0].Observations != 2 {
		t.Errorf("s0 %+v, want caught from +15%%", power[0])
	}
	// s1 is noisy: its bar is twice a 30% threshold, ln(1.3)*2 = +69%.
	if power[1].Detectable != 1 {
		t.Errorf("s1 %+v, want caught from +100%%", power[1])
	}
}

// TestGateNoiseBars_TheCommittedBarsAreWhole pins that the committed noise
// bars parse, name their runs and margin, and hold a non-negative bar for
// each metric of every shape they list.
func TestGateNoiseBars_TheCommittedBarsAreWhole(t *testing.T) {
	bars := GateNoiseBars()
	if len(bars.Runs) == 0 || bars.Margin < 1 || len(bars.Bars) == 0 {
		t.Fatalf("committed noise bars: %d runs, margin %v, %d lines", len(bars.Runs), bars.Margin, len(bars.Bars))
	}
	for line, shapes := range bars.Bars {
		for shape, metrics := range shapes {
			for _, metric := range []string{MetricCPU, MetricMemory} {
				if bar, ok := metrics[metric]; !ok || bar < 0 {
					t.Errorf("%s %s: %s bar %v (present %v)", line, shape, metric, bar, ok)
				}
			}
		}
	}
}
