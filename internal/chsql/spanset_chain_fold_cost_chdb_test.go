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

// foldCostRuns is how many times each wall is measured; the least is kept.
const foldCostRuns = 3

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
			wwall, wrows := foldBestRun(t, sess, written)
			swall, srows := foldBestRun(t, sess, shared)
			wpeak := foldPeakMemory(t, sess, written)
			t.Logf("written: %d rows, %.3fs, %d MiB; shared: %d rows, %.3fs", wrows, wwall, wpeak>>20, srows, swall)
			if srows != wrows {
				t.Errorf("the shared marks read %d rows, the written filters %d", srows, wrows)
			}
			if ratio := swall / wwall; name != "boundary" && ratio > foldCostWallRatioBound {
				t.Errorf("the shared marks took %.2fx the written filters' wall, past %.2fx", ratio, foldCostWallRatioBound)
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
		_, pruned := foldBestRun(t, sess, counted(t, func() (string, []any, error) { return chsql.FoldSpansetChainShared(emitCtx, head) }))
		_, unpruned := foldBestRun(t, sess, counted(t, func() (string, []any, error) { return chsql.FoldSpansetChainSharedUnpruned(emitCtx, head) }))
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

// foldBestRun runs query foldCostRuns times and returns its least elapsed
// time, in seconds, and the rows it read, as ClickHouse reports them.
func foldBestRun(t *testing.T, sess *chdb.Session, query string) (float64, uint64) {
	t.Helper()
	return foldBestRunUnder(t, sess, query+" SETTINGS use_query_condition_cache = 0", foldCostRuns)
}

// foldBestRunUnder is foldBestRun of query, its settings written in, over
// runs runs.
func foldBestRunUnder(t *testing.T, sess *chdb.Session, query string, runs int) (float64, uint64) {
	t.Helper()
	best, rows := 0.0, uint64(0)
	for range runs {
		out, err := foldQuery(sess, query)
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
		if best == 0 || answer.Statistics.Elapsed < best {
			best = answer.Statistics.Elapsed
		}
		rows = answer.Statistics.RowsRead
	}
	return best, rows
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

// The chains TestSpansetChainFoldDistinctOperandsCost_ChDB compares: `>>`
// chains of distinct `duration` filters, the short one folding over each
// span's flags and the tall one over the runs' flags
// (maxCapturedFoldOperands).
const (
	foldDistinctShortOperands = 50
	foldDistinctTallOperands  = 1000
)

// The most the tall chain's wall and peak memory per distinct operand may
// come to over the short chain's. Measured over foldCostSeed on ClickHouse
// 26.8, the chain of 50 folded in 0.48 s and 8.9 MiB and the chain of 1,000
// in 8.0 s and 165 MiB, 0.83 times the wall and 0.93 times the memory per
// operand; on chDB 26.5, on a loaded host, the chain of 1,000 took 0.32
// times the chain of 50's wall per operand. Copying every operand's flags
// at each step, the chain of 50 took 0.45 s and 44 MiB on ClickHouse 26.8,
// the chain of 400 5.75 s and 1.63 GiB, 1.6 times the wall and 4.6 times the
// memory per operand, and the chain of 1,000 did not run within 6 GiB; on
// chDB it did not run within twice the chain of 50's memory per operand.
// Each bound lies well clear of both.
const (
	foldDistinctWallRatioBound   = 3
	foldDistinctMemoryRatioBound = 2
)

// TestSpansetChainFoldDistinctOperandsCost_ChDB pins #4760: the fold of a
// chain of distinct spanset filters, as /api/search renders it, takes wall
// time and peak memory linear in its distinct operands, within
// foldDistinctWallRatioBound and foldDistinctMemoryRatioBound times the
// short chain's per operand. Copying every operand's flags at each step of
// the fold, and each span's flags for each operand to lay them out operand
// by operand, made both quadratic.
func TestSpansetChainFoldDistinctOperandsCost_ChDB(t *testing.T) {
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
	search := func(operands int) string {
		expr, err := ast.Parse(distinctFoldChain(">>", operands, 0))
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		ctx := tql.WithSearchWindow(tql.WithSearchTraceLimit(context.Background(), scanWindowEmitLimit), start, end)
		plan, err := tql.Lower(ctx, expr, s)
		if err != nil {
			t.Fatalf("lower: %v", err)
		}
		sql, args, err := chsql.Emit(emitCtx, plan)
		if err != nil {
			t.Fatalf("emit: %.300v", err)
		}
		if !strings.Contains(sql, "_sf_kept") {
			t.Fatalf("the chain of %d distinct filters did not render through the fold", operands)
		}
		return "SELECT count() FROM (" + profile.InlineArgs(sql, args) + ")"
	}
	short, tall := search(foldDistinctShortOperands), search(foldDistinctTallOperands)
	height := float64(foldDistinctTallOperands) / foldDistinctShortOperands
	shortWall, shortRows := foldBestRun(t, sess, short)
	shortPeak := foldPeakMemory(t, sess, short)
	// The tall chain runs once, within its memory bound: a run past it fails
	// with ClickHouse's memory limit error. One run of it suffices for its
	// wall, which a fold linear in its operands keeps far below its bound;
	// the short chain's, which the ratio divides by, is the least of
	// foldCostRuns.
	bound := int64(foldDistinctMemoryRatioBound * height * float64(shortPeak))
	t.Logf("the chain of %d runs under %d bytes, %d times the chain of %d's %d MiB per operand",
		foldDistinctTallOperands, bound, foldDistinctMemoryRatioBound, foldDistinctShortOperands, shortPeak>>20)
	tallWall, tallRows := foldBestRunUnder(t, sess, tall+foldMemorySettings(bound), 1)
	t.Logf("a chain of %d: %d rows, %.3fs, %d MiB; a chain of %d: %d rows, %.3fs",
		foldDistinctShortOperands, shortRows, shortWall, shortPeak>>20, foldDistinctTallOperands, tallRows, tallWall)
	if tallRows != shortRows {
		t.Errorf("the chain of %d read %d rows, the chain of %d %d", foldDistinctTallOperands, tallRows, foldDistinctShortOperands, shortRows)
	}
	if ratio := tallWall / shortWall / height; ratio > foldDistinctWallRatioBound {
		t.Errorf("the chain of %d took %.3fs, %.2fx the chain of %d's %.3fs per operand, past %dx",
			foldDistinctTallOperands, tallWall, ratio, foldDistinctShortOperands, shortWall, foldDistinctWallRatioBound)
	}
}
