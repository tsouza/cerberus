//go:build chdb

// The arithmetic-chain cost sentinel (#4678, #4680).
//
// PRONG 1 pins the cost of lowering a long arithmetic chain: #4678's chain
// of 120 integer `/` and #4680's run of 4,000 unary minuses over a sum of
// 4,001 reads must parse, lower and emit within maxChainLoweringBytes of
// allocation, into a statement within the statement-size bound. Lowering
// each integer operand twice at every operation allocated about 1 GB for the
// first and emitted a statement past the bound for both.
//
// PRONG 2 pins the cost of executing an integer chain against its float
// twin, the same chain over float operands, which lowers as v1.25.0 lowered
// the integer chain, before integer arithmetic followed Tempo's: one float
// operation per operator. The chains are `/` and `/` with `%` mixed, over a
// literal and over a new attribute at each operation, from 1 operator to 120.
// Over a seeded table both must read the same rows, the integer chain must
// take at most chainWallRatioBound times the twin's best-of-N wall (or
// inlineChainWallRatioBound up to inlineChainOperators), measured by
// ClickHouse in the same process so that machine speed cancels, and
// ClickHouse must analyse the integer chain within maxChainAnalysisSeconds.
//
// PRONG 3 pins #4716's tall integer chains: the tallest integer `/`, `%` and
// `^` chains the default size cap admits must lower and emit into a statement
// of at most tallIntegerChainStatementBytes, where lowering each operation
// rendered past the statement-size bound; and the shortest chain computed in
// folds (lowerIntegerChain) must take at most foldedChainWallRatioBound times
// the wall of the longest one lowerIntegerTree computes, over
// foldedChainRows spans.
//
// Build-tagged chdb; rides `just perf-chdb`.
package perf

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/chdb-io/chdb-go/chdb"

	traceqlast "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/traceql"
	"github.com/tsouza/cerberus/test/perf/profile"
)

// maxChainLoweringBytes is #4678's ceiling on the memory a 610-byte query may
// cost: 100 MiB, here the bytes parsing, lowering and emitting it allocate,
// which bound the peak the process grows by.
const maxChainLoweringBytes = 100 << 20

// The long chains PRONG 1 lowers: #4678's 120 integer divisions, and #4680's
// 4,000 negations over a sum of 4,001 reads.
const (
	integerChainOperators = 120
	negatedSumOperators   = 4000
)

// The seeded table PRONG 2 scans: spans whose `a` is an integer from 1 to
// arithmeticChainDistinctValues, every arithmeticChainFloatEvery-th one the
// float 2.5, so both of lowerIntegerArithmetic's branches run.
const (
	arithmeticChainRows           = 1_000_000
	arithmeticChainDistinctValues = 9
	arithmeticChainFloatEvery     = 10
	// arithmeticChainWallIters is the best-of-N count, as scaleWallIters.
	arithmeticChainWallIters = 9
)

// chainOperatorCounts are the chain lengths PRONG 2 runs: the expressions
// lowered with their operands repeated at each operation (up to
// inlineChainOperators), and the longer ones lowerIntegerTree lowers.
var chainOperatorCounts = []int{1, 2, 3, 4, 8, 16, 30, 120}

// distinctChainOperatorCounts are the lengths PRONG 2 runs a chain over
// distinct attributes at. Its float twin nests an operation per operator,
// with a multiplication in each, which ClickHouse parses no deeper than this.
var distinctChainOperatorCounts = []int{1, 2, 3, 4, 8, 16, 30}

// moduloChainOperatorCounts are the lengths PRONG 2 runs a chain with `%`
// at. A float `%` is Go's math.Mod, which costs each span several integer
// operations of its own, so these stop shorter.
var moduloChainOperatorCounts = []int{2, 4, 8, 16}

// inlineChainOperators is the longest integer chain lowered with its
// operands repeated at each operation (lowerIntegerArithmetic).
const inlineChainOperators = 3

// The most an integer chain's wall may be over its float twin's: a chain
// lowered with its operands repeated (up to inlineChainOperators), which
// measured 1.0x to 1.45x in chDB, the cost of parsing each read as an
// integer too, and a longer one, which also computes each operation in
// Int64: 1.2x to 2.8x over a literal (an integer division costs ClickHouse
// about four float ones), up to 4.6x at 30 operators over a new attribute at
// each (whose float values one arrayFold computes, a fold step per
// operation), and below 1x with `%` (whose float branch the integer chain
// spares most spans). Each bound carries headroom for runner noise, as
// wallRatioHeadroom does.
const (
	inlineChainWallRatioBound = 2.5
	chainWallRatioBound       = 6.0
)

// maxChainAnalysisSeconds is the most time ClickHouse may take to analyse
// an integer chain. The chains measured at most 0.5 s in chDB; a 32-operator
// chain of alternating `/` and `%` took 85 s when each binding nested in the
// one before it.
const maxChainAnalysisSeconds = 5.0

