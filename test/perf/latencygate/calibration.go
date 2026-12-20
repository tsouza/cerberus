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
// ClickHouse CPU, whose noise is continuous. DetectionPower measures it off
// the calibration runs.
//
// A metric past the cut-off is noisy: its own threshold understates what its
// change does across runs, so it is judged against a noisy bar instead
// (Rule.bar). NoisyScale and DeriveNoiseBars read that bar's two parts off
// the same runs, DeriveMargin checks it against runs the bars never saw, and
// ShapesPower names the regression each shape's bar lets through.
type Calibration struct {
	// Rule is the derived rule: UnstableCutoff is the highest threshold any
	// observation showed, below the target, at which F stays below the
	// target too, and Floor is F there. Its NoisyThresholdScale is
	// NoisyScale's.
	Rule Rule
	// Runs is the number of distinct calibration runs, Reports the number
	// of reports (one per run and server) and Observations the number of
	// metric judgments read from them (CPU and memory of every shape both
	// builds answered with ClickHouse work to compare).
	Runs, Reports, Observations int
	// Unstable is how many of the observations are noisy (past Rule's
	// cut-off), and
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

// observation is one metric judgment on the log scale: the run, line and
// shape it came from, the metric, its signed change and its threshold.
type observation struct {
	run, line, shape  string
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
				obs = append(obs, observation{
					run: r.Run, line: r.ClickHouse, shape: s.ID, metric: m.name,
					change: math.Log1p(m.j.Change), threshold: math.Log1p(m.j.Threshold),
				})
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
	c.Rule.NoisyThresholdScale = noisyScale(obs, c.Rule)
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

// Verdicts is how many of the calibration reports' shapes rule and bars
// judge each way: a rule the calibration supports judges none regressed or
// improved.
func Verdicts(reports []Report, rule Rule, bars NoiseBars) map[string]int {
	counts := map[string]int{}
	for _, r := range reports {
		for _, s := range r.Shapes {
			cpu := rejudge(s.CPU, rule, bars.For(r.ClickHouse, s.ID, MetricCPU))
			memory := rejudge(s.Memory, rule, bars.For(r.ClickHouse, s.ID, MetricMemory))
			counts[ShapeVerdict(s.Base, s.Head, cpu, memory)]++
		}
	}
	return counts
}

// rejudge applies rule and the shape's noise bar to a judgment's own change
// and threshold.
func rejudge(j Judgment, rule Rule, noiseBar float64) Judgment {
	if j.Verdict == VerdictUnjudged || j.Verdict == VerdictNewWork {
		return j
	}
	return rule.judge(j, math.Log1p(j.Change), math.Log1p(j.Threshold), noiseBar)
}

// observationVerdict is the verdict rule and the noise bar (relative) give
// an observation whose change is moved by shift on the log scale.
func (o observation) verdict(rule Rule, noiseBar, shift float64) string {
	return rule.judge(Judgment{}, o.change+shift, o.threshold, noiseBar).Verdict
}

// NoisyScale is the NoisyThresholdScale the calibration reports need under
// rule's cut-off: the largest ratio of a noisy observation's change to its
// own threshold, both on the log scale, so no noisy observation passes its
// threshold scaled by it. 0 when no observation is noisy.
func NoisyScale(reports []Report, rule Rule) (float64, error) {
	obs, _, err := observations(reports)
	if err != nil {
		return 0, err
	}
	return noisyScale(obs, rule), nil
}

func noisyScale(obs []observation, rule Rule) float64 {
	scale := 0.0
	for _, o := range obs {
		if o.threshold > math.Log1p(rule.UnstableCutoff) {
			scale = max(scale, math.Abs(o.change)/o.threshold)
		}
	}
	return scale
}

// DeriveNoiseBars is each shape's noise bar from calibration reports: its
// largest change, either way, on the log scale, times margin.
func DeriveNoiseBars(reports []Report, margin float64) (NoiseBars, error) {
	obs, _, err := observations(reports)
	if err != nil {
		return NoiseBars{}, err
	}
	b := noiseBars(obs, margin)
	for _, r := range reports {
		if !slices.Contains(b.Runs, r.Run) {
			b.Runs = append(b.Runs, r.Run)
		}
	}
	slices.Sort(b.Runs)
	return b, nil
}

func noiseBars(obs []observation, margin float64) NoiseBars {
	b := NoiseBars{Margin: margin, Bars: map[string]map[string]map[string]float64{}}
	for _, o := range obs {
		if b.Bars[o.line] == nil {
			b.Bars[o.line] = map[string]map[string]float64{}
		}
		if b.Bars[o.line][o.shape] == nil {
			b.Bars[o.line][o.shape] = map[string]float64{}
		}
		bar := math.Ceil(math.Expm1(margin*math.Abs(o.change))/barResolution) * barResolution
		b.Bars[o.line][o.shape][o.metric] = max(b.Bars[o.line][o.shape][o.metric], bar)
	}
	return b
}

// barResolution is the step a noise bar is rounded up to, so the committed
// file stays readable; rounding up keeps every bar at or past the change it
// was read from.
const barResolution = 1e-4

// HeldOut is how one noise-bar margin fares when each calibration run is
// judged by the scale and the bars the other runs give: the false positives
// (observations judged regressed or improved) a run the bars never saw shows.
type HeldOut struct {
	Margin float64
	// FalsePositives counts the observations judged changed, and Reports
	// the reports (run and line) holding at least one.
	FalsePositives, Reports int
}

// DeriveMargin picks the noise bars' margin: the smallest of margins under
// which every calibration run, judged by the NoisyScale and the noise bars
// the other runs alone give, shows no false positive. A margin the runs
// themselves set cannot be checked against them, since a shape's bar is never
// below its own largest change; holding each run out measures what a run the
// bars never saw, a pull request's, will show. ok is false when no margin of
// margins holds.
func DeriveMargin(reports []Report, rule Rule, margins []float64) (margin float64, table []HeldOut, ok bool, err error) {
	obs, _, err := observations(reports)
	if err != nil {
		return 0, nil, false, err
	}
	byRun := map[string][]observation{}
	for _, o := range obs {
		byRun[o.run] = append(byRun[o.run], o)
	}
	for _, m := range margins {
		h := HeldOut{Margin: m}
		for run, held := range byRun {
			others := slices.DeleteFunc(slices.Clone(obs), func(o observation) bool { return o.run == run })
			heldRule := rule
			heldRule.NoisyThresholdScale = noisyScale(others, rule)
			bars := noiseBars(others, m)
			flagged := map[string]bool{}
			for _, o := range held {
				if v := o.verdict(heldRule, bars.For(o.line, o.shape, o.metric), 0); v == VerdictRegressed || v == VerdictImproved {
					h.FalsePositives++
					flagged[o.line] = true
				}
			}
			h.Reports += len(flagged)
		}
		table = append(table, h)
		if h.FalsePositives == 0 && !ok {
			margin, ok = m, true
		}
	}
	return margin, table, ok, nil
}

// Power is how a rule would judge one metric of the calibration runs'
// shapes under a regression of Change added to every one of them.
type Power struct {
	Metric string
	Change float64
	// Observations is the metric's observations, Judged how many of them
	// are quiet (within the cut-off), and Caught how many of all of them,
	// quiet or noisy, the regression on top of the observation's own change
	// makes regressed.
	Observations, Judged, Caught int
}

// DetectionPower is how often rule and bars would catch a regression of
// each of changes (relative changes), per metric, CPU first. A regression
// that scales every request of a shape by the same factor moves each pair's
// log ratio, and so the median, by ln(1+change), and leaves the threshold,
// read off the ratios with their median taken out, where it was: so an
// observation of a calibration run shows what the same shape measures under
// that regression.
func DetectionPower(reports []Report, rule Rule, bars NoiseBars, changes []float64) ([]Power, error) {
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
				if o.threshold <= math.Log1p(rule.UnstableCutoff) {
					p.Judged++
				}
				if o.verdict(rule, bars.For(o.line, o.shape, o.metric), math.Log1p(change)) == VerdictRegressed {
					p.Caught++
				}
			}
			out = append(out, p)
		}
	}
	return out, nil
}

