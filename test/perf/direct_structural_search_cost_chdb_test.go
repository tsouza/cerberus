//go:build chdb

// Sentinel: a direct structural search (`>`, `<`, `~` and their negated and
// union forms) costs no more than cerberus v1.25.0's statement for the same
// request at production scale.
//
// A windowed search evaluates every trace it reads over the request window
// widened by the maximum trace duration (chplan.WindowTraceEvaluation), so a
// relation's partner side and its rootedness gate read three hours of spans
// for a one-hour search. The gate is where that read multiplies: walking
// each trace down from its roots reads the widened window once per level of
// the deepest trace. The test runs the statement cerberus sends today and
// the one v1.25.0 sent (testdata/direct_structural_search_v1.25.0.sql,
// v1.25.0's engine.DryRunSQL for the same request, arguments written in)
// over the same corpus, and holds the rows it reads, its peak memory and
// its wall time to v1.25.0's.
package perf

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chdb-io/chdb-go/chdb"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/costtest"
	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
	"github.com/tsouza/cerberus/test/perf/profile"
)

// directCostDatabase is the database the corpus is written to, dropped when
// the test ends.
const directCostDatabase = "direct_structural_cost"

// directCostQuery is the search the sentinel measures, over the request
// window directCostStart..directCostEnd, keeping directCostLimit traces: the
// production-scale request of cerberus issue #4929.
const (
	directCostQuery = `{ name = "op-1" } !< { name = "op-2" }`
	directCostLimit = 20
)

// directCostStartUnix is the request window's start, 2026-03-05 10:00 UTC,
// inside the corpus's fifth day; directCostWindow is its length.
const (
	directCostStartUnix = 1772704800
	directCostWindow    = time.Hour
)

// directCostReference is v1.25.0's statement for the request.
const directCostReference = "testdata/direct_structural_search_v1.25.0.sql"

// directCostTraces is the number of traces of the whole corpus.
const directCostTraces = 1_000_000

// directCostSeed is the format of the statement that writes a run of the
// corpus's traces, given the first one's number and how many: a week of spans
// in the production schema, one trace of eight spans every 604.8 ms from
// 2026-03-01 00:00 UTC. Each span is named op-<k>, k its position in the
// trace: op-0 the root, op-1, op-3 and op-4 its children, op-5 to op-7 a
// chain under op-4, and op-2 the child of op-1 in every second trace and of
// the root in the others.
const directCostSeed = `INSERT INTO otel_traces (Timestamp, TraceId, SpanId, ParentSpanId, SpanName, SpanKind, ServiceName,
    ResourceAttributes, ScopeName, SpanAttributes, Duration, StatusCode)
SELECT
  toDateTime64('2026-03-01 00:00:00', 9, 'UTC') + toIntervalNanosecond(t * 604800000 + s * 10000000) AS Timestamp,
  lower(hex(cityHash64(t, 'trace'))) || lower(hex(cityHash64(t, 'trace2'))) AS TraceId,
  lower(hex(cityHash64(t, s))) AS SpanId,
  multiIf(s = 0, '', s = 2 AND t %% 2 = 0, lower(hex(cityHash64(t, 1))), s >= 5, lower(hex(cityHash64(t, s - 1))),
    lower(hex(cityHash64(t, 0)))) AS ParentSpanId,
  'op-' || toString(s) AS SpanName,
  ['Server', 'Client', 'Internal'][1 + s %% 3] AS SpanKind,
  'svc-' || toString(s %% 4) AS ServiceName,
  map('service.name', 'svc-' || toString(s %% 4), 'k8s.namespace.name', 'ns-' || toString(t %% 10),
    'host.name', 'host-' || toString(t %% 50)) AS ResourceAttributes,
  'scope' AS ScopeName,
  map('http.method', if(s %% 3 = 0, 'GET', 'POST'), 'http.status_code', toString(200 + (t %% 7) * 50),
    'user.id', toString(t %% 1000)) AS SpanAttributes,
  toUInt64(5000000 + (cityHash64(t, s, 'd') %% 50000000)) AS Duration,
  if((t + s) %% 13 = 0, 'Error', if((t + s) %% 5 = 0, 'Ok', 'Unset')) AS StatusCode
FROM (SELECT number AS t FROM numbers(%d, %d)) ARRAY JOIN range(8) AS s
SETTINGS max_partitions_per_insert_block = 100`

