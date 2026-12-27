//go:build chdb

// The float-modulo cost sentinel (#4700).
//
// A float `%` is Go's math.Mod, which the emitter computes as the integer
// remainder of its operands' significands. This pins its cost against a
// float `/` over the same operands: over the arithmetic chain seed (one
// million spans), each `%` shape must read the rows its `/` twin reads, add
// at most floatModuloOperationCost times the twin's wall for each `%` it
// holds, measured by ClickHouse in the same process so that machine speed
// cancels, as the median ratio of interleaved pairs (compareSessionWalls)
// so that a stall on the runner does not, and run within floatModuloMemoryRatioBound times the twin's
// peak memory.
//
// Build-tagged chdb; rides `just perf-chdb`.
package perf

import (
	"strconv"
	"strings"
	"testing"

	"github.com/chdb-io/chdb-go/chdb"

	"github.com/tsouza/cerberus/test/perf/profile"
)

// floatModuloOperationCost bounds what each `%` of a shape may add to its
// `/` twin's wall, as a multiple of that wall: a shape of n `%` may take at
// most 1 + n*floatModuloOperationCost times the twin's. The integer remainder
// measured 0.35 to 1.45 per `%` in chDB 26.5, the most where few spans take
// the remainder's short path for a dividend below the divisor; the 64-step
// fold it replaced measured about 10 for one `%`. The bound carries headroom
// for runner noise, as wallRatioHeadroom does.
const floatModuloOperationCost = 2.0

// floatModuloMemoryRatioBound is the most a float `%` shape's peak memory may
// be over its `/` twin's. The integer remainder measured the twin's peak,
// 18 MiB in chDB 26.5; the 64-step fold, which materialised a 64-element
// array per span, twice it.
const floatModuloMemoryRatioBound = 1.5

// floatModuloChainLength is the length of the chain shape: a run of `%`
// short enough to be nested (maxNestedModuloOperations).
const floatModuloChainLength = 8

// floatModuloTwins are the shapes the sentinel runs, each a `%` query and
// its `/` twin: a float literal divisor, an attribute divisor, an integer
// literal divisor (the integer lowering, whose float branch the float spans
// take), and a nested chain.
var floatModuloTwins = []struct {
	name, modulo, divide string
	modulos              int
}{
	{"float literal", "{ .a % 3.5 > 1 }", "{ .a / 3.5 > 1 }", 1},
	{"attribute", "{ .a % (.b * 1.0) > 1 }", "{ .a / (.b * 1.0) > 1 }", 1},
	{"integer literal", "{ .a % 3 > 1 }", "{ .a / 3 > 1 }", 1},
	{
		"chain",
		"{ .a" + strings.Repeat(" % 7.5", floatModuloChainLength) + " > 1 }",
		"{ .a" + strings.Repeat(" / 7.5", floatModuloChainLength) + " > 1 }",
		floatModuloChainLength,
	},
}

func TestFloatModuloCost(t *testing.T) {
	sess, err := chdb.NewSession("")
	if err != nil {
		t.Fatalf("open chdb session: %v", err)
	}
	for _, stmt := range []string{arithmeticChainDDL, arithmeticChainInsert(arithmeticChainRows)} {
		if _, err := sessionQuery(sess, stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	t.Cleanup(func() { _, _ = sessionQuery(sess, "DROP TABLE IF EXISTS otel_traces") })
	for _, twin := range floatModuloTwins {
		modulo, divide := chainStatementOf(t, sess, twin.modulo), chainStatementOf(t, sess, twin.divide)
		walls := compareSessionWalls(t, sess, divide.stmt, modulo.stmt)
		wallRatio := walls.Ratio
		dividePeak := peakMemory(t, sess, twin.divide)
		memoryBound := int64(floatModuloMemoryRatioBound * float64(dividePeak))
		t.Logf("%s: %% %v, / %v: %.2fx wall (pairs %.2f); / peaks at %d MiB; rows to read %q and %q",
			twin.name, walls.After, walls.Before, wallRatio, walls.PairRatios, dividePeak>>20, modulo.rows, divide.rows)
		if modulo.rows != divide.rows {
			t.Errorf("%s: %q reads %q, %q reads %q", twin.name, twin.modulo, modulo.rows, twin.divide, divide.rows)
		}
		if bound := 1 + float64(twin.modulos)*floatModuloOperationCost; wallRatio > bound {
			t.Errorf("%s: %q took %.2fx the wall of %q, past %.1fx", twin.name, twin.modulo, wallRatio, twin.divide, bound)
		}
		if err := runWithin(sess, twin.modulo, memoryBound); err != nil {
			t.Errorf("%s: %q does not run within %.1fx the peak memory of %q, %d bytes: %.300v",
				twin.name, twin.modulo, floatModuloMemoryRatioBound, twin.divide, memoryBound, err)
		}
	}
}

// peakMemoryPrecision is the precision peakMemory finds a peak to: a 50th of
// the bound it searches under.
const peakMemoryPrecision = 50

// The range peakMemory searches a search statement's peak memory in.
const (
	minPeakMemory = 1 << 20
	maxPeakMemory = 8 << 30
)

// peakMemory is the least max_memory_usage, to within a
// peakMemoryPrecision-th, under which query's search statement runs: its
// peak memory, which chDB keeps no query log of.
func peakMemory(t *testing.T, sess *chdb.Session, query string) int64 {
	t.Helper()
	return leastPassing(t, query, func(bytes int64) error { return runWithin(sess, query, bytes) })
}

// leastPassing is the least memory limit, to within a peakMemoryPrecision-th,
// under which run succeeds. run must succeed under maxPeakMemory.
func leastPassing(t *testing.T, name string, run func(bytes int64) error) int64 {
	t.Helper()
	lo, hi := int64(minPeakMemory), int64(maxPeakMemory)
	if err := run(hi); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	for hi-lo > hi/peakMemoryPrecision {
		mid := lo + (hi-lo)/2
		if run(mid) != nil {
			lo = mid
		} else {
			hi = mid
		}
	}
	return hi
}

// runWithin runs query's search statement under max_memory_usage = bytes.
func runWithin(sess *chdb.Session, query string, bytes int64) error {
	sqlText, args, err := lowerSearchSQL(query)
	if err != nil {
		return err
	}
	stmt := "SELECT count() FROM (" + strings.TrimRight(profile.InlineArgs(sqlText, args), "; \n") + ")" +
		arithmeticChainSettings + ", max_memory_usage = " + strconv.FormatInt(bytes, 10)
	_, err = sessionQuery(sess, stmt)
	return err
}
