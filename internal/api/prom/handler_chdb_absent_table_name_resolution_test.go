//go:build chdb

// chDB round-trips of regex `__name__` queries on a deployment whose
// metric gauge table does not exist. A selector with no pinned name scans
// the gauge and sum tables through `merge()`, which skips an absent
// table, so these queries answer from the tables that exist; the name
// resolution that prunes the scan reads each table by name, and must
// never be built over the absent one.

package prom_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
)

// The tables of the absent-gauge deployment. Their names are this test's
// own, so no other test's seed creates or drops them in chDB's shared
// catalog; the gauge table is configured and never created.
const (
	absentGaugeTable     = "absent_gauge_nr_gauge"
	absentGaugeSum       = "absent_gauge_nr_sum"
	absentGaugeHistogram = "absent_gauge_nr_histogram"
	absentGaugeExp       = "absent_gauge_nr_exp"
)

// absentGaugeStart bounds the seeded samples: one per minute over
// [absentGaugeStart+20m, absentGaugeStart+45m].
var absentGaugeStart = time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)

// absentGaugeSamples is how many one-minute samples each series holds.
const absentGaugeSamples = 26

// absentGaugeSeed creates the sum, classic and exponential histogram
// tables, each holding one series, and no gauge table.
func absentGaugeSeed() string {
	var sum, hist, exp []string
	for i := range absentGaugeSamples {
		at := fmt.Sprintf("toDateTime64('%s', 9)",
			absentGaugeStart.Add(20*time.Minute+time.Duration(i)*time.Minute).Format("2006-01-02 15:04:05.000"))
		v := 10 * (i + 1)
		sum = append(sum, fmt.Sprintf("('nr_absent_c_total', '', '', map('job', 'c'), %s, %d, true)", at, v))
		hist = append(hist, fmt.Sprintf("('nr_absent_h', '', '', map('job', 'h'), %s, %d, %d, [%d, %d], [0.5])", at, 2*v, v, v, v))
		exp = append(exp, fmt.Sprintf("('nr_absent_e', '', '', map('job', 'e'), %s, %d, %d, 0, 0, 0, [%d], 0, [], 2)", at, v, v, v))
	}
	return "DROP TABLE IF EXISTS " + absentGaugeTable + ";\n" +
		nameResolutionTableDDL(absentGaugeSum, sumTableColumns, nameResolutionKeyByName) +
		nameResolutionTableDDL(absentGaugeHistogram, histogramTableColumns, nameResolutionKeyByName) +
		nameResolutionTableDDL(absentGaugeExp, expHistogramTableColumns+`, AggregationTemporality Int32`, nameResolutionKeyByName) +
		"INSERT INTO " + absentGaugeSum + " (MetricName, MetricDescription, MetricUnit, Attributes, TimeUnix, Value, IsMonotonic) VALUES " + strings.Join(sum, ", ") + ";\n" +
		"INSERT INTO " + absentGaugeHistogram + " (MetricName, MetricDescription, MetricUnit, Attributes, TimeUnix, Count, Sum, BucketCounts, ExplicitBounds) VALUES " + strings.Join(hist, ", ") + ";\n" +
		"INSERT INTO " + absentGaugeExp + " (MetricName, MetricDescription, MetricUnit, Attributes, TimeUnix, Count, Sum, Scale, ZeroCount, PositiveOffset, PositiveBucketCounts, NegativeOffset, NegativeBucketCounts, AggregationTemporality) VALUES " + strings.Join(exp, ", ") + ";\n"
}

// The columns past the common ones of each metric table kind the name
// resolution tests create.
const (
	gaugeTableColumns        = `Value Float64`
	sumTableColumns          = `Value Float64, IsMonotonic Bool`
	histogramTableColumns    = `Count UInt64, Sum Float64, BucketCounts Array(UInt64), ExplicitBounds Array(Float64)`
	expHistogramTableColumns = `Count UInt64, Sum Float64, Scale Int32, ZeroCount UInt64, PositiveOffset Int32, PositiveBucketCounts Array(UInt64), NegativeOffset Int32, NegativeBucketCounts Array(UInt64)`
)

// nameResolutionKeyByName is the sorting key of a metric table as the DDL
// creates it.
const nameResolutionKeyByName = `ORDER BY (MetricName, TimeUnix)`

// nameResolutionTableDDL creates table with the columns every metric table
// carries, then columns, sorted and set up by engineTail.
func nameResolutionTableDDL(table, columns, engineTail string) string {
	const common = `MetricName String, MetricDescription String, MetricUnit String, Attributes Map(String, String), ResourceAttributes Map(String, String), ServiceName String, TimeUnix DateTime64(9)`
	return "CREATE TABLE " + table + " (" + common + ", " + columns + ") ENGINE = MergeTree() " + engineTail + ";\n"
}

