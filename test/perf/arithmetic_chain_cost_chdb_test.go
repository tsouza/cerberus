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
// PRONG 2 pins the cost of executing a short chain (1 to 3 operators) of
// integer `/` against its float twin, the same chain over float literals,
// which lowers as v1.25.0 lowered the integer chain, before integer
// arithmetic followed Tempo's: one float division per operator. Over a seeded
// table both must read the same rows, and the integer chain must take at
// most shortChainWallRatioBound times the twin's best-of-N wall, measured by
// ClickHouse in the same process so that machine speed cancels.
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

// shortChainOperators is the longest short chain PRONG 2 runs.
const shortChainOperators = 3

// shortChainWallRatioBound is the most a short integer chain's wall may be
// over its float twin's. Over this seed the integer chains measured 1.1x
// (one operator) to 1.5x (two and three) in chDB, the cost of parsing each
// read as an integer too; the bound carries headroom for runner noise, as
// wallRatioHeadroom does.
const shortChainWallRatioBound = 2.5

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

func arithmeticChainInsert() string {
	return fmt.Sprintf(`INSERT INTO otel_traces (Timestamp, TraceId, SpanId, SpanAttributes, ResourceAttributes)
SELECT toDateTime64('2026-05-01 00:00:00', 9) + INTERVAL number MICROSECOND,
       leftPad(lower(hex(intDiv(number, 8))), 32, '0'),
       leftPad(lower(hex(number)), 16, '0'),
       map('a', if(number %% %d = 0, '2.5', toString(number %% %d + 1))),
       map('service.name', 'svc')
FROM numbers(%d)`, arithmeticChainFloatEvery, arithmeticChainDistinctValues, arithmeticChainRows)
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

func TestShortArithmeticChainExecutionCost(t *testing.T) {
	sess, err := chdb.NewSession("")
	if err != nil {
		t.Fatalf("open chdb session: %v", err)
	}
	for _, stmt := range []string{arithmeticChainDDL, arithmeticChainInsert()} {
		if _, err := sessionQuery(sess, stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	t.Cleanup(func() { _, _ = sessionQuery(sess, "DROP TABLE IF EXISTS otel_traces") })
	for operators := 1; operators <= shortChainOperators; operators++ {
		integer := "{ .a" + strings.Repeat(" / 3", operators) + " > 1 }"
		float := "{ .a" + strings.Repeat(" / 3.0", operators) + " > 1 }"
		intWall, intRows := bestOfSessionWall(t, sess, integer)
		floatWall, floatRows := bestOfSessionWall(t, sess, float)
		ratio := intWall / floatWall
		t.Logf("%d operators: integer %.1fms, float twin %.1fms (%.2fx); rows to read %q and %q",
			operators, intWall*1000, floatWall*1000, ratio, intRows, floatRows)
		if intRows != floatRows {
			t.Errorf("%d operators: the integer chain reads %q, the float twin %q", operators, intRows, floatRows)
		}
		if ratio > shortChainWallRatioBound {
			t.Errorf("%d operators: the integer chain took %.2fx the float twin's wall, past %.1fx", operators, ratio, shortChainWallRatioBound)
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

// bestOfSessionWall is the fastest of arithmeticChainWallIters runs of
// query's search statement, by ClickHouse's own elapsed time in seconds,
// after one untimed warm-up, and the rows ClickHouse plans to read for it
// (EXPLAIN ESTIMATE).
func bestOfSessionWall(t *testing.T, sess *chdb.Session, query string) (best float64, rowsRead string) {
	t.Helper()
	sqlText, args, err := lowerSearchSQL(query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	stmt := "SELECT count() FROM (" + strings.TrimRight(profile.InlineArgs(sqlText, args), "; \n") + ")"
	if rowsRead, err = sessionQuery(sess, "EXPLAIN ESTIMATE "+stmt); err != nil {
		t.Fatalf("%s: estimate: %v", query, err)
	}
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
		if elapsed := res.Elapsed(); i == 0 || elapsed < best {
			best = elapsed
		}
	}
	return best, rowsRead
}
