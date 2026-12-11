//go:build chdb

// Lever: a windowed search chooses its traces by whether they overlap the
// request window, and pays for the traces whose matches all lie outside it
// only when the window leaves places free.
//
// /api/search ranks the traces with a matching span inside the request
// window W first. Only while fewer than `limit` of them match does it read
// the same search over W widened by CERBERUS_TEMPO_MAX_TRACE_DURATION (W+)
// and the extents of those traces, to fill the places with the overlapping
// traces whose matches lie outside W. A single-statement choice (the
// structure tab's root scope) gates every leaf of that complement on the
// ranking leaving places free, so ClickHouse reads none of it otherwise; any
// other search sends the complement's statement only then.
//
// This guard seeds a spans table partitioned by the hour with traces whose
// four spans lie a minute apart and drives the real handler:
//
//   - over a one-hour window, where the window fills the limit, a
//     single-statement choice reads, measured by ClickHouse's own read
//     limit, exactly what it reads with every condition its complement is
//     gated on forced false, and less than with them forced true; a
//     two-statement choice sends no statement reading trace extents;
//   - over a 30-second window, which a few traces' roots start in and the
//     traces started in the three minutes before it span, each search
//     returns every trace that overlaps it, as reference Tempo does — most
//     of them only through spans outside it.
package perf

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
)

const (
	// overlapChoiceTraces is how many traces the corpus holds, one starting
	// every overlapChoiceTraceSpacing, over two days.
	overlapChoiceTraces = 17_280
	// overlapChoiceSpansPerTrace spans of a trace each start a minute after
	// the one before (overlapChoiceSpanGap), lasting a millisecond: a trace
	// lasts three minutes and no span reaches the next.
	overlapChoiceSpansPerTrace = 4
	// overlapChoiceSearchLimit is the limit the searches send: above every
	// sparse answer, below every dense one.
	overlapChoiceSearchLimit = 50
)

// overlapChoiceTraceSpacing / overlapChoiceSpanGap / overlapChoiceSpanDuration
// shape the corpus (see the constants above).
const (
	overlapChoiceTraceSpacing = 10 * time.Second
	overlapChoiceSpanGap      = time.Minute
	overlapChoiceSpanDuration = time.Millisecond
)

// overlapChoiceEpoch is the corpus's first instant.
var overlapChoiceEpoch = time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)

// overlapChoiceSpansInsert seeds overlapChoiceTraces traces: span 0 a Server
// root named op-0, each later span the child of the one before it, named
// after its depth.
func overlapChoiceSpansInsert() string {
	return fmt.Sprintf(`INSERT INTO otel_traces
SELECT
    toDateTime64('%s', 9)
        + toIntervalSecond(intDiv(number, %[2]d) * %[3]d)
        + toIntervalSecond((number %% %[2]d) * %[4]d) AS Timestamp,
    leftPad(lower(hex(intDiv(number, %[2]d))), 32, '0') AS TraceId,
    leftPad(lower(hex(number + 1)), 16, '0') AS SpanId,
    if(number %% %[2]d = 0, '', leftPad(lower(hex(number)), 16, '0')) AS ParentSpanId,
    concat('op-', toString(number %% %[2]d)) AS SpanName,
    if(number %% %[2]d = 0, 'Server', 'Internal') AS SpanKind,
    %[5]d AS Duration,
    'Unset', '', '', '', map(), map('service.name', 'svc')
FROM numbers(%[6]d)
SETTINGS max_partitions_per_insert_block = 0`,
		overlapChoiceEpoch.Format("2006-01-02 15:04:05"),
		overlapChoiceSpansPerTrace, int(overlapChoiceTraceSpacing/time.Second), int(overlapChoiceSpanGap/time.Second),
		overlapChoiceSpanDuration.Nanoseconds(), overlapChoiceTraces*overlapChoiceSpansPerTrace)
}

// complementGate matches the WHERE condition a single-statement choice gates
// its complement on, the ranking's traces fewer than the limit, written with
// the limit inline; the same condition in the complement's leaves and its
// overlap test's read carries the limit as a bound argument.
var complementGate = regexp.MustCompile("length\\(`?_cerberus_chosen_first`?\\) < " + strconv.Itoa(overlapChoiceSearchLimit))

