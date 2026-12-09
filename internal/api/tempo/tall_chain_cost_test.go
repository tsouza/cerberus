package tempo

import (
	"net/http"
	"net/url"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/schema"
)

// tallChainShapes are the chains whose cost #4688 measured, each built at
// a given height: the arithmetic chain, the spanset `||` and `>>` chains, and
// a run of parenthesised `&&` chains of tallChainRun operators each.
var tallChainShapes = map[string]func(height int) string{
	"arithmetic": func(n int) string { return "{ .a" + strings.Repeat(" + 1", n) + " = 1 }" },
	"spanset ||": func(n int) string { return "{ }" + strings.Repeat("||{ }", n) },
	"structural >>": func(n int) string {
		return "{ }" + strings.Repeat(">>{ }", n)
	},
	"parenthesised &&": func(n int) string {
		levels := n / tallChainRun
		return "{ } | " + strings.Repeat("(", levels) + "{ }" +
			strings.Repeat(strings.Repeat(" && { }", tallChainRun)+")", levels)
	},
}

// tallChainRun is the length of each parenthesised `&&` chain of the
// "parenthesised &&" shape: #4688 measured 800 levels of 100.
const tallChainRun = 100

// tallChainHeight is the height at which the cost is compared with the cost
// at a tallChainGrowth-th of it, past half the tallest `>>` chain the
// default size cap admits. Each of the passes #4688 measured walked the
// chain beneath every level of it, so the cost of each of these shapes grew
// sixteenfold from a quarter of this height, to seconds for the spanset
// chains.
const tallChainHeight = 1 << 14

// tallChainGrowth is how many times taller the chain whose cost is compared
// is.
const tallChainGrowth = 4

// tallChainGrowthCeiling is the most the cost may grow when the height grows
// tallChainGrowth-fold: fourfold for a linear cost, with room for the timer,
// a quadratic cost growing sixteenfold.
const tallChainGrowthCeiling = 8

// tallChainRuns is how many times each cost is measured; the least is
// kept.
const tallChainRuns = 5

// processCPU is the CPU time the process has spent, in user and system
// mode. A cost read off it holds under a loaded host, where the wall clock
// counts the time the process waited for a CPU.
func processCPU(t *testing.T) time.Duration {
	t.Helper()
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		t.Fatalf("getrusage: %v", err)
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

// TestTallChainCostIsLinear pins #4688: parsing, validating, lowering and
// emitting a tall chain, as /api/search does, costs CPU time linear in its
// height. The cost at tallChainHeight is at most tallChainGrowthCeiling
// times the cost at a tallChainGrowth-th of it. Not parallel: the CPU time is the process's.
func TestTallChainCostIsLinear(t *testing.T) {
	h := New(pipelineStubQuerier{}, schema.DefaultOTelTraces(), "v1.0.0-test", nil)
	cost := func(query string) time.Duration {
		best := time.Duration(0)
		for range tallChainRuns {
			vals := url.Values{}
			vals.Set("q", query)
			// The collector runs between the measurements, not during
			// them: its cost scanning the stack of a deep recursion grows
			// with the heap the query builds, apart from the passes'.
			runtime.GC()
			gcPercent := debug.SetGCPercent(-1)
			start := processCPU(t)
			status, msg := httpOutcome(t, h.handleSearch, "/api/search?"+vals.Encode())
			elapsed := processCPU(t) - start
			debug.SetGCPercent(gcPercent)
			if status != http.StatusOK {
				t.Fatalf("%.60q…: got %d %.300q; want it answered", query, status, msg)
			}
			if best == 0 || elapsed < best {
				best = elapsed
			}
		}
		return best
	}
	for name, shape := range tallChainShapes {
		t.Run(name, func(t *testing.T) {
			short, tall := cost(shape(tallChainHeight/tallChainGrowth)), cost(shape(tallChainHeight))
			t.Logf("%v at height %d, %v at %d", short, tallChainHeight/tallChainGrowth, tall, tallChainHeight)
			if tall > tallChainGrowthCeiling*short {
				t.Errorf("%v at height %d, %v at %d: %.1fx for a %dx taller chain, past %dx",
					short, tallChainHeight/tallChainGrowth, tall, tallChainHeight, float64(tall)/float64(short), tallChainGrowth, tallChainGrowthCeiling)
			}
		})
	}
}
