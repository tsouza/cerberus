//go:build chdb

package chsql_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chdb-io/chdb-go/chdb"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/costtest"
	"github.com/tsouza/cerberus/internal/schema"
	tql "github.com/tsouza/cerberus/internal/traceql"
	"github.com/tsouza/cerberus/internal/traceql/ast"
	"github.com/tsouza/cerberus/test/perf/profile"
)

// foldCostDDL is the spans table as the OTel exporter shapes it: sorted by
// service, span name and time, with its TraceId bloom filter and Duration
// minmax index, over granules of foldCostGranule rows, so a read that keeps
// the operands' filters prunes the granules they rule out and one that does
// not reads them all.
var foldCostDDL = fmt.Sprintf("CREATE TABLE otel_traces (TraceId String, SpanId String, ParentSpanId String, "+
	"SpanName LowCardinality(String), SpanKind LowCardinality(String), Duration UInt64, Timestamp DateTime64(9), "+
	"StatusCode LowCardinality(String), StatusMessage String, ScopeName String, ScopeVersion String, "+
	"SpanAttributes Map(LowCardinality(String), String), ResourceAttributes Map(LowCardinality(String), String), "+
	"ServiceName LowCardinality(String), "+
	"INDEX idx_trace_id TraceId TYPE bloom_filter(0.001) GRANULARITY 1, INDEX idx_duration Duration TYPE minmax GRANULARITY 1"+
	") ENGINE = MergeTree PARTITION BY toDate(Timestamp) ORDER BY (ServiceName, SpanName, toDateTime(Timestamp)) "+
	"SETTINGS index_granularity = %d", foldCostGranule)

// foldCostGranule is the rows of a granule of foldCostDDL: small enough that
// the seed's few thousand spans make granules a filter on the span name can
// rule out.
const foldCostGranule = 64

// foldCostSeed is foldCostTraces traces of ten spans, one every
// foldCostTraceEvery from foldCostLead before the search window
// (scanWindowEmitBounds) on: each a root over three children over two
// grandchildren each, each span named one of foldCostNames names, so each
// `name = "opK"` filter of a chain matches spans of its own.
func foldCostSeed() string {
	start, _ := scanWindowEmitBounds()
	return fmt.Sprintf("INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, "+
		"StatusCode, StatusMessage, ScopeName, ScopeVersion, SpanAttributes, ResourceAttributes, ServiceName) "+
		"SELECT leftPad(lower(hex(intDiv(number, 10))), 32, '0'), leftPad(lower(hex(number)), 16, '0'), "+
		"multiIf(number %% 10 = 0, '', number %% 10 <= 3, leftPad(lower(hex(number - number %% 10)), 16, '0'), "+
		"leftPad(lower(hex(number - 3)), 16, '0')), concat('op', toString(cityHash64(number) %% %d)), 'Server', 1000, "+
		"fromUnixTimestamp64Nano(toInt64(%d + intDiv(number, 10) * %d + number %% 10)), "+
		"'Unset', '', '', '', map(), map('service.name', 'svc'), 'svc' FROM numbers(%d)",
		foldCostNames, start.Add(-foldCostLead).UnixNano(), foldCostTraceEvery.Nanoseconds(), foldCostTraces*10)
}

// The traces foldCostSeed holds: about 90 in the search window and 450 in
// its trace window, a few hundred times faster to fold than a
// production-sized window while each costs what it would there.
const (
	foldCostTraces     = 1080
	foldCostTraceEvery = 20 * time.Second
	foldCostLead       = 3 * time.Hour
	foldCostNames      = 1000
)

// foldNameChain is the chain of `>>` over the filters `{ name = "op0" }` to
// `{ name = "op<operands-1>" }`, distinct, or repeating every repeating
// operands when that is not 0.
func foldNameChain(operations, repeating int) string {
	var b strings.Builder
	b.WriteString(`{ name = "op0" }`)
	for i := 1; i <= operations; i++ {
		k := i
		if repeating > 0 {
			k %= repeating
		}
		b.WriteString(` >> { name = "op` + strconv.Itoa(k) + `" }`)
	}
	return b.String()
}

