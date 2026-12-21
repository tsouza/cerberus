package latencygate

import (
	"fmt"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"slices"
)

// The decision rule's constants. A shape's metric is judged from its timed
// pairs' log ratios ln(head/base): their median is the change, and the
// bootstrap threshold is how far that median moves under resampling once
// the change is taken out, the run's own noise for that shape.
const (
	// bootstrapResamples is how many resamples the threshold is read from.
	bootstrapResamples = 2000
	// bootstrapQuantile is the share of resampled medians the threshold
	// sits above: a change inside it is one the run's own noise reaches.
	bootstrapQuantile = 0.99
)

// Verdicts a metric, and a shape, can carry.
const (
	VerdictRegressed = "regressed"
	VerdictImproved  = "improved"
	VerdictUnchanged = "unchanged"
	VerdictUnstable  = "unstable"
	// VerdictNewWork is a metric the head charges where the base charges
	// nothing in every pair: a ratio cannot say by how much.
	VerdictNewWork = "new work"
	// VerdictUnjudged is a metric with no ratio to judge: no ClickHouse work
	// on either side, or a pair with work on one side only while another
	// pair has it on both (a run whose statements the query log did not
	// attribute).
	VerdictUnjudged = "unjudged"
)

// Rule is the decision rule's calibrated part, all relative changes (0.1 is
// 10%). A metric whose bootstrap threshold is within UnstableCutoff is quiet:
// its change counts above both the threshold and Floor. A metric whose
// threshold passes UnstableCutoff is noisy: its change counts only above its
// noisy bar, the largest of the threshold scaled by NoisyThresholdScale (a
// multiplier, not a change), Floor, and the shape's own noise bar
// (NoiseBars), and short of it the metric is unstable.
type Rule struct {
	Floor          float64 `json:"floor"`
	UnstableCutoff float64 `json:"unstable_cutoff"`
	// NoisyThresholdScale is how many times its own threshold a noisy
	// metric's change has to pass, on the log scale.
	NoisyThresholdScale float64 `json:"noisy_threshold_scale"`
}

// Judgment is one metric of one shape: the medians of the timed runs on
// each side, the median paired ratio and its bootstrap threshold, both as
// relative changes, and the verdict the rule reads from them.
type Judgment struct {
	BaseMedian float64 `json:"base_median"`
	HeadMedian float64 `json:"head_median"`
	// Change is exp(median ln(head/base)) - 1: 0.25 is head 25% above base.
	Change float64 `json:"change"`
	// Threshold is exp(t) - 1 for the bootstrap threshold t on the log
	// scale.
	Threshold float64 `json:"threshold"`
	// Bar is the change the metric had to pass, either way, to be judged
	// regressed or improved: the larger of the threshold and the floor for
	// a quiet metric, the noisy bar for a noisy one.
	Bar     float64 `json:"bar"`
	Verdict string  `json:"verdict"`
	// PastBar is whether the change, either way, passes both the threshold
	// and the rule's floor. An unstable metric can be past them and still
	// inside its noisy bar: the report lists such a shape, so a large
	// change on a noisy shape is in front of the reader.
	PastBar bool `json:"past_bar"`
}

// Judge reads one metric's timed pairs. base[i] and head[i] are the i-th
// pair's two measurements; seed fixes the bootstrap's resampling so the same
// pairs always give the same threshold. noiseBar is the shape's own noise
// bar for the metric (NoiseBars.For), 0 when it has none.
func Judge(base, head []float64, seed string, rule Rule, noiseBar float64) Judgment {
	if len(base) != len(head) || len(base) == 0 {
		panic(fmt.Sprintf("latencygate.Judge: %d base and %d head measurements are not a set of pairs", len(base), len(head)))
	}
	j := Judgment{BaseMedian: median(base), HeadMedian: median(head), Verdict: VerdictUnjudged}
	if slices.Max(base) <= 0 && slices.Min(head) > 0 {
		j.Verdict = VerdictNewWork
		return j
	}
	logRatios := make([]float64, 0, len(base))
	for i := range base {
		if base[i] <= 0 || head[i] <= 0 {
			return j
		}
		logRatios = append(logRatios, math.Log(head[i]/base[i]))
	}
	change := median(logRatios)
	threshold := bootstrapThreshold(logRatios, change, seed)
	j.Change = math.Expm1(change)
	j.Threshold = math.Expm1(threshold)
	return rule.judge(j, change, threshold, noiseBar)
}

// judge sets j's bar, verdict and past-bar flag from its change and threshold
// on the log scale and the shape's noise bar (relative).
func (r Rule) judge(j Judgment, change, threshold, noiseBar float64) Judgment {
	bar, noisy := r.bar(threshold, noiseBar)
	j.Bar = math.Expm1(bar)
	j.PastBar = math.Abs(change) > max(threshold, math.Log1p(r.Floor))
	switch {
	case math.Abs(change) > bar && change > 0:
		j.Verdict = VerdictRegressed
	case math.Abs(change) > bar:
		j.Verdict = VerdictImproved
	case noisy:
		j.Verdict = VerdictUnstable
	default:
		j.Verdict = VerdictUnchanged
	}
	return j
}

// bar is the change, on the log scale, a metric with threshold (log scale)
// and the shape's noise bar (relative) has to pass either way, and whether
// the metric is noisy.
func (r Rule) bar(threshold, noiseBar float64) (bar float64, noisy bool) {
	floor := math.Log1p(r.Floor)
	if threshold <= math.Log1p(r.UnstableCutoff) {
		return max(threshold, floor), false
	}
	return max(threshold, r.NoisyThresholdScale*threshold, floor, math.Log1p(noiseBar)), true
}

