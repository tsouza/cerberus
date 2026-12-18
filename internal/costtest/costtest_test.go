package costtest

import (
	"runtime/debug"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

const (
	pairedTestReps   = 6
	pairedTestWarmup = 2
	pairedTestBase   = 100 * time.Millisecond
)

// scripted returns the before and after workloads of a ComparePaired call
// that answer their n-th call with the n-th scripted duration, and append
// their names to order.
func scripted(before, after []time.Duration, order *[]string) (func() time.Duration, func() time.Duration) {
	var nb, na int
	return func() time.Duration {
			*order = append(*order, "before")
			nb++
			return before[nb-1]
		}, func() time.Duration {
			*order = append(*order, "after")
			na++
			return after[na-1]
		}
}

// constant returns a workload that takes d on every call.
func constant(d time.Duration) func() time.Duration {
	return func() time.Duration { return d }
}

// TestComparePairedAlternatesWithinEachPair pins the run order: the two
// workloads alternate call by call, and the one that runs first flips every
// pair, warmup included.
func TestComparePairedAlternatesWithinEachPair(t *testing.T) {
	var order []string
	durations := slices.Repeat([]time.Duration{pairedTestBase}, pairedTestReps)
	before, after := scripted(durations, durations, &order)
	ComparePaired(pairedTestReps, pairedTestWarmup, before, after)
	var want []string
	for i := range pairedTestReps {
		if i%2 == 0 {
			want = append(want, "before", "after")
		} else {
			want = append(want, "after", "before")
		}
	}
	if !slices.Equal(order, want) {
		t.Fatalf("run order = %v, want %v", order, want)
	}
}

// TestComparePairedIgnoresAStallSpanningWholePairs replays the failure
// shape that sampling each workload in its own block is exposed to: a stall
// that covers the second half of the runs. Sampled as all before then all
// after, it would land on after alone and triple its median. Paired, it
// inflates both runs of each pair it covers, so the ratio of two equally
// fast workloads stays exactly 1.
func TestComparePairedIgnoresAStallSpanningWholePairs(t *testing.T) {
	const stall = 3
	calls := 0
	run := func() time.Duration {
		calls++
		if calls > pairedTestReps {
			return stall * pairedTestBase
		}
		return pairedTestBase
	}
	got := ComparePaired(pairedTestReps, pairedTestWarmup, run, run)
	if got.Ratio != 1 {
		t.Fatalf("Ratio = %v under a stall spanning whole pairs, want 1 (pairs %v)", got.Ratio, got.PairRatios)
	}
}

// TestComparePairedIgnoresAStallOnOneRun pins that a stall on a single run
// moves one pair's ratio and not the median.
func TestComparePairedIgnoresAStallOnOneRun(t *testing.T) {
	const stall = 10
	calls := 0
	after := func() time.Duration {
		calls++
		if calls == pairedTestReps {
			return stall * pairedTestBase
		}
		return pairedTestBase
	}
	got := ComparePaired(pairedTestReps, pairedTestWarmup, constant(pairedTestBase), after)
	if got.Ratio != 1 || !slices.Contains(got.PairRatios, stall) {
		t.Fatalf("Ratio = %v, pairs %v; want 1, with one pair at %dx", got.Ratio, got.PairRatios, stall)
	}
}

// TestComparePairedRatioIsTheMedianOfPairRatios pins that Ratio is the
// median of the per-pair ratios, not the ratio of the two medians: on this
// script the pair ratios are 1.5, 0.5, 1.2 (median 1.2), while
// median(after)/median(before) is 250ms/300ms.
func TestComparePairedRatioIsTheMedianOfPairRatios(t *testing.T) {
	const timedPairs = 3
	var order []string
	before, after := scripted(
		[]time.Duration{100 * time.Millisecond, 500 * time.Millisecond, 300 * time.Millisecond},
		[]time.Duration{150 * time.Millisecond, 250 * time.Millisecond, 360 * time.Millisecond},
		&order,
	)
	const wantRatio = 1.2
	got := ComparePaired(timedPairs, 0, before, after)
	if got.Ratio != wantRatio {
		t.Fatalf("Ratio = %v, want %v (the median of pair ratios %v)", got.Ratio, wantRatio, got.PairRatios)
	}
}

// TestComparePairedDiscardsTheWarmupPairs pins that the first warmup pairs
// are dropped from every output. The warmup pairs are slow, with a 10x spike
// on after; the timed pairs step up from pairedTestBase so that two extra
// slow runs would move each workload's upper median by one step.
func TestComparePairedDiscardsTheWarmupPairs(t *testing.T) {
	const warmupSpike = 10
	cold := warmupSpike * pairedTestBase * pairedTestReps
	var befores, afters []time.Duration
	for i := range pairedTestReps {
		if i < pairedTestWarmup {
			befores = append(befores, cold)
			afters = append(afters, warmupSpike*cold)
			continue
		}
		step := time.Duration(i-pairedTestWarmup+1) * pairedTestBase
		befores = append(befores, step)
		afters = append(afters, step)
	}
	var order []string
	before, after := scripted(befores, afters, &order)
	got := ComparePaired(pairedTestReps, pairedTestWarmup, before, after)
	wantPairs := slices.Repeat([]float64{1}, pairedTestReps-pairedTestWarmup)
	if !slices.Equal(got.PairRatios, wantPairs) {
		t.Fatalf("PairRatios = %v, want %v: the warmup pairs leaked into the timed set", got.PairRatios, wantPairs)
	}
	wantMedian := median(befores[pairedTestWarmup:])
	if got.Before != wantMedian || got.After != wantMedian || got.Ratio != 1 {
		t.Fatalf("Before=%s After=%s Ratio=%v, want %s, %s, 1: the warmup pairs leaked into the medians",
			got.Before, got.After, got.Ratio, wantMedian, wantMedian)
	}
}

// TestComparePairedReportsARealRegression proves the comparison still
// bites: an after that is twice as slow on every run reports a ratio of 2,
// whichever workload runs first in the pair.
func TestComparePairedReportsARealRegression(t *testing.T) {
	const regression = 2
	got := ComparePaired(pairedTestReps, pairedTestWarmup, constant(pairedTestBase), constant(regression*pairedTestBase))
	if got.Ratio != regression || got.Before != pairedTestBase || got.After != regression*pairedTestBase {
		t.Fatalf("Ratio %v, medians (%s, %s); want %v, (%s, %s)",
			got.Ratio, got.Before, got.After, float64(regression), pairedTestBase, regression*pairedTestBase)
	}
}

// TestComparePairedRefusesNoTimedPair pins that a call with no pair left to
// time fails loudly rather than comparing nothing.
func TestComparePairedRefusesNoTimedPair(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("ComparePaired with reps == warmup did not panic")
		}
	}()
	ComparePaired(pairedTestWarmup, pairedTestWarmup, constant(pairedTestBase), constant(pairedTestBase))
}