// arithmeticChainDDL is the spans table, with the columns a search plan
// reads.
const arithmeticChainDDL = `CREATE OR REPLACE TABLE otel_traces (
    Timestamp DateTime64(9),
    TraceId String,
    SpanId String,
    ParentSpanId String DEFAULT '',
    SpanName String DEFAULT '',
    Duration Int64 DEFAULT 0,
    SpanAttributes Map(String, String),
    ResourceAttributes Map(String, String)
) ENGINE = MergeTree ORDER BY (TraceId, SpanId)`

func arithmeticChainInsert(rows int) string {
	return fmt.Sprintf(`INSERT INTO otel_traces (Timestamp, TraceId, SpanId, SpanAttributes, ResourceAttributes)
SELECT toDateTime64('2026-05-01 00:00:00', 9) + INTERVAL number MICROSECOND,
       leftPad(lower(hex(intDiv(number, 8))), 32, '0'),
       leftPad(lower(hex(number)), 16, '0'),
       map('a', if(number %% %d = 0, '2.5', toString(number %% %d + 1)),
           'b', toString(number %% 7 + 1), 'c', toString(number %% 5 + 1), 'd', toString(number %% 3 + 1),
           'e', toString(number %% 11 + 1), 'f', toString(number %% 13 + 1), 'g', toString(number %% 17 + 1)),
       map('service.name', 'svc')
FROM numbers(%d)`, arithmeticChainFloatEvery, arithmeticChainDistinctValues, rows)
}

// lowerSearchSQL parses, lowers, optimises and emits query as /api/search
// runs it.
func lowerSearchSQL(query string) (string, []any, error) {
	expr, err := traceqlast.Parse(query)
	if err != nil {
		return "", nil, err
	}
	plan, _, err := traceql.LowerSearch(context.Background(), expr, schema.DefaultOTelTraces())
	if err != nil {
		return "", nil, err
	}
	plan = optimizer.Default().Run(context.Background(), plan)
	return chsql.Emit(context.Background(), plan)
}

func TestArithmeticChainLoweringCost(t *testing.T) {
	queries := []string{
		"{ .a" + strings.Repeat(" / .a", integerChainOperators) + " > 1 }",
		"{ " + strings.Repeat("-", negatedSumOperators) + "(.a" + strings.Repeat(" + .a", negatedSumOperators) + ") = 1 }",
	}
	for _, q := range queries {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		_, _, err := lowerSearchSQL(q)
		runtime.ReadMemStats(&after)
		if err != nil {
			t.Errorf("%.40s… (%d bytes): %v", q, len(q), err)
			continue
		}
		allocated := after.TotalAlloc - before.TotalAlloc
		t.Logf("%.40s… (%d bytes): %d bytes allocated", q, len(q), allocated)
		if allocated > maxChainLoweringBytes {
			t.Errorf("%.40s… (%d bytes): lowering allocated %d bytes, past %d", q, len(q), allocated, maxChainLoweringBytes)
		}
	}
}

// chainTwin is one chain shape PRONG 2 runs: its integer chain of n
// operators, and the float twin v1.25.0 lowers alike.
type chainTwin struct {
	name           string
	integer, float func(n int) string
	operators      []int
}

// chainOf is `.a` followed by n operations, the i-th (from 0) op(i) by
// operand(i).
func chainOf(n int, op, operand func(i int) string) string {
	var b strings.Builder
	b.WriteString("{ .a")
	for i := range n {
		b.WriteString(" " + op(i) + " " + operand(i))
	}
	b.WriteString(" > 1 }")
	return b.String()
}

// distinctAttrs are the attributes a distinct-attribute chain cycles
// through, each an integer on every span.
var distinctAttrs = []string{".b", ".c", ".d", ".e", ".f", ".g"}

func divide(int) string { return "/" }

func alternate(i int) string {
	if i%2 == 0 {
		return "/"
	}
	return "%"
}

var chainTwins = []chainTwin{
	{
		name:      "/ literal",
		integer:   func(n int) string { return chainOf(n, divide, func(int) string { return "3" }) },
		float:     func(n int) string { return chainOf(n, divide, func(int) string { return "3.0" }) },
		operators: chainOperatorCounts,
	},
	{
		name:      "/ and % literal",
		integer:   func(n int) string { return chainOf(n, alternate, func(int) string { return "3" }) },
		float:     func(n int) string { return chainOf(n, alternate, func(int) string { return "3.0" }) },
		operators: moduloChainOperatorCounts,
	},
	{
		name: "/ distinct attributes",
		integer: func(n int) string {
			return chainOf(n, divide, func(i int) string { return distinctAttrs[i%len(distinctAttrs)] })
		},
		float: func(n int) string {
			return chainOf(n, divide, func(i int) string { return "(" + distinctAttrs[i%len(distinctAttrs)] + " * 1.0)" })
		},
		operators: distinctChainOperatorCounts,
	},
	{
		name: "/ and % distinct attributes",
		integer: func(n int) string {
			return chainOf(n, alternate, func(i int) string { return distinctAttrs[i%len(distinctAttrs)] })
		},
		float: func(n int) string {
			return chainOf(n, alternate, func(i int) string { return "(" + distinctAttrs[i%len(distinctAttrs)] + " * 1.0)" })
		},
		operators: moduloChainOperatorCounts,
	},
}