// ShapePower is how large a regression of one metric of one shape on one
// line the gate catches: Detectable is the smallest of the sizes tried that
// the rule and bars judge regressed in at least the asked share of the
// shape's calibration observations, and 0 when none of them is.
type ShapePower struct {
	Line, Shape, Metric string
	Observations        int
	Detectable          float64
}

// ShapesPower is ShapePower for every line, shape and metric the calibration
// reports measured, sorted by line, shape and metric. sizes are tried in
// ascending order.
func ShapesPower(reports []Report, rule Rule, bars NoiseBars, sizes []float64, share float64) ([]ShapePower, error) {
	obs, _, err := observations(reports)
	if err != nil {
		return nil, err
	}
	type key struct{ line, shape, metric string }
	byKey := map[key][]observation{}
	for _, o := range obs {
		k := key{o.line, o.shape, o.metric}
		byKey[k] = append(byKey[k], o)
	}
	out := make([]ShapePower, 0, len(byKey))
	for k, os := range byKey {
		p := ShapePower{Line: k.line, Shape: k.shape, Metric: k.metric, Observations: len(os)}
		bar := bars.For(k.line, k.shape, k.metric)
		for _, size := range sizes {
			caught := 0
			for _, o := range os {
				if o.verdict(rule, bar, math.Log1p(size)) == VerdictRegressed {
					caught++
				}
			}
			if float64(caught) >= share*float64(len(os)) {
				p.Detectable = size
				break
			}
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b ShapePower) int {
		return cmp.Or(cmp.Compare(a.Line, b.Line), cmp.Compare(a.Shape, b.Shape), cmp.Compare(a.Metric, b.Metric))
	})
	return out, nil
}