// unknownTableCounter counts the statements ClickHouse rejects for naming a
// metric table that does not exist: UNKNOWN_TABLE, or a merge() over no
// existing table.
type unknownTableCounter struct {
	*chclienttest.Client
	rejected atomic.Int64
}

func (c *unknownTableCounter) count(err error) error {
	if chclient.IsUnknownTable(err) || chclient.IsMergeOfNoTable(err) {
		c.rejected.Add(1)
	}
	return err
}

func (c *unknownTableCounter) Query(ctx context.Context, sql string, args ...any) ([]chclient.Sample, error) {
	out, err := c.Client.Query(ctx, sql, args...)
	return out, c.count(err)
}

func (c *unknownTableCounter) QueryCursor(ctx context.Context, sql string, args ...any) (chclient.Cursor, error) {
	out, err := c.Client.QueryCursor(ctx, sql, args...)
	return out, c.count(err)
}

func (c *unknownTableCounter) QueryStrings(ctx context.Context, sql string, args ...any) ([]string, error) {
	out, err := c.Client.QueryStrings(ctx, sql, args...)
	return out, c.count(err)
}

func TestQuery_RegexName_AbsentGaugeTable_ChDB(t *testing.T) {
	c := &unknownTableCounter{Client: chclienttest.NewChDB(t)}
	c.Seed(t, absentGaugeSeed())
	s := schema.DefaultOTelMetrics()
	s.GaugeTable, s.SumTable, s.HistogramTable, s.ExpHistogramTable = absentGaugeTable, absentGaugeSum, absentGaugeHistogram, absentGaugeExp
	mux := http.NewServeMux()
	prom.New(c, s, nil).Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	rangeStart := absentGaugeStart.Add(30 * time.Minute)
	rangeEnd := absentGaugeStart.Add(45 * time.Minute)
	every := []string{
		"nr_absent_c_total/c",
		"nr_absent_e/e",
		"nr_absent_h_bucket/h",
		"nr_absent_h_bucket/h",
		"nr_absent_h_count/h",
		"nr_absent_h_sum/h",
	}
	cases := []struct {
		name  string
		path  string
		query string
		// series is `<__name__>/<job>` per series answered, sorted.
		series []string
	}{
		{"selector", "/api/v1/query_range", `{__name__=~"nr_absent_.*"}`, every},
		{"literal set", "/api/v1/query_range", `{__name__=~"nr_absent_c_total|nr_absent_g"}`, []string{"nr_absent_c_total/c"}},
		{"rate", "/api/v1/query_range", `rate({__name__=~"nr_absent_c.*"}[5m])`, []string{"/c"}},
		{"subquery", "/api/v1/query_range", `max_over_time({__name__=~"nr_absent_c.*"}[10m:1m])`, []string{"/c"}},
		{"instant", "/api/v1/query", `{__name__=~"nr_absent_.*"}`, every},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := url.Values{"query": {tc.query}}
			if tc.path == "/api/v1/query" {
				q.Set("time", fmt.Sprint(rangeEnd.Unix()))
			} else {
				q.Set("start", fmt.Sprint(rangeStart.Unix()))
				q.Set("end", fmt.Sprint(rangeEnd.Unix()))
				q.Set("step", "300")
			}
			resp, err := http.Get(srv.URL + tc.path + "?" + q.Encode())
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			body := readBody(t, resp)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s: status=%d body=%s", tc.query, resp.StatusCode, body)
			}
			if got := absentGaugeSeries(t, body); !slices.Equal(got, tc.series) {
				t.Errorf("%s: series = %v, want %v", tc.query, got, tc.series)
			}
		})
	}
	// The first query learns the gauge table is absent; every later one
	// lowers knowing it, so ClickHouse rejects no other statement.
	if got := c.rejected.Load(); got != 1 {
		t.Errorf("UNKNOWN_TABLE rejections = %d, want 1 (the first query's, before the handler knew)", got)
	}
}

// absentGaugeSeries reduces a query or query_range answer to
// `<__name__>/<job>` per series, sorted.
func absentGaugeSeries(t *testing.T, body string) []string {
	t.Helper()
	var r struct {
		Data struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatalf("decode: %v; body=%s", err, body)
	}
	out := make([]string, 0, len(r.Data.Result))
	for _, s := range r.Data.Result {
		out = append(out, s.Metric["__name__"]+"/"+s.Metric["job"])
	}
	sort.Strings(out)
	return out
}
