//go:build chdb

// Lever: a TraceQL statement evaluates each trace over the statement window
// widened by the maximum trace duration, and reads no further.
//
// A structural relation, its root walk and closure, and the nested-set
// numbering read the trace window: the statement window W (a search's
// request window, a metrics query's RangeWindow input span) widened by
// CERBERUS_TEMPO_MAX_TRACE_DURATION on both sides, so a trace overlapping W
// is evaluated whole. That costs reads beyond W, bounded by the trace window
// — and nothing may read past it. A metrics pipeline over a direct relation
// (`{ } > { } | count_over_time()`) or a spanset operation used to read its
// partner side, or its operands, with no window at all: the RangeWindow
// bounds the rows the metric counts outside the scan, the relation's root
// walk bounds the partner's spans to rooted ones by a
// `(TraceId, SpanId) IN (...)` test, and neither prunes a partition of the
// scan itself, which read full retention.
//
// This guard seeds the OTel-CH spans table over many days, partitioned by
// the hour rather than the exporter's day so a partition is as fine as the
// window, drives the real handler for representative metrics and search
// shapes over a one-hour window, records every statement the handler sends,
// and asks ClickHouse for each statement's read estimate (EXPLAIN ESTIMATE).
// Each physical scan of the spans table may read at most the partitions the
// trace window covers, so a statement's estimate may not exceed its scan
// count times the rows of those partitions. A scan of full retention, or one
// widened past the trace window by more than a partition, breaks the bound.
package perf

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
)

const (
	// traceWindowDays is how many days the corpus spans: enough that one
	// full-retention scan reads several times what every in-window scan of a
	// statement reads together.
	traceWindowDays = 10
	// traceWindowTraces / traceWindowSpansPerTrace size the corpus: each
	// trace is a root and a chain of children, all on one day.
	traceWindowTraces        = 100_000
	traceWindowSpansPerTrace = 4
	// traceWindowDayIdx is the day the request window lies in.
	traceWindowDayIdx = 5
	// traceWindowSecondsPerDay spreads each day's traces over its seconds,
	// under a day so every trace stays in one day-partition.
	traceWindowSecondsPerDay = 80_000
	// traceWindowSearchLimit is the /api/search limit the search shapes send.
	traceWindowSearchLimit = 20
)

// traceWindowEpoch is the corpus's first day.
var traceWindowEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// traceWindowSpansDDL is the OTel-CH spans table, partitioned by the hour.
const traceWindowSpansDDL = `CREATE TABLE otel_traces (
    Timestamp DateTime64(9),
    TraceId String,
    SpanId String,
    ParentSpanId String,
    SpanName LowCardinality(String),
    SpanKind LowCardinality(String),
    Duration Int64,
    StatusCode LowCardinality(String),
    StatusMessage String,
    ScopeName String,
    ScopeVersion String,
    SpanAttributes Map(String, String),
    ResourceAttributes Map(String, String)
) ENGINE = MergeTree()
PARTITION BY toStartOfHour(Timestamp)
ORDER BY (SpanName, toDateTime(Timestamp))`

// traceWindowSpansInsert seeds traceWindowTraces traces of
// traceWindowSpansPerTrace spans: span 0 a Server root, each later span the
// child of the one before it, a second apart, named after its depth.
func traceWindowSpansInsert() string {
	return fmt.Sprintf(`INSERT INTO otel_traces
SELECT
    toDateTime64('%s', 9)
        + INTERVAL (intDiv(number, %[2]d) %% %[3]d) DAY
        + INTERVAL (intDiv(number, %[2]d) %% %[4]d) SECOND
        + INTERVAL (number %% %[2]d) SECOND AS Timestamp,
    leftPad(lower(hex(intDiv(number, %[2]d))), 32, '0') AS TraceId,
    leftPad(lower(hex(number + 1)), 16, '0') AS SpanId,
    if(number %% %[2]d = 0, '', leftPad(lower(hex(number)), 16, '0')) AS ParentSpanId,
    concat('op-', toString(number %% %[2]d)) AS SpanName,
    if(number %% %[2]d = 0, 'Server', 'Internal') AS SpanKind,
    1000000 AS Duration,
    'Unset', '', '', '', map(), map('service.name', 'svc')
FROM numbers(%[5]d)
SETTINGS max_partitions_per_insert_block = 0`,
		traceWindowEpoch.Format("2006-01-02 15:04:05"),
		traceWindowSpansPerTrace, traceWindowDays, traceWindowSecondsPerDay,
		traceWindowTraces*traceWindowSpansPerTrace)
}

// statementRecorder records every statement the handler sends to ClickHouse.
type statementRecorder struct {
	*chclienttest.Client
	mu         sync.Mutex
	statements []recordedStatement
}

type recordedStatement struct {
	sql  string
	args []any
}

func (q *statementRecorder) record(sql string, args []any) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.statements = append(q.statements, recordedStatement{sql: sql, args: args})
}

func (q *statementRecorder) Query(ctx context.Context, sql string, args ...any) ([]chclient.Sample, error) {
	q.record(sql, args)
	return q.Client.Query(ctx, sql, args...)
}

func (q *statementRecorder) QueryStrings(ctx context.Context, sql string, args ...any) ([]string, error) {
	q.record(sql, args)
	return q.Client.QueryStrings(ctx, sql, args...)
}

// take returns the statements recorded since the last take and forgets them.
func (q *statementRecorder) take() []recordedStatement {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := q.statements
	q.statements = nil
	return out
}