func TestArithmeticChainExecutionCost(t *testing.T) {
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
	for _, twin := range chainTwins {
		for _, operators := range twin.operators {
			integer, float := twin.integer(operators), twin.float(operators)
			intCost, floatCost := bestOfSessionWall(t, sess, integer), bestOfSessionWall(t, sess, float)
			ratio := intCost.wall / floatCost.wall
			t.Logf("%s, %d operators: integer %.1fms (analysis %.1fms), float twin %.1fms (analysis %.1fms), %.2fx; rows to read %q and %q",
				twin.name, operators, intCost.wall*1000, intCost.analysis*1000, floatCost.wall*1000, floatCost.analysis*1000,
				ratio, intCost.rows, floatCost.rows)
			if intCost.rows != floatCost.rows {
				t.Errorf("%s, %d operators: the integer chain reads %q, the float twin %q", twin.name, operators, intCost.rows, floatCost.rows)
			}
			bound := chainWallRatioBound
			if operators <= inlineChainOperators {
				bound = inlineChainWallRatioBound
			}
			if ratio > bound {
				t.Errorf("%s, %d operators: the integer chain took %.2fx the float twin's wall, past %.1fx", twin.name, operators, ratio, bound)
			}
			if intCost.analysis > maxChainAnalysisSeconds {
				t.Errorf("%s, %d operators: ClickHouse analysed the integer chain in %.2fs, past %.1fs", twin.name, operators, intCost.analysis, maxChainAnalysisSeconds)
			}
		}
	}
}

// sessionQuery runs stmt in sess and returns its result's text.
func sessionQuery(sess *chdb.Session, stmt string) (string, error) {
	res, err := sess.Query(stmt, "TSV")
	if err != nil {
		return "", err
	}
	if e := res.Error(); e != nil {
		return "", e
	}
	return res.String(), nil
}

// arithmeticChainSettings keeps every timed run computing its filter: the
// query condition cache would answer a repeated filter from the first run.
const arithmeticChainSettings = " SETTINGS use_query_condition_cache = 0"

// chainCost is what bestOfSessionWall measures of a query: its best wall
// and its analysis, each in seconds by ClickHouse's own elapsed time, and the
// rows ClickHouse plans to read for it (EXPLAIN ESTIMATE).
type chainCost struct {
	wall, analysis float64
	rows           string
}