// chosenLength matches every reading of the ranking's count of chosen
// traces, which each of the complement's gates compares with the limit.
var chosenLength = regexp.MustCompile("length\\(`?_cerberus_chosen_first`?\\)")

// complementClosed and complementOpen replace every chosenLength with a
// count at the limit, and with none, so that each gate is false, and true,
// whatever traces the ranking chose. The ranking's scalar is still evaluated
// for its other readings, so the reads differ only by what the complement
// reads.
var (
	complementClosed = strconv.Itoa(overlapChoiceSearchLimit)
	complementOpen   = "0"
)

// overlapChoiceStructureQuery is the Traces Drilldown structure tab's
// search, whose nested-set numbering chooses its traces by their roots in
// one statement.
const overlapChoiceStructureQuery = `({ nestedSetParent < 0 } &>> { kind = server }) || ({ nestedSetParent < 0 }) | select(nestedSetParent, nestedSetLeft, nestedSetRight)`

// maxRowsRead bounds rowsRead's search: far above anything a statement over
// the corpus reads.
const maxRowsRead int64 = 1 << 30

// traceExtentMarker is a fragment only the statements that read trace
// extents (chplan.TraceOverlap) carry.
const traceExtentMarker = "_cerb_trace_end_ns"

// TestSearchOverlapChoice_ChDB drives the handler over a dense and a sparse
// window and bounds what each statement reads.
func TestSearchOverlapChoice_ChDB(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, traceWindowSpansDDL)
	c.Seed(t, overlapChoiceSpansInsert())
	s := schema.DefaultOTelTraces()
	rec := &statementRecorder{Client: c}
	h := tempo.New(rec, s, "v-test", nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	search := func(t *testing.T, query string, start, end time.Time) ([]string, []recordedStatement) {
		t.Helper()
		params := url.Values{"q": {query}, "limit": {strconv.Itoa(overlapChoiceSearchLimit)}}
		maps.Copy(params, url.Values{"start": {strconv.FormatInt(start.Unix(), 10)}, "end": {strconv.FormatInt(end.Unix(), 10)}})
		resp, err := http.Get(srv.URL + "/api/search?" + params.Encode())
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		body := readAll(t, resp)
		statements := rec.take()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d: %s", resp.StatusCode, body)
		}
		var sr tempo.SearchResponse
		if err := json.Unmarshal([]byte(body), &sr); err != nil {
			t.Fatalf("decode: %v", err)
		}
		ids := make([]string, 0, len(sr.Traces))
		for _, tr := range sr.Traces {
			ids = append(ids, tr.TraceID)
		}
		slices.Sort(ids)
		return ids, statements
	}

	t.Run("dense", func(t *testing.T) {
		start := overlapChoiceEpoch.Add(10 * time.Hour)
		end := start.Add(time.Hour)
		for _, tc := range []struct {
			query string
			// singleStatement reports a shape choosing in one statement,
			// whose complement is gated; any other sends its complement
			// as a statement of its own.
			singleStatement bool
		}{
			{overlapChoiceStructureQuery, true},
			{`{ name = "op-0" }`, false},
			{`{ name = "op-3" } | by(name)`, false},
			{`{ name = "op-0" } >> { name = "op-3" }`, false},
			{`{ name = "op-0" } && { name = "op-1" }`, false},
			{`{ } | count() > 3`, false},
		} {
			t.Run(tc.query, func(t *testing.T) {
				ids, statements := search(t, tc.query, start, end)
				if len(ids) != overlapChoiceSearchLimit {
					t.Fatalf("returned %d traces, want the limit %d", len(ids), overlapChoiceSearchLimit)
				}
				gated := 0
				for i, st := range statements {
					if strings.Contains(st.sql, summaryLookupAlias) {
						continue
					}
					if !tc.singleStatement {
						if strings.Contains(st.sql, traceExtentMarker) {
							t.Errorf("statement %d reads trace extents while the window fills the limit\nSQL: %s", i, st.sql)
						}
						continue
					}
					if !complementGate.MatchString(st.sql) {
						continue
					}
					gated++
					closed, open := st, st
					closed.sql = chosenLength.ReplaceAllString(st.sql, complementClosed)
					open.sql = chosenLength.ReplaceAllString(st.sql, complementOpen)
					read, readClosed, readOpen := rowsRead(t, c, st), rowsRead(t, c, closed), rowsRead(t, c, open)
					t.Logf("statement %d reads %d rows; %d with its complement closed, %d open", i, read, readClosed, readOpen)
					if read != readClosed {
						t.Errorf("statement %d reads %d rows, %d with its complement's conditions false: the complement reads while the window fills the limit\nSQL: %s", i, read, readClosed, st.sql)
					}
					if readOpen <= read {
						t.Errorf("statement %d reads %d rows with its complement open, no more than the %d it reads: the measure cannot see the complement\nSQL: %s", i, readOpen, read, st.sql)
					}
				}
				if tc.singleStatement && gated == 0 {
					t.Error("no statement chooses its traces with a gated complement")
				}
			})
		}
	})

	t.Run("sparse", func(t *testing.T) {
		// A few roots start in these 30 seconds; the traces started in the
		// three minutes before them span them.
		start := overlapChoiceEpoch.Add(10*time.Hour + 2*overlapChoiceSpanGap + 5*time.Second)
		end := start.Add(30 * time.Second)
		widenedStart, widenedEnd := start.Add(-s.MaxTraceDuration), end.Add(s.MaxTraceDuration)
		for _, query := range []string{
			`{ name = "op-0" }`,
			`{ name = "op-2" }`,
			`{ name = "op-0" } >> { name = "op-3" }`,
			`{ name = "op-1" } && { name = "op-2" }`,
			`{ } | count() > 3`,
			`{ name = "op-3" } | by(name)`,
			overlapChoiceStructureQuery,
		} {
			t.Run(query, func(t *testing.T) {
				ids, _ := search(t, query, start, end)
				want := overlappingTraces(t, c, start, end, widenedStart, widenedEnd)
				if !slices.Equal(ids, want) {
					t.Errorf("returned %d traces %v, want the %d overlapping the window %v", len(ids), ids, len(want), want)
				}
			})
		}
	})
}

