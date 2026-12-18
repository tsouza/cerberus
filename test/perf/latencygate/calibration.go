package latencygate

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
)

// Calibration is what a set of calibration runs says about the decision rule.
//
// A calibration run is a gate run whose base and head are the same build of
// main, so every change it reports is the measurement's own noise: the rule
// the gate judges with has to call each of those shapes unchanged or
// unstable. A metric is judged when its threshold is within the cut-off, and
// a judged metric is a false positive when its change passes both its own
// threshold and the floor. So at a cut-off u the floor has to reach F(u), the
// largest change among the judged metrics whose change passed their own
// threshold (the misses of the bootstrap threshold), and F grows with u: a
// higher cut-off judges noisier shapes and the floor has to grow with them.
//
// DeriveRule takes the highest cut-off below target whose floor also stays
// below target, the smallest change the gate is required to catch: then a
// judged shape's bar, the larger of its threshold and the floor, is below
// target, so its regression of that size passes both.
type Calibration struct {
	// Rule is the derived rule: UnstableCutoff is the highest threshold any
	// observation showed, below the target, at which F stays below the
	// target too, and Floor is F there.
	Rule Rule
	// Runs is the number of distinct calibration runs, Reports the number
	// of reports (one per run and server) and Observations the number of
	// metric judgments read from them (CPU and memory of every shape both
	// builds answered with ClickHouse work to compare).
	Runs, Reports, Observations int
	// Unstable is how many of the observations Rule calls unstable, and
	// Covered how many judged ones changed by more than their own threshold
	// and are held unchanged by the floor alone.
	Unstable, Covered int
	// MaxChange is the largest change of any observation, judged or not.
	MaxChange float64
}

// errNotCalibration is a report that compares two different builds: its
// changes are not the measurement's noise alone.
var errNotCalibration = errors.New("not a calibration run: the base and the head are different builds")

// observation is one metric judgment on the log scale.
type observation struct{ change, threshold float64 }

// observations reads every judged metric of calibration reports, and the
// number of distinct runs they came from.
func observations(reports []Report) ([]observation, int, error) {
	if len(reports) == 0 {
		return nil, 0, errors.New("no calibration report")
	}
	runs := map[string]bool{}
	var obs []observation
	for _, r := range reports {
		if r.Base.SHA == "" || r.Base.SHA != r.Head.SHA {
			return nil, 0, fmt.Errorf("run %s on ClickHouse %s (base %s, head %s): %w", r.Run, r.ClickHouse, r.Base.SHA, r.Head.SHA, errNotCalibration)
		}
		runs[r.Run] = true
		for _, s := range r.Shapes {
			if s.Base.Refused || s.Head.Refused {
				continue
			}
			for _, j := range []Judgment{s.CPU, s.Memory} {
				if j.Verdict == VerdictUnjudged {
					continue
				}
				obs = append(obs, observation{change: math.Abs(math.Log1p(j.Change)), threshold: math.Log1p(j.Threshold)})
			}
		}
	}
	if len(obs) == 0 {
		return nil, 0, errors.New("the calibration reports hold no judged measurement")
	}
	return obs, len(runs), nil
}

// FloorAt is F at each cut-off of cutoffs (relative changes): the floor the
// calibration reports need for no judged shape to be a false positive, and
// how many of their observations the cut-off judges.
func FloorAt(reports []Report, cutoffs []float64) (floors []float64, judged []int, total int, err error) {
	obs, _, err := observations(reports)
	if err != nil {
		return nil, nil, 0, err
	}
	for _, c := range cutoffs {
		u := math.Log1p(c)
		f, n := 0.0, 0
		for _, o := range obs {
			if o.threshold > u {
				continue
			}
			n++
			if o.change > o.threshold {
				f = max(f, o.change)
			}
		}
		floors = append(floors, math.Expm1(f))
		judged = append(judged, n)
	}
	return floors, judged, len(obs), nil
}

// DeriveRule reads the decision rule off calibration reports for a gate that
// has to catch a change of target (a relative change: 0.1 is 10%).
func DeriveRule(reports []Report, target float64) (Calibration, error) {
	obs, runs, err := observations(reports)
	if err != nil {
		return Calibration{}, err
	}
	cutoff, floor, ok := deriveLog(obs, math.Log1p(target))
	if !ok {
		return Calibration{}, fmt.Errorf("no cut-off keeps the floor below %.1f%%: the least noisy shapes alone need a floor of %.1f%%",
			100*target, 100*math.Expm1(floor))
	}
	c := Calibration{
		Rule:         Rule{Floor: math.Expm1(floor), UnstableCutoff: math.Expm1(cutoff)},
		Runs:         runs,
		Reports:      len(reports),
		Observations: len(obs),
	}
	for _, o := range obs {
		c.MaxChange = max(c.MaxChange, math.Expm1(o.change))
		switch {
		case o.threshold > cutoff:
			c.Unstable++
		case o.change > o.threshold:
			c.Covered++
		}
	}
	return c, nil
}

// deriveLog is the cut-off and the floor on the log scale: the highest
// observed threshold u below target at which F(u) < target, and F(u). F only steps up at
// an observation's threshold, so it is swept in threshold order. ok is false
// when F already reaches target at the lowest threshold; floor is then F
// there.
func deriveLog(obs []observation, target float64) (cutoff, floor float64, ok bool) {
	sorted := slices.Clone(obs)
	slices.SortFunc(sorted, func(a, b observation) int { return cmp.Compare(a.threshold, b.threshold) })
	f := 0.0
	for i := 0; i < len(sorted); {
		u := sorted[i].threshold
		// A judged shape's bar is at least its own threshold: past target,
		// a judged shape could not catch a change of target.
		if u >= target {
			break
		}
		next := f
		// Every observation at threshold u is judged together.
		for ; i < len(sorted) && sorted[i].threshold == u; i++ {
			if sorted[i].change > sorted[i].threshold {
				next = max(next, sorted[i].change)
			}
		}
		if next >= target {
			if !ok {
				return 0, next, false
			}
			return cutoff, f, true
		}
		cutoff, f, ok = u, next, true
	}
	return cutoff, f, ok
}

// Verdicts is how many of the calibration reports' shapes rule judges each
// way: a rule the calibration supports judges none regressed or improved.
func Verdicts(reports []Report, rule Rule) map[string]int {
	counts := map[string]int{}
	for _, r := range reports {
		for _, s := range r.Shapes {
			counts[ShapeVerdict(s.Base, s.Head, rejudge(s.CPU, rule), rejudge(s.Memory, rule))]++
		}
	}
	return counts
}

// rejudge applies rule to a judgment's own change and threshold.
func rejudge(j Judgment, rule Rule) Judgment {
	if j.Verdict != VerdictUnjudged {
		j.Verdict = rule.verdict(math.Log1p(j.Change), math.Log1p(j.Threshold))
	}
	return j
}
