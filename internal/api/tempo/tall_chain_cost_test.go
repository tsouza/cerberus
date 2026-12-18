package tempo

import (
	"math"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/costtest"
	"github.com/tsouza/cerberus/internal/schema"
)

// tallChainShapes are the chains whose cost #4688 measured, each built with
// a given number of operators: the arithmetic chain, the spanset `||` and
// `>>` chains, and a chain of `&&` with one pair of parentheses around each
// operation, as many levels of parentheses deep as it has operators. Every
// shape's length is linear in its operators (tallestUnderSizeCap).
//
// #4688 measured the parenthesised chain as levels of 100 `&&` each. A pass
// that walks the chain beneath every level of parentheses costs the levels
// times the operators, a hundredth of the operators squared in that shape:
// at the heights the size cap admits, the parser's walk #4723 removed
// (carriesWrappedPipeline) grew it 5.1x for 4x the operators, under the
// ceiling. One operator per level makes the same walk the operators squared,
// and it grows 15.4x.
var tallChainShapes = map[string]func(operators int) string{
	"arithmetic": func(n int) string { return "{ .a" + strings.Repeat(" + 1", n) + " = 1 }" },
	"spanset ||": func(n int) string { return "{ }" + strings.Repeat("||{ }", n) },
	"structural >>": func(n int) string {
		return "{ }" + strings.Repeat(">>{ }", n)
	},
	"parenthesised &&": func(n int) string {
		return "{ } | " + strings.Repeat("(", n) + "{ }" + strings.Repeat("&&{ })", n)
	},
}

// tallChainGrowth is how many times more operators the taller of the two
// chains whose costs are compared has.
const tallChainGrowth = 4

// tallChainGrowthExponentCeiling is the largest exponent k for which the
// cost may grow as a power of the chain's operators: the cost may grow at
// most tallChainGrowth^k-fold when the operators grow tallChainGrowth-fold.
// A linear cost grows by exponent 1 and a pass that walks the chain beneath
// every level of it by exponent 2; the ceiling sits halfway between them, at
// 8x for a fourfold taller chain against the 4x of a linear cost and the 16x
// of a quadratic one.
const tallChainGrowthExponentCeiling = 1.5

// tallChainRuns is how many times each cost is measured; the least is kept.
// The runs of one chain follow each other, so that each run after the first
// reuses the heap the first grew to the chain's size. Alternated with the
// shorter chain's runs, every run of the taller one grew the heap again,
// which no run of the shorter one did: the arithmetic chain measured 5x for
// 4x the operators that way, and 4x run after run.
const tallChainRuns = 5

// tallestUnderSizeCap is the most operators a chain of the shape may have
// under the default query size cap (Traces.MaxQueryExpressionSizeBytes).
func tallestUnderSizeCap(shape func(operators int) string) int {
	head, perOperator := len(shape(0)), len(shape(1))-len(shape(0))
	return (schema.DefaultMaxQueryExpressionSizeBytes - head) / perOperator
}

// TestTallChainCostIsLinear pins #4688: parsing, validating, lowering and
// emitting a tall chain, as /api/search does, costs CPU time linear in its
// operators. Each shape is measured at the most operators the default size
// cap admits and at a tallChainGrowth-th of that, and the cost may grow by an
// exponent of at most tallChainGrowthExponentCeiling between them. The
// arithmetic chain is longer than the lowering's
// maxRegionedArithmeticOperations at both heights, so both costs are of its
// folded rendering. The cost is the CPU time of the thread the query runs on
// (costtest.OnThread): not the threads libchdb starts under the chdb tag,
// nor the goroutines other tests leave behind, which the process's CPU time
// counts. Not parallel: the measurement stops the collector.
func TestTallChainCostIsLinear(t *testing.T) {
	h := New(pipelineStubQuerier{}, schema.DefaultOTelTraces(), "v1.0.0-test", nil)
	// The least of tallChainRuns measurements of the query's cost. The
	// collector runs between the measurements, not during them: its cost
	// scanning the stack of a deep recursion grows with the heap the query
	// builds, apart from the passes'. Nothing on the search path starts a
	// goroutine, so the query's whole cost is spent on the measured thread.
	cost := func(query string) time.Duration {
		vals := url.Values{}
		vals.Set("q", query)
		return costtest.Least(tallChainRuns, func() time.Duration {
			var status int
			var msg string
			elapsed := costtest.OnThread(t, func() {
				status, msg = httpOutcome(t, h.handleSearch, "/api/search?"+vals.Encode())
			})
			if status != http.StatusOK {
				t.Fatalf("%.60q…: got %d %.300q; want it answered", query, status, msg)
			}
			return elapsed
		})
	}
	ceiling := math.Pow(tallChainGrowth, tallChainGrowthExponentCeiling)
	for name, shape := range tallChainShapes {
		t.Run(name, func(t *testing.T) {
			short := tallestUnderSizeCap(shape) / tallChainGrowth
			tall := short * tallChainGrowth
			shortCost, tallCost := cost(shape(short)), cost(shape(tall))
			growth := float64(tallCost) / float64(shortCost)
			t.Logf("%v at %d operators, %v at %d: %.2fx", shortCost, short, tallCost, tall, growth)
			if growth > ceiling {
				t.Errorf("%v at %d operators, %v at %d: %.1fx for %dx the operators, exponent %.2f, past %.1fx (exponent %.1f)",
					shortCost, short, tallCost, tall, growth, tallChainGrowth,
					math.Log(growth)/math.Log(tallChainGrowth), ceiling, tallChainGrowthExponentCeiling)
			}
		})
	}
}