// TestLeastIsTheLeastOfItsRuns pins that Least calls measure runs times and
// keeps the least result, wherever it falls.
func TestLeastIsTheLeastOfItsRuns(t *testing.T) {
	script := []time.Duration{5, 3, 9, 1, 4}
	calls := 0
	got := Least(len(script), func() time.Duration {
		calls++
		return script[calls-1]
	})
	if got != 1 || calls != len(script) {
		t.Fatalf("Least = %v after %d calls; want 1 after %d", got, calls, len(script))
	}
}

// TestLeastRefusesNoRun pins that Least with no run fails loudly.
func TestLeastRefusesNoRun(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("Least(0, …) did not panic")
		}
	}()
	Least(0, constant(pairedTestBase))
}

// onThreadSleep is how long TestOnThreadCountsOnlyItsOwnThread's
// computation sleeps, and onThreadSleepCPU the most CPU time that sleep may
// count: a few scheduler wake-ups, far below the time another goroutine
// spins meanwhile.
const (
	onThreadSleep    = 200 * time.Millisecond
	onThreadSleepCPU = 20 * time.Millisecond
)

// TestOnThreadCountsOnlyItsOwnThread pins what OnThread counts: a
// computation that sleeps while another goroutine spins costs almost
// nothing, though the process burns a full core meanwhile; one that spins
// costs at least the CPU time it spins for.
func TestOnThreadCountsOnlyItsOwnThread(t *testing.T) {
	var stop atomic.Bool
	var spins atomic.Int64
	spinning := make(chan struct{})
	go func() {
		close(spinning)
		for !stop.Load() {
			spins.Add(1)
		}
	}()
	<-spinning
	slept := OnThread(t, func() { time.Sleep(onThreadSleep) })
	stop.Store(true)
	if spins.Load() == 0 {
		t.Fatal("the other goroutine never spun while the computation slept")
	}
	if slept > onThreadSleepCPU {
		t.Errorf("sleeping %v beside a spinning goroutine counted %v of CPU, past %v", onThreadSleep, slept, onThreadSleepCPU)
	}

	var spun time.Duration
	counted := OnThread(t, func() {
		start := ThreadCPU(t)
		for spun < onThreadSleep {
			spun = ThreadCPU(t) - start
		}
	})
	if counted < spun {
		t.Errorf("spinning for %v of CPU counted %v", spun, counted)
	}
}

// TestOnThreadRestoresTheCollector pins that OnThread puts the collector's
// setting back as it found it.
func TestOnThreadRestoresTheCollector(t *testing.T) {
	const percent = 150
	defer debug.SetGCPercent(debug.SetGCPercent(percent))
	OnThread(t, func() {
		if got := debug.SetGCPercent(-1); got != -1 {
			t.Errorf("the collector ran at %d%% during the measurement; want it stopped", got)
		}
	})
	if got := debug.SetGCPercent(percent); got != percent {
		t.Errorf("the collector runs at %d%% after the measurement; want %d%%", got, percent)
	}
}
