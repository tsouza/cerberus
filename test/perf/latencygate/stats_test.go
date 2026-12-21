package latencygate

import (
	"math"
	"testing"
)

// testRule is a decision rule with round numbers, so each case below reads
// against it directly: a 10% floor, a 20% unstable cut-off, and a noisy
// change counted past twice its threshold.
var testRule = Rule{Floor: 0.10, UnstableCutoff: 0.20, NoisyThresholdScale: 2}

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
	j := Judge(quiet, quiet, "identical", testRule, 0)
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
	if j := Judge(quiet, scaled(quiet, up), "up", testRule, 0); j.Verdict != VerdictRegressed || math.Abs(j.Change-0.5) > 0.02 {
		t.Fatalf("head 1.5x base: %+v, want regressed at about +50%%", j)
	}
	if j := Judge(quiet, scaled(quiet, down), "down", testRule, 0); j.Verdict != VerdictImproved {
		t.Fatalf("head base/1.5: %+v, want improved", j)
	}
}

func TestJudge_AChangeUnderTheFloorIsUnchanged(t *testing.T) {
	factors := make([]float64, len(steady))
	for i, f := range steady {
		factors[i] = 1.05 * f
	}
	j := Judge(quiet, scaled(quiet, factors), "small", testRule, 0)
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
	j := Judge(quiet, scaled(quiet, noisy), "noisy", testRule, 0)
	if j.Verdict != VerdictUnstable || j.Threshold <= testRule.UnstableCutoff {
		t.Fatalf("swinging pairs: %+v, want unstable with a threshold above %v", j, testRule.UnstableCutoff)
	}
}

func TestJudge_APairWithNoWorkIsUnjudged(t *testing.T) {
	head := append([]float64(nil), quiet...)
	head[3] = 0
	if j := Judge(quiet, head, "zero", testRule, 0); j.Verdict != VerdictUnjudged {
		t.Fatalf("a pair with no ClickHouse work: %+v, want unjudged", j)
	}
}

func TestJudge_TheSeedFixesTheThreshold(t *testing.T) {
	factors := []float64{1.1, 0.95, 1.2, 1.0, 0.9, 1.15, 1.05, 0.97}
	a := Judge(quiet, scaled(quiet, factors), "shape/cpu", testRule, 0)
	b := Judge(quiet, scaled(quiet, factors), "shape/cpu", testRule, 0)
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
	Judge(quiet, quiet[:7], "unpaired", testRule, 0)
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
	if j := Judge(none, quiet, "new", testRule, 0); j.Verdict != VerdictNewWork {
		t.Fatalf("the head charging CPU where the base charged none: %+v, want new work", j)
	}
	if j := Judge(quiet, none, "gone", testRule, 0); j.Verdict != VerdictUnjudged {
		t.Fatalf("the head charging none: %+v, want unjudged", j)
	}
}

// TestJudge_ANoisyChangePastItsNoisyBarIsRegressed pins #4963: a metric
// past the cut-off is judged against its noisy bar, not reported unstable
// however far it moved, so a real regression on a noisy shape is one the
// failing gate acts on.
func TestJudge_ANoisyChangePastItsNoisyBarIsRegressed(t *testing.T) {
	// Pairs swinging around a 3x median: noisy, far past twice the
	// threshold and the floor.
	swinging := []float64{1.8, 4.8, 2.1, 4.5, 3.0, 3.0, 1.95, 4.65}
	j := Judge(quiet, scaled(quiet, swinging), "moved", testRule, 0)
	if j.Threshold <= testRule.UnstableCutoff {
		t.Fatalf("threshold %v is within the cut-off, so the noisy rule is not what this case tests", j.Threshold)
	}
	if j.Verdict != VerdictRegressed || !j.PastBar {
		t.Fatalf("a noisy 3x: %+v, want regressed", j)
	}
	if verdictRank[j.Verdict] >= verdictRank[VerdictUnstable] || !Failing(j.Verdict) {
		t.Fatalf("verdict %q does not rank above unstable, or does not fail the gate", j.Verdict)
	}
	// The same pairs under a shape noise bar past their change: unstable.
	if j := Judge(quiet, scaled(quiet, swinging), "moved", testRule, 3); j.Verdict != VerdictUnstable {
		t.Fatalf("a noisy 3x inside a +300%% shape noise bar: %+v, want unstable", j)
	}
}

// TestJudge_ANoisyChangeUnderTheFloorIsUnstable pins the other half of
// #4963: a noisy shape that did not move past the floor stays unstable.
func TestJudge_ANoisyChangeUnderTheFloorIsUnstable(t *testing.T) {
	noisy := []float64{0.6, 1.6, 0.7, 1.5, 0.6, 1.6, 0.65, 1.55}
	j := Judge(quiet, scaled(quiet, noisy), "noisy", testRule, 0)
	if j.Verdict != VerdictUnstable || math.Abs(j.Change) >= testRule.Floor {
		t.Fatalf("noise around no change: %+v, want unstable with a change under the floor", j)
	}
}

// TestJudge_PastBarIsSetForAnUnstableShapeThatMovedPastBoth pins the field
// the report script lists an unstable shape by: a noisy change past its
// threshold and the floor but inside its noisy bar.
func TestJudge_PastBarIsSetForAnUnstableShapeThatMovedPastBoth(t *testing.T) {
	// Pairs swinging around a 1.5x median: noisy, past the threshold and
	// the floor, inside twice the threshold.
	swinging := []float64{1.1, 1.9, 1.2, 1.8, 1.5, 1.5, 1.15, 1.85}
	j := Judge(quiet, scaled(quiet, swinging), "moved", testRule, 0)
	if j.Verdict != VerdictUnstable || !j.PastBar || j.Bar <= j.Change {
		t.Fatalf("a noisy 1.5x: %+v, want unstable, past its threshold and the floor, inside its noisy bar", j)
	}
	small := make([]float64, len(steady))
	for i, f := range steady {
		small[i] = 1.05 * f
	}
	if j := Judge(quiet, scaled(quiet, small), "small", testRule, 0); j.PastBar {
		t.Fatalf("a steady +5%% under a 10%% floor: %+v, want not past its bar", j)
	}
	if j := Judge(quiet, scaled(quiet, []float64{1.5, 1.5, 1.5, 1.5, 1.5, 1.5, 1.5, 1.5}), "up", testRule, 0); j.Verdict != VerdictRegressed || !j.PastBar {
		t.Fatalf("a steady 1.5x: %+v, want regressed and past its bar", j)
	}
}

// TestRuleBar pins the bar each kind of metric is judged against, on the
// log scale: a quiet one's is the larger of its threshold and the floor, a
// noisy one's the largest of the scaled threshold, the floor and the
// shape's noise bar.
func TestRuleBar(t *testing.T) {
	log := math.Log1p
	for _, c := range []struct {
		name             string
		threshold, noise float64
		want             float64
		wantNoisy        bool
	}{
		{"quiet, under the floor", log(0.05), 0, log(0.10), false},
		{"quiet, the threshold past the floor", log(0.15), 0, log(0.15), false},
		{"noisy, the scaled threshold", log(0.25), 0, 2 * log(0.25), true},
		{"noisy, the shape's noise bar", log(0.25), 1.0, math.Log(2), true},
	} {
		if got, noisy := testRule.bar(c.threshold, c.noise); !near(got, c.want) || noisy != c.wantNoisy {
			t.Errorf("%s: bar %v noisy %v, want %v %v", c.name, got, noisy, c.want, c.wantNoisy)
		}
	}
}