// foldCostChains are the chains TestSpansetChainFoldSharedMarksCost_ChDB
// compares the two fold inputs over: one past MaxWrittenFoldOperands
// distinct operands (the last operand reads the search window, a distinct
// operand of its own), and 100 distinct operands. foldCostTallOperations is
// a taller chain, whose search statement must answer and whose fold the
// operands' disjunction must prune.
var foldCostChains = map[string]string{
	"boundary": foldNameChain(2*chsql.MaxWrittenFoldOperands+1, chsql.MaxWrittenFoldOperands),
	"100":      foldNameChain(99, 0),
}

const foldCostTallOperations = 199

// The most the fold over shared marks may cost over the fold over written
// filters of the same chain at 100 distinct operands: measured on chDB 26.5
// over foldCostSeed, 1.57 to 1.88 s against 4.52 to 4.76 s, reading the same
// 17,840 rows, and on ClickHouse 26.8 1,284 ms against 1,553. At the
// boundary the two cost about the same, which chDB's own timing noise
// outweighs, so only the rows and memory are compared there. Each bound
// leaves room for runner noise.
const (
	foldCostWallRatioBound   = 1.25
	foldCostMemoryRatioBound = 1.15
)

// The pairs a wall ratio is measured over (foldCompare): foldCostPairs
// pairs of the two statements run back to back, the first foldCostWarmup of
// them discarded so that neither statement's first-run costs count.
const (
	foldCostPairs  = 4
	foldCostWarmup = 1
)

// The range and precision foldPeakMemory searches a statement's peak memory
// in.
const (
	foldMinPeakMemory       = 1 << 20
	foldMaxPeakMemory       = 4 << 30
	foldPeakMemoryPrecision = 20
)

