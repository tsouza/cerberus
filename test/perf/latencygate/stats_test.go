package latencygate

import (
	"math"
	"testing"
)

// testRule is a decision rule with round numbers, so each case below reads
// against it directly: a 10% floor, a 20% unstable cut-off.
var testRule = Rule{Floor: 0.10, UnstableCutoff: 0.20}

// scaled is base with every element multiplied by the matching factor.
func scaled(base, factors []float64) []float64 {
	out := make([]float64, len(base))
	for i := range base {
		out[i] = base[i] * factors[i]
	}
	return out
}

// quiet is eight pairs' base measurements, and steady is the pairs' ratio
// noise: within ±1%, well under the 10% floor.
var (
	quiet  = []float64{100, 102, 98, 101, 99, 103, 97, 100}
	steady = []float64{1.00, 1.01, 0.99, 1.005, 0.995, 1.01, 0.99, 1.00}
)

func TestJudge_IdenticalPairsAreUnchanged(t *testing.T) {
	j := Judge(quiet, quiet, "identical", testRule)
	if j.Verdict != VerdictUnchanged || j.Change != 0 || j.Threshold != 0 {
		t.Fatalf("identical pairs: %+v, want unchanged with no change and no threshold", j)
	}
}

func TestJudge_AChangeAboveTheFloorAndTheThresholdIsJudged(t *testing.T) {
	up := make([]float64, len(steady))
	down := make([]float64, len(steady))
	for i, f := range steady {
		up[i], down[i] = 1.5*f, f/1.5
	}
	if j := Judge(quiet, scaled(quiet, up), "up", testRule); j.Verdict != VerdictRegressed || math.Abs(j.Change-0.5) > 0.02 {
		t.Fatalf("head 1.5x base: %+v, want regressed at about +50%%", j)
	}
	if j := Judge(quiet, scaled(quiet, down), "down", testRule); j.Verdict != VerdictImproved {
		t.Fatalf("head base/1.5: %+v, want improved", j)
	}
}

func TestJudge_AChangeUnderTheFloorIsUnchanged(t *testing.T) {
	factors := make([]float64, len(steady))
	for i, f := range steady {
		factors[i] = 1.05 * f
	}
	j := Judge(quiet, scaled(quiet, factors), "small", testRule)
	if j.Change <= j.Threshold {
		t.Fatalf("a steady +5%%: change %v not above its threshold %v, so the floor is not what this case tests", j.Change, j.Threshold)
	}
	if j.Verdict != VerdictUnchanged {
		t.Fatalf("a steady +5%% under a 10%% floor: %+v, want unchanged", j)
	}
}

func TestJudge_NoiseAboveTheCutoffIsUnstable(t *testing.T) {
	// Ratios swinging between 0.6 and 1.6: the median moves by far more
	// than the 20% cut-off under resampling.
	noisy := []float64{0.6, 1.6, 0.7, 1.5, 0.6, 1.6, 0.65, 1.55}
	j := Judge(quiet, scaled(quiet, noisy), "noisy", testRule)
	if j.Verdict != VerdictUnstable || j.Threshold <= testRule.UnstableCutoff {
		t.Fatalf("swinging pairs: %+v, want unstable with a threshold above %v", j, testRule.UnstableCutoff)
	}
}

func TestJudge_APairWithNoWorkIsUnjudged(t *testing.T) {
	head := append([]float64(nil), quiet...)
	head[3] = 0
	if j := Judge(quiet, head, "zero", testRule); j.Verdict != VerdictUnjudged {
		t.Fatalf("a pair with no ClickHouse work: %+v, want unjudged", j)
	}
}

func TestJudge_TheSeedFixesTheThreshold(t *testing.T) {
	factors := []float64{1.1, 0.95, 1.2, 1.0, 0.9, 1.15, 1.05, 0.97}
	a := Judge(quiet, scaled(quiet, factors), "shape/cpu", testRule)
	b := Judge(quiet, scaled(quiet, factors), "shape/cpu", testRule)
	if a != b {
		t.Fatalf("the same pairs and seed judged twice: %+v then %+v", a, b)
	}
}

