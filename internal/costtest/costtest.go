// Package costtest measures what a computation costs in a form that the
// rest of the host cannot move: the CPU time of the one thread a
// computation runs on, and the ratio of two workloads' wall times taken in
// adjacent, alternating pairs. Cost tests that bound a ratio — a cost's
// growth with its input, or one workload's cost over another's — measure
// through it.
//
// A wall time read around a computation counts every millisecond the
// runner spends elsewhere: another process, the collector's workers, the
// threads an embedded ClickHouse starts. A ratio of two such readings, each
// the least of its own block of runs, moves whenever a stall lands on one
// block and not the other.
package costtest

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// ThreadCPU is the CPU time the calling thread has spent, in user and
// system mode.
func ThreadCPU(tb testing.TB) time.Duration {
	tb.Helper()
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &ts); err != nil {
		tb.Fatalf("clock_gettime(CLOCK_THREAD_CPUTIME_ID): %v", err)
	}
	return time.Duration(ts.Nano())
}

// OnThread runs f and returns the CPU time it spent: f runs with the
// calling goroutine locked to its thread, after a collection and with the
// collector stopped, so the time counts f's own work on that thread and
// nothing else the process runs meanwhile. f must do its work on the
// calling goroutine; work it hands to another goroutine or thread is not
// counted. The collector setting is the process's, so a test that measures
// through OnThread must not run in parallel with another.
func OnThread(tb testing.TB, f func()) time.Duration {
	tb.Helper()
	runtime.GC()
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	start := ThreadCPU(tb)
	f()
	return ThreadCPU(tb) - start
}

// Least returns the least of runs calls of measure.
func Least(runs int, measure func() time.Duration) time.Duration {
	if runs < 1 {
		panic(fmt.Sprintf("costtest.Least: %d runs measure nothing", runs))
	}
	least := measure()
	for range runs - 1 {
		least = min(least, measure())
	}
	return least
}

// Paired is ComparePaired's result: each workload's median over its timed
// runs, and the median of the per-pair after/before ratios, which is the
// number a cost bound compares.
type Paired struct {
	Before, After time.Duration
	// Ratio is the median over the timed pairs of after/before: above 1
	// means after is the slower.
	Ratio float64
	// PairRatios holds every timed pair's after/before, in run order, for a
	// failure message to show the whole distribution.
	PairRatios []float64
}

// ComparePaired times before and after as reps adjacent pairs, discarding
// the first warmup pairs, and returns their medians and the median of the
// per-pair ratios. Each call of before or after runs its workload once and
// returns its wall time. The pairs alternate which workload runs first
// (before then after on even pairs, after then before on odd ones), so a
// first-in-pair advantage cancels out over an even number of timed pairs.
// A pair's two runs are taken back to back, so a stall that spans a pair
// inflates both and leaves its ratio intact, and one that lands on a single
// run moves one pair's ratio and not the median: Ratio moves only when such
// one-sided stalls land in at least half of the timed pairs.
func ComparePaired(reps, warmup int, before, after func() time.Duration) Paired {
	if reps <= warmup {
		panic(fmt.Sprintf("costtest.ComparePaired: %d reps leave no timed pair after %d warmup pairs", reps, warmup))
	}
	var befores, afters []time.Duration
	var ratios []float64
	for i := range reps {
		var b, a time.Duration
		if i%2 == 0 {
			b = before()
			a = after()
		} else {
			a = after()
			b = before()
		}
		if i < warmup {
			continue
		}
		befores = append(befores, b)
		afters = append(afters, a)
		ratios = append(ratios, float64(a)/float64(max(b, 1)))
	}
	return Paired{
		Before:     median(befores),
		After:      median(afters),
		Ratio:      median(ratios),
		PairRatios: ratios,
	}
}

// median returns the upper median of xs without reordering it.
func median[T float64 | time.Duration](xs []T) T {
	sorted := slices.Clone(xs)
	slices.Sort(sorted)
	return sorted[len(sorted)/2]
}
