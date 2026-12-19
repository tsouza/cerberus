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
// below target, the smallest change the gate is meant to catch: then a
// judged shape's bar, the larger of its threshold and the floor, is below
// target. That makes target the size at which a judged shape's regression
// starts to be caught, not one it is sure to be: a regression of target is
// measured with the run's noise on top, so it passes the bar only when that
// noise does not pull it back below the floor, about half the time on
// ClickHouse CPU, whose noise is continuous. A shape past the cut-off is not
// judged at any size. DetectionPower measures both off the calibration runs.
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

// The metrics a shape is judged on.
const (
	MetricCPU    = "cpu"
	MetricMemory = "memory"
)

// observation is one metric judgment on the log scale: the metric, its
// signed change and its threshold.
type observation struct {
	metric            string
	change, threshold float64
}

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
			for _, m := range []struct {
				name string
				j    Judgment
			}{{MetricCPU, s.CPU}, {MetricMemory, s.Memory}} {
				if m.j.Verdict == VerdictUnjudged {
					continue
				}
				obs = append(obs, observation{metric: m.name, change: math.Log1p(m.j.Change), threshold: math.Log1p(m.j.Threshold)})
			}
		}
	}
	if len(obs) == 0 {
		return nil, 0, errors.New("the calibration reports hold no judged measurement")
	}
	return obs, len(runs), nil
}

// missed reports whether the observation's change passed its own threshold:
// with the same build on both sides, a miss of the bootstrap threshold.
func (o observation) missed() bool { return math.Abs(o.change) > o.threshold }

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
			if o.missed() {
				f = max(f, math.Abs(o.change))
			}
		}
		floors = append(floors, math.Expm1(f))
		judged = append(judged, n)
	}
	return floors, judged, len(obs), nil
}

// DeriveRule reads the decision rule off calibration reports for a gate
// meant to catch a change of target (a relative change: 0.1 is 10%).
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
		c.MaxChange = max(c.MaxChange, math.Expm1(math.Abs(o.change)))
		switch {
		case o.threshold > cutoff:
			c.Unstable++
		case o.missed():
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
			if sorted[i].missed() {
				next = max(next, math.Abs(sorted[i].change))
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
		change, threshold := math.Log1p(j.Change), math.Log1p(j.Threshold)
		j.Verdict, j.PastBar = rule.verdict(change, threshold), rule.pastBar(change, threshold)
	}
	return j
}

// Power is how a rule would judge one metric of the calibration runs'
// shapes under a regression of Change added to every one of them.
type Power struct {
	Metric string
	Change float64
	// Observations is the metric's judged observations, Judged how many of
	// them the rule's cut-off judges, and Caught how many of those the
	// regression, on top of the observation's own change, makes regressed.
	Observations, Judged, Caught int
}

// DetectionPower is how often rule would catch a regression of each of
// changes (relative changes), per metric, CPU first. A regression that
// scales every request of a shape by the same factor moves each pair's log
// ratio, and so the median, by ln(1+change), and leaves the threshold,
// read off the ratios with their median taken out, where it was: so an
// observation of a calibration run shows what the same shape measures under
// that regression.
func DetectionPower(reports []Report, rule Rule, changes []float64) ([]Power, error) {
	obs, _, err := observations(reports)
	if err != nil {
		return nil, err
	}
	var out []Power
	for _, metric := range []string{MetricCPU, MetricMemory} {
		for _, change := range changes {
			p := Power{Metric: metric, Change: change}
			for _, o := range obs {
				if o.metric != metric {
					continue
				}
				p.Observations++
				if o.threshold > math.Log1p(rule.UnstableCutoff) {
					continue
				}
				p.Judged++
				if rule.verdict(o.change+math.Log1p(change), o.threshold) == VerdictRegressed {
					p.Caught++
				}
			}
			out = append(out, p)
		}
	}
	return out, nil
}