// bestOfSessionWall measures query's search statement: the fastest of
// arithmeticChainWallIters runs after one untimed warm-up, the time
// ClickHouse takes to analyse it (EXPLAIN, which plans the statement and runs
// none of it), and the rows it plans to read.
func bestOfSessionWall(t *testing.T, sess *chdb.Session, query string) chainCost {
	t.Helper()
	var cost chainCost
	sqlText, args, err := lowerSearchSQL(query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	stmt := "SELECT count() FROM (" + strings.TrimRight(profile.InlineArgs(sqlText, args), "; \n") + ")"
	if cost.rows, err = sessionQuery(sess, "EXPLAIN ESTIMATE "+stmt); err != nil {
		t.Fatalf("%s: estimate: %v", query, err)
	}
	explained, err := sess.Query("EXPLAIN "+stmt, "TSV")
	if err != nil {
		t.Fatalf("%s: explain: %v", query, err)
	}
	if e := explained.Error(); e != nil {
		t.Fatalf("%s: explain: %v", query, e)
	}
	cost.analysis = explained.Elapsed()
	stmt += arithmeticChainSettings
	if _, err := sessionQuery(sess, stmt); err != nil {
		t.Fatalf("%s: warm-up: %v", query, err)
	}
	for i := range arithmeticChainWallIters {
		res, err := sess.Query(stmt, "CSV")
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		if e := res.Error(); e != nil {
			t.Fatalf("%s: %v", query, e)
		}
		if elapsed := res.Elapsed(); i == 0 || elapsed < cost.wall {
			cost.wall = elapsed
		}
	}
	return cost
}

// tallIntegerChainStatementBytes is the most a tall integer chain's search
// statement may take: a fold writes a repeated operation once, so each of
// the tallest chains measured about 4 KiB; lowering each operation rendered
// at least 515 KiB for the tallest `%` chain.
const tallIntegerChainStatementBytes = 16 << 10

// tallIntegerChainUnits are the repeated operations of the tallest integer
// chains PRONG 3 lowers.
var tallIntegerChainUnits = []string{" / 1", " % 7", " ^ 1"}

// foldedChainShapes are the chains PRONG 3 times, each a unit of
// operations repeated: at treeOperations operations, the most
// lowerIntegerTree computes (internal/traceql's
// maxRegionedArithmeticOperations, or maxPowerTreeOperations with a `^`),
// and one unit more, which lowerIntegerChain folds, over foldedChainRows
// spans, as many as the tree computes in about a second. The `% 1000 % 1001
// …` unit repeats a period of foldedChainPeriod operations, the longest the
// integer value's fold nests in place.
var foldedChainShapes = []struct {
	unit                           string
	unitOperations, treeOperations int
}{
	{" / 1", 1, 4096},
	{" % 7", 1, 4096},
	{" ^ 1", 1, 2048},
	{periodicModuloUnit(), foldedChainPeriod, 4096},
}

const (
	foldedChainRows   = 20_000
	foldedChainPeriod = 16
)

// periodicModuloUnit is `% 1000 % 1001 …`, foldedChainPeriod operations.
func periodicModuloUnit() string {
	var b strings.Builder
	for i := range foldedChainPeriod {
		fmt.Fprintf(&b, " %% %d", 1000+i)
	}
	return b.String()
}

// foldedChainWallRatioBound is the most the shortest folded chain's wall may
// be over the longest tree's: no slower, with headroom for runner noise. The
// fold measured 0.12x the tree for `/`, 0.45x for `%` and 0.4x for `^` in
// chDB 26.5.
const foldedChainWallRatioBound = 1.5

func TestTallIntegerChainCost(t *testing.T) {
	for _, unit := range tallIntegerChainUnits {
		const head, tail = "{ .a", " > 0 }"
		query := head + strings.Repeat(unit, (schema.DefaultMaxQueryExpressionSizeBytes-len(head)-len(tail))/len(unit)) + tail
		sqlText, args, err := lowerSearchSQL(query)
		if err != nil {
			t.Errorf("%q chain (%d bytes): %v", unit, len(query), err)
			continue
		}
		statement := profile.InlineArgs(sqlText, args)
		t.Logf("%q chain (%d bytes): %d-byte statement", unit, len(query), len(statement))
		if len(statement) > tallIntegerChainStatementBytes {
			t.Errorf("%q chain (%d bytes): %d-byte statement, past %d", unit, len(query), len(statement), tallIntegerChainStatementBytes)
		}
	}

	sess, err := chdb.NewSession("")
	if err != nil {
		t.Fatalf("open chdb session: %v", err)
	}
	for _, stmt := range []string{arithmeticChainDDL, arithmeticChainInsert(foldedChainRows)} {
		if _, err := sessionQuery(sess, stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	t.Cleanup(func() { _, _ = sessionQuery(sess, "DROP TABLE IF EXISTS otel_traces") })
	chain := func(unit string, n int) string { return "{ .a" + strings.Repeat(unit, n) + " > 1 }" }
	for _, shape := range foldedChainShapes {
		units := shape.treeOperations / shape.unitOperations
		treeQuery, foldedQuery := chain(shape.unit, units), chain(shape.unit, units+1)
		treeSQL, _, err := lowerSearchSQL(treeQuery)
		if err != nil {
			t.Fatalf("%.20q, %d operations: %v", shape.unit, shape.treeOperations, err)
		}
		foldedSQL, _, err := lowerSearchSQL(foldedQuery)
		if err != nil {
			t.Fatalf("%.20q, %d operations: %v", shape.unit, shape.treeOperations+shape.unitOperations, err)
		}
		if len(foldedSQL) >= len(treeSQL) {
			t.Fatalf("%.20q: %d operations render %d bytes, %d render %d: the longer chain is not folded",
				shape.unit, shape.treeOperations+shape.unitOperations, len(foldedSQL), shape.treeOperations, len(treeSQL))
		}
		tree, folded := bestOfSessionWall(t, sess, treeQuery), bestOfSessionWall(t, sess, foldedQuery)
		ratio := folded.wall / tree.wall
		t.Logf("%.20q: %d operations %.1fms, %d %.1fms: %.2fx", shape.unit, shape.treeOperations, tree.wall*1000,
			shape.treeOperations+shape.unitOperations, folded.wall*1000, ratio)
		if folded.rows != tree.rows {
			t.Errorf("%.20q: the folded chain reads %q, the tree %q", shape.unit, folded.rows, tree.rows)
		}
		if ratio > foldedChainWallRatioBound {
			t.Errorf("%.20q: the folded chain took %.2fx the tree's wall, past %.1fx", shape.unit, ratio, foldedChainWallRatioBound)
		}
	}
}