// rowsReadWithin re-runs st under a ClickHouse read limit of bound rows and
// returns the error that limit raises, nil when st reads no more.
func rowsReadWithin(t *testing.T, c *chclienttest.Client, st recordedStatement, bound int64) error {
	t.Helper()
	ctx := chclient.WithQuerySetting(context.Background(), "max_rows_to_read", bound)
	ctx = chclient.WithQuerySetting(ctx, "read_overflow_mode", "throw")
	// One reading thread: the limit is checked block by block, and blocks
	// read in parallel reach it in an order that varies between runs.
	ctx = chclient.WithQuerySetting(ctx, "max_threads", 1)
	_, err := c.QueryStrings(ctx, "SELECT toString(count()) FROM ("+st.sql+")", st.args...)
	return err
}

// overlappingTraces is every trace of the corpus whose extent overlaps
// [start, end] — its earliest span start at or before end, its latest span
// end at or after start — read over the widened window, sorted.
func overlappingTraces(t *testing.T, c *chclienttest.Client, start, end, widenedStart, widenedEnd time.Time) []string {
	t.Helper()
	ids, err := c.QueryStrings(context.Background(), fmt.Sprintf(`SELECT TraceId FROM otel_traces
WHERE Timestamp BETWEEN fromUnixTimestamp64Nano(%d) AND fromUnixTimestamp64Nano(%d)
GROUP BY TraceId
HAVING min(Timestamp) <= fromUnixTimestamp64Nano(%d) AND max(toUnixTimestamp64Nano(Timestamp) + Duration) >= %d
ORDER BY TraceId`, widenedStart.UnixNano(), widenedEnd.UnixNano(), end.UnixNano(), start.UnixNano()))
	if err != nil {
		t.Fatalf("overlapping traces: %v", err)
	}
	if len(ids) == 0 || len(ids) >= overlapChoiceSearchLimit {
		t.Fatalf("%d traces overlap the sparse window, want some under the limit %d", len(ids), overlapChoiceSearchLimit)
	}
	return ids
}

// rowsRead is the rows st reads: the least read limit it runs within.
func rowsRead(t *testing.T, c *chclienttest.Client, st recordedStatement) int64 {
	t.Helper()
	lo, hi := int64(0), maxRowsRead
	for lo < hi {
		mid := (lo + hi) / 2
		if rowsReadWithin(t, c, st, mid) == nil {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}