// The wall-time comparison: directCostPairs interleaved pairs, the first
// directCostWarmup of them discarded. The bound is the latency gate's floor:
// today's statement may take at most 5% more wall time than v1.25.0's.
const (
	directCostPairs          = 6
	directCostWarmup         = 1
	directCostWallRatioBound = 1.05
)

// The peak-memory search: the least max_memory_usage, to within a
// directCostPeakPrecision-th, between directCostMinPeak and directCostMaxPeak
// under which a statement runs.
const (
	directCostMinPeak       = 1 << 20
	directCostMaxPeak       = 4 << 30
	directCostPeakPrecision = 20
)

// directCostSession opens a chDB session on a database holding the corpus's
// traces from number first on, traces of them, dropped when the test ends.
func directCostSession(t *testing.T, first, traces int) *chdb.Session {
	t.Helper()
	sess, err := chdb.NewSession("")
	if err != nil {
		t.Fatalf("open chdb session: %v", err)
	}
	for _, stmt := range []string{"DROP DATABASE IF EXISTS " + directCostDatabase, "CREATE DATABASE " + directCostDatabase, "USE " + directCostDatabase} {
		if _, err := directCostRun(sess, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	t.Cleanup(func() {
		_, _ = directCostRun(sess, "USE default")
		_, _ = directCostRun(sess, "DROP DATABASE IF EXISTS "+directCostDatabase)
	})
	stmts, err := ddl.RenderAll(ddl.Config{Database: directCostDatabase}, []ddl.Signal{ddl.Traces})
	if err != nil {
		t.Fatalf("render the traces DDL: %v", err)
	}
	spans := schema.DefaultOTelTraces().SpansTable
	for _, stmt := range append(stmts, fmt.Sprintf(directCostSeed, first, traces), "OPTIMIZE TABLE "+spans+" FINAL") {
		if _, err := directCostRun(sess, stmt); err != nil {
			t.Fatalf("seed: %.300v", err)
		}
	}
	return sess
}

func TestDirectStructuralSearchCost_ChDB(t *testing.T) {
	sess := directCostSession(t, 0, directCostTraces)
	reference, err := os.ReadFile(directCostReference)
	if err != nil {
		t.Fatalf("read v1.25.0's statement: %v", err)
	}
	before := strings.TrimSpace(string(reference))
	after := directCostStatement(t, directCostQuery)

	if b, a := directCostAnswer(t, sess, before), directCostAnswer(t, sess, after); a != b {
		t.Fatalf("the statement answers %s, v1.25.0's %s", a, b)
	}
	var beforeRows, afterRows uint64
	walls := costtest.ComparePaired(directCostPairs, directCostWarmup,
		directCostTimed(t, sess, before, &beforeRows), directCostTimed(t, sess, after, &afterRows))
	beforePeak, afterPeak := directCostPeak(t, sess, before), directCostPeak(t, sess, after)
	t.Logf("v1.25.0: %d rows, %d MiB, %v; now: %d rows, %d MiB, %v; wall %.2fx (pairs %.2f)",
		beforeRows, beforePeak>>20, walls.Before, afterRows, afterPeak>>20, walls.After, walls.Ratio, walls.PairRatios)
	if afterRows > beforeRows {
		t.Errorf("the statement reads %d rows, v1.25.0's %d", afterRows, beforeRows)
	}
	if _, err := directCostRun(sess, after+directCostMemorySettings(beforePeak)); err != nil {
		t.Errorf("the statement does not run within v1.25.0's peak memory, %d bytes: %.300v", beforePeak, err)
	}
	if walls.Ratio > directCostWallRatioBound {
		t.Errorf("the statement takes %.2fx v1.25.0's wall time (pairs %.2f), past %.2fx", walls.Ratio, walls.PairRatios, directCostWallRatioBound)
	}
}

// directCostStatement is the statement cerberus sends for query over the
// request window, a metrics query stepping by the minute, its arguments
// written in.
func directCostStatement(t *testing.T, query string) string {
	t.Helper()
	start := time.Unix(directCostStartUnix, 0).UTC()
	ctx := tempo.ExplainContext(context.Background(), start, start.Add(directCostWindow), directCostLimit)
	eng := &engine.Engine{Optimizer: optimizer.Default()}
	dr, err := eng.DryRunSQL(ctx, tempo.NewExplainLang(schema.DefaultOTelTraces(), time.Minute), query)
	if err != nil {
		t.Fatalf("the statement: %v", err)
	}
	return profile.InlineArgs(dr.SQL, dr.Args)
}

// directCostAnswer is the spans statement answers with, as their count and
// the sum of their (TraceId, SpanId) hashes.
func directCostAnswer(t *testing.T, sess *chdb.Session, statement string) string {
	t.Helper()
	out, err := directCostRun(sess, "SELECT count() AS n, sum(cityHash64(Attributes['__cerberus_traceID'], Attributes['__cerberus_spanID'])) AS h FROM ("+statement+")")
	if err != nil {
		t.Fatalf("answer: %.300v", err)
	}
	var answer struct {
		Data []struct {
			N json.Number `json:"n"`
			H json.Number `json:"h"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &answer); err != nil || len(answer.Data) != 1 {
		t.Fatalf("decode the answer %.300q: %v", out, err)
	}
	return answer.Data[0].N.String() + " spans, hash " + answer.Data[0].H.String()
}

// directCostTimed runs statement once per call, records the rows it read
// in rows and returns its wall time, as ClickHouse reports both.
func directCostTimed(t *testing.T, sess *chdb.Session, statement string, rows *uint64) func() time.Duration {
	return func() time.Duration {
		out, err := directCostRun(sess, statement+" SETTINGS use_query_condition_cache = 0")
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
		*rows = answer.Statistics.RowsRead
		return time.Duration(answer.Statistics.Elapsed * float64(time.Second))
	}
}

// directCostPeak is the least max_memory_usage, to within a
// directCostPeakPrecision-th, under which statement runs.
func directCostPeak(t *testing.T, sess *chdb.Session, statement string) int64 {
	t.Helper()
	within := func(bytes int64) error {
		_, err := directCostRun(sess, statement+directCostMemorySettings(bytes))
		return err
	}
	lo, hi := int64(directCostMinPeak), int64(directCostMaxPeak)
	if err := within(hi); err != nil {
		t.Fatalf("run: %.300v", err)
	}
	for hi-lo > hi/directCostPeakPrecision {
		mid := lo + (hi-lo)/2
		if within(mid) != nil {
			lo = mid
		} else {
			hi = mid
		}
	}
	// chDB hands what a statement past its memory limit had written so far to
	// the statement after it.
	if _, err := directCostRun(sess, "SELECT 1"); err != nil {
		t.Fatalf("drain: %v", err)
	}
	return hi
}

// directCostMemorySettings runs a statement under max_memory_usage = bytes,
// its granule filters computed afresh.
func directCostMemorySettings(bytes int64) string {
	return " SETTINGS use_query_condition_cache = 0, max_memory_usage = " + strconv.FormatInt(bytes, 10)
}

// directCostRun runs stmt in sess and returns its answer in JSON.
func directCostRun(sess *chdb.Session, stmt string) (string, error) {
	res, err := sess.Query(stmt, "JSON")
	if err != nil {
		return "", err
	}
	if e := res.Error(); e != nil {
		return "", e
	}
	return res.String(), nil
}
