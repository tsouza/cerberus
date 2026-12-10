//go:build chdb

package chsql_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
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

// foldCostSeed is foldCostTraces traces of ten spans, one every
// foldCostTraceEvery from foldCostLead before the search window
// (scanWindowEmitBounds) on: each a root over three children over two
// grandchildren each, with durations spread over 1 to foldCostDurations
// nanoseconds, so each `duration > k` filter of a chain matches spans of
// its own.
func foldCostSeed() string {
	start, _ := scanWindowEmitBounds()
	return fmt.Sprintf("INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, "+
		"StatusCode, StatusMessage, ScopeName, ScopeVersion, SpanAttributes, ResourceAttributes) "+
		"SELECT leftPad(lower(hex(intDiv(number, 10))), 32, '0'), leftPad(lower(hex(number)), 16, '0'), "+
		"multiIf(number %% 10 = 0, '', number %% 10 <= 3, leftPad(lower(hex(number - number %% 10)), 16, '0'), "+
		"leftPad(lower(hex(number - 3)), 16, '0')), 'op', 'Server', cityHash64(number) %% %d + 1, "+
		"fromUnixTimestamp64Nano(toInt64(%d + intDiv(number, 10) * %d + number %% 10)), "+
		"'Unset', '', '', '', map(), map('service.name', 'svc') FROM numbers(%d)",
		foldCostDurations, start.Add(-foldCostLead).UnixNano(), foldCostTraceEvery.Nanoseconds(), foldCostTraces*10)
}

// The traces foldCostSeed holds: about 90 in the search window and 450 in
// its trace window, a few hundred times faster to fold than a
// production-sized window while each costs what it would there.
const (
	foldCostTraces     = 1080
	foldCostTraceEvery = 20 * time.Second
	foldCostLead       = 3 * time.Hour
	foldCostDurations  = 2000
)

// foldCostHeight is the chain height TestSpansetChainFoldSharedMarksCost_ChDB
// compares the two fold inputs at, within the about 170 distinct operands up
// to which ClickHouse parses the fold over written filters' statement; and
// foldCostTallHeight one past it, whose fold over shared marks must answer.
const (
	foldCostHeight     = 100
	foldCostTallHeight = 200
)

// The most the fold over shared marks may cost over the fold over written
// filters of the same chain. Measured on chDB 26.5 over foldCostSeed at
// foldCostHeight, the shared marks took 1.19 s to the written filters' 3.30
// s and peaked at 176 MiB to their 192, reading the same 21,600 rows; each
// bound leaves room for runner noise.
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
// fold over shared marks reads the rows the fold over written filters reads,
// in no more wall time and peak memory, for a chain of distinct filters both
// render (foldCostHeight), and the search statement of a chain past the
// written filters' parse depth (foldCostTallHeight) answers, reading the rows
// the shorter chain's reads.
func TestSpansetChainFoldSharedMarksCost_ChDB(t *testing.T) {
	sess, err := chdb.NewSession("")
	if err != nil {
		t.Fatalf("open chdb session: %v", err)
	}
	t.Cleanup(func() { _, _ = foldQuery(sess, "DROP TABLE IF EXISTS otel_traces") })
	for _, stmt := range []string{"DROP TABLE IF EXISTS otel_traces", anchorWindowSpansDDL, foldCostSeed()} {
		if _, err := foldQuery(sess, stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	start, end := scanWindowEmitBounds()
	s := schema.DefaultOTelTraces()
	emitCtx := chsql.WithSpansTable(context.Background(), s.SpansTable)
	plan := func(t *testing.T, operands int) chplan.Node {
		t.Helper()
		expr, err := ast.Parse(distinctFoldChain(">>", operands, 0))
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
	t.Run(strconv.Itoa(foldCostHeight), func(t *testing.T) {
		head := chainHead(plan(t, foldCostHeight))
		written := counted(t, func() (string, []any, error) { return chsql.FoldSpansetChainWritten(emitCtx, head) })
		shared := counted(t, func() (string, []any, error) { return chsql.FoldSpansetChainShared(emitCtx, head) })
		wwall, wrows := foldBestRun(t, sess, written)
		swall, srows := foldBestRun(t, sess, shared)
		wpeak := foldPeakMemory(t, sess, written)
		t.Logf("written: %d rows, %.3fs, %d MiB; shared: %d rows, %.3fs", wrows, wwall, wpeak>>20, srows, swall)
		if srows != wrows {
			t.Errorf("the shared marks read %d rows, the written filters %d", srows, wrows)
		}
		if ratio := swall / wwall; ratio > foldCostWallRatioBound {
			t.Errorf("the shared marks took %.2fx the written filters' wall, past %.2fx", ratio, foldCostWallRatioBound)
		}
		bound := int64(foldCostMemoryRatioBound * float64(wpeak))
		if _, err := foldQuery(sess, shared+foldMemorySettings(bound)); err != nil {
			t.Errorf("the shared marks do not run within %.2fx the written filters' peak memory, %d bytes: %.300v", foldCostMemoryRatioBound, bound, err)
		}
	})
	t.Run(strconv.Itoa(foldCostTallHeight), func(t *testing.T) {
		search := func(operands int) string {
			return counted(t, func() (string, []any, error) { return chsql.Emit(emitCtx, plan(t, operands)) })
		}
		_, short := foldBestRun(t, sess, search(foldCostHeight))
		_, tall := foldBestRun(t, sess, search(foldCostTallHeight))
		if tall != short {
			t.Errorf("%d distinct operands read %d rows, %d read %d", foldCostTallHeight, tall, foldCostHeight, short)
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
	best, rows := 0.0, uint64(0)
	for range foldCostRuns {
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
