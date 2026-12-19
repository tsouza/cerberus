package latencygate

import (
	"errors"
	"math"
	"testing"
)

// calibrationReport is one A/A report whose shapes carry the given CPU
// judgments (change, threshold) and no memory to compare.
func calibrationReport(run string, cpu ...[2]float64) Report {
	r := Report{Run: run, ClickHouse: "26.8", Base: Build{SHA: "abc"}, Head: Build{SHA: "abc"}}
	for _, j := range cpu {
		r.Shapes = append(r.Shapes, ShapeResult{
			CPU:    Judgment{Change: j[0], Threshold: j[1], Verdict: VerdictUnchanged},
			Memory: Judgment{Verdict: VerdictUnjudged},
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
	counts := Verdicts(reports, c.Rule)
	if counts[VerdictRegressed] != 0 || counts[VerdictImproved] != 0 {
		t.Fatalf("the derived rule judges the calibration runs %v, want nothing changed", counts)
	}
	// The same runs under a rule with no floor judge the misses changed.
	if counts := Verdicts(reports, Rule{UnstableCutoff: c.Rule.UnstableCutoff}); counts[VerdictRegressed]+counts[VerdictImproved] != 2 {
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
// calibration measures what a rule catches: a regression moves each judged
// shape's own change, noise included, and leaves its threshold; a shape past
// the cut-off is not judged at any size.
func TestDetectionPower_AddsTheRegressionToEachJudgedShape(t *testing.T) {
	reports := []Report{calibrationReport(
		"1",
		// Noise pulls a 5% regression down to 2.9%, under the 5% floor.
		[2]float64{-0.02, 0.01},
		// Noise pushes it to 6.05%, past the floor.
		[2]float64{0.01, 0.01},
		// Past the 3% cut-off: unstable whatever it moves by.
		[2]float64{0, 0.04},
	)}
	powers, err := DetectionPower(reports, Rule{Floor: 0.05, UnstableCutoff: 0.03}, []float64{0.05})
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
