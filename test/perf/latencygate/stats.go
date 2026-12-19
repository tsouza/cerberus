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

// Rule is the decision rule's calibrated part: a change counts only above
// both the shape's bootstrap threshold and Floor, and a shape whose
// threshold exceeds UnstableCutoff is reported unstable instead of judged.
// Both are relative changes (0.1 is 10%).
type Rule struct {
	Floor          float64 `json:"floor"`
	UnstableCutoff float64 `json:"unstable_cutoff"`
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
	Verdict   string  `json:"verdict"`
	// PastBar is whether the change, either way, passes both the threshold
	// and the rule's floor. It is set for an unstable metric too, whose
	// verdict does not say so: the report lists an unstable shape that moved
	// past both, so a large change on a noisy shape is in front of the
	// reader.
	PastBar bool `json:"past_bar"`
}

// Judge reads one metric's timed pairs. base[i] and head[i] are the i-th
// pair's two measurements; seed fixes the bootstrap's resampling so the same
// pairs always give the same threshold.
func Judge(base, head []float64, seed string, rule Rule) Judgment {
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
	j.Verdict = rule.verdict(change, threshold)
	j.PastBar = rule.pastBar(change, threshold)
	return j
}

// verdict applies the rule to a change and its threshold, both on the log
// scale.
func (r Rule) verdict(change, threshold float64) string {
	switch {
	case threshold > math.Log1p(r.UnstableCutoff):
		return VerdictUnstable
	case !r.pastBar(change, threshold):
		return VerdictUnchanged
	case change > 0:
		return VerdictRegressed
	default:
		return VerdictImproved
	}
}

// pastBar reports whether a change passes its bar, the larger of its
// threshold and the floor, either way; both on the log scale.
func (r Rule) pastBar(change, threshold float64) bool {
	return math.Abs(change) > max(threshold, math.Log1p(r.Floor))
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
// show no change at all. A shape past the cut-off is not judged at any size,
// and 50.7% of the CPU observations are (2.6% of the memory ones): a CPU
// regression on those shapes is reported unstable, not regressed. `go run
// ./test/perf/latencygate/calibrate -target 0.1 <the runs' latency-gate-reports>`
// reproduces every number here.
var GateRule = Rule{Floor: 0.098, UnstableCutoff: 0.0664}