// estimatedRows is ClickHouse's read estimate for a statement: the rows its
// scans read, summed over every table.
func estimatedRows(t *testing.T, c *chclienttest.Client, st recordedStatement) int64 {
	t.Helper()
	out, err := c.QueryStrings(context.Background(), "SELECT toString(sum(rows)) FROM (EXPLAIN ESTIMATE "+st.sql+")", st.args...)
	if err != nil || len(out) != 1 {
		t.Fatalf("EXPLAIN ESTIMATE: %v (%d rows)\nSQL: %s", err, len(out), st.sql)
	}
	n, err := strconv.ParseInt(out[0], 10, 64)
	if err != nil {
		t.Fatalf("EXPLAIN ESTIMATE rows %q: %v", out[0], err)
	}
	return n
}

// summaryLookupAlias marks the search response's root-metadata lookup
// (resolveTraceRoots): its root-span-name aggregate's alias. The lookup is
// keyed by the trace ids the search returns, not by a window, so it lies
// outside the bound this guard holds the statement a query lowers to.
const summaryLookupAlias = "AS `RootSpanName`"

// spansScans counts the physical scans of the spans table a statement
// renders.
func spansScans(sql string) int {
	return strings.Count(sql, "`otel_traces`")
}

// TestTraceWindowReadBound_ChDB drives each shape through the handler and
// bounds every statement it sends by the partitions the trace window covers.
func TestTraceWindowReadBound_ChDB(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, traceWindowSpansDDL)
	c.Seed(t, traceWindowSpansInsert())
	s := schema.DefaultOTelTraces()
	rec := &statementRecorder{Client: c}
	h := tempo.New(rec, s, "v-test", nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	day := traceWindowEpoch.AddDate(0, 0, traceWindowDayIdx)
	start, end := day.Add(10*time.Hour), day.Add(11*time.Hour)
	traceStart, traceEnd := start.Add(-time.Minute-s.MaxTraceDuration), end.Add(s.MaxTraceDuration)
	covered, err := c.QueryStrings(context.Background(), fmt.Sprintf(
		"SELECT toString(count()) FROM otel_traces WHERE toStartOfHour(Timestamp) BETWEEN toStartOfHour(fromUnixTimestamp64Nano(%d)) AND toStartOfHour(fromUnixTimestamp64Nano(%d))",
		traceStart.UnixNano(), traceEnd.UnixNano(),
	))
	if err != nil || len(covered) != 1 {
		t.Fatalf("count the trace window's partitions: %v", err)
	}
	partitionRows, err := strconv.ParseInt(covered[0], 10, 64)
	if err != nil || partitionRows == 0 {
		t.Fatalf("the trace window's partitions hold %q rows: %v", covered[0], err)
	}

	window := url.Values{
		"start": {strconv.FormatInt(start.Unix(), 10)},
		"end":   {strconv.FormatInt(end.Unix(), 10)},
	}
	for _, tc := range []struct {
		path, query string
	}{
		{"/api/metrics/query_range", `{ } > { } | count_over_time()`},
		{"/api/metrics/query_range", `{ } >> { } | count_over_time()`},
		{"/api/metrics/query_range", `{ } ~ { } | count_over_time()`},
		{"/api/metrics/query_range", `{ } &> { } | count_over_time()`},
		{"/api/metrics/query_range", `{ } !> { } | count_over_time()`},
		{"/api/metrics/query_range", `{ nestedSetLeft > 0 } | count_over_time()`},
		{"/api/metrics/query_range", `{ name = "op-1" } && { name = "op-2" } | count_over_time()`},
		{"/api/search", `{ name = "op-0" } >> { name = "op-3" }`},
		{"/api/search", `{ name = "op-1" } > { name = "op-2" }`},
		{"/api/search", `{ name = "op-0" } !>> { name = "op-3" }`},
		{"/api/search", `{ name = "op-0" } &>> { name = "op-3" }`},
		{"/api/search", `{ name = "op-3" } | select(nestedSetParent)`},
		{"/api/search", `{ name = "op-3" } | by(name)`},
		{"/api/search", `{ name = "op-3" } | coalesce()`},
		{"/api/search", `({ nestedSetParent < 0 } &>> { kind = server }) || ({ nestedSetParent < 0 }) | select(nestedSetParent)`},
	} {
		t.Run(tc.path+"/"+tc.query, func(t *testing.T) {
			params := url.Values{"q": {tc.query}}
			maps.Copy(params, window)
			if tc.path == "/api/search" {
				params.Set("limit", strconv.Itoa(traceWindowSearchLimit))
			} else {
				params.Set("step", "60s")
			}
			resp, err := http.Get(srv.URL + tc.path + "?" + params.Encode())
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			body := readAll(t, resp)
			statements := rec.take()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d: %s", resp.StatusCode, body)
			}
			if len(statements) == 0 {
				t.Fatal("the handler sent no statement")
			}
			for i, st := range statements {
				if strings.Contains(st.sql, summaryLookupAlias) {
					// The search response's root-metadata lookup reads the
					// returned traces by id, not by window.
					continue
				}
				scans := spansScans(st.sql)
				rows := estimatedRows(t, c, st)
				t.Logf("statement %d: %d spans scans, %d rows estimated", i, scans, rows)
				if bound := int64(scans) * partitionRows; rows > bound {
					t.Errorf("statement %d reads %d rows, over its %d spans scans' bound of %d rows "+
						"(the trace window's %d-row partitions each): a scan reads past the trace window\nSQL: %s",
						i, rows, scans, bound, partitionRows, st.sql)
				}
			}
		})
	}
}