// bootstrapThreshold is the bootstrapQuantile quantile of |median| over
// bootstrapResamples resamples, with replacement, of the log ratios centred
// on their median: the spread the median shows when the pairs differ only
// by their noise.
func bootstrapThreshold(logRatios []float64, center float64, seed string) float64 {
	residuals := make([]float64, len(logRatios))
	for i, r := range logRatios {
		residuals[i] = r - center
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(seed))
	// A seeded generator: the same pairs resample the same way on every run,
	// so a report's thresholds are reproducible from its measurements.
	rng := rand.New(rand.NewPCG(h.Sum64(), uint64(len(residuals)))) //nolint:gosec // a reproducible resample, not a secret
	sample := make([]float64, len(residuals))
	medians := make([]float64, bootstrapResamples)
	for b := range medians {
		for i := range sample {
			sample[i] = residuals[rng.IntN(len(residuals))]
		}
		medians[b] = math.Abs(median(sample))
	}
	slices.Sort(medians)
	return medians[int(math.Ceil(bootstrapQuantile*float64(len(medians))))-1]
}

// median is the middle value of xs, the mean of the two middle values when
// len(xs) is even. xs is not reordered.
func median(xs []float64) float64 {
	sorted := slices.Clone(xs)
	slices.Sort(sorted)
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

// GateRule is the rule the gate judges with, read off 20 calibration runs
// (DeriveRule) for a 10% target: the regression size the gate's bar is held
// under, below the bare-selector range histogram_quantile cost #4887 records
// (+12% ClickHouse CPU at the gate's scale for #4869 alone, #4928).
//
// The runs are latency-gate dispatches measuring main 97c806396 against
// itself, eight slices per server on 26.3 and 26.8, every one of the 1,651
// shapes measured in each: 50313145735, 50313151195, 50313157133,
// 50313163742, 50352024781, 50352030502, 50352036328, 50352042112,
// 50369770762, 50369776708, 50369781675, 50369787312, 50385238019,
// 50385251740, 50385265697, 50385278832, 50396095453, 50396110425,
// 50396123355 and 50396136106. Their 40 reports hold 126,960 CPU and memory
// observations; the largest change any of them shows is 79.9%. A run's
// reports are kept ReportRetentionDays (90) after it, so these expire around
// 2027-03-18; a calibration after that takes new runs.
//
// The floor each cut-off needs, and the share of observations it judges:
//
//	cut-off   1%     3%     5%     7.5%    10%     15%
//	judged    40.5%  52.4%  65.8%  76.1%   81.1%   86.6%
//	floor     5.01%  5.62%  9.28%  11.74%  12.06%  26.48%
//
// The highest cut-off whose floor stays below the target is 6.6408%, with a
// floor of 9.7954%. UnstableCutoff is that cut-off rounded down and Floor that
// floor rounded up, so the rounding never judges a calibration shape it
// would have called unstable, nor lets one through below its floor. Under
// it, 26.7% of the observations are unstable and none of the judged ones is
// regressed or improved.
//
// The floor is there for multiplicity, not because a shape's threshold
// underestimates its noise. Each threshold is a 99% bound, and it holds: 573
// of the 93,086 judged observations (0.62%) changed by more than their own
// threshold. But one run judges about 4,650 metrics, CPU and memory of every
// shape on both servers, so even that rate would report some 29 unchanged
// shapes regressed or improved in every run. The floor keeps them out, which
// is why it sits above the cut-off: every judged shape's bar, the larger of
// its threshold and the floor, is the floor, and the cut-off only decides
// which shapes are quiet enough to be judged at all.
//
// The 10% target is where a regression starts to be caught, not where it is
// sure to be. A regression adds to each shape's own measured change, noise
// included, so how often one is reported is read off the same runs
// (DetectionPower):
//
//	regression                           10%    11%    12%    15%
//	CPU, of the judged observations      53.4%  80.2%  93.0%  99.8%
//	memory, of the judged observations   97.5%  99.2%  99.5%  99.9%
//
// Memory is caught almost always because most of its judged observations
// show no change at all.
//
// A metric past the cut-off is noisy, 50.7% of the CPU observations and 2.6%
// of the memory ones, and its change counts only past its noisy bar: the
// larger of NoisyThresholdScale times its own threshold, the floor, and the
// shape's noise bar (NoiseBars, noise_bars.json). Its own threshold alone
// does not hold it: judged against the threshold and the floor alone, 75 of
// the calibration shapes would be regressed or improved. NoisyThresholdScale is the largest ratio, on the log scale, of a
// noisy observation's change to its own threshold (2.0, NoisyScale). The
// noise bars are each shape's largest change across the runs, on the log
// scale, times a margin of 2 (DeriveMargin): judged by the scale and the bars
// of the other 19 runs, each run shows one false positive at margins 1, 1.25
// and 1.5, and none from 2 up. Under both, the calibration runs judge no shape
// regressed or improved, and the share of every shape metric caught under a
// regression added to it, quiet or noisy, is:
//
//	regression   10%    12%    15%    20%    50%
//	CPU          26.4%  46.3%  52.3%  60.3%  81.8%
//	memory       94.9%  97.0%  97.8%  98.7%  99.6%
//
// docs/latency-gate-power.md names, per shape, the regression caught in nine
// of ten calibration runs, and the 845 of 6,348 shape metrics (822 of them
// CPU) that do not catch +50% that way. `go run
// ./test/perf/latencygate/calibrate -target 0.1 <the runs' latency-gate-reports>`
// reproduces every number here.
var GateRule = Rule{Floor: 0.098, UnstableCutoff: 0.0664, NoisyThresholdScale: 2}