// TestSpansetChainFoldSharedMarksCost_ChDB pins #4721's perf obligation: the
// fold over shared marks, as /api/search renders it, reads the rows the fold
// over written filters reads, in no more wall time and peak memory, for each
// of foldCostChains; and at foldCostTallOperations, the search statement of
// a chain of distinct `duration` filters answers, and the fold of a chain of
// distinct name filters prunes by the operands' disjunction what it reads.
func TestSpansetChainFoldSharedMarksCost_ChDB(t *testing.T) {
	sess, err := chdb.NewSession("")
	if err != nil {
		t.Fatalf("open chdb session: %v", err)
	}
	t.Cleanup(func() { _, _ = foldQuery(sess, "DROP TABLE IF EXISTS otel_traces") })
	for _, stmt := range []string{"DROP TABLE IF EXISTS otel_traces", foldCostDDL, foldCostSeed()} {
		if _, err := foldQuery(sess, stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	start, end := scanWindowEmitBounds()
	s := schema.DefaultOTelTraces()
	emitCtx := chsql.WithSpansTable(context.Background(), s.SpansTable)
	plan := func(t *testing.T, q string) chplan.Node {
		t.Helper()
		expr, err := ast.Parse(q)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		ctx := tql.WithSearchWindow(tql.WithSearchTraceLimit(context.Background(), scanWindowEmitLimit), start, end)
		p, err := tql.Lower(ctx, expr, s)
		if err != nil {
			t.Fatalf("lower: %v", err)
		}
		return p
	}
	// counted renders a statement as a count of its rows, its arguments
	// written in: the session binds none.
	counted := func(t *testing.T, render func() (string, []any, error)) string {
		t.Helper()
		sql, args, err := render()
		if err != nil {
			t.Fatalf("emit: %.300v", err)
		}
		return "SELECT count() FROM (" + profile.InlineArgs(sql, args) + ")"
	}
	for name, chain := range foldCostChains {
		t.Run(name, func(t *testing.T) {
			head := chainHead(plan(t, chain))
			written := counted(t, func() (string, []any, error) { return chsql.FoldSpansetChainWritten(emitCtx, head) })
			shared := counted(t, func() (string, []any, error) { return chsql.FoldSpansetChainShared(emitCtx, head) })
			walls, wrows, srows := foldCompare(t, sess, written, shared)
			wpeak := foldPeakMemory(t, sess, written)
			t.Logf("written: %d rows, %v, %d MiB; shared: %d rows, %v; %.2fx (pairs %.2f)",
				wrows, walls.Before, wpeak>>20, srows, walls.After, walls.Ratio, walls.PairRatios)
			if srows != wrows {
				t.Errorf("the shared marks read %d rows, the written filters %d", srows, wrows)
			}
			if name != "boundary" && walls.Ratio > foldCostWallRatioBound {
				t.Errorf("the shared marks took %.2fx the written filters' wall (pairs %.2f), past %.2fx", walls.Ratio, walls.PairRatios, foldCostWallRatioBound)
			}
			bound := int64(foldCostMemoryRatioBound * float64(wpeak))
			if _, err := foldQuery(sess, shared+foldMemorySettings(bound)); err != nil {
				t.Errorf("the shared marks do not run within %.2fx the written filters' peak memory, %d bytes: %.300v", foldCostMemoryRatioBound, bound, err)
			}
		})
	}
	t.Run(strconv.Itoa(foldCostTallOperations), func(t *testing.T) {
		search := plan(t, distinctFoldChain(">>", foldCostTallOperations+1, 0))
		if _, err := foldQuery(sess, counted(t, func() (string, []any, error) { return chsql.Emit(emitCtx, search) })); err != nil {
			t.Fatalf("the search statement: %.300v", err)
		}
		head := chainHead(plan(t, foldNameChain(foldCostTallOperations, 0)))
		_, pruned := foldRun(t, sess, counted(t, func() (string, []any, error) { return chsql.FoldSpansetChainShared(emitCtx, head) }))
		_, unpruned := foldRun(t, sess, counted(t, func() (string, []any, error) { return chsql.FoldSpansetChainSharedUnpruned(emitCtx, head) }))
		t.Logf("the fold read %d rows, %d without the operands' disjunction", pruned, unpruned)
		if pruned >= unpruned {
			t.Errorf("the fold read %d rows, and %d without the operands' disjunction; want fewer", pruned, unpruned)
		}
	})
}

// foldQuery runs stmt in sess and returns its answer in JSON.
func foldQuery(sess *chdb.Session, stmt string) (string, error) {
	res, err := sess.Query(stmt, "JSON")
	if err != nil {
		return "", err
	}
	if e := res.Error(); e != nil {
		return "", e
	}
	return res.String(), nil
}

// foldRun runs query once and returns its elapsed time and the rows it
// read, as ClickHouse reports them.
func foldRun(t *testing.T, sess *chdb.Session, query string) (time.Duration, uint64) {
	t.Helper()
	out, err := foldQuery(sess, query+" SETTINGS use_query_condition_cache = 0")
	if err != nil {
		t.Fatalf("run: %.300v", err)
	}
	var answer struct {
		Statistics struct {
			Elapsed  float64 `json:"elapsed"`
			RowsRead uint64  `json:"rows_read"`
		} `json:"statistics"`
	}
	if err := json.Unmarshal([]byte(out), &answer); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return time.Duration(answer.Statistics.Elapsed * float64(time.Second)), answer.Statistics.RowsRead
}

// foldCompare measures after's wall time over before's as foldCostPairs
// interleaved pairs (costtest.ComparePaired), and returns the rows each
// read.
func foldCompare(t *testing.T, sess *chdb.Session, before, after string) (walls costtest.Paired, beforeRows, afterRows uint64) {
	t.Helper()
	run := func(query string, rows *uint64) func() time.Duration {
		return func() time.Duration {
			wall, read := foldRun(t, sess, query)
			*rows = read
			return wall
		}
	}
	walls = costtest.ComparePaired(foldCostPairs, foldCostWarmup, run(before, &beforeRows), run(after, &afterRows))
	return walls, beforeRows, afterRows
}

// foldMemorySettings runs a statement under max_memory_usage = bytes, each
// run computing its filters.
func foldMemorySettings(bytes int64) string {
	return " SETTINGS use_query_condition_cache = 0, max_memory_usage = " + strconv.FormatInt(bytes, 10)
}

// foldPeakMemory is the least max_memory_usage, to within a
// foldPeakMemoryPrecision-th, under which query runs.
func foldPeakMemory(t *testing.T, sess *chdb.Session, query string) int64 {
	t.Helper()
	within := func(bytes int64) error {
		_, err := foldQuery(sess, query+foldMemorySettings(bytes))
		return err
	}
	lo, hi := int64(foldMinPeakMemory), int64(foldMaxPeakMemory)
	if err := within(hi); err != nil {
		t.Fatalf("run: %.300v", err)
	}
	for hi-lo > hi/foldPeakMemoryPrecision {
		mid := lo + (hi-lo)/2
		if within(mid) != nil {
			lo = mid
		} else {
			hi = mid
		}
	}
	return hi
}