func TestJudge_UnpairedMeasurementsPanic(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("Judge accepted 8 base and 7 head measurements")
		}
	}()
	Judge(quiet, quiet[:7], "unpaired", testRule)
}

func TestShapeVerdict(t *testing.T) {
	answers, refuses := Side{Status: 200}, Side{Status: 422, Refused: true}
	regressed, unstable, unchanged := Judgment{Verdict: VerdictRegressed}, Judgment{Verdict: VerdictUnstable}, Judgment{Verdict: VerdictUnchanged}
	for _, c := range []struct {
		name        string
		base, head  Side
		cpu, memory Judgment
		want        string
	}{
		{"a new refusal outranks every cost", answers, refuses, unchanged, unchanged, VerdictNewRefusal},
		{"a lifted refusal", refuses, answers, unchanged, unchanged, VerdictRefusalLifted},
		{"both refuse alike", refuses, refuses, unchanged, unchanged, VerdictBothRefuse},
		{"a refusal that became a timeout", refuses, Side{Status: 504, Refused: true}, unchanged, unchanged, VerdictRefusalChanged},
		{"new work outranks a regression", answers, answers, Judgment{Verdict: VerdictNewWork}, regressed, VerdictNewWork},
		{"memory regressed, CPU unchanged", answers, answers, unchanged, regressed, VerdictRegressed},
		{"CPU regressed, memory unstable", answers, answers, regressed, unstable, VerdictRegressed},
		{"unstable outranks unchanged", answers, answers, unchanged, unstable, VerdictUnstable},
	} {
		if got := ShapeVerdict(c.base, c.head, c.cpu, c.memory); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestJudge_WorkWhereTheBaseHadNoneIsNewWork(t *testing.T) {
	none := make([]float64, len(quiet))
	if j := Judge(none, quiet, "new", testRule); j.Verdict != VerdictNewWork {
		t.Fatalf("the head charging CPU where the base charged none: %+v, want new work", j)
	}
	if j := Judge(quiet, none, "gone", testRule); j.Verdict != VerdictUnjudged {
		t.Fatalf("the head charging none: %+v, want unjudged", j)
	}
}

// TestJudge_PastBarIsSetForAnUnstableShapeThatMovedPastBoth pins the field
// the report script lists an unstable shape by: the verdict alone cannot
// say whether a noisy shape's change passed its threshold and the floor.
func TestJudge_PastBarIsSetForAnUnstableShapeThatMovedPastBoth(t *testing.T) {
	// Pairs swinging around a 2x median: unstable, but far past both bars.
	swinging := []float64{1.2, 3.2, 1.4, 3.0, 2.0, 2.0, 1.3, 3.1}
	if j := Judge(quiet, scaled(quiet, swinging), "moved", testRule); j.Verdict != VerdictUnstable || !j.PastBar {
		t.Fatalf("a noisy 2x: %+v, want unstable and past its bar", j)
	}
	noisy := []float64{0.6, 1.6, 0.7, 1.5, 0.6, 1.6, 0.65, 1.55}
	if j := Judge(quiet, scaled(quiet, noisy), "noisy", testRule); j.Verdict != VerdictUnstable || j.PastBar {
		t.Fatalf("noise around no change: %+v, want unstable and not past its bar", j)
	}
	small := make([]float64, len(steady))
	for i, f := range steady {
		small[i] = 1.05 * f
	}
	if j := Judge(quiet, scaled(quiet, small), "small", testRule); j.PastBar {
		t.Fatalf("a steady +5%% under a 10%% floor: %+v, want not past its bar", j)
	}
	if j := Judge(quiet, scaled(quiet, []float64{1.5, 1.5, 1.5, 1.5, 1.5, 1.5, 1.5, 1.5}), "up", testRule); j.Verdict != VerdictRegressed || !j.PastBar {
		t.Fatalf("a steady 1.5x: %+v, want regressed and past its bar", j)
	}
}
